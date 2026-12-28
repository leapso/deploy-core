package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"deploy-core/internal/dockerx"
	"deploy-core/internal/store"
)

// Observer stores logs and metrics in a separate SQLite file (logs.db): it can be
// deleted without losing anything else.
type Observer struct {
	db    *sql.DB
	in    chan rawLine
	maxMB int

	mu      sync.Mutex
	sources map[string]*logSource // container → source
	hosts   map[string]string     // domain → service
	http    map[httpKey]*httpAgg
	follows map[string]bool
}

type httpKey struct {
	service string
	minute  int64
}

type httpAgg struct {
	req, c4, c5, bytes int64
	dur                []float64
}

type logSource struct {
	id                                                       int64
	Kind, ProjectID, ServiceID, Service, Container, ContName string
	Replica                                                  int
	last                                                     time.Time
}

type rawLine struct {
	src    *logSource
	ts     time.Time
	level  int
	stream string
	msg    string
}

const obsSchema = `
PRAGMA auto_vacuum = INCREMENTAL;
CREATE TABLE IF NOT EXISTS sources (
    id INTEGER PRIMARY KEY, kind TEXT NOT NULL, project_id TEXT NOT NULL, service_id TEXT NOT NULL, service TEXT NOT NULL,
    container TEXT NOT NULL UNIQUE, container_name TEXT NOT NULL, replica INTEGER NOT NULL, last TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS lines (id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, source INTEGER NOT NULL, level INTEGER NOT NULL, stream TEXT NOT NULL, message TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS lines_ts ON lines (ts, id);
CREATE INDEX IF NOT EXISTS lines_source ON lines (source, ts, id);
CREATE TABLE IF NOT EXISTS counts (minute INTEGER NOT NULL, source INTEGER NOT NULL, level INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY (minute, source, level)) WITHOUT ROWID;
-- target: '' for the server, otherwise the id of the service.
CREATE TABLE IF NOT EXISTS metrics (target TEXT NOT NULL, ts INTEGER NOT NULL, step INTEGER NOT NULL, cpu REAL NOT NULL, mem INTEGER NOT NULL, rx REAL NOT NULL, tx REAL NOT NULL, disk INTEGER NOT NULL, PRIMARY KEY (target, ts)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS http (service TEXT NOT NULL, minute INTEGER NOT NULL, req INTEGER NOT NULL, c4 INTEGER NOT NULL, c5 INTEGER NOT NULL, bytes INTEGER NOT NULL, p50 REAL NOT NULL, p95 REAL NOT NULL, PRIMARY KEY (service, minute)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS acme (host TEXT PRIMARY KEY, error TEXT NOT NULL, ts TEXT NOT NULL);
`

func OpenObserver(path string, maxMB int) (*Observer, error) {
	db, err := store.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(obsSchema); err != nil {
		return nil, err
	}
	if maxMB <= 0 {
		maxMB = 2048
	}
	return &Observer{db: db, in: make(chan rawLine, 4096), maxMB: maxMB, sources: map[string]*logSource{}, hosts: map[string]string{}, http: map[httpKey]*httpAgg{}, follows: map[string]bool{}}, nil
}

func (o *Observer) Close() error { return o.db.Close() }

func (o *Observer) setHosts(m map[string]string) {
	o.mu.Lock()
	o.hosts = m
	o.mu.Unlock()
}

func (o *Observer) certError(ctx context.Context, host string) string {
	var s string
	_ = o.db.QueryRowContext(ctx, `SELECT error FROM acme WHERE host = ?`, host).Scan(&s)
	return s
}

// --- Collection ---

var ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07]*\x07|\x1b[()][A-Z0-9]")

// cleanLine strips colors and control characters, and cuts oversized lines.
func cleanLine(s string) string {
	if i := strings.LastIndexByte(strings.TrimRight(s, "\r"), '\r'); i >= 0 { // progress bar: last state
		s = s[i+1:]
	}
	if strings.IndexByte(s, 0x1b) >= 0 {
		s = ansiRe.ReplaceAllString(s, "")
	}
	s = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	if len(s) > 16<<10 {
		s = strings.ToValidUTF8(s[:16<<10], "") + "…"
	}
	return s
}

const (
	lvDebug = iota
	lvInfo
	lvWarn
	lvError
)

var levelNames = []string{"debug", "info", "warn", "error"}

var levelRe = regexp.MustCompile(`(?i)(?:^|[\s\[\(<|:"=])(trace|debug|info|notice|log|warn|warning|error|err|fatal|critical|crit|panic|emerg|alert|severe)(?:[\]\)>|:\s",]|$)`)

func levelOf(s string) (int, bool) {
	switch strings.ToLower(s) {
	case "trace", "debug", "dbug", "10", "20":
		return lvDebug, true
	case "info", "notice", "log", "information", "30":
		return lvInfo, true
	case "warn", "warning", "40":
		return lvWarn, true
	case "error", "err", "fatal", "critical", "crit", "panic", "emerg", "alert", "severe", "50", "60":
		return lvError, true
	}
	return lvInfo, false
}

func detectLevel(s string) int {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "{") {
		var m map[string]any
		if json.Unmarshal([]byte(t), &m) == nil {
			for _, k := range []string{"level", "severity", "lvl", "log.level", "levelname"} {
				if v, ok := m[k]; ok {
					if l, ok := levelOf(fmt.Sprint(v)); ok {
						return l
					}
				}
			}
			return lvInfo
		}
	}
	// The level is at the start of the line; further on, the word "error" is often plain text.
	head := short(t, 90)
	if m := levelRe.FindStringSubmatch(head); m != nil {
		if i := strings.Index(head, m[1]); i < 60 && (i < 1 || m[1] == strings.ToUpper(m[1]) || strings.ContainsAny(string(head[i-1]), `[(<|="`) || i+len(m[1]) < len(head) && strings.ContainsAny(string(head[i+len(m[1])]), `]):>`)) {
			l, _ := levelOf(m[1])
			return l
		}
	}
	for _, p := range []string{"Traceback (most recent", "panic:", "Unhandled", "Uncaught", "Exception in thread"} {
		if strings.HasPrefix(t, p) {
			return lvError
		}
	}
	return lvInfo
}

func (o *Observer) source(ctx context.Context, want logSource) (*logSource, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if s := o.sources[want.Container]; s != nil {
		return s, nil
	}
	var last string
	s := want
	err := o.db.QueryRowContext(ctx, `INSERT INTO sources (kind, project_id, service_id, service, container, container_name, replica) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(container) DO UPDATE SET kind = excluded.kind RETURNING id, last`, s.Kind, s.ProjectID, s.ServiceID, s.Service, s.Container, s.ContName, s.Replica).Scan(&s.id, &last)
	if err != nil {
		return nil, err
	}
	s.last = store.Time(last)
	o.sources[want.Container] = &s
	return &s, nil
}

func (o *Observer) run(e *Engine) {
	go o.writer(e)
	go o.sampler(e)
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		names, _ := e.serviceNames(e.ctx)
		for _, c := range e.containers(e.ctx) {
			if c.Labels[dockerx.LabelRole] == "helper" || c.State == "created" {
				continue
			}
			o.mu.Lock()
			busy := o.follows[c.ID]
			if !busy && c.State == "running" {
				o.follows[c.ID] = true
			}
			known := o.sources[c.ID] != nil
			o.mu.Unlock()
			if busy || (c.State != "running" && known) {
				continue
			}
			v := e.containerView(c, names, nil)
			src, err := o.source(e.ctx, logSource{Kind: v.Origin, ProjectID: v.ProjectID, ServiceID: v.ServiceID, Service: v.ServiceName, Container: c.ID, ContName: c.Name, Replica: v.Replica})
			if err != nil {
				e.Log.Warn("log source", "err", err)
				continue
			}
			go o.follow(e, c, src)
		}
		select {
		case <-e.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// follow reads the logs of a container until it stops, resuming where it left off.
func (o *Observer) follow(e *Engine, c dockerx.ContainerInfo, src *logSource) {
	defer func() {
		o.mu.Lock()
		delete(o.follows, c.ID)
		o.mu.Unlock()
	}()
	opt := dockerx.LogOptions{Tail: -1, Follow: c.State == "running", TTY: c.TTY}
	o.mu.Lock()
	last := src.last
	o.mu.Unlock()
	if !last.IsZero() {
		opt.Since = last.Add(time.Nanosecond).Format(time.RFC3339Nano)
	} else if src.Kind == "external" {
		opt.Tail = 1000
	}
	err := e.Docker.Logs(e.ctx, c.ID, opt, func(l dockerx.LogLine) {
		if !l.Timestamp.After(last) {
			return
		}
		r := rawLine{src: src, ts: l.Timestamp, stream: l.Stream, msg: cleanLine(l.Message)}
		if src.Kind == "proxy" {
			r.msg, r.level = o.caddyLine(r.msg)
		} else {
			r.level = detectLevel(r.msg)
		}
		select {
		case o.in <- r:
		case <-e.ctx.Done():
		}
	})
	if err != nil && e.ctx.Err() == nil && !dockerx.IsNotFound(err) {
		e.Log.Debug("log follow", "container", c.Name, "err", err)
		time.Sleep(2 * time.Second)
	}
}

// caddyLine makes a Caddy line readable and counts requests per service.
func (o *Observer) caddyLine(s string) (string, int) {
	var l struct {
		Level    string  `json:"level"`
		Logger   string  `json:"logger"`
		Msg      string  `json:"msg"`
		Error    string  `json:"error"`
		TS       float64 `json:"ts"`
		Status   int     `json:"status"`
		Duration float64 `json:"duration"`
		Size     int64   `json:"size"`
		Request  struct {
			ClientIP string `json:"client_ip"`
			Method   string `json:"method"`
			Host     string `json:"host"`
			URI      string `json:"uri"`
		} `json:"request"`
	}
	if !strings.HasPrefix(s, "{") || json.Unmarshal([]byte(s), &l) != nil {
		return s, detectLevel(s)
	}
	if strings.HasPrefix(l.Logger, "http.log.access") {
		host := strings.ToLower(strings.SplitN(l.Request.Host, ":", 2)[0])
		o.mu.Lock()
		if svc := o.hosts[host]; svc != "" {
			k := httpKey{svc, int64(l.TS) / 60}
			a := o.http[k]
			if a == nil {
				a = &httpAgg{}
				o.http[k] = a
			}
			a.req++
			a.bytes += l.Size
			if l.Status >= 500 {
				a.c5++
			} else if l.Status >= 400 {
				a.c4++
			}
			if len(a.dur) < 10000 {
				a.dur = append(a.dur, l.Duration*1000)
			}
		}
		o.mu.Unlock()
		lv := lvInfo
		if l.Status >= 500 {
			lv = lvError
		} else if l.Status >= 400 {
			lv = lvWarn
		}
		uri := l.Request.URI
		if i := strings.IndexByte(uri, '?'); i >= 0 { // parameters sometimes contain tokens
			uri = uri[:i] + "?…"
		}
		return fmt.Sprintf("%s %s%s %d %.0f ms %s", l.Request.Method, l.Request.Host, uri, l.Status, l.Duration*1000, l.Request.ClientIP), lv
	}
	if host, msg, ok := acmeError(s); ok {
		if msg == "" {
			_, _ = o.db.Exec(`DELETE FROM acme WHERE host = ?`, host)
		} else {
			_, _ = o.db.Exec(`INSERT INTO acme (host, error, ts) VALUES (?,?,?) ON CONFLICT(host) DO UPDATE SET error = excluded.error, ts = excluded.ts`, host, msg, store.TS(store.Now()))
		}
	}
	lv, _ := levelOf(l.Level)
	out := l.Msg
	if l.Logger != "" {
		out = l.Logger + ": " + out
	}
	if l.Error != "" {
		out += ": " + l.Error
	}
	return out, lv
}

func (o *Observer) writer(e *Engine) {
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	minute := time.NewTicker(20 * time.Second)
	defer minute.Stop()
	batch := []rawLine{}
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := o.store(e, batch); err != nil {
			e.Log.Debug("logs write", "err", err)
		}
		batch = batch[:0]
	}
	for {
		select {
		case <-e.ctx.Done():
			for {
				select {
				case l := <-o.in:
					batch = append(batch, l)
				default:
					flush()
					o.flushHTTP(true)
					return
				}
			}
		case l := <-o.in:
			if batch = append(batch, l); len(batch) >= 1000 {
				flush()
			}
		case <-t.C:
			flush()
		case <-minute.C:
			o.flushHTTP(false)
		}
	}
}

func (o *Observer) store(e *Engine, batch []rawLine) error {
	tx, err := o.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ins, err := tx.Prepare(`INSERT INTO lines (ts, source, level, stream, message) VALUES (?,?,?,?,?)`)
	if err != nil {
		return err
	}
	type ck struct {
		m, s int64
		l    int
	}
	counts, last, out := map[ck]int{}, map[*logSource]time.Time{}, make([]LogLine, 0, len(batch))
	for _, l := range batch {
		ms := l.ts.UnixMilli()
		res, err := ins.Exec(ms, l.src.id, l.level, l.stream, l.msg)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		counts[ck{ms / 60000, l.src.id, l.level}]++
		if l.ts.After(last[l.src]) {
			last[l.src] = l.ts
		}
		out = append(out, l.src.view(id, ms, l.level, l.stream, l.msg))
	}
	for k, n := range counts {
		if _, err := tx.Exec(`INSERT INTO counts (minute, source, level, n) VALUES (?,?,?,?) ON CONFLICT DO UPDATE SET n = n + excluded.n`, k.m, k.s, k.l, n); err != nil {
			return err
		}
	}
	for s, t := range last {
		if _, err := tx.Exec(`UPDATE sources SET last = ? WHERE id = ?`, t.Format(time.RFC3339Nano), s.id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	o.mu.Lock()
	for s, t := range last {
		s.last = t
	}
	o.mu.Unlock()
	e.Bus.Publish("logs", out)
	return nil
}

func (o *Observer) flushHTTP(all bool) {
	now := time.Now().Unix() / 60
	o.mu.Lock()
	ready := map[httpKey]*httpAgg{}
	for k, a := range o.http {
		if all || k.minute < now {
			ready[k] = a
			delete(o.http, k)
		}
	}
	o.mu.Unlock()
	for k, a := range ready {
		sort.Float64s(a.dur)
		_, _ = o.db.Exec(`INSERT INTO http (service, minute, req, c4, c5, bytes, p50, p95) VALUES (?,?,?,?,?,?,?,?) ON CONFLICT DO UPDATE SET req = req + excluded.req, c4 = c4 + excluded.c4,
			c5 = c5 + excluded.c5, bytes = bytes + excluded.bytes, p50 = MAX(p50, excluded.p50), p95 = MAX(p95, excluded.p95)`,
			k.service, k.minute, a.req, a.c4, a.c5, a.bytes, percentile(a.dur, .5), percentile(a.dur, .95))
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

// SlogHandler also stores the logs of Deploy with those of the containers.
func (o *Observer) SlogHandler(next slog.Handler) slog.Handler {
	src, err := o.source(context.Background(), logSource{Kind: "deploy", Container: selfID, ContName: "deploy"})
	if err != nil {
		return next
	}
	return &teeHandler{next, o, src, ""}
}

type teeHandler struct {
	slog.Handler
	o     *Observer
	src   *logSource
	attrs string
}

func (h *teeHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelInfo {
		msg := r.Message + h.attrs
		r.Attrs(func(a slog.Attr) bool { msg += " " + a.Key + "=" + a.Value.String(); return true })
		lv := lvInfo
		if r.Level >= slog.LevelError {
			lv = lvError
		} else if r.Level >= slog.LevelWarn {
			lv = lvWarn
		}
		select {
		case h.o.in <- rawLine{h.src, r.Time.UTC(), lv, "stderr", cleanLine(msg)}:
		default:
		}
	}
	return h.Handler.Handle(ctx, r)
}

func (h *teeHandler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.Handler = h.Handler.WithAttrs(as)
	for _, a := range as {
		c.attrs += " " + a.Key + "=" + a.Value.String()
	}
	return &c
}

func (h *teeHandler) WithGroup(n string) slog.Handler {
	c := *h
	c.Handler = h.Handler.WithGroup(n)
	return &c
}

// --- Maintenance ---

// trim groups old metrics and applies the retention periods.
func (o *Observer) trim(ctx context.Context, logDays, metricDays int) {
	day := time.Now().Add(-24*time.Hour).Unix() / 300 * 300
	if tx, err := o.db.BeginTx(ctx, nil); err == nil {
		_, e1 := tx.Exec(`CREATE TEMP TABLE IF NOT EXISTS agg AS SELECT * FROM metrics WHERE 0`)
		_, e2 := tx.Exec(`DELETE FROM agg`)
		_, e3 := tx.Exec(`INSERT INTO agg SELECT target, ts / 300 * 300, 300, AVG(cpu), CAST(AVG(mem) AS INTEGER), AVG(rx), AVG(tx), MAX(disk) FROM metrics WHERE step = 15 AND ts < ? GROUP BY target, ts / 300`, day)
		_, e4 := tx.Exec(`DELETE FROM metrics WHERE step = 15 AND ts < ?`, day)
		_, e5 := tx.Exec(`INSERT OR REPLACE INTO metrics SELECT * FROM agg`)
		if e1 == nil && e2 == nil && e3 == nil && e4 == nil && e5 == nil {
			_ = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	mcut := time.Now().AddDate(0, 0, -metricDays).Unix()
	_, _ = o.db.ExecContext(ctx, `DELETE FROM metrics WHERE ts < ?`, mcut)
	_, _ = o.db.ExecContext(ctx, `DELETE FROM http WHERE minute < ?`, mcut/60)
	_, _ = o.deleteLogs(ctx, time.Now().AddDate(0, 0, -logDays))
	// Size cap: the oldest lines go first.
	for range 200 {
		if o.size(ctx) <= int64(o.maxMB)<<20 || ctx.Err() != nil {
			break
		}
		var ms sql.NullInt64
		if o.db.QueryRowContext(ctx, `SELECT ts FROM lines ORDER BY ts LIMIT 1 OFFSET 50000`).Scan(&ms) != nil || !ms.Valid {
			break
		}
		if n, err := o.deleteLogs(ctx, time.UnixMilli(ms.Int64)); err != nil || n == 0 {
			break
		}
	}
	_, _ = o.db.ExecContext(ctx, `DELETE FROM sources WHERE container != ? AND id NOT IN (SELECT DISTINCT source FROM lines) AND id NOT IN (SELECT DISTINCT source FROM counts) AND last < ?`,
		selfID, time.Now().AddDate(0, 0, -logDays).UTC().Format(time.RFC3339Nano))
}

// deleteLogs deletes the lines older than t, in batches so as not to block writes.
func (o *Observer) deleteLogs(ctx context.Context, t time.Time) (int64, error) {
	total := int64(0)
	for {
		res, err := o.db.ExecContext(ctx, `DELETE FROM lines WHERE id IN (SELECT id FROM lines WHERE ts < ? LIMIT 20000)`, t.UnixMilli())
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		if total += n; n < 20000 {
			break
		}
	}
	_, err := o.db.ExecContext(ctx, `DELETE FROM counts WHERE minute < ?`, t.UnixMilli()/60000)
	_, _ = o.db.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	return total, err
}

// size: space actually used.
func (o *Observer) size(ctx context.Context) int64 {
	var pages, free, sz int64
	_ = o.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages)
	_ = o.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free)
	_ = o.db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&sz)
	return (pages - free) * sz
}

// logBytes estimates the size of the lines, in total and beyond t.
func (o *Observer) logBytes(ctx context.Context, before time.Time) (total, old int64) {
	_ = o.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(LENGTH(message) + 60), 0), COALESCE(SUM(CASE WHEN ts < ? THEN LENGTH(message) + 60 ELSE 0 END), 0) FROM lines`, before.UnixMilli()).Scan(&total, &old)
	return
}
