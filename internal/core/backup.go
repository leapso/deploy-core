package core

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/store"
)

type BackupSource struct {
	Key          string       `json:"key"`
	Kind         string       `json:"kind"` // database | volume
	Name         string       `json:"name"`
	ProjectID    string       `json:"projectId"`
	ProjectName  string       `json:"projectName"`
	ServiceID    string       `json:"serviceId,omitempty"`
	Volume       string       `json:"volume,omitempty"`
	Engine       string       `json:"engine,omitempty"`
	SizeBytes    *int64       `json:"sizeBytes"`
	BackedUp     bool         `json:"backedUp"`
	Ignored      bool         `json:"ignored"`
	PlanIDs      []string     `json:"planIds"`
	LastBackupAt *time.Time   `json:"lastBackupAt"`
	Services     []ServiceRef `json:"services"` // stopped during a restore
}

func (e *Engine) BackupSources(ctx context.Context) ([]BackupSource, error) {
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	plans, err := e.plans(ctx, "")
	if err != nil {
		return nil, err
	}
	ignored, err := store.Query(ctx, e.St.DB, store.String, `SELECT key FROM backup_ignored`)
	if err != nil {
		return nil, err
	}
	last := map[string]time.Time{}
	runs, err := store.Query(ctx, e.St.DB, scanRun, `SELECT `+runCols+` FROM backup_runs WHERE id IN (SELECT MAX(id) FROM backup_runs WHERE status = 'succeeded' GROUP BY kind, project_id, service_id, volume)`)
	if err != nil {
		return nil, err
	}
	key := func(kind, project, service, volume string) string {
		if kind == "database" {
			return "database:" + service
		}
		return "volume:" + project + "/" + volume
	}
	for _, r := range runs {
		if k := key(r.Kind, r.ProjectID, r.ServiceID, r.Volume); r.StartedAt.After(last[k]) {
			last[k] = r.StartedAt
		}
	}
	sizes := map[string]int64{}
	if du, err := e.Docker.DiskUsage(ctx, 10*time.Minute); err == nil {
		for _, v := range du.Volumes {
			if v.UsageData != nil && v.UsageData.Size >= 0 {
				sizes[v.Name] = v.UsageData.Size
			}
		}
	}
	out := []BackupSource{}
	add := func(s BackupSource, docker string) {
		s.PlanIDs = []string{}
		for _, p := range plans {
			if (p.Kind == "database" || p.Kind == "volume") && key(p.Kind, p.ProjectID, p.ServiceID, p.Volume) == s.Key {
				s.PlanIDs = append(s.PlanIDs, p.ID)
				s.BackedUp = s.BackedUp || p.Enabled
			}
		}
		if t, ok := last[s.Key]; ok {
			s.LastBackupAt = &t
		}
		if n, ok := sizes[docker]; ok {
			s.SizeBytes = &n
		}
		s.Ignored = slices.Contains(ignored, s.Key)
		out = append(out, s)
	}
	for _, p := range projects {
		covered := map[string]bool{}
		for _, n := range p.File.ServiceNames() {
			s, r := p.Specs[n], p.Row(n)
			db := databaseOf(s)
			if db == nil || r == nil {
				continue
			}
			b := BackupSource{Key: key("database", "", r.ID, ""), Kind: "database", Name: n, ProjectID: p.ID, ProjectName: p.Name, ServiceID: r.ID, Engine: strings.TrimSpace(db.Engine + " " + db.Version), Services: []ServiceRef{}}
			for _, d := range p.dependents(n) {
				if x := p.Row(d); x != nil {
					b.Services = append(b.Services, ServiceRef{x.ID, d})
				}
			}
			docker := ""
			if v := dataVolume(s); v != "" {
				covered[v] = true
				docker = p.volumeName(p.File, v)
			}
			add(b, docker)
		}
		for _, v := range p.File.VolumeNames() {
			if covered[v] {
				continue
			}
			b := BackupSource{Key: key("volume", p.ID, "", v), Kind: "volume", Name: v, ProjectID: p.ID, ProjectName: p.Name, Volume: v, Services: []ServiceRef{}}
			for _, id := range p.volumeRows(v) {
				b.Services = append(b.Services, ServiceRef{id, p.RowByID(id).Name})
			}
			if len(b.Services) > 0 {
				add(b, p.volumeName(p.File, v))
			}
		}
	}
	return out, nil
}

// IgnoreSources hides (or reports again) data without a backup.
func (e *Engine) IgnoreSources(ctx context.Context, keys []string, ignored bool) ([]BackupSource, error) {
	list, err := e.BackupSources(ctx)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, apierr.BadField("keys", "no items")
	}
	for _, k := range keys {
		if !slices.ContainsFunc(list, func(s BackupSource) bool { return s.Key == k }) {
			return nil, apierr.BadField("keys", "unknown item: %s", k)
		}
	}
	for _, k := range keys {
		q, a := `DELETE FROM backup_ignored WHERE key = ?`, []any{k}
		if ignored {
			q, a = `INSERT OR IGNORE INTO backup_ignored (key, created_at) VALUES (?,?)`, []any{k, store.TS(store.Now())}
		}
		if err := e.St.Exec(ctx, q, a...); err != nil {
			return nil, err
		}
	}
	return e.BackupSources(ctx)
}

type BackupSummary struct {
	Days        int        `json:"days"`
	Succeeded   int        `json:"succeeded"`
	Failed      int        `json:"failed"`
	SuccessRate *float64   `json:"successRate"` // null: no backup over the period
	StoredBytes int64      `json:"storedBytes"`
	Backups     int        `json:"backups"`
	Plans       int        `json:"plans"`
	NextRunAt   *time.Time `json:"nextRunAt"`
	NextPlanID  string     `json:"nextPlanId,omitempty"`
	LastRun     *Run       `json:"lastRun"`
	Failing     []string   `json:"failingPlanIds"` // routines whose last run failed
	Unprotected int        `json:"unprotected"`
}

func (e *Engine) BackupSummary(ctx context.Context) (*BackupSummary, error) {
	s := &BackupSummary{Days: 30, Failing: []string{}}
	if err := e.St.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(status = 'succeeded' AND started_at > ?1), 0), COALESCE(SUM(status = 'failed' AND started_at > ?1), 0),
		COALESCE(SUM(CASE WHEN status = 'succeeded' THEN size_bytes END), 0), COALESCE(SUM(status = 'succeeded'), 0) FROM backup_runs`, store.TS(store.Now().AddDate(0, 0, -s.Days))).
		Scan(&s.Succeeded, &s.Failed, &s.StoredBytes, &s.Backups); err != nil {
		return nil, err
	}
	if n := s.Succeeded + s.Failed; n > 0 {
		r := math.Round(float64(s.Succeeded)/float64(n)*1000) / 10
		s.SuccessRate = &r
	}
	plans, err := e.Plans(ctx, PlanFilter{})
	if err != nil {
		return nil, err
	}
	s.Plans = len(plans)
	for _, p := range plans {
		if p.NextRunAt != nil && (s.NextRunAt == nil || p.NextRunAt.Before(*s.NextRunAt)) {
			s.NextRunAt, s.NextPlanID = p.NextRunAt, p.ID
		}
		if p.LastRun != nil && p.LastRun.Status == StFailed {
			s.Failing = append(s.Failing, p.ID)
		}
	}
	last, err := e.runs(ctx, "", 1)
	if err != nil {
		return nil, err
	}
	if len(last) > 0 {
		s.LastRun = last[0]
	}
	src, err := e.BackupSources(ctx)
	for _, x := range src {
		if !x.BackedUp && !x.Ignored {
			s.Unprotected++
		}
	}
	return s, err
}
