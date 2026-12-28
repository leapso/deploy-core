package core

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/apierr"
)

type LogLine struct {
	Cursor        string    `json:"cursor"`
	Timestamp     time.Time `json:"timestamp"`
	Level         string    `json:"level"`
	Stream        string    `json:"stream"`
	Origin        string    `json:"origin"` // service | proxy | deploy | interface | external
	ProjectID     string    `json:"projectId,omitempty"`
	ServiceID     string    `json:"serviceId,omitempty"`
	ServiceName   string    `json:"serviceName,omitempty"`
	ContainerID   string    `json:"containerId"`
	ContainerName string    `json:"containerName"`
	Replica       int       `json:"replica,omitempty"`
	Message       string    `json:"message"`
}

func (s *logSource) view(id, ms int64, level int, stream, msg string) LogLine {
	return LogLine{fmt.Sprintf("%d-%d", ms, id), time.UnixMilli(ms).UTC(), levelNames[level], stream, s.Kind, s.ProjectID, s.ServiceID, s.Service, s.Container, s.ContName, s.Replica, msg}
}

type LogFilter struct {
	ProjectIDs, ServiceIDs, Containers, Origins, Levels []string
	From, To                                            *time.Time
	Search                                              string
	Before, After                                       string // cursors
	Limit                                               int
}

func (f *LogFilter) Check() error {
	for _, l := range f.Levels {
		if !slices.Contains(levelNames, l) {
			return apierr.BadField("level", "unknown level: %s (debug, info, warn, error)", l)
		}
	}
	for _, c := range [][2]string{{"before", f.Before}, {"after", f.After}} {
		if c[1] != "" {
			if _, _, ok := parseCursor(c[1]); !ok {
				return apierr.BadField(c[0], "invalid cursor")
			}
		}
	}
	return nil
}

func parseCursor(s string) (int64, int64, bool) {
	a, b, ok := strings.Cut(s, "-")
	ms, e1 := strconv.ParseInt(a, 10, 64)
	id, e2 := strconv.ParseInt(b, 10, 64)
	return ms, id, ok && e1 == nil && e2 == nil
}

// Match applies the filter to a line received live.
func (f *LogFilter) Match(l LogLine) bool {
	in := func(list []string, vals ...string) bool {
		return len(list) == 0 || slices.ContainsFunc(vals, func(v string) bool { return v != "" && slices.Contains(list, v) })
	}
	return in(f.ProjectIDs, l.ProjectID) && in(f.ServiceIDs, l.ServiceID) && in(f.Containers, l.ContainerID, l.ContainerName) && in(f.Origins, l.Origin) && in(f.Levels, l.Level) &&
		(f.Search == "" || strings.Contains(strings.ToLower(l.Message), strings.ToLower(f.Search)))
}

func (f *LogFilter) where(timeCol string, scale int64) *where {
	w, sub := &where{}, &where{}
	sub.in("project_id", f.ProjectIDs)
	sub.in("service_id", f.ServiceIDs)
	sub.in("kind", f.Origins)
	if len(f.Containers) > 0 {
		ph := `(?` + strings.Repeat(",?", len(f.Containers)-1) + `)`
		a := []any{}
		for range 2 {
			for _, c := range f.Containers {
				a = append(a, c)
			}
		}
		sub.add(`(container IN `+ph+` OR container_name IN `+ph+`)`, a...)
	}
	if len(sub.parts) > 0 {
		w.add(`source IN (SELECT id FROM sources`+sub.sql()+`)`, sub.args...)
	}
	if len(f.Levels) > 0 {
		l := []string{}
		for _, x := range f.Levels {
			l = append(l, strconv.Itoa(slices.Index(levelNames, x)))
		}
		w.add(`level IN (` + strings.Join(l, ",") + `)`)
	}
	if f.From != nil {
		w.add(timeCol+` >= ?`, f.From.UnixMilli()/scale)
	}
	if f.To != nil {
		w.add(timeCol+` <= ?`, f.To.UnixMilli()/scale)
	}
	if f.Search != "" {
		w.add(`fold(message) LIKE ? ESCAPE '\'`, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(f.Search))+"%")
	}
	return w
}

// Logs returns lines from oldest to newest. Without a cursor: the last ones.
func (e *Engine) Logs(ctx context.Context, f LogFilter) ([]LogLine, bool, error) {
	w := f.where("ts", 1)
	order := "DESC"
	if f.Before != "" {
		ms, id, _ := parseCursor(f.Before)
		w.add(`(ts, id) < (?, ?)`, ms, id)
	}
	if f.After != "" {
		ms, id, _ := parseCursor(f.After)
		w.add(`(ts, id) > (?, ?)`, ms, id)
		order = "ASC"
	}
	out := []LogLine{}
	err := e.Obs.scan(ctx, `SELECT id, ts, source, level, stream, message FROM lines`+w.sql()+` ORDER BY ts `+order+`, id `+order+` LIMIT ?`, append(w.args, f.Limit+1), func(l LogLine) error { out = append(out, l); return nil })
	out, next := cutPage(out, f.Limit, func(l LogLine) string { return l.Cursor })
	if order == "DESC" {
		slices.Reverse(out)
	}
	return out, next != "", err
}

// EachLog goes through all the filtered lines (download).
func (e *Engine) EachLog(ctx context.Context, f LogFilter, fn func(LogLine) error) error {
	w := f.where("ts", 1)
	return e.Obs.scan(ctx, `SELECT id, ts, source, level, stream, message FROM lines`+w.sql()+` ORDER BY ts, id LIMIT ?`, append(w.args, f.Limit), fn)
}

func (o *Observer) scan(ctx context.Context, q string, args []any, fn func(LogLine) error) error {
	srcs := map[int64]*logSource{}
	if err := func() error {
		rows, err := o.db.QueryContext(ctx, `SELECT id, kind, project_id, service_id, service, container, container_name, replica FROM sources`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s logSource
			if err := rows.Scan(&s.id, &s.Kind, &s.ProjectID, &s.ServiceID, &s.Service, &s.Container, &s.ContName, &s.Replica); err != nil {
				return err
			}
			srcs[s.id] = &s
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	rows, err := o.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, ms, src int64
		var lv int
		var stream, msg string
		if err := rows.Scan(&id, &ms, &src, &lv, &stream, &msg); err != nil {
			return err
		}
		if s := srcs[src]; s != nil {
			if err := fn(s.view(id, ms, lv, stream, msg)); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

type LogBucket struct {
	Timestamp time.Time `json:"timestamp"`
	Debug     int       `json:"debug"`
	Info      int       `json:"info"`
	Warn      int       `json:"warn"`
	Error     int       `json:"error"`
}

type Histogram struct {
	From    time.Time   `json:"from"`
	To      time.Time   `json:"to"`
	Step    int         `json:"stepSeconds"`
	Total   int         `json:"total"`
	Buckets []LogBucket `json:"buckets"`
}

func (e *Engine) LogHistogram(ctx context.Context, f LogFilter, buckets int) (*Histogram, error) {
	now := time.Now().UTC()
	if f.To == nil {
		f.To = &now
	}
	if f.From == nil {
		t := f.To.Add(-time.Hour)
		f.From = &t
	}
	span := int(f.To.Sub(*f.From).Seconds())
	if span <= 0 {
		return nil, apierr.BadField("from", "the period is empty")
	}
	step := niceStep(span/buckets, 60)
	start := f.From.Unix() / int64(step) * int64(step)
	h := &Histogram{From: *f.From, To: *f.To, Step: step, Buckets: []LogBucket{}}
	for t := start; t <= f.To.Unix(); t += int64(step) {
		h.Buckets = append(h.Buckets, LogBucket{Timestamp: time.Unix(t, 0).UTC()})
	}
	q, div := `SELECT minute * 60 / ? AS b, level, SUM(n) FROM counts`, int64(60000)
	col := "minute"
	if f.Search != "" { // the search has to read the lines again
		q, div, col = `SELECT ts / 1000 / ? AS b, level, COUNT(*) FROM lines`, 1, "ts"
	}
	w := f.where(col, div)
	rows, err := e.Obs.db.QueryContext(ctx, q+w.sql()+` GROUP BY b, level`, append([]any{step}, w.args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b int64
		var lv, n int
		if err := rows.Scan(&b, &lv, &n); err != nil {
			return nil, err
		}
		i := int(b - start/int64(step))
		if i < 0 || i >= len(h.Buckets) {
			continue
		}
		h.Total += n
		*[]*int{&h.Buckets[i].Debug, &h.Buckets[i].Info, &h.Buckets[i].Warn, &h.Buckets[i].Error}[lv] += n
	}
	return h, rows.Err()
}

// niceStep rounds an interval to a readable duration (seconds).
func niceStep(want, min int) int {
	for _, s := range []int{15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 10800, 21600, 43200, 86400} {
		if s >= want && s >= min {
			return s
		}
	}
	return (want/86400 + 1) * 86400
}
