package core

import (
	"context"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/store"
)

func (e *Engine) next(ctx context.Context, p *Plan) *time.Time {
	if !p.Enabled || p.Frequency == "on_change" {
		return nil
	}
	t := nextTime(p.Frequency, p.Time, p.Weekday, p.MonthDay, time.Now().In(e.Location(ctx))).UTC()
	return &t
}

// nextTime computes the next run after `from`, in the time zone of `from`.
func nextTime(freq, at string, weekday, monthDay int, from time.Time) time.Time {
	hs, ms, _ := strings.Cut(at, ":")
	h, _ := strconv.Atoi(hs)
	m, _ := strconv.Atoi(ms)
	if freq == "hourly" || freq == "6h" {
		t := time.Date(from.Year(), from.Month(), from.Day(), from.Hour(), m, 0, 0, from.Location())
		for !t.After(from) || freq == "6h" && t.Hour()%6 != h%6 {
			t = t.Add(time.Hour)
		}
		return t
	}
	for i := 0; ; i++ {
		t := time.Date(from.Year(), from.Month(), from.Day()+i, h, m, 0, 0, from.Location())
		if !t.After(from) {
			continue
		}
		last := time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, t.Location()).Day()
		if freq == "weekly" && int(t.Weekday()) != weekday%7 || freq == "monthly" && t.Day() != min(monthDay, last) {
			continue
		}
		return t
	}
}

// replan computes the next runs again (time zone change).
func (e *Engine) replan(ctx context.Context) {
	list, err := e.plans(ctx, `WHERE enabled = 1`)
	if err != nil {
		return
	}
	for _, p := range list {
		_ = e.St.Exec(ctx, `UPDATE backup_plans SET next_run_at = ? WHERE id = ?`, store.TSPtr(e.next(ctx, p)), p.ID)
	}
	e.planCleanup(ctx)
}

// scheduleLoop starts what is due. A missed run (server off) is caught up once.
func (e *Engine) scheduleLoop() {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for i := 0; ; i++ {
		ctx := e.ctx
		list, err := e.plans(ctx, `WHERE enabled = 1 AND next_run_at <= ?`, store.TS(store.Now()))
		if err == nil && i%15 == 14 { // every 5 min
			change, _ := e.plans(ctx, `WHERE enabled = 1 AND frequency = 'on_change'`)
			for _, p := range change {
				if h := e.configHash(ctx, p.Scope); h != "" && h != e.St.Setting(ctx, "backup.hash."+p.ID, "") {
					list = append(list, p)
				}
			}
		}
		for _, p := range list {
			_ = e.St.Exec(ctx, `UPDATE backup_plans SET next_run_at = ? WHERE id = ?`, store.TSPtr(e.next(ctx, p)), p.ID)
			if _, err := e.startBackups(ctx, []*Plan{p}, "schedule"); err != nil {
				e.Log.Warn("scheduled backup", "plan", p.ID, "err", err)
			}
		}
		e.scheduledCleanup(ctx)
		select {
		case <-e.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// dailyLoop: maintenance, connection checks, new images and versions.
func (e *Engine) dailyLoop() {
	wait := 2 * time.Minute
	for i := 0; ; i++ {
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = time.Hour
		s := e.Settings(e.ctx)
		e.Obs.trim(e.ctx, s.LogRetentionDays, s.MetricRetentionDays)
		if i%6 != 0 { // the rest every 6 h
			continue
		}
		e.checkConnections()
		e.checkImageUpdates(e.ctx)
		_, _ = e.CheckUpdates(e.ctx, true)
		if list, err := e.Projects(e.ctx); err == nil {
			for _, p := range list {
				if p.Git != nil {
					e.checkGitLinkChanges(p.ID)
				}
			}
		}
		e.purge(e.ctx)
	}
}

func (e *Engine) checkConnections() {
	for table, f := range map[string]func(string){"registries": e.checkRegistry, "git_accounts": e.checkGitAccount, "backup_destinations": e.checkDestination} {
		list, _ := store.Query(e.ctx, e.St.DB, store.String, `SELECT id FROM `+table)
		for _, id := range list {
			f(id)
		}
	}
}

// purge limits the size of the history.
func (e *Engine) purge(ctx context.Context) {
	old := func(days int) string { return store.TS(store.Now().AddDate(0, 0, -days)) }
	for _, q := range []struct {
		sql string
		arg any
	}{
		{`DELETE FROM job_logs WHERE job_id IN (SELECT id FROM jobs WHERE created_at < ? AND status NOT IN ('queued','running'))`, old(90)},
		{`DELETE FROM jobs WHERE created_at < ? AND status NOT IN ('queued','running')`, old(90)},
		{`DELETE FROM events WHERE ts < ?`, old(90)},
		{`DELETE FROM image_pulls WHERE ts < ?`, old(30)},
		{`DELETE FROM backup_runs WHERE status = 'failed' AND started_at < ?`, old(30)},
	} {
		if err := e.St.Exec(ctx, q.sql, q.arg); err != nil {
			e.Log.Warn("purge", "err", err)
		}
	}
	// Safety copies made before a restore, once their routine is gone.
	list, _ := e.runs(ctx, `WHERE status = 'succeeded' AND trigger = 'safety' AND started_at < ? AND plan_id NOT IN (SELECT id FROM backup_plans)`, 100, old(30))
	for _, r := range list {
		_ = e.deleteRun(ctx, r)
	}
}
