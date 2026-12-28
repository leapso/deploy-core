package core

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/s3"

	"github.com/docker/docker/api/types/mount"
)

func (r *Run) FileName() string { return strings.TrimSuffix(path.Base(r.objectKey), ".enc") }

// OpenRun opens a backup in clear text.
func (e *Engine) OpenRun(ctx context.Context, id string) (*Run, io.ReadCloser, error) {
	r, err := e.run(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if r.Status != StSucceeded || r.objectKey == "" {
		return nil, nil, apierr.Conflict("not_available", "this backup did not complete")
	}
	d, err := e.destination(ctx, r.DestinationID)
	if err != nil {
		return nil, nil, err
	}
	body, err := d.client().Get(ctx, r.objectKey)
	if err != nil {
		return nil, nil, apierr.New(502, "storage_error", "could not read from %s: %s", d.Name, err)
	}
	if !r.Encrypted {
		return r, body, nil
	}
	pass, err := e.Passphrase(ctx)
	if err != nil {
		body.Close()
		return nil, nil, err
	}
	plain, err := s3.Decrypt(body, pass)
	if err != nil {
		body.Close()
		return nil, nil, err
	}
	return r, plain, nil
}

type RestoreIn struct {
	SafetyBackup *bool  `json:"safetyBackup"`
	ServiceID    string `json:"serviceId"` // another database of the same engine
}

func (e *Engine) Restore(ctx context.Context, id string, in RestoreIn) (*Job, error) {
	r, err := e.run(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.Status != StSucceeded {
		return nil, apierr.Conflict("not_available", "this backup did not complete")
	}
	if r.Kind == "config" {
		return nil, apierr.Conflict("offline_only", "the configuration is restored while Deploy is stopped: download the archive and extract it into its data folder")
	}
	if in.ServiceID != "" && r.Kind != "database" {
		return nil, apierr.BadField("serviceId", "for databases only")
	}
	safety := in.SafetyBackup == nil || *in.SafetyBackup
	steps := []Step{{ID: "fetch", Label: "Download and check the backup"}}
	if safety {
		steps = append(steps, Step{ID: "safety", Label: "Back up the current data"})
	}
	steps = append(steps, Step{ID: "stop", Label: "Stop linked services"}, Step{ID: "restore", Label: "Restore"}, Step{ID: "start", Label: "Restart linked services"})
	spec := JobSpec{Type: "restore", Title: "Restore " + r.Label, ProjectID: r.ProjectID, Steps: steps, Locks: []string{}}
	x := &restore{e: e, run: r, safety: safety}
	switch r.Kind {
	case "database":
		target := in.ServiceID
		if target == "" {
			target = r.ServiceID
		}
		p, row, _, db, err := e.databaseService(ctx, target)
		if err != nil {
			if in.ServiceID == "" {
				return nil, apierr.Conflict("target_missing", "this database no longer exists: choose another database with the same engine (serviceId)")
			}
			return nil, fieldTo("serviceId", err)
		}
		if eng := strings.Fields(r.Engine); len(eng) > 0 && eng[0] != db.Engine {
			return nil, apierr.BadField("serviceId", "this backup comes from %s, not %s", eng[0], db.Engine)
		}
		if e.runningContainer(ctx, row) == nil {
			return nil, apierr.Conflict("not_running", "%s must be online to be restored", row.Name)
		}
		x.p, x.row, x.db = p, row, db
		all := []string{row.ID}
		for _, n := range p.dependents(row.Name) {
			if d := p.Row(n); d != nil && d.DeploymentID != "" {
				all, x.deps = append(all, d.ID), append(x.deps, d.ID)
			}
		}
		spec.ProjectID, spec.ServiceIDs, spec.Locks, spec.Title = p.ID, all, p.lockKeys(all...), "Restore "+row.Name
	case "volume":
		p, err := e.Project(ctx, r.ProjectID)
		if err != nil || p.File.Volume(r.Volume) == nil {
			return nil, apierr.Conflict("target_missing", "the volume %s no longer exists in the project", r.Volume)
		}
		x.p = p
		if l := p.volumeRows(r.Volume); len(l) > 0 {
			spec.ServiceIDs, spec.Locks = l, p.lockKeys(l...)
		}
	}
	return e.StartJob(ctx, spec, x.do)
}

func fieldTo(field string, err error) error { return apierr.BadField(field, "%s", err) }

type restore struct {
	e      *Engine
	run    *Run
	safety bool
	p      *Project
	row    *ServiceRow
	db     *Database
	deps   []string
}

func (x *restore) do(ctx context.Context, j *JobRun) error {
	e, r := x.e, x.run
	dir, err := e.tmpDir("restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "archive")
	// Everything is downloaded and checked before touching the data.
	if err := j.Do(ctx, "fetch", func() error {
		_, body, err := e.OpenRun(ctx, r.ID)
		if err != nil {
			return err
		}
		defer body.Close()
		var n int64
		err = writeFile(file, func(w io.Writer) (err error) {
			n, err = io.Copy(w, body)
			return err
		})
		if err == nil && strings.HasSuffix(r.FileName(), ".gz") {
			err = checkGzip(file)
		}
		if err != nil {
			return fmt.Errorf("unreadable backup: %w", err)
		}
		j.Info(r.Label, "Backup from %s downloaded (%s)", r.StartedAt.In(e.Location(ctx)).Format("02/01/2006 15:04"), human(n))
		return nil
	}); err != nil {
		return err
	}
	if x.safety {
		if err := j.Do(ctx, "safety", func() error {
			p := &Plan{Kind: r.Kind, ProjectID: r.ProjectID, ServiceID: r.ServiceID, Volume: r.Volume, Path: r.Path, DestinationID: r.DestinationID, Encrypt: true, RetentionDays: 30}
			if x.row != nil {
				p.ServiceID, p.ProjectID = x.row.ID, x.p.ID
			}
			if own, err := e.plan(ctx, r.PlanID); err == nil && own.ServiceID == p.ServiceID {
				p = own
			}
			s, err := e.runBackup(ctx, j, p, "safety")
			if err == nil {
				j.SetResult(map[string]any{"safetyRunId": s.ID})
			}
			return err
		}); err != nil {
			return fmt.Errorf("fallback backup: %w", err)
		}
	}
	resume := func() error { return nil }
	defer func() { _ = resume() }() // whatever happens, the services come back
	if err := j.Do(ctx, "stop", func() (err error) {
		list := e.containersOf(ctx, x.p, x.deps)
		if r.Kind == "volume" {
			list = e.using(ctx, x.p.volumeName(x.p.File, r.Volume))
		}
		resume, err = e.pause(ctx, j, list)
		return err
	}); err != nil {
		return err
	}
	if err := j.Do(ctx, "restore", func() error {
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		defer f.Close()
		switch r.Kind {
		case "volume":
			vol := x.p.volumeName(x.p.File, r.Volume)
			if err := e.Docker.EnsureVolume(ctx, vol, "", nil, e.Docker.Labels("volume", dockerx.LabelProject, x.p.ID, dockerx.LabelVolume, r.Volume)); err != nil {
				return err
			}
			return e.untar(ctx, mount.Mount{Type: mount.TypeVolume, Source: vol, Target: "/data"}, true, f)
		case "folder": // files added since then are kept
			return e.untar(ctx, mount.Mount{Type: mount.TypeBind, Source: r.Path, Target: "/data"}, false, f)
		}
		c := e.runningContainer(ctx, x.row)
		if c == nil {
			return fmt.Errorf("the database is no longer online")
		}
		if x.db.Engine == "redis" {
			return e.restoreRedis(ctx, x, c, f)
		}
		return e.Docker.ExecStream(ctx, c.ID, dbTool{x.db.Engine}.restore(x.row.ID == r.ServiceID), f, nil)
	}); err != nil {
		return err
	}
	return j.Do(ctx, "start", func() error {
		if err := resume(); err != nil {
			return err
		}
		ev := Event{Type: "backup.restored", Severity: "success", ProjectID: r.ProjectID, ServiceID: r.ServiceID, JobID: j.ID(), Message: r.Label + " restored"}
		if x.row != nil {
			ev.ProjectID, ev.ServiceID = x.p.ID, x.row.ID
		}
		e.Emit(ctx, ev, map[string]any{"runId": r.ID, "backupDate": r.StartedAt})
		return nil
	})
}

func checkGzip(file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, z)
	return err
}

func (e *Engine) untar(ctx context.Context, m mount.Mount, empty bool, in io.Reader) error {
	script := "tar xzf - -C /data"
	if empty {
		script = "find /data -mindepth 1 -delete && " + script
	}
	return e.Docker.RunHelper(ctx, dockerx.HelperImage, []string{"sh", "-c", script}, []mount.Mount{m}, in, nil)
}

// restoreRedis replaces dump.rdb while Redis is stopped.
func (e *Engine) restoreRedis(ctx context.Context, x *restore, c *dockerx.ContainerInfo, in io.Reader) error {
	out, err := e.execOut(ctx, c.ID, sh(`redis-cli `+redisAuth+` config get appendonly`))
	if err != nil {
		return err
	}
	if strings.HasSuffix(out, "yes") {
		return fmt.Errorf(`can't restore with "appendonly yes": remove this Redis option, redeploy, then restore`)
	}
	i := slices.IndexFunc(c.Mounts, func(m dockerx.MountPoint) bool { return m.Target == "/data" })
	if i < 0 {
		return fmt.Errorf("the Redis data is not in a volume")
	}
	m := mount.Mount{Type: mount.Type(c.Mounts[i].Type), Source: c.Mounts[i].Source, Target: "/data"}
	if err := e.Docker.Stop(ctx, c.ID, time.Minute); err != nil {
		return err
	}
	err = e.Docker.RunHelper(ctx, dockerx.HelperImage, []string{"sh", "-c", `cat > /data/.restore.rdb && chown --reference=/data /data/.restore.rdb 2>/dev/null; chmod 644 /data/.restore.rdb; mv /data/.restore.rdb /data/dump.rdb`}, []mount.Mount{m}, in, nil)
	bg, cancel := detached(3 * time.Minute)
	defer cancel()
	if e2 := e.Docker.Start(bg, c.ID); err == nil {
		err = e2
	}
	if err == nil {
		err = e.waitDB(bg, c.ID, dbTool{"redis"}, 2*time.Minute)
	}
	return err
}

func human(n int64) string {
	f, u := float64(n), []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for f >= 1024 && i < len(u)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, u[i])
}
