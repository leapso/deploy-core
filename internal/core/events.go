package core

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"deploy-core/internal/store"
)

// Bus broadcasts in-memory messages to the SSE streams. A subscriber that is too slow
// loses messages rather than blocking the sender: it can read everything again from the database.
type Bus struct {
	mu   sync.Mutex
	subs map[string]map[chan any]struct{}
}

func NewBus() *Bus { return &Bus{subs: map[string]map[chan any]struct{}{}} }

func (b *Bus) Subscribe(topic string) (<-chan any, func()) {
	ch := make(chan any, 1024)
	b.mu.Lock()
	if b.subs[topic] == nil {
		b.subs[topic] = map[chan any]struct{}{}
	}
	b.subs[topic][ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs[topic], ch)
		if len(b.subs[topic]) == 0 {
			delete(b.subs, topic)
		}
		b.mu.Unlock()
	}
}

func (b *Bus) Publish(topic string, v any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs[topic] {
		select {
		case ch <- v:
		default:
		}
	}
}

func (b *Bus) Listening(topic string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs[topic]) > 0
}

// Event = one line of the server journal. Seq is used as a cursor.
type Event struct {
	Seq       int64           `json:"seq"`
	Timestamp time.Time       `json:"timestamp"`
	Type      string          `json:"type"`
	Severity  string          `json:"severity"` // info | success | warning | error
	ProjectID string          `json:"projectId,omitempty"`
	ServiceID string          `json:"serviceId,omitempty"`
	JobID     string          `json:"jobId,omitempty"`
	Actor     string          `json:"actor,omitempty"`
	Message   string          `json:"message"`
	Data      json.RawMessage `json:"data"`
}

// Emit stores then broadcasts an event.
func (e *Engine) Emit(ctx context.Context, ev Event, data ...any) {
	if ev.Severity == "" {
		ev.Severity = "info"
	}
	if ev.Actor == "" {
		ev.Actor = Actor(ctx)
	}
	ev.Timestamp, ev.Data = store.Now(), json.RawMessage(`{}`)
	if len(data) > 0 {
		ev.Data, _ = json.Marshal(data[0])
	}
	res, err := e.St.DB.ExecContext(context.WithoutCancel(ctx), `INSERT INTO events (ts, type, severity, project_id, service_id, job_id, actor, message, data_json) VALUES (?,?,?,?,?,?,?,?,?)`,
		store.TS(ev.Timestamp), ev.Type, ev.Severity, ev.ProjectID, ev.ServiceID, ev.JobID, ev.Actor, ev.Message, string(ev.Data))
	if err != nil {
		e.Log.Error("event", "err", err)
		return
	}
	ev.Seq, _ = res.LastInsertId()
	e.Bus.Publish("events", ev)
}

func scanEvent(sc store.Scanner) (Event, error) {
	var ev Event
	var ts, data string
	err := sc.Scan(&ev.Seq, &ts, &ev.Type, &ev.Severity, &ev.ProjectID, &ev.ServiceID, &ev.JobID, &ev.Actor, &ev.Message, &data)
	ev.Timestamp, ev.Data = store.Time(ts), json.RawMessage(data)
	return ev, err
}

const eventCols = `seq, ts, type, severity, project_id, service_id, job_id, actor, message, data_json`

// Events reads the journal after a cursor, from oldest to newest.
func (e *Engine) Events(ctx context.Context, after int64, limit int) ([]Event, error) {
	return store.Query(ctx, e.St.DB, scanEvent, `SELECT `+eventCols+` FROM events WHERE seq > ? ORDER BY seq LIMIT ?`, after, limit)
}

// LastEvents reads the last events (always from oldest to newest).
func (e *Engine) LastEvents(ctx context.Context, limit int) ([]Event, error) {
	return store.Query(ctx, e.St.DB, scanEvent, `SELECT * FROM (SELECT `+eventCols+` FROM events ORDER BY seq DESC LIMIT ?) ORDER BY seq`, limit)
}

func (e *Engine) LastEventSeq(ctx context.Context) (n int64) {
	_ = e.St.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&n)
	return
}
