package core

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/ids"
	"deploy-core/internal/store"
)

type Plan struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"` // database | volume | folder | config
	Label         string     `json:"label"`
	ProjectID     string     `json:"projectId,omitempty"`
	ServiceID     string     `json:"serviceId,omitempty"`
	Volume        string     `json:"volume,omitempty"`
	Path          string     `json:"path,omitempty"`
	Scope         string     `json:"scope,omitempty"` // config : all | compose
	DestinationID string     `json:"destinationId"`
	Frequency     string     `json:"frequency"`
	Time          string     `json:"time"`
	Weekday       int        `json:"weekday"`
	MonthDay      int        `json:"monthDay"`
	RetentionDays int        `json:"retentionDays"`
	Encrypt       bool       `json:"encrypt"`
	StopService   bool       `json:"stopService"`
	Enabled       bool       `json:"enabled"`
	NextRunAt     *time.Time `json:"nextRunAt"`
	StoredBytes   int64      `json:"storedBytes"`
	Backups       int        `json:"backups"`
	LastRun       *Run       `json:"lastRun"`
	JobID         string     `json:"jobId,omitempty"` // backup in progress
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

const planCols = `id, kind, project_id, service_id, volume, path, scope, destination_id, frequency, at_time, weekday, month_day, retention_days, encrypt, stop_service, enabled, next_run_at, created_at, updated_at,
	(SELECT COALESCE(SUM(size_bytes), 0) FROM backup_runs r WHERE r.plan_id = backup_plans.id AND r.status = 'succeeded'),
	(SELECT COUNT(*) FROM backup_runs r WHERE r.plan_id = backup_plans.id AND r.status = 'succeeded')`

func scanPlan(sc store.Scanner) (*Plan, error) {
	var p Plan
	var next sql.NullString
	var c, u string
	err := sc.Scan(&p.ID, &p.Kind, &p.ProjectID, &p.ServiceID, &p.Volume, &p.Path, &p.Scope, &p.DestinationID, &p.Frequency, &p.Time, &p.Weekday, &p.MonthDay, &p.RetentionDays, &p.Encrypt, &p.StopService, &p.Enabled,
		&next, &c, &u, &p.StoredBytes, &p.Backups)
	p.NextRunAt, p.CreatedAt, p.UpdatedAt = store.TimePtr(next), store.Time(c), store.Time(u)
	return &p, err
}

func (e *Engine) plans(ctx context.Context, where string, args ...any) ([]*Plan, error) {
	return store.Query(ctx, e.St.DB, scanPlan, `SELECT `+planCols+` FROM backup_plans `+where+` ORDER BY id`, args...)
}

func (e *Engine) plan(ctx context.Context, id string) (*Plan, error) {
	p, err := store.Get(ctx, e.St.DB, scanPlan, `SELECT `+planCols+` FROM backup_plans WHERE id = ?`, id)
	return p, nf(err, "routine")
}

type PlanFilter struct{ ServiceID, ProjectID, Kind string }

// Plans returns the routines completed for display.
func (e *Engine) Plans(ctx context.Context, f PlanFilter) ([]*Plan, error) {
	var w where
	w.eq("project_id", f.ProjectID)
	w.eq("kind", f.Kind)
	list, err := e.plans(ctx, w.sql(), w.args...)
	if err != nil {
		return nil, err
	}
	names, _ := e.serviceNames(ctx)
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	last, err := store.Query(ctx, e.St.DB, scanRun, `SELECT `+runCols+` FROM backup_runs WHERE id IN (SELECT MAX(id) FROM backup_runs WHERE plan_id != '' GROUP BY plan_id)`)
	if err != nil {
		return nil, err
	}
	byPlan := map[string]*Run{}
	for _, r := range last {
		byPlan[r.PlanID] = r
	}
	out := []*Plan{}
	for _, p := range list {
		if f.ServiceID != "" && p.ServiceID != f.ServiceID && !volumeUsedBy(projects, p, f.ServiceID) {
			continue
		}
		p.Label, p.LastRun = label(p, names, projects), byPlan[p.ID]
		if p.LastRun != nil && p.LastRun.Status == StRunning {
			p.JobID = p.LastRun.JobID
		}
		out = append(out, p)
	}
	return out, nil
}

func volumeUsedBy(projects []*Project, pl *Plan, serviceID string) bool {
	if pl.Kind != "volume" {
		return false
	}
	for _, p := range projects {
		if r := p.RowByID(serviceID); p.ID == pl.ProjectID && r != nil && p.Specs[r.Name] != nil {
			return mounts(p.Specs[r.Name], pl.Volume)
		}
	}
	return false
}

func mounts(s *compose.Service, volume string) bool {
	return slices.ContainsFunc(s.Volumes, func(m compose.Mount) bool { return m.Type == "volume" && m.Source == volume })
}

func label(p *Plan, names map[string][2]string, projects []*Project) string {
	switch p.Kind {
	case "database":
		if n, ok := names[p.ServiceID]; ok {
			return n[0]
		}
		return "database deleted"
	case "volume":
		return p.Volume
	case "folder":
		return p.Path
	}
	if p.Scope == "compose" {
		return "Projects"
	}
	return "Deploy configuration"
}

type PlanIn struct {
	Kind          *string `json:"kind"`
	ProjectID     *string `json:"projectId"`
	ServiceID     *string `json:"serviceId"`
	Volume        *string `json:"volume"`
	Path          *string `json:"path"`
	Scope         *string `json:"scope"`
	DestinationID *string `json:"destinationId"`
	Frequency     *string `json:"frequency"`
	Time          *string `json:"time"`
	Weekday       *int    `json:"weekday"`
	MonthDay      *int    `json:"monthDay"`
	RetentionDays *int    `json:"retentionDays"`
	Encrypt       *bool   `json:"encrypt"`
	StopService   *bool   `json:"stopService"`
	Enabled       *bool   `json:"enabled"`
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

func newPlan() *Plan {
	return &Plan{Frequency: "daily", Time: "03:00", Weekday: 1, MonthDay: 1, RetentionDays: 14, Encrypt: true, Enabled: true}
}

func planFrom(in *BackupIn) *Plan {
	p := newPlan()
	p.DestinationID = in.DestinationID
	if in.Frequency != "" {
		p.Frequency = in.Frequency
	}
	if in.Time != "" {
		p.Time = in.Time
	}
	if in.RetentionDays != 0 {
		p.RetentionDays = in.RetentionDays
	}
	set(&p.Weekday, in.Weekday)
	set(&p.MonthDay, in.MonthDay)
	return p
}

func (p *Plan) apply(in PlanIn) {
	set(&p.DestinationID, in.DestinationID)
	set(&p.Frequency, in.Frequency)
	set(&p.Time, in.Time)
	set(&p.Weekday, in.Weekday)
	set(&p.MonthDay, in.MonthDay)
	set(&p.RetentionDays, in.RetentionDays)
	set(&p.Encrypt, in.Encrypt)
	set(&p.StopService, in.StopService)
	set(&p.Enabled, in.Enabled)
}

var timeRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

var folderForbidden = []string{"/", "/proc", "/sys", "/dev", "/run"}

// checkSchedule: rules shared by backups and cleanup.
func checkSchedule(freq, at string, weekday, monthDay int, allowed ...string) []apierr.Field {
	var bad []apierr.Field
	if !slices.Contains(allowed, freq) {
		bad = append(bad, apierr.Field{Field: "frequency", Message: "possible frequencies: " + strings.Join(allowed, ", ")})
	}
	if !timeRe.MatchString(at) {
		bad = append(bad, apierr.Field{Field: "time", Message: "time expected as HH:MM"})
	}
	if weekday < 1 || weekday > 7 {
		bad = append(bad, apierr.Field{Field: "weekday", Message: "between 1 (Monday) and 7 (Sunday)"})
	}
	if monthDay < 1 || monthDay > 31 {
		bad = append(bad, apierr.Field{Field: "monthDay", Message: "between 1 and 31 (31: last day of the month)"})
	}
	return bad
}

func (e *Engine) checkPlan(ctx context.Context, p *Plan) error {
	bad := checkSchedule(p.Frequency, p.Time, p.Weekday, p.MonthDay, "hourly", "6h", "daily", "weekly", "monthly", "on_change")
	if p.Frequency == "on_change" && p.Kind != "config" {
		bad = append(bad, apierr.Field{Field: "frequency", Message: `"on_change" is only for the configuration`})
	}
	if p.RetentionDays < 1 || p.RetentionDays > 3650 {
		bad = append(bad, apierr.Field{Field: "retentionDays", Message: "between 1 and 3650 days"})
	}
	if _, err := e.destination(ctx, p.DestinationID); err != nil {
		bad = append(bad, apierr.Field{Field: "destinationId", Message: "unknown destination"})
	}
	if len(bad) > 0 {
		return apierr.Invalid(bad...)
	}
	return nil
}

// checkTarget checks what is backed up.
func (e *Engine) checkTarget(ctx context.Context, p *Plan) error {
	switch p.Kind {
	case "database":
		proj, r, _, _, err := e.databaseService(ctx, p.ServiceID)
		if err != nil {
			return apierr.BadField("serviceId", "%s", err)
		}
		if r.Removed {
			return apierr.BadField("serviceId", "service removed from the project")
		}
		p.ProjectID, p.Volume, p.Path, p.Scope = proj.ID, "", "", ""
	case "volume":
		proj, err := e.Project(ctx, p.ProjectID)
		if err != nil {
			return apierr.BadField("projectId", "unknown project")
		}
		if proj.File.Volume(p.Volume) == nil {
			return apierr.BadField("volume", "unknown volume in this project")
		}
		p.ServiceID, p.Path, p.Scope = "", "", ""
	case "folder":
		c := path.Clean(p.Path)
		if !path.IsAbs(p.Path) || slices.Contains(folderForbidden, c) || strings.HasPrefix(c, "/proc/") || strings.HasPrefix(c, "/sys/") || strings.HasPrefix(c, "/dev/") {
			return apierr.BadField("path", "full path of a server folder expected (example: /srv/files)")
		}
		if st, err := os.Stat(c); err != nil || !st.IsDir() {
			return apierr.BadField("path", "this folder doesn't exist on the server")
		}
		p.Path, p.ProjectID, p.ServiceID, p.Volume, p.Scope = c, "", "", "", ""
	case "config":
		if p.Scope == "" {
			p.Scope = "all"
		}
		if p.Scope != "all" && p.Scope != "compose" {
			return apierr.BadField("scope", "all or compose")
		}
		p.Encrypt = true // it contains every secret
		p.ProjectID, p.ServiceID, p.Volume, p.Path = "", "", "", ""
	default:
		return apierr.BadField("kind", "database, volume, folder or config")
	}
	return nil
}

func (e *Engine) CreatePlans(ctx context.Context, items []PlanIn) ([]*Plan, error) {
	if len(items) == 0 {
		return nil, apierr.BadField("plans", "no routine")
	}
	list := []*Plan{}
	for i, in := range items {
		p := newPlan()
		p.apply(in)
		set(&p.Kind, in.Kind)
		set(&p.ProjectID, in.ProjectID)
		set(&p.ServiceID, in.ServiceID)
		set(&p.Volume, in.Volume)
		set(&p.Path, in.Path)
		set(&p.Scope, in.Scope)
		pre := ""
		if len(items) > 1 {
			pre = fmt.Sprintf("plans[%d].", i)
		}
		if err := e.checkPlan(ctx, p); err != nil {
			return nil, fieldError(pre, err)
		}
		if err := e.checkTarget(ctx, p); err != nil {
			return nil, fieldError(pre, err)
		}
		list = append(list, p)
	}
	for _, p := range list {
		if _, err := e.insertPlan(ctx, p); err != nil {
			return nil, err
		}
	}
	e.Emit(ctx, Event{Type: "backup.plans_created", ProjectID: list[0].ProjectID, ServiceID: list[0].ServiceID, Message: fmt.Sprintf("%d backup routine(s) created", len(list))})
	all, err := e.Plans(ctx, PlanFilter{})
	if err != nil {
		return nil, err
	}
	for i, p := range list { // in the order of the request
		if k := slices.IndexFunc(all, func(x *Plan) bool { return x.ID == p.ID }); k >= 0 {
			list[i] = all[k]
		}
	}
	return list, nil
}

func (e *Engine) insertPlan(ctx context.Context, p *Plan) (*Plan, error) {
	p.ID, p.CreatedAt = ids.New(ids.Plan), store.Now()
	p.UpdatedAt, p.NextRunAt = p.CreatedAt, e.next(ctx, p)
	now := store.TS(p.CreatedAt)
	return p, e.St.Exec(ctx, `INSERT INTO backup_plans (id, kind, project_id, service_id, volume, path, scope, destination_id, frequency, at_time, weekday, month_day, retention_days, encrypt, stop_service, enabled, next_run_at, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, p.ID, p.Kind, p.ProjectID, p.ServiceID, p.Volume, p.Path, p.Scope, p.DestinationID, p.Frequency, p.Time, p.Weekday, p.MonthDay, p.RetentionDays,
		p.Encrypt, p.StopService, p.Enabled, store.TSPtr(p.NextRunAt), now, now)
}

func (e *Engine) UpdatePlan(ctx context.Context, id string, in PlanIn) (*Plan, error) {
	p, err := e.plan(ctx, id)
	if err != nil {
		return nil, err
	}
	for f, v := range map[string]*string{"kind": in.Kind, "projectId": in.ProjectID, "serviceId": in.ServiceID, "volume": in.Volume, "path": in.Path, "scope": in.Scope} {
		if v != nil {
			return nil, apierr.BadField(f, "what is backed up can't be changed: create another routine")
		}
	}
	p.apply(in)
	if p.Kind == "config" {
		p.Encrypt = true
	}
	if err := e.checkPlan(ctx, p); err != nil {
		return nil, err
	}
	if err := e.St.Exec(ctx, `UPDATE backup_plans SET destination_id = ?, frequency = ?, at_time = ?, weekday = ?, month_day = ?, retention_days = ?, encrypt = ?, stop_service = ?, enabled = ?, next_run_at = ?, updated_at = ? WHERE id = ?`,
		p.DestinationID, p.Frequency, p.Time, p.Weekday, p.MonthDay, p.RetentionDays, p.Encrypt, p.StopService, p.Enabled, store.TSPtr(e.next(ctx, p)), store.TS(store.Now()), id); err != nil {
		return nil, err
	}
	e.Emit(ctx, Event{Type: "backup.plan_updated", ProjectID: p.ProjectID, ServiceID: p.ServiceID, Message: "Backup routine updated"}, map[string]any{"planId": id})
	return e.planView(ctx, id)
}

func (e *Engine) planView(ctx context.Context, id string) (*Plan, error) {
	list, err := e.Plans(ctx, PlanFilter{})
	if err != nil {
		return nil, err
	}
	for _, p := range list {
		if p.ID == id {
			return p, nil
		}
	}
	return nil, apierr.NotFound("routine")
}

// DeletePlan deletes a routine; its backups stay, unless runs is set.
func (e *Engine) DeletePlan(ctx context.Context, id string, runs bool) (*Job, error) {
	p, err := e.planView(ctx, id)
	if err != nil {
		return nil, err
	}
	drop := func(ctx context.Context) error {
		if err := e.St.Exec(ctx, `DELETE FROM backup_plans WHERE id = ?`, id); err != nil {
			return err
		}
		e.Emit(ctx, Event{Type: "backup.plan_deleted", Severity: "warning", ProjectID: p.ProjectID, ServiceID: p.ServiceID, Message: "Backup routine for " + p.Label + " deleted"}, map[string]any{"runs": runs})
		return nil
	}
	if !runs {
		if e.locks.busy("backup:" + id) {
			return nil, apierr.Conflict("busy", "a backup of this routine is in progress")
		}
		return nil, drop(ctx)
	}
	return e.StartJob(ctx, JobSpec{Type: "delete", Title: "Delete the routine and backups for " + p.Label, ProjectID: p.ProjectID, Steps: []Step{{ID: "files", Label: "Delete backups"}}, Locks: []string{"backup:" + id}},
		func(ctx context.Context, j *JobRun) error {
			if err := j.Do(ctx, "files", func() error {
				list, err := e.runs(ctx, `WHERE plan_id = ?`, 100000, id)
				if err != nil {
					return err
				}
				for _, r := range list {
					if err := e.deleteRun(ctx, r); err != nil {
						return err
					}
				}
				j.Info("", "%d backup(s) deleted", len(list))
				return nil
			}); err != nil {
				return err
			}
			return drop(ctx)
		})
}

func (e *Engine) deleteRun(ctx context.Context, r *Run) error {
	if r.objectKey != "" {
		d, err := e.destination(ctx, r.DestinationID)
		if err != nil {
			return err
		}
		if err := d.client().Delete(ctx, r.objectKey); err != nil {
			return err
		}
	}
	return e.St.Exec(ctx, `DELETE FROM backup_runs WHERE id = ?`, r.ID)
}
