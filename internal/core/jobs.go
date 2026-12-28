package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/ids"
	"deploy-core/internal/store"
)

// Every long operation is a job: state, steps, logs, cancellation.

const (
	StPending   = "pending" // step not started yet
	StQueued    = "queued"  // queued job
	StWaiting   = "waiting" // waiting for other services
	StRunning   = "running"
	StSucceeded = "succeeded"
	StFailed    = "failed"
	StCancelled = "cancelled"
	StSkipped   = "skipped"
)

type Step struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	ServiceID  string     `json:"serviceId,omitempty"`
	Status     string     `json:"status"`
	WaitingFor []string   `json:"waitingFor,omitempty"`
	Error      string     `json:"error,omitempty"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

type Job struct {
	ID         string     `json:"id"`
	Type       string     `json:"type"`
	Status     string     `json:"status"`
	Title      string     `json:"title"`
	ProjectID  string     `json:"projectId,omitempty"`
	ServiceIDs []string   `json:"serviceIds"`
	Actor      string     `json:"actor,omitempty"`
	Trigger    string     `json:"trigger"`
	Steps      []Step     `json:"steps"`
	Result     any        `json:"result"`
	Error      string     `json:"error,omitempty"`
	DurationMs *int64     `json:"durationMs"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

func (x *Job) Active() bool { return x.Status == StQueued || x.Status == StRunning }

type JobLog struct {
	Seq       int       `json:"seq"`
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`
	Service   string    `json:"service,omitempty"`
	Message   string    `json:"message"`
}

// JobRun = a job being run.
type JobRun struct {
	e      *Engine
	mu     sync.Mutex
	job    Job
	seq    int
	cancel context.CancelCauseFunc
	done   chan struct{}
}

type jobTable struct {
	mu      sync.Mutex
	running map[string]*JobRun
	wg      sync.WaitGroup
}

var errCancelled = errors.New("cancelled")

// JobSpec describes a job.
type JobSpec struct {
	Type, Title, ProjectID, Trigger string
	ServiceIDs                      []string
	Steps                           []Step
	Locks                           []string // keys held during the job
	Queue                           bool     // wait for the locks instead of refusing
}

// StartJob runs fn in the background. Without Queue, a lock already held returns a conflict.
func (e *Engine) StartJob(ctx context.Context, s JobSpec, fn func(ctx context.Context, j *JobRun) error) (*Job, error) {
	if s.Trigger == "" {
		s.Trigger = "manual"
	}
	if s.ServiceIDs == nil {
		s.ServiceIDs = []string{}
	}
	id := ids.New(ids.Job)
	var release func()
	if !s.Queue {
		var err error
		if release, err = e.locks.try(s.Locks, id, s.Title); err != nil {
			return nil, err
		}
	}
	for i := range s.Steps {
		s.Steps[i].Status = StPending
	}
	if s.Steps == nil {
		s.Steps = []Step{}
	}
	jctx, cancel := context.WithCancelCause(WithActor(e.ctx, Actor(ctx)))
	j := &JobRun{e: e, cancel: cancel, done: make(chan struct{}), job: Job{ID: id, Type: s.Type, Status: StQueued, Title: s.Title, ProjectID: s.ProjectID,
		ServiceIDs: s.ServiceIDs, Actor: Actor(ctx), Trigger: s.Trigger, Steps: s.Steps, CreatedAt: store.Now()}}
	if err := e.St.Exec(ctx, `INSERT INTO jobs (id, type, status, title, project_id, service_ids, actor, trigger, steps_json, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		id, s.Type, StQueued, s.Title, s.ProjectID, store.JSON(s.ServiceIDs), j.job.Actor, s.Trigger, store.JSON(s.Steps), store.TS(j.job.CreatedAt)); err != nil {
		if release != nil {
			release()
		}
		cancel(nil)
		return nil, err
	}
	e.jobs.mu.Lock()
	e.jobs.running[id] = j
	e.jobs.mu.Unlock()
	e.jobs.wg.Add(1)
	go func() {
		defer e.jobs.wg.Done()
		defer cancel(nil)
		var err error
		if s.Queue {
			release, err = e.locks.wait(jctx, s.Locks, id, s.Title)
		}
		if err == nil {
			j.update(func(x *Job) { t := store.Now(); x.Status, x.StartedAt = StRunning, &t })
			err = e.safely(func() error { return fn(jctx, j) })
		}
		j.finish(jctx, err)
		if release != nil {
			release()
		}
		e.jobs.mu.Lock()
		delete(e.jobs.running, id)
		e.jobs.mu.Unlock()
		close(j.done)
	}()
	snap := j.Snapshot()
	return &snap, nil
}

// safely turns an unexpected error into a job failure; the cause stays in the logs.
func (e *Engine) safely(f func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			e.Log.Error("panic", "err", fmt.Sprint(v), "stack", string(debug.Stack()))
			err = errors.New("internal error: details are in the Deploy logs")
		}
	}()
	return f()
}

func (j *JobRun) Snapshot() Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.copyLocked()
}

func (j *JobRun) copyLocked() Job {
	c := j.job
	c.Steps = append([]Step{}, j.job.Steps...)
	c.setDuration()
	return c
}

func (x *Job) setDuration() {
	if x.StartedAt != nil && x.FinishedAt != nil {
		d := x.FinishedAt.Sub(*x.StartedAt).Milliseconds()
		x.DurationMs = &d
	}
}

func (j *JobRun) ID() string { return j.job.ID }

func (j *JobRun) update(f func(*Job)) {
	j.mu.Lock()
	f(&j.job)
	c := j.copyLocked()
	res := ""
	if c.Result != nil {
		res = store.JSON(c.Result)
	}
	err := j.e.St.Exec(context.Background(), `UPDATE jobs SET status = ?, title = ?, service_ids = ?, steps_json = ?, result_json = ?, error = ?, started_at = ?, finished_at = ? WHERE id = ?`,
		c.Status, c.Title, store.JSON(c.ServiceIDs), store.JSON(c.Steps), res, c.Error, store.TSPtr(c.StartedAt), store.TSPtr(c.FinishedAt), c.ID)
	j.mu.Unlock()
	if err != nil {
		j.e.Log.Error("job update", "err", err)
	}
	j.e.Bus.Publish("job:"+c.ID, c)
}

func (j *JobRun) SetResult(v any) { j.update(func(x *Job) { x.Result = v }) }

// Step changes the state of a step.
func (j *JobRun) Step(id, status string, more ...func(*Step)) {
	j.update(func(x *Job) {
		for i := range x.Steps {
			s := &x.Steps[i]
			if s.ID != id {
				continue
			}
			t := store.Now()
			if status == StRunning && s.StartedAt == nil {
				s.StartedAt = &t
			}
			if status == StSucceeded || status == StFailed || status == StCancelled || status == StSkipped {
				s.FinishedAt = &t
			}
			s.Status, s.WaitingFor = status, nil
			for _, f := range more {
				f(s)
			}
		}
	})
}

// Do runs a step and records its result.
func (j *JobRun) Do(ctx context.Context, id string, f func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	j.Step(id, StRunning)
	err := f()
	switch {
	case err == nil:
		j.Step(id, StSucceeded)
	case ctx.Err() != nil:
		j.Step(id, StCancelled)
	default:
		j.Step(id, StFailed, func(s *Step) { s.Error = err.Error() })
	}
	return err
}

func (j *JobRun) log(level, service, msg string) {
	msg = strings.TrimRight(strings.ToValidUTF8(msg, "?"), "\n")
	j.mu.Lock()
	j.seq++
	l := JobLog{Seq: j.seq, Timestamp: store.Now(), Level: level, Service: service, Message: msg}
	err := j.e.St.Exec(context.Background(), `INSERT INTO job_logs (job_id, seq, ts, level, service, message) VALUES (?,?,?,?,?,?)`, j.job.ID, l.Seq, store.TS(l.Timestamp), level, service, msg)
	j.mu.Unlock()
	if err != nil {
		j.e.Log.Error("job log", "err", err)
	}
	j.e.Bus.Publish("job:"+j.job.ID, l)
}

func (j *JobRun) Info(service, f string, a ...any)  { j.log("info", service, fmt.Sprintf(f, a...)) }
func (j *JobRun) Warn(service, f string, a ...any)  { j.log("warn", service, fmt.Sprintf(f, a...)) }
func (j *JobRun) Error(service, f string, a ...any) { j.log("error", service, fmt.Sprintf(f, a...)) }

func (j *JobRun) finish(ctx context.Context, err error) {
	status, msg := StSucceeded, ""
	switch {
	case err == nil:
		j.Info("", "Done")
	case errors.Is(context.Cause(ctx), errCancelled):
		status, msg = StCancelled, "cancelled"
		j.Warn("", "Cancelled")
	case ctx.Err() != nil:
		status, msg = StFailed, "interrupted: Deploy stopped"
	default:
		status, msg = StFailed, err.Error()
		j.Error("", "Failed: %s", err)
	}
	j.update(func(x *Job) {
		t := store.Now()
		if x.StartedAt == nil {
			x.StartedAt = &t
		}
		x.Status, x.Error, x.FinishedAt = status, msg, &t
		for i := range x.Steps {
			if s := &x.Steps[i]; s.FinishedAt == nil {
				s.WaitingFor = nil
				if s.Status == StPending {
					s.Status = StSkipped
				} else {
					s.Status, s.FinishedAt = status, &t
				}
			}
		}
	})
	j.e.kickFirewall()
	c := j.Snapshot()
	sev := map[string]string{StSucceeded: "success", StFailed: "error", StCancelled: "warning"}[status]
	ev := Event{Type: "job." + status, Severity: sev, ProjectID: c.ProjectID, JobID: c.ID, Message: c.Title}
	if len(c.ServiceIDs) == 1 {
		ev.ServiceID = c.ServiceIDs[0]
	}
	j.e.Emit(ctx, ev, map[string]any{"jobType": c.Type, "error": c.Error, "trigger": c.Trigger, "durationMs": c.DurationMs, "serviceIds": c.ServiceIDs})
}

// --- Reading ---

const jobCols = `id, type, status, title, project_id, service_ids, actor, trigger, steps_json, result_json, error, created_at, started_at, finished_at`

func scanJob(sc store.Scanner) (*Job, error) {
	var x Job
	var svcs, steps, res, c string
	var st, fin sql.NullString
	if err := sc.Scan(&x.ID, &x.Type, &x.Status, &x.Title, &x.ProjectID, &svcs, &x.Actor, &x.Trigger, &steps, &res, &x.Error, &c, &st, &fin); err != nil {
		return nil, err
	}
	x.ServiceIDs, x.Steps = fromJSON[[]string](svcs), fromJSON[[]Step](steps)
	if res != "" {
		x.Result = json.RawMessage(res)
	}
	x.CreatedAt, x.StartedAt, x.FinishedAt = store.Time(c), store.TimePtr(st), store.TimePtr(fin)
	x.setDuration()
	return &x, nil
}

func (e *Engine) Job(ctx context.Context, id string) (*Job, error) {
	x, err := store.Get(ctx, e.St.DB, scanJob, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id)
	return x, nf(err, "job")
}

type JobFilter struct {
	Types, Statuses             []string
	ProjectID, ServiceID, After string // After: cursor (id of the last item received)
	Limit                       int
}

func (e *Engine) Jobs(ctx context.Context, f JobFilter) ([]*Job, string, error) {
	var q where
	q.in("type", f.Types)
	q.in("status", f.Statuses)
	q.eq("project_id", f.ProjectID)
	if f.ServiceID != "" {
		q.add(`EXISTS (SELECT 1 FROM json_each(service_ids) WHERE value = ?)`, f.ServiceID)
	}
	if f.After != "" {
		q.add(`id < ?`, f.After)
	}
	list, err := store.Query(ctx, e.St.DB, scanJob, `SELECT `+jobCols+` FROM jobs`+q.sql()+` ORDER BY id DESC LIMIT ?`, append(q.args, f.Limit+1)...)
	if err != nil {
		return nil, "", err
	}
	list, next := cutPage(list, f.Limit, func(x *Job) string { return x.ID })
	return list, next, nil
}

func (e *Engine) JobLogs(ctx context.Context, id string, after int) ([]JobLog, error) {
	return store.Query(ctx, e.St.DB, func(sc store.Scanner) (JobLog, error) {
		var l JobLog
		var ts string
		err := sc.Scan(&l.Seq, &ts, &l.Level, &l.Service, &l.Message)
		l.Timestamp = store.Time(ts)
		return l, err
	}, `SELECT seq, ts, level, service, message FROM job_logs WHERE job_id = ? AND seq > ? ORDER BY seq`, id, after)
}

// CancelJob cancels and waits for the state to be restored.
func (e *Engine) CancelJob(ctx context.Context, id string) (*Job, error) {
	x, err := e.Job(ctx, id)
	if err != nil {
		return nil, err
	}
	if !x.Active() {
		return nil, apierr.Conflict("job_finished", "this job is already finished")
	}
	if x.Type == "update" {
		return nil, apierr.Conflict("not_cancellable", "an update can't be cancelled")
	}
	e.jobs.mu.Lock()
	j := e.jobs.running[id]
	e.jobs.mu.Unlock()
	if j != nil {
		j.cancel(errCancelled)
		select {
		case <-j.done:
		case <-time.After(20 * time.Second):
		case <-ctx.Done():
		}
	}
	return e.Job(ctx, id)
}

// activeJobs returns the running jobs (state of the services).
func (e *Engine) activeJobs() []Job {
	e.jobs.mu.Lock()
	defer e.jobs.mu.Unlock()
	out := []Job{}
	for _, j := range e.jobs.running {
		out = append(out, j.Snapshot())
	}
	slices.SortFunc(out, func(a, b Job) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// activeJob returns the running job of one of these kinds, or "".
func (e *Engine) activeJob(types ...string) string {
	for _, j := range e.activeJobs() {
		if slices.Contains(types, j.Type) {
			return j.ID
		}
	}
	return ""
}

func (e *Engine) failInterrupted(ctx context.Context) error {
	now := store.TS(store.Now())
	const why = "interrupted: Deploy restarted"
	for _, q := range []string{
		`UPDATE jobs SET status = 'failed', error = ?, finished_at = ? WHERE status IN ('queued','running') AND type != 'update'`,
		`UPDATE deployments SET status = 'failed', error = ?, finished_at = ? WHERE status IN ('queued','running')`,
		`UPDATE backup_runs SET status = 'failed', error = ?, finished_at = ? WHERE status = 'running'`,
	} {
		if err := e.St.Exec(ctx, q, why, now); err != nil {
			return err
		}
	}
	return nil
}

// Shutdown waits for the jobs to end (cancelled by the context of the process).
func (e *Engine) Shutdown(d time.Duration) {
	done := make(chan struct{})
	go func() { e.jobs.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// --- Named locks (a service, a database, the cleanup…) ---

type lockEntry struct {
	job, title string
	free       chan struct{}
}

type lockTable struct {
	mu   sync.Mutex
	held map[string]*lockEntry
}

func (t *lockTable) take(keys []string, job, title string) (func(), *lockEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range keys {
		if h := t.held[k]; h != nil {
			return nil, h
		}
	}
	en := &lockEntry{job, title, make(chan struct{})}
	for _, k := range keys {
		t.held[k] = en
	}
	return func() {
		t.mu.Lock()
		for _, k := range keys {
			if t.held[k] == en {
				delete(t.held, k)
			}
		}
		t.mu.Unlock()
		close(en.free)
	}, nil
}

func (t *lockTable) try(keys []string, job, title string) (func(), error) {
	rel, h := t.take(keys, job, title)
	if h != nil {
		return nil, busyError(h.title, h.job)
	}
	return rel, nil
}

func (t *lockTable) wait(ctx context.Context, keys []string, job, title string) (func(), error) {
	for {
		rel, h := t.take(keys, job, title)
		if h == nil {
			return rel, nil
		}
		select {
		case <-h.free:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (t *lockTable) busy(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.held[key] != nil
}
