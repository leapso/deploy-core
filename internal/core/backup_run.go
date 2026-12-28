package core

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/ids"
	"deploy-core/internal/s3"
	"deploy-core/internal/store"

	"github.com/docker/docker/api/types/mount"
)

type Run struct {
	ID            string     `json:"id"`
	PlanID        string     `json:"planId,omitempty"`
	JobID         string     `json:"jobId,omitempty"`
	Kind          string     `json:"kind"`
	ProjectID     string     `json:"projectId,omitempty"`
	ServiceID     string     `json:"serviceId,omitempty"`
	Volume        string     `json:"volume,omitempty"`
	Path          string     `json:"path,omitempty"`
	Scope         string     `json:"scope,omitempty"`
	Label         string     `json:"label"`
	Engine        string     `json:"engine,omitempty"` // "postgres 17"
	DestinationID string     `json:"destinationId"`
	Trigger       string     `json:"trigger"` // manual | schedule | safety | upgrade
	Actor         string     `json:"actor,omitempty"`
	Status        string     `json:"status"` // running | succeeded | failed
	SizeBytes     int64      `json:"sizeBytes"`
	Encrypted     bool       `json:"encrypted"`
	Error         string     `json:"error,omitempty"`
	DurationMs    *int64     `json:"durationMs"`
	StartedAt     time.Time  `json:"startedAt"`
	FinishedAt    *time.Time `json:"finishedAt"`
	objectKey     string
}

const runCols = `id, plan_id, job_id, kind, project_id, service_id, volume, path, scope, label, engine, destination_id, trigger, actor, status, object_key, size_bytes, encrypted, error, started_at, finished_at`

func scanRun(sc store.Scanner) (*Run, error) {
	var r Run
	var st string
	var fin sql.NullString
	err := sc.Scan(&r.ID, &r.PlanID, &r.JobID, &r.Kind, &r.ProjectID, &r.ServiceID, &r.Volume, &r.Path, &r.Scope, &r.Label, &r.Engine, &r.DestinationID, &r.Trigger, &r.Actor, &r.Status, &r.objectKey, &r.SizeBytes,
		&r.Encrypted, &r.Error, &st, &fin)
	r.StartedAt, r.FinishedAt = store.Time(st), store.TimePtr(fin)
	if r.FinishedAt != nil {
		d := r.FinishedAt.Sub(r.StartedAt).Milliseconds()
		r.DurationMs = &d
	}
	return &r, err
}

func (e *Engine) runs(ctx context.Context, where string, limit int, args ...any) ([]*Run, error) {
	return store.Query(ctx, e.St.DB, scanRun, `SELECT `+runCols+` FROM backup_runs `+where+` ORDER BY id DESC LIMIT `+strconv.Itoa(limit), args...)
}

type RunFilter struct {
	ServiceID, ProjectID, PlanID, Kind, After string
	Statuses                                  []string
	Limit                                     int
}

func (e *Engine) Runs(ctx context.Context, f RunFilter) ([]*Run, string, error) {
	var w where
	w.eq("service_id", f.ServiceID)
	w.eq("project_id", f.ProjectID)
	w.eq("plan_id", f.PlanID)
	w.eq("kind", f.Kind)
	w.in("status", f.Statuses)
	if f.After != "" {
		w.add(`id < ?`, f.After)
	}
	list, err := e.runs(ctx, w.sql(), f.Limit+1, w.args...)
	list, next := cutPage(list, f.Limit, func(r *Run) string { return r.ID })
	return list, next, err
}

func (e *Engine) run(ctx context.Context, id string) (*Run, error) {
	r, err := store.Get(ctx, e.St.DB, scanRun, `SELECT `+runCols+` FROM backup_runs WHERE id = ?`, id)
	return r, nf(err, "backup")
}

type RunIn struct {
	PlanIDs   []string `json:"planIds"`
	ServiceID string   `json:"serviceId"`
	All       bool     `json:"all"`
}

// StartBackups runs routines right away.
func (e *Engine) StartBackups(ctx context.Context, in RunIn) (*Job, error) {
	list, err := e.Plans(ctx, PlanFilter{ServiceID: in.ServiceID})
	if err != nil {
		return nil, err
	}
	switch {
	case in.ServiceID != "":
		if len(list) == 0 {
			return nil, apierr.Conflict("no_plan", "this service has no backup routine")
		}
	case in.All:
		if len(list) == 0 {
			return nil, apierr.Conflict("no_plan", "no backup routine")
		}
	case len(in.PlanIDs) == 0:
		return nil, apierr.BadField("planIds", "specify planIds, serviceId or all")
	default:
		for _, id := range in.PlanIDs {
			if !slices.ContainsFunc(list, func(p *Plan) bool { return p.ID == id }) {
				return nil, apierr.BadField("planIds", "unknown routine: %s", id)
			}
		}
		list = slices.DeleteFunc(list, func(p *Plan) bool { return !slices.Contains(in.PlanIDs, p.ID) })
	}
	return e.startBackups(ctx, list, "manual")
}

func (e *Engine) startBackups(ctx context.Context, list []*Plan, trigger string) (*Job, error) {
	names, _ := e.serviceNames(ctx)
	spec := JobSpec{Type: "backup", Trigger: trigger}
	for _, p := range list {
		p.Label = label(p, names, nil)
		spec.Steps = append(spec.Steps, Step{ID: p.ID, Label: p.Label, ServiceID: p.ServiceID})
		spec.Locks = append(spec.Locks, "backup:"+p.ID)
		if p.ServiceID != "" {
			spec.ServiceIDs = append(spec.ServiceIDs, p.ServiceID)
		}
	}
	spec.Title, spec.ProjectID = "Back up "+list[0].Label, list[0].ProjectID
	if len(list) > 1 {
		spec.Title, spec.ProjectID = fmt.Sprintf("Back up %d items", len(list)), ""
	}
	return e.StartJob(ctx, spec, func(ctx context.Context, j *JobRun) error {
		failed := []string{}
		done := []string{}
		for _, p := range list { // a failure does not prevent the next ones
			err := j.Do(ctx, p.ID, func() error {
				keys, err := e.backupLocks(ctx, p)
				if err != nil {
					return err
				}
				free, err := e.locks.wait(ctx, keys, j.ID(), "Back up "+p.Label)
				if err != nil {
					return err
				}
				defer free()
				r, err := e.runBackup(ctx, j, p, trigger)
				if r != nil {
					done = append(done, r.ID)
				}
				return err
			})
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				j.Error(p.Label, "%s", err)
				failed = append(failed, p.Label+": "+err.Error())
			}
		}
		j.SetResult(map[string]any{"runIds": done})
		if len(failed) > 0 {
			return fmt.Errorf("%s", strings.Join(failed, " ; "))
		}
		return nil
	})
}

// backupLocks: a deployment must not replace the container during the copy.
func (e *Engine) backupLocks(ctx context.Context, p *Plan) ([]string, error) {
	if p.Kind == "database" {
		return []string{"service:" + p.ServiceID}, nil
	}
	if p.Kind == "volume" && p.StopService {
		proj, err := e.Project(ctx, p.ProjectID)
		if err != nil {
			return nil, err
		}
		if l := proj.volumeRows(p.Volume); len(l) > 0 {
			return proj.lockKeys(l...), nil
		}
	}
	return nil, nil
}

// volumeRows: services whose live version uses this volume.
func (p *Project) volumeRows(volume string) []string {
	out := []string{}
	for _, r := range p.Rows {
		s := p.Specs[r.Name]
		if r.Deployed() {
			_, s = p.deployedFile(r)
		}
		if s != nil && mounts(s, volume) {
			out = append(out, r.ID)
		}
	}
	return out
}

// runBackup performs a full backup; the caller holds the locks.
func (e *Engine) runBackup(ctx context.Context, j *JobRun, p *Plan, trigger string) (*Run, error) {
	r := &Run{ID: ids.New(ids.Run), PlanID: p.ID, JobID: j.ID(), Kind: p.Kind, ProjectID: p.ProjectID, ServiceID: p.ServiceID, Volume: p.Volume, Path: p.Path, Scope: p.Scope, Label: p.Label,
		DestinationID: p.DestinationID, Trigger: trigger, Actor: j.job.Actor, Status: StRunning, Encrypted: p.Encrypt || p.Kind == "config", StartedAt: store.Now()}
	if r.Label == "" {
		names, _ := e.serviceNames(ctx)
		r.Label = label(p, names, nil)
	}
	if err := e.St.Exec(ctx, `INSERT INTO backup_runs (id, plan_id, job_id, kind, project_id, service_id, volume, path, scope, label, destination_id, trigger, actor, status, encrypted, started_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.PlanID, r.JobID, r.Kind, r.ProjectID, r.ServiceID, r.Volume, r.Path, r.Scope, r.Label, r.DestinationID, r.Trigger, r.Actor, r.Status, r.Encrypted, store.TS(r.StartedAt)); err != nil {
		return nil, err
	}
	hash := ""
	if p.Kind == "config" {
		hash = e.configHash(ctx, p.Scope)
	}
	err := e.execBackup(ctx, j, p, r)
	t := store.Now()
	r.FinishedAt, r.Status = &t, StSucceeded
	if err != nil {
		r.Status, r.Error = StFailed, err.Error()
		if ctx.Err() != nil {
			r.Error = "cancelled"
		}
	}
	bg := context.WithoutCancel(ctx)
	if e2 := e.St.Exec(bg, `UPDATE backup_runs SET status = ?, error = ?, object_key = ?, size_bytes = ?, engine = ?, finished_at = ? WHERE id = ?`, r.Status, r.Error, r.objectKey, r.SizeBytes, r.Engine, store.TS(t), r.ID); e2 != nil {
		e.Log.Error("backup run", "err", e2)
	}
	data := map[string]any{"runId": r.ID, "planId": r.PlanID, "kind": r.Kind, "sizeBytes": r.SizeBytes, "error": r.Error, "trigger": trigger}
	if err != nil {
		if ctx.Err() == nil {
			e.Emit(bg, Event{Type: "backup.failed", Severity: "error", ProjectID: r.ProjectID, ServiceID: r.ServiceID, JobID: r.JobID, Message: "Backup of " + r.Label + " failed"}, data)
		}
		return r, err
	}
	if hash != "" && p.ID != "" {
		_ = e.St.SetSetting(bg, "backup.hash."+p.ID, hash)
	}
	e.Emit(bg, Event{Type: "backup.succeeded", Severity: "success", ProjectID: r.ProjectID, ServiceID: r.ServiceID, JobID: r.JobID, Message: "Backup of " + r.Label + " finished"}, data)
	e.retention(ctx, p)
	return r, nil
}

func (e *Engine) execBackup(ctx context.Context, j *JobRun, p *Plan, r *Run) error {
	d, err := e.destination(ctx, p.DestinationID)
	if err != nil {
		return err
	}
	dir, err := e.tmpDir("backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "archive")
	var ext string
	if err := writeFile(file, func(w io.Writer) (err error) {
		ext, err = e.produce(ctx, j, p, r, w)
		return err
	}); err != nil {
		return err
	}
	if st, err := os.Stat(file); err != nil || st.Size() == 0 {
		return fmt.Errorf("the resulting backup is empty")
	}
	if r.Encrypted {
		pass, err := e.Passphrase(ctx)
		if err != nil {
			return err
		}
		in, err := os.Open(file)
		if err != nil {
			return err
		}
		defer in.Close()
		if err := writeFile(file+".enc", func(w io.Writer) error { return s3.Encrypt(w, in, pass) }); err != nil {
			return fmt.Errorf("encryption: %w", err)
		}
		file, ext = file+".enc", ext+".enc"
	}
	host, _ := os.Hostname()
	safe := func(s string) string {
		return strings.Trim(keyRe.ReplaceAllString(s, "-"), "-.")
	}
	name := r.Label
	if n, err := e.Project(ctx, p.ProjectID); err == nil {
		name = n.Name + "-" + name
	}
	key := path.Join(d.Prefix, safe(host), p.Kind, safe(name), r.StartedAt.Format("2006-01-02T15-04-05Z")+"-"+strings.ToLower(ids.Short(r.ID))+"."+ext)
	j.Info(r.Label, "Uploading to %s", d.Name)
	n, err := d.client().PutFile(ctx, key, file)
	if err != nil {
		e.noteDestination(d.ID, err)
		return fmt.Errorf("upload to %s: %w", d.Name, err)
	}
	r.objectKey, r.SizeBytes = key, n
	j.Info(r.Label, "Backup sent (%s)", human(n))
	return nil
}

// writeFile creates a private file. An error on close (disk full) counts too.
func writeFile(name string, fill func(io.Writer) error) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(fill(f), f.Close())
}

func (e *Engine) produce(ctx context.Context, j *JobRun, p *Plan, r *Run, w io.Writer) (string, error) {
	switch p.Kind {
	case "database":
		_, row, _, db, err := e.databaseService(ctx, p.ServiceID)
		if err != nil {
			return "", err
		}
		c := e.runningContainer(ctx, row)
		if c == nil {
			return "", fmt.Errorf("the database must be online")
		}
		r.Engine = strings.TrimSpace(db.Engine + " " + db.Version)
		cmd, ext := dbTool{db.Engine}.dump()
		j.Info(r.Label, "Exporting the database")
		return ext, e.Docker.ExecStream(ctx, c.ID, cmd, nil, w)
	case "volume":
		proj, err := e.Project(ctx, p.ProjectID)
		if err != nil {
			return "", err
		}
		vol := proj.volumeName(proj.File, p.Volume)
		if !e.Docker.VolumeExists(ctx, vol) {
			return "", fmt.Errorf("the volume %s doesn't exist on the server yet", p.Volume)
		}
		if p.StopService {
			resume, err := e.pause(ctx, j, e.using(ctx, vol))
			defer func() { _ = resume() }()
			if err != nil {
				return "", err
			}
		}
		j.Info(r.Label, "Copying the volume")
		return "tar.gz", e.tarMount(ctx, mount.Mount{Type: mount.TypeVolume, Source: vol, Target: "/data", ReadOnly: true}, w)
	case "folder":
		j.Info(r.Label, "Copying the folder")
		return "tar.gz", e.tarMount(ctx, mount.Mount{Type: mount.TypeBind, Source: p.Path, Target: "/data", ReadOnly: true}, w)
	}
	if p.Scope == "compose" {
		return "tar.gz", e.composeArchive(ctx, w)
	}
	return "tar.gz", e.configArchive(ctx, w)
}

func (e *Engine) tarMount(ctx context.Context, m mount.Mount, w io.Writer) error {
	return e.Docker.RunHelper(ctx, dockerx.HelperImage, []string{"tar", "czf", "-", "-C", "/data", "."}, []mount.Mount{m}, nil, w)
}

// pause stops containers; resume restarts them in reverse order, only once.
// resume is always usable, even after an error.
func (e *Engine) pause(ctx context.Context, j *JobRun, list []dockerx.ContainerInfo) (resume func() error, err error) {
	stopped := []dockerx.ContainerInfo{}
	resume = func() error {
		bg, cancel := detached(2 * time.Minute)
		defer cancel()
		var first error
		for _, c := range slices.Backward(stopped) {
			if err := e.Docker.Start(bg, c.ID); err != nil {
				j.Error("", "%s couldn't be restarted: %s", c.Name, err)
				if first == nil {
					first = err
				}
			}
		}
		stopped = nil
		e.markDirty()
		return first
	}
	for _, c := range list {
		if c.State != "running" && c.State != "restarting" {
			continue
		}
		j.Info("", "Stopping %s", c.Name)
		if err := e.Docker.Stop(ctx, c.ID, 30*time.Second); err != nil {
			return resume, err
		}
		stopped = append(stopped, c)
	}
	return resume, nil
}

// using: containers that mount a volume.
func (e *Engine) using(ctx context.Context, vol string) []dockerx.ContainerInfo {
	e.markDirty()
	return slices.DeleteFunc(slices.Clone(e.containers(ctx)), func(c dockerx.ContainerInfo) bool {
		return !slices.ContainsFunc(c.Mounts, func(m dockerx.MountPoint) bool { return m.Type == "volume" && m.Source == vol })
	})
}

// containersOf: live containers of these services.
func (e *Engine) containersOf(ctx context.Context, p *Project, ids []string) []dockerx.ContainerInfo {
	out := []dockerx.ContainerInfo{}
	for _, id := range ids {
		if r := p.RowByID(id); r != nil {
			out = append(out, serviceContainers(e.containers(ctx), id, r.DeploymentID)...)
		}
	}
	return out
}

// configHash changes when the configuration changes (not on every Git token renewal).
func (e *Engine) configHash(ctx context.Context, scope string) string {
	q := []string{`SELECT id || name || updated_at FROM projects ORDER BY id`}
	if scope != "compose" {
		q = append(q, `SELECT id || name || deployment_id FROM services ORDER BY id`, `SELECT id || updated_at FROM registries ORDER BY id`, `SELECT id || name || url FROM git_accounts ORDER BY id`,
			`SELECT id || updated_at FROM backup_destinations ORDER BY id`, `SELECT id || updated_at FROM backup_plans ORDER BY id`, `SELECT name FROM networks ORDER BY name`,
			`SELECT key || value FROM settings WHERE key LIKE 'logs.%' OR key LIKE 'metrics.%' OR key LIKE 'deploy.%' OR key IN ('timezone','interface.domain','cleanup.schedule') ORDER BY key`)
	}
	h := sha256.New()
	for _, s := range q {
		l, err := store.Query(ctx, e.St.DB, store.String, s)
		if err != nil {
			return ""
		}
		fmt.Fprintln(h, strings.Join(l, "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type archive struct {
	gz *gzip.Writer
	tw *tar.Writer
}

func newArchive(w io.Writer) *archive {
	gz := gzip.NewWriter(w)
	return &archive{gz, tar.NewWriter(gz)}
}

func (a *archive) add(name string, b []byte) error {
	if err := a.tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b)), ModTime: time.Now()}); err != nil {
		return err
	}
	_, err := a.tw.Write(b)
	return err
}

func (a *archive) close() error {
	if err := a.tw.Close(); err != nil {
		return err
	}
	return a.gz.Close()
}

// configArchive: snapshot of the database and encryption key. Put back in an empty data
// directory, it restores the whole server (except volumes).
func (e *Engine) configArchive(ctx context.Context, w io.Writer) error {
	dir, err := e.tmpDir("config-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	snap := filepath.Join(dir, "deploy.db")
	if _, err := e.St.DB.ExecContext(ctx, `VACUUM INTO ?`, snap); err != nil {
		return fmt.Errorf("copying the configuration: %w", err)
	}
	a := newArchive(w)
	for name, p := range map[string]string{"deploy.db": snap, "secret.key": filepath.Join(e.Opts.DataDir, "secret.key")} {
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := a.add(name, b); err != nil {
			return err
		}
	}
	return a.close()
}

// composeArchive: one folder per project, with its compose.yaml and .env.
func (e *Engine) composeArchive(ctx context.Context, w io.Writer) error {
	list, err := e.Projects(ctx)
	if err != nil {
		return err
	}
	a := newArchive(w)
	for _, p := range list {
		dir := Slug(p.Name) + "-" + strings.ToLower(ids.Short(p.ID))
		env := ""
		for _, v := range p.Env {
			env += v.Key + "='" + strings.ReplaceAll(v.Value, "'", `\'`) + "'\n"
		}
		if err := a.add(dir+"/compose.yaml", []byte(p.Compose)); err != nil {
			return err
		}
		if err := a.add(dir+"/.env", []byte(env)); err != nil {
			return err
		}
	}
	return a.close()
}

// retention deletes backups that are too old, never the last successful one.
func (e *Engine) retention(ctx context.Context, p *Plan) {
	if p.ID == "" {
		return
	}
	list, err := e.runs(ctx, `WHERE plan_id = ? AND status = 'succeeded'`, 100000, p.ID)
	if err != nil || len(list) < 2 {
		return
	}
	cut := time.Now().AddDate(0, 0, -p.RetentionDays)
	for _, r := range list[1:] {
		if r.StartedAt.Before(cut) {
			if err := e.deleteRun(ctx, r); err != nil {
				e.Log.Warn("backup retention", "run", r.ID, "err", err)
			}
		}
	}
}

// Passphrase returns the passphrase of encrypted archives (created on first use).
func (e *Engine) Passphrase(ctx context.Context) (string, error) {
	e.passMu.Lock()
	defer e.passMu.Unlock()
	if v := e.St.Setting(ctx, "backup.passphrase", ""); v != "" {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return "", err
		}
		return e.unseal(b)
	}
	p := GeneratePassword()
	return p, e.St.SetSetting(ctx, "backup.passphrase", base64.StdEncoding.EncodeToString(e.seal(p)))
}
