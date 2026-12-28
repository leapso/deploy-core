package core

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/store"
)

type liveUsage struct {
	CPUPercent       float64
	MemoryUsedBytes  int64
	Rx, Tx           float64 // bytes per second
	service, project string
	raw              *dockerx.Usage
}

type usageCache struct {
	mu   sync.Mutex
	m    map[string]*liveUsage
	cpu  float64
	mem  int64
	disk int64
}

func (u *usageCache) get(id string) *liveUsage {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.m[id]
}

func (e *Engine) selfUsage() (float64, int64) {
	e.usage.mu.Lock()
	defer e.usage.mu.Unlock()
	return e.usage.cpu, e.usage.mem
}

type LiveContainer struct {
	ID          string  `json:"id"`
	ServiceID   string  `json:"serviceId,omitempty"`
	CPUPercent  float64 `json:"cpuPercent"`
	MemoryBytes int64   `json:"memoryBytes"`
	Rx          float64 `json:"rxBytesPerSec"`
	Tx          float64 `json:"txBytesPerSec"`
}

type LiveServer struct {
	CPUPercent       float64   `json:"cpuPercent"`
	MemoryBytes      int64     `json:"memoryBytes"`
	MemoryTotalBytes int64     `json:"memoryTotalBytes"`
	DiskUsedBytes    int64     `json:"diskUsedBytes"`
	Rx               float64   `json:"rxBytesPerSec"`
	Tx               float64   `json:"txBytesPerSec"`
	Load             []float64 `json:"load"`
}

// Live = a message of `/metrics/stream`.
type Live struct {
	Timestamp  time.Time       `json:"timestamp"`
	Server     LiveServer      `json:"server"`
	Services   []LiveContainer `json:"services"`
	Containers []LiveContainer `json:"containers"`
}

// LivePoint = one second of the server, sent when `/metrics/stream` opens.
type LivePoint struct {
	Timestamp        time.Time `json:"timestamp"`
	CPUPercent       float64   `json:"cpuPercent"`
	MemoryBytes      int64     `json:"memoryBytes"`
	MemoryTotalBytes int64     `json:"memoryTotalBytes"`
	Rx               float64   `json:"rxBytesPerSec"`
	Tx               float64   `json:"txBytesPerSec"`
}

// Recent returns the last 30 seconds of the server, read even when nobody is watching.
func (e *Engine) Recent() []LivePoint {
	out := []LivePoint{}
	for _, s := range e.Sys.Recent() {
		p := LivePoint{Timestamp: s.Timestamp, CPUPercent: math.Round(s.CPUPercent*100) / 100, MemoryBytes: s.Memory.UsedBytes, MemoryTotalBytes: s.Memory.TotalBytes}
		if s.Network != nil {
			p.Rx, p.Tx = math.Round(s.Network.RxBytesPerSec), math.Round(s.Network.TxBytesPerSec)
		}
		out = append(out, p)
	}
	return out
}

const (
	sampleEvery = 15 * time.Second // measurements kept
	liveEvery   = time.Second      // while someone is watching, never saved
)

func (o *Observer) sampler(e *Engine) {
	next := time.Time{}
	for {
		live := o.sample(e)
		if !time.Now().Before(next) {
			if !next.IsZero() { // percentages need two readings
				o.saveMetrics(live)
			}
			next = time.Now().Truncate(sampleEvery).Add(sampleEvery)
		}
		wait := time.Until(next)
		if e.Bus.Listening("metrics") {
			e.Bus.Publish("metrics", live)
			wait = min(wait, time.Until(time.Now().Truncate(liveEvery).Add(liveEvery)))
		}
		for end := time.Now().Add(max(wait, 100*time.Millisecond)); time.Now().Before(end); { // a new subscriber does not wait 15 s
			select {
			case <-e.ctx.Done():
				return
			case <-time.After(min(500*time.Millisecond, time.Until(end)+time.Millisecond)):
			}
			if wait > liveEvery && e.Bus.Listening("metrics") {
				break
			}
		}
	}
}

// sample reads all counters and computes the rates since the previous reading.
func (o *Observer) sample(e *Engine) Live {
	list := e.containers(e.ctx)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	fresh := map[string]*liveUsage{}
	var mu sync.Mutex
	for _, c := range list {
		if c.State != "running" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
			defer cancel()
			raw, err := e.Docker.Usage(ctx, c.ID)
			if err != nil {
				return
			}
			u := &liveUsage{MemoryUsedBytes: raw.Memory, raw: raw}
			if e.Docker.Mine(c.Labels) {
				u.service, u.project = c.Labels[dockerx.LabelService], c.Labels[dockerx.LabelProject]
			}
			if p := e.usage.get(c.ID); p != nil {
				if raw.CPUTotal >= p.raw.CPUTotal && raw.System > p.raw.System {
					u.CPUPercent = math.Round(float64(raw.CPUTotal-p.raw.CPUTotal)/float64(raw.System-p.raw.System)*1e4) / 100
				}
				if dt := raw.At.Sub(p.raw.At).Seconds(); dt > 0 && raw.Rx >= p.raw.Rx && raw.Tx >= p.raw.Tx {
					u.Rx, u.Tx = math.Round(float64(raw.Rx-p.raw.Rx)/dt), math.Round(float64(raw.Tx-p.raw.Tx)/dt)
				}
			}
			mu.Lock()
			fresh[c.ID] = u
			mu.Unlock()
		}()
	}
	wg.Wait()
	cpu, mem := procUsage()
	s := e.Sys.Latest()
	disk := diskUsed(e.Opts.DataDir)
	e.usage.mu.Lock()
	e.usage.m, e.usage.cpu, e.usage.mem, e.usage.disk = fresh, cpu, mem, disk
	e.usage.mu.Unlock()
	live := Live{Timestamp: store.Now(), Services: []LiveContainer{}, Containers: []LiveContainer{}}
	live.Server = LiveServer{CPUPercent: math.Round(s.CPUPercent*100) / 100, MemoryBytes: s.Memory.UsedBytes, MemoryTotalBytes: s.Memory.TotalBytes, DiskUsedBytes: disk, Load: s.Load}
	if s.Network != nil {
		live.Server.Rx, live.Server.Tx = math.Round(s.Network.RxBytesPerSec), math.Round(s.Network.TxBytesPerSec)
	}
	per := map[string]*LiveContainer{}
	for id, u := range fresh {
		live.Containers = append(live.Containers, LiveContainer{id, u.service, u.CPUPercent, u.MemoryUsedBytes, u.Rx, u.Tx})
		if u.service == "" {
			continue
		}
		x := per[u.service]
		if x == nil {
			x = &LiveContainer{ID: u.service, ServiceID: u.service}
			per[u.service] = x
		}
		x.CPUPercent += u.CPUPercent
		x.MemoryBytes += u.MemoryUsedBytes
		x.Rx += u.Rx
		x.Tx += u.Tx
	}
	for _, x := range per {
		live.Services = append(live.Services, *x)
	}
	slices.SortFunc(live.Services, func(a, b LiveContainer) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(live.Containers, func(a, b LiveContainer) int { return strings.Compare(a.ID, b.ID) })
	return live
}

func (o *Observer) saveMetrics(l Live) {
	tx, err := o.db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	ts := l.Timestamp.Unix() / 15 * 15
	const q = `INSERT OR REPLACE INTO metrics (target, ts, step, cpu, mem, rx, tx, disk) VALUES (?,?,15,?,?,?,?,?)`
	_, _ = tx.Exec(q, "", ts, l.Server.CPUPercent, l.Server.MemoryBytes, l.Server.Rx, l.Server.Tx, l.Server.DiskUsedBytes)
	for _, s := range l.Services {
		_, _ = tx.Exec(q, s.ServiceID, ts, s.CPUPercent, s.MemoryBytes, s.Rx, s.Tx, 0)
	}
	_ = tx.Commit()
}

type MetricPoint struct {
	Timestamp   time.Time `json:"timestamp"`
	CPUPercent  *float64  `json:"cpuPercent"` // null: no measurement (stopped service)
	CPUMax      *float64  `json:"cpuMaxPercent"`
	MemoryBytes *int64    `json:"memoryBytes"`
	Rx          *float64  `json:"rxBytesPerSec"`
	Tx          *float64  `json:"txBytesPerSec"`
	Disk        *int64    `json:"diskUsedBytes,omitempty"`
	Requests    *float64  `json:"requestsPerMin,omitempty"`
	Errors4xx   *float64  `json:"errors4xxPerMin,omitempty"`
	Errors5xx   *float64  `json:"errors5xxPerMin,omitempty"`
	P95         *float64  `json:"p95Ms,omitempty"`
}

type MetricSeries struct {
	From   time.Time     `json:"from"`
	To     time.Time     `json:"to"`
	Step   int           `json:"stepSeconds"`
	Points []MetricPoint `json:"points"`
}

// Metrics returns the history of the server (empty serviceID) or of a service.
func (e *Engine) Metrics(ctx context.Context, serviceID string, from, to *time.Time, step int) (*MetricSeries, error) {
	now := store.Now()
	if to == nil {
		to = &now
	}
	if from == nil {
		t := to.Add(-time.Hour)
		from = &t
	}
	span := int(to.Sub(*from).Seconds())
	if span <= 0 {
		return nil, apierr.BadField("from", "the period is empty")
	}
	if step == 0 {
		step = niceStep(span/240, 15)
	}
	floor := 15
	if time.Since(*from) > 25*time.Hour { // beyond 24 h, one measurement every 5 min
		floor = 300
	}
	if serviceID != "" {
		floor = max(floor, 60) // requests are counted per minute
	}
	step = max(step, floor)
	if span/step > 5000 {
		return nil, apierr.BadField("step", "too many points: increase step")
	}
	s := &MetricSeries{From: *from, To: *to, Step: step, Points: []MetricPoint{}}
	first := from.Unix() / int64(step)
	for b := first; b*int64(step) <= to.Unix(); b++ {
		p := MetricPoint{Timestamp: time.Unix(b*int64(step), 0).UTC()}
		if serviceID != "" {
			p.Requests, p.Errors4xx, p.Errors5xx = new(float64), new(float64), new(float64)
		}
		s.Points = append(s.Points, p)
	}
	rows, err := e.Obs.db.QueryContext(ctx, `SELECT ts / ? AS b, AVG(cpu), MAX(cpu), CAST(AVG(mem) AS INTEGER), AVG(rx), AVG(tx), MAX(disk) FROM metrics WHERE target = ? AND ts >= ? AND ts <= ? GROUP BY b`,
		step, serviceID, first*int64(step), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b, mem, disk int64
		var cpu, mx, rx, tx float64
		if err := rows.Scan(&b, &cpu, &mx, &mem, &rx, &tx, &disk); err != nil {
			return nil, err
		}
		if i := int(b - first); i >= 0 && i < len(s.Points) {
			p := &s.Points[i]
			cpu = math.Round(cpu*100) / 100
			p.CPUPercent, p.CPUMax, p.MemoryBytes, p.Rx, p.Tx = &cpu, &mx, &mem, &rx, &tx
			if serviceID == "" {
				p.Disk = &disk
			}
		}
	}
	if err := rows.Err(); err != nil || serviceID == "" {
		return s, err
	}
	e.Obs.flushHTTP(true)
	hr, err := e.Obs.db.QueryContext(ctx, `SELECT minute * 60 / ? AS b, SUM(req), SUM(c4), SUM(c5), MAX(p95) FROM http WHERE service = ? AND minute * 60 >= ? AND minute * 60 <= ? GROUP BY b`, step, serviceID, first*int64(step), to.Unix())
	if err != nil {
		return nil, err
	}
	defer hr.Close()
	perMin := float64(step) / 60
	for hr.Next() {
		var b int64
		var req, c4, c5, p95 float64
		if err := hr.Scan(&b, &req, &c4, &c5, &p95); err != nil {
			return nil, err
		}
		if i := int(b - first); i >= 0 && i < len(s.Points) {
			p := &s.Points[i]
			*p.Requests, *p.Errors4xx, *p.Errors5xx, p.P95 = req/perMin, c4/perMin, c5/perMin, &p95
		}
	}
	return s, hr.Err()
}

// DiskFullAt extends the trend of the last 7 days. nil: stable, or not enough history.
func (e *Engine) DiskFullAt(ctx context.Context, total int64) *time.Time {
	rows, err := e.Obs.db.QueryContext(ctx, `SELECT ts / 3600, AVG(disk) FROM metrics WHERE target = '' AND disk > 0 AND ts > ? GROUP BY 1`, time.Now().Add(-7*24*time.Hour).Unix())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var n, sx, sy, sxx, sxy, first, last, y float64
	for rows.Next() {
		var x float64
		if rows.Scan(&x, &y) != nil {
			return nil
		}
		if n == 0 {
			first = x
		}
		last = x
		x -= first
		n++
		sx, sy, sxx, sxy = sx+x, sy+y, sxx+x*x, sxy+x*y
	}
	d := n*sxx - sx*sx
	if n < 24 || d == 0 {
		return nil
	}
	slope := (n*sxy - sx*sy) / d // bytes per hour
	if slope <= 0 {
		return nil
	}
	h := (float64(total) - y) / slope
	if h < 0 || h > 24*365 {
		return nil
	}
	t := time.Unix(int64((last+h)*3600), 0).UTC()
	return &t
}
