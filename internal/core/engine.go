// Package core holds all the logic of Deploy on one server: projects, deployments,
// databases, backups, logs, metrics. The HTTP API is only a facade.
package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/ids"
	"deploy-core/internal/proxy"
	"deploy-core/internal/secrets"
	"deploy-core/internal/store"
	"deploy-core/internal/sysinfo"
)

type Options struct {
	Version       string
	DataDir       string
	PublicIPs     []string // declared (server behind a NAT)
	PublicURL     string
	ReservedPorts []int
	InterfaceName string // container of the interface installed on the same machine
	Contract      string // version of the API contract
	UpdateURL     string // JSON file describing the latest published version
	UpdateKey     string // ed25519 public key (hex) that signs versions ("": checksum only)
	LogsMaxMB     int
	Restart       func() // restarts the process
}

type Engine struct {
	St     *store.Store
	Docker *dockerx.Client
	Caddy  *proxy.Caddy
	Box    *secrets.Box
	Log    *slog.Logger
	Opts   Options

	Instance  string // id of this server (label of the Docker resources)
	StartedAt time.Time
	Obs       *Observer
	Sys       *sysinfo.Collector
	Bus       *Bus

	ctx       context.Context // lifetime of the process
	projectMu sync.Mutex      // one project change at a time
	proxyMu   sync.Mutex
	jobs      jobTable
	locks     lockTable
	deploySem *semaphore
	watch     watcher
	usage     usageCache
	lastState map[string]string
	passMu    sync.Mutex
	fw        firewallState
}

func New(ctx context.Context, st *store.Store, d *dockerx.Client, c *proxy.Caddy, box *secrets.Box, log *slog.Logger, obs *Observer, o Options) (*Engine, error) {
	e := &Engine{St: st, Docker: d, Caddy: c, Box: box, Log: log, Opts: o, StartedAt: store.Now(), Obs: obs, Sys: sysinfo.NewCollector(), Bus: NewBus(),
		ctx: ctx, lastState: map[string]string{}, fw: firewallState{kick: make(chan struct{}, 1)}}
	e.jobs.running = map[string]*JobRun{}
	e.locks.held = map[string]*lockEntry{}
	e.deploySem = newSemaphore(func() int { return e.Settings(ctx).ConcurrentDeploys })
	id := st.Setting(ctx, "instance.id", "")
	if id == "" {
		id = strings.ToLower(ids.New(ids.Instance))
		if err := st.SetSetting(ctx, "instance.id", id); err != nil {
			return nil, err
		}
	}
	e.Instance, d.Instance = id, id
	return e, e.failInterrupted(ctx)
}

// Run starts the background loops.
func (e *Engine) Run() {
	go e.Sys.Run(e.ctx)
	go e.proxyLoop()
	go e.watchLoop()
	go e.Obs.run(e)
	go e.scheduleLoop()
	go e.dailyLoop()
	go e.firewallLoop()
}

// --- Person behind an action (sent by the interface) ---

type actorKey struct{}

func WithActor(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, actorKey{}, name)
}

func Actor(ctx context.Context) string { s, _ := ctx.Value(actorKey{}).(string); return s }

// --- Settings ---

type Settings struct {
	LogRetentionDays    int    `json:"logRetentionDays"`
	MetricRetentionDays int    `json:"metricRetentionDays"`
	ConcurrentDeploys   int    `json:"concurrentDeploys"`
	VersionsKept        int    `json:"versionsKept"`
	Timezone            string `json:"timezone"`
}

func (e *Engine) Settings(ctx context.Context) Settings {
	num := func(k string, def int) int {
		if n, err := strconv.Atoi(e.St.Setting(ctx, k, "")); err == nil {
			return n
		}
		return def
	}
	return Settings{num("logs.days", 30), num("metrics.days", 30), num("deploy.concurrent", 2), num("deploy.versions", 5), e.St.Setting(ctx, "timezone", localZone())}
}

func localZone() string {
	if tz := os.Getenv("TZ"); tz != "" {
		if _, err := time.LoadLocation(tz); err == nil {
			return tz
		}
	}
	if l, err := os.Readlink("/etc/localtime"); err == nil {
		if _, z, ok := strings.Cut(l, "zoneinfo/"); ok {
			return z
		}
	}
	return "UTC"
}

func (e *Engine) Location(ctx context.Context) *time.Location {
	if l, err := time.LoadLocation(e.Settings(ctx).Timezone); err == nil {
		return l
	}
	return time.UTC
}

type SettingsPatch struct {
	LogRetentionDays    *int    `json:"logRetentionDays"`
	MetricRetentionDays *int    `json:"metricRetentionDays"`
	ConcurrentDeploys   *int    `json:"concurrentDeploys"`
	VersionsKept        *int    `json:"versionsKept"`
	Timezone            *string `json:"timezone"`
}

func (e *Engine) UpdateSettings(ctx context.Context, in SettingsPatch) (Settings, error) {
	var bad []apierr.Field
	set := map[string]string{}
	num := func(field, key string, v *int, min, max int) {
		if v == nil {
			return
		}
		if *v < min || *v > max {
			bad = append(bad, apierr.Field{Field: field, Message: fmt.Sprintf("between %d and %d", min, max)})
		}
		set[key] = strconv.Itoa(*v)
	}
	num("logRetentionDays", "logs.days", in.LogRetentionDays, 1, 365)
	num("metricRetentionDays", "metrics.days", in.MetricRetentionDays, 1, 365)
	num("concurrentDeploys", "deploy.concurrent", in.ConcurrentDeploys, 1, 4)
	num("versionsKept", "deploy.versions", in.VersionsKept, 1, 50)
	if in.Timezone != nil {
		if _, err := time.LoadLocation(*in.Timezone); err != nil || *in.Timezone == "" {
			bad = append(bad, apierr.Field{Field: "timezone", Message: "unknown time zone"})
		}
		set["timezone"] = *in.Timezone
	}
	if len(bad) > 0 {
		return Settings{}, apierr.Invalid(bad...)
	}
	for k, v := range set {
		if err := e.St.SetSetting(ctx, k, v); err != nil {
			return Settings{}, err
		}
	}
	if in.Timezone != nil {
		e.replan(ctx)
	}
	e.deploySem.wake()
	e.Emit(ctx, Event{Type: "server.settings_updated", Message: "Server settings updated"})
	return e.Settings(ctx), nil
}

// PublicIPs = declared then detected IPs, without duplicates.
func (e *Engine) PublicIPs() []string {
	seen, out := map[string]bool{}, []string{}
	for _, ip := range append(append([]string{}, e.Opts.PublicIPs...), sysinfo.PublicIPs()...) {
		if !seen[ip] {
			seen[ip] = true
			out = append(out, ip)
		}
	}
	return out
}

// --- Encryption ---

func (e *Engine) seal(s string) []byte {
	b, err := e.Box.Encrypt([]byte(s))
	if err != nil { // only possible cause: the system has no more randomness
		panic(err)
	}
	return b
}

func (e *Engine) unseal(b []byte) (string, error) {
	if len(b) == 0 {
		return "", nil
	}
	p, err := e.Box.Decrypt(b)
	if err != nil {
		return "", fmt.Errorf("can't decrypt (did secret.key change?): %w", err)
	}
	return string(p), nil
}

func fromJSON[T any](s string) T {
	var v T
	_ = json.Unmarshal([]byte(s), &v)
	return v
}

func detached(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func short(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// --- Resizable semaphore ---

type semaphore struct {
	mu    sync.Mutex
	used  int
	limit func() int
	ch    chan struct{} // closed on every release
}

func newSemaphore(limit func() int) *semaphore {
	return &semaphore{limit: limit, ch: make(chan struct{})}
}

func (s *semaphore) wake() {
	s.mu.Lock()
	close(s.ch)
	s.ch = make(chan struct{})
	s.mu.Unlock()
}

func (s *semaphore) acquire(ctx context.Context) error {
	for {
		limit := s.limit()
		s.mu.Lock()
		if s.used < limit {
			s.used++
			s.mu.Unlock()
			return nil
		}
		ch := s.ch
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (s *semaphore) release() {
	s.mu.Lock()
	s.used--
	s.mu.Unlock()
	s.wake()
}
