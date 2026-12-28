package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/store"

	gnet "github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
)

// Server ports: who uses them, who can reach them. ufw is the only reference: a rule
// added by hand is read and respected. See ufw.go for Docker ports.

const fwTrial = 45 * time.Second // without confirmation, the old setting comes back

type PortRef struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"` // tcp | udp
}

type FirewallIn struct {
	Enabled bool      `json:"enabled"`
	Open    []PortRef `json:"open"` // ports to open at the same time; existing rules stay
}

type PortRule struct {
	PortRef
	Access    string   `json:"access"`              // open | limited | closed
	Sources   []string `json:"sources"`             // allowed addresses (limited)
	ServiceID string   `json:"serviceId,omitempty"` // service that will publish this port, if not deployed yet
}

type PortView struct {
	PortRef
	Listening   bool     `json:"listening"` // a program answers on this port
	LocalOnly   bool     `json:"localOnly"` // only listens on the machine itself
	Origin      string   `json:"origin"`    // ssh | deploy | proxy | interface | service | container | system | none
	Program     string   `json:"program"`
	ContainerID string   `json:"containerId,omitempty"`
	ProjectID   string   `json:"projectId,omitempty"`
	ProjectName string   `json:"projectName,omitempty"`
	ServiceID   string   `json:"serviceId,omitempty"`
	ServiceName string   `json:"serviceName,omitempty"`
	Access      string   `json:"access"` // open | limited | closed
	Sources     []string `json:"sources"`
	Reopens     bool     `json:"reopens"`  // stopped service: the port will reopen with it
	Required    bool     `json:"required"` // SSH: cannot be closed
}

type Firewall struct {
	Available    bool       `json:"available"`
	Message      string     `json:"message,omitempty"` // why it is not available
	Enabled      bool       `json:"enabled"`
	ConfirmUntil *time.Time `json:"confirmUntil"` // setting on trial: reverted at this time without confirmation
	Ports        []PortView `json:"ports"`
}

// serviceOpening: port opened for a service. The rule only exists while it is running.
type serviceOpening struct {
	ServiceID string
	PortRef
	Sources []string // empty: everyone
}

// fwSnapshot = everything a trial can change.
type fwSnapshot struct {
	Enabled       bool
	Rules, Rules6 []byte
	Openings      []serviceOpening
}

type firewallState struct {
	mu      sync.Mutex
	until   time.Time // end of the current trial; zero: none
	timer   *time.Timer
	applied string // last rules given to nftables
	kick    chan struct{}
}

func (e *Engine) openings(ctx context.Context) []serviceOpening {
	if l := settingJSON[[]serviceOpening](ctx, e, "firewall.services"); l != nil {
		return *l
	}
	return nil
}

func (e *Engine) saveOpenings(ctx context.Context, l []serviceOpening) error {
	return e.St.SetSetting(ctx, "firewall.services", store.JSON(l))
}

func (e *Engine) Firewall(ctx context.Context) (*Firewall, error) {
	e.fw.mu.Lock()
	defer e.fw.mu.Unlock()
	return e.firewallLocked(ctx)
}

func (e *Engine) firewallLocked(ctx context.Context) (*Firewall, error) {
	msg := firewallProblem()
	f := &Firewall{Available: msg == "", Message: msg, Enabled: msg == "" && ufwEnabled()}
	if !e.fw.until.IsZero() {
		t := e.fw.until
		f.ConfirmUntil = &t
	}
	ports, err := e.ports(ctx)
	if err != nil {
		return nil, err
	}
	var rules []ufwTuple
	if f.Available {
		if rules, err = readUFW(); err != nil {
			return nil, fmt.Errorf("ufw rules unreadable: %w", err)
		}
	}
	if f.Enabled { // open ports nothing uses
		for _, t := range rules {
			if !t.plain() || !t.allows() {
				continue
			}
			for _, s := range strings.Split(t.dport, ",") {
				n, err := strconv.Atoi(s)
				for _, proto := range []string{"tcp", "udp"} {
					ref := PortRef{n, proto}
					if err != nil || t.proto != anyone && t.proto != proto || slices.ContainsFunc(ports, func(p PortView) bool { return p.PortRef == ref }) {
						continue
					}
					// "allow 53" covers both protocols: no need to show the unused one.
					if t.proto == anyone && slices.ContainsFunc(ports, func(p PortView) bool { return p.Port == n }) {
						continue
					}
					ports = append(ports, PortView{PortRef: ref, Origin: "none"})
				}
			}
		}
	}
	def := !f.Enabled || ufwOpenByDefault()
	if !f.Enabled {
		rules = nil
	}
	intents := e.openings(ctx)
	for i := range ports {
		p := &ports[i]
		p.Access, p.Sources = portAccess(rules, p.Port, p.Protocol, def)
		// Stopped service: the rule is removed, the intent remains.
		if p.Origin == "service" && !p.Listening && f.Enabled && p.Access == "closed" {
			for _, o := range intents {
				if o.PortRef == p.PortRef && o.ServiceID == p.ServiceID {
					p.Reopens = true
				}
			}
		}
	}
	slices.SortFunc(ports, func(a, b PortView) int {
		if a.Port != b.Port {
			return a.Port - b.Port
		}
		return strings.Compare(a.Protocol, b.Protocol)
	})
	f.Ports = ports
	return f, nil
}

func fwFailed(err error) error {
	if rule, ok := strings.CutPrefix(err.Error(), errWideRule.Error()+": "); ok && errors.Is(err, errWideRule) {
		return apierr.Conflict("wide_rule", "a broader ufw rule opens this port: %s. Remove it in ufw first", rule)
	}
	return apierr.Unavailable("firewall_failed", "the firewall didn't accept the change: %s", err)
}

// change applies a setting. On trial, it must be confirmed, otherwise the old one comes back.
func (e *Engine) change(ctx context.Context, trial bool, f func(ctx context.Context) error) (*Firewall, error) {
	if msg := firewallProblem(); msg != "" {
		return nil, apierr.Unavailable("firewall_unavailable", "%s", msg)
	}
	e.fw.mu.Lock()
	defer e.fw.mu.Unlock()
	if !e.fw.until.IsZero() {
		return nil, apierr.Conflict("busy", "a change is waiting for confirmation: try again in a minute")
	}
	ctx = context.WithoutCancel(ctx) // a change that has started runs to the end, even if the call is cut
	snap, err := e.fwSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	if trial { // read again at startup: stopping during the trial cancels it too
		if err := os.WriteFile(e.trialPath(), []byte(store.JSON(snap)), 0o600); err != nil {
			return nil, err
		}
	}
	if err = f(ctx); err == nil {
		err = e.syncFirewall(ctx)
	}
	if err != nil {
		if back := e.restoreFirewall(ctx, snap); back != nil {
			e.Log.Error("firewall: previous setting not restored", "err", back)
		}
		var known *apierr.Error
		if errors.As(err, &known) {
			return nil, err
		}
		return nil, fwFailed(err)
	}
	if trial {
		until := store.Now().Add(fwTrial)
		e.fw.until, e.fw.timer = until, time.AfterFunc(fwTrial, func() { e.revertFirewall(until) })
	} else {
		e.Emit(ctx, Event{Type: "server.firewall_updated", Message: "Server ports updated"})
	}
	return e.firewallLocked(ctx)
}

// SetFirewall turns ufw on or off. SSH is always opened before turning it on.
func (e *Engine) SetFirewall(ctx context.Context, in FirewallIn) (*Firewall, error) {
	if len(in.Open) > 200 {
		return nil, apierr.BadField("open", "200 ports at most")
	}
	for i, p := range in.Open {
		if err := p.check(fmt.Sprintf("open[%d]", i)); err != nil {
			return nil, err
		}
	}
	return e.change(ctx, true, func(ctx context.Context) error {
		if !in.Enabled {
			return ufwRun(ctx, "--force", "disable")
		}
		rules, err := readUFW()
		if err != nil {
			return err
		}
		used, err := e.ports(ctx)
		if err != nil {
			return err
		}
		for _, n := range sshPorts(ctx) {
			if a, _ := portAccess(rules, n, "tcp", false); a == "closed" {
				if err := ufwAdd(ctx, n, "tcp", anyone, fwMark); err != nil {
					return err
				}
			}
		}
		for _, n := range []string{"docker0", "br-+"} { // containers can always reach their server
			if err := ufwRun(ctx, "allow", "in", "on", n, "comment", fwMark); err != nil {
				return err
			}
		}
		for _, p := range in.Open {
			if err := e.openPort(ctx, used, PortRule{PortRef: p, Access: "open"}); err != nil {
				return err
			}
		}
		if err := ufwRun(ctx, "default", "deny", "incoming"); err != nil {
			return err
		}
		return ufwRun(ctx, "--force", "enable")
	})
}

// SetPort opens, limits or closes a port. For a service, the opening follows its life.
func (e *Engine) SetPort(ctx context.Context, in PortRule) (*Firewall, error) {
	if err := in.check("port"); err != nil {
		return nil, err
	}
	src := []string{}
	switch in.Access {
	case "open", "closed":
	case "limited":
		if len(in.Sources) == 0 || len(in.Sources) > 100 {
			return nil, apierr.BadField("sources", "from 1 to 100 addresses")
		}
		for _, s := range in.Sources {
			a, err := parseSource(s)
			if err != nil {
				return nil, apierr.BadField("sources", "invalid address: %s (example: 203.0.113.10 or 203.0.113.0/24)", s)
			}
			if !slices.Contains(src, a) {
				src = append(src, a)
			}
		}
	default:
		return nil, apierr.BadField("access", "open, limited or closed")
	}
	in.Sources = src
	if in.Access == "closed" && in.Protocol == "tcp" && slices.Contains(sshPorts(ctx), in.Port) {
		return nil, apierr.BadField("access", "SSH can't be closed: limit it to your addresses")
	}
	if in.ServiceID != "" {
		p, r, err := e.Service(ctx, in.ServiceID)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(servicePorts(p, r, true), in.PortRef) {
			return nil, apierr.BadField("port", "%s doesn't publish port %d", r.Name, in.Port)
		}
	}
	return e.change(ctx, in.Access != "open", func(ctx context.Context) error {
		if !ufwEnabled() {
			return apierr.Conflict("firewall_disabled", "turn on the firewall first")
		}
		used, err := e.ports(ctx)
		if err != nil {
			return err
		}
		return e.openPort(ctx, used, in)
	})
}

// openPort applies a rule: directly in ufw, or through the service publishing the port.
func (e *Engine) openPort(ctx context.Context, used []PortView, in PortRule) error {
	if in.ServiceID == "" {
		for _, p := range used {
			if p.PortRef == in.PortRef {
				in.ServiceID = p.ServiceID
			}
		}
	}
	list := slices.DeleteFunc(e.openings(ctx), func(o serviceOpening) bool { return o.PortRef == in.PortRef })
	if in.ServiceID != "" && in.Access != "closed" {
		list = append(list, serviceOpening{in.ServiceID, in.PortRef, in.Sources})
	}
	if err := e.saveOpenings(ctx, list); err != nil {
		return err
	}
	src, mark := in.Sources, fwMark
	if in.Access == "open" {
		src = []string{anyone}
	}
	if in.ServiceID != "" {
		src = nil // syncFirewall opens it if it is running
	}
	return ufwSetPort(ctx, in.Port, in.Protocol, src, mark)
}

func (p PortRef) check(field string) error {
	if p.Port < 1 || p.Port > 65535 {
		return apierr.BadField(field, "port between 1 and 65535")
	}
	if p.Protocol != "tcp" && p.Protocol != "udp" {
		return apierr.BadField(field, "protocol: tcp or udp")
	}
	return nil
}

// ConfirmFirewall keeps the change on trial.
func (e *Engine) ConfirmFirewall(ctx context.Context) (*Firewall, error) {
	e.fw.mu.Lock()
	defer e.fw.mu.Unlock()
	if e.fw.until.IsZero() {
		return nil, apierr.Conflict("nothing_to_confirm", "no change to confirm: the previous setting may already have been restored")
	}
	if err := os.Remove(e.trialPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	e.fw.timer.Stop()
	e.fw.until = time.Time{}
	msg := "Server ports updated"
	if !ufwEnabled() {
		msg = "Firewall turned off"
	}
	e.Emit(ctx, Event{Type: "server.firewall_updated", Message: msg})
	return e.firewallLocked(ctx)
}

// --- Trial and rollback ---

func (e *Engine) trialPath() string { return filepath.Join(e.Opts.DataDir, "firewall-trial.json") }

func (e *Engine) fwSnapshot(ctx context.Context) (fwSnapshot, error) {
	s := fwSnapshot{Enabled: ufwEnabled(), Openings: e.openings(ctx)}
	var err error
	if s.Rules, err = os.ReadFile(filepath.Join(ufwDir, "user.rules")); err == nil {
		s.Rules6, err = os.ReadFile(filepath.Join(ufwDir, "user6.rules"))
	}
	return s, err
}

func (e *Engine) restoreFirewall(ctx context.Context, s fwSnapshot) error {
	err := errors.Join(
		os.WriteFile(filepath.Join(ufwDir, "user.rules"), s.Rules, 0o640),
		os.WriteFile(filepath.Join(ufwDir, "user6.rules"), s.Rules6, 0o640),
		e.saveOpenings(ctx, s.Openings))
	switch {
	case !s.Enabled:
		err = errors.Join(err, ufwRun(ctx, "--force", "disable"))
	case ufwEnabled():
		err = errors.Join(err, ufwRun(ctx, "reload"))
	default:
		err = errors.Join(err, ufwRun(ctx, "--force", "enable"))
	}
	if err = errors.Join(err, e.syncFirewall(ctx)); err == nil {
		_ = os.Remove(e.trialPath())
	}
	return err
}

func (e *Engine) revertFirewall(until time.Time) {
	e.fw.mu.Lock()
	defer e.fw.mu.Unlock()
	if !e.fw.until.Equal(until) || e.ctx.Err() != nil {
		return
	}
	e.fw.until = time.Time{}
	e.undoTrial()
}

// undoTrial restores the setting from before the trial, if any. fw.mu is held.
func (e *Engine) undoTrial() {
	b, err := os.ReadFile(e.trialPath())
	if err != nil {
		return
	}
	if err := e.restoreFirewall(e.ctx, fromJSON[fwSnapshot](string(b))); err != nil {
		e.Log.Error("firewall: previous setting not restored", "err", err)
		return
	}
	e.Emit(e.ctx, Event{Type: "server.firewall_reverted", Severity: "warning", Message: "Server ports: change cancelled, it was not confirmed"})
}

// --- Synchronization ---

// servicePorts: server ports published by a service, live or (saved) stored.
func servicePorts(p *Project, r *ServiceRow, saved bool) []PortRef {
	out := []PortRef{}
	add := func(list []compose.Port) {
		for _, x := range list {
			if ref := (PortRef{x.Host, x.Protocol}); x.Host > 0 && !isLoopback(x.IP) && !slices.Contains(out, ref) {
				out = append(out, ref)
			}
		}
	}
	if r.Deployed() {
		if _, s := p.deployedFile(r); s != nil {
			add(s.Ports)
		}
	}
	if saved && !r.Removed {
		if s, _ := p.File.Service(r.Name, p.Vars()); s != nil {
			add(s.Ports)
		}
	}
	return out
}

// syncFirewall opens the ports of running services, closes those of stopped or deleted
// ones, then copies the ufw rules in front of Docker. fw.mu is held.
func (e *Engine) syncFirewall(ctx context.Context) error {
	if !ufwEnabled() {
		_ = os.Remove(e.bootPath())
		e.fw.applied = ""
		if nftLoaded(ctx) {
			return nftApply(ctx, noDockerRules)
		}
		return nil
	}
	rules, err := readUFW()
	if err != nil {
		return err
	}
	type want struct {
		PortRef
		src, mark string
	}
	wanted, keep, list := []want{}, []serviceOpening{}, e.openings(ctx)
	for _, o := range list {
		p, r, err := e.Service(ctx, o.ServiceID)
		var known *apierr.Error
		if errors.As(err, &known) && known.Status == 404 {
			continue // deleted service
		} else if err != nil {
			return err
		}
		keep = append(keep, o)
		if r.Stopped || !slices.Contains(servicePorts(p, r, false), o.PortRef) {
			continue
		}
		src := o.Sources
		if len(src) == 0 {
			src = []string{anyone}
		}
		for _, s := range src {
			wanted = append(wanted, want{o.PortRef, s, fwMark + " " + o.ServiceID})
		}
	}
	if len(keep) != len(list) {
		if err := e.saveOpenings(ctx, keep); err != nil {
			return err
		}
	}
	changed := false
	for _, w := range wanted {
		if !slices.ContainsFunc(rules, func(t ufwTuple) bool {
			return t.plain() && t.allows() && t.proto == w.Protocol && t.dport == strconv.Itoa(w.Port) && t.src == w.src
		}) {
			if err := ufwAdd(ctx, w.Port, w.Protocol, w.src, w.mark); err != nil {
				return err
			}
			changed = true
		}
	}
	gone := map[string]bool{}
	for _, t := range rules {
		k := strings.Join(ufwArgs(t.action, t.proto, t.dport, t.src), " ")
		if strings.HasPrefix(t.comment, fwMark+" ") && !gone[k] && !slices.ContainsFunc(wanted, func(w want) bool {
			return t.comment == w.mark && t.proto == w.Protocol && t.dport == strconv.Itoa(w.Port) && t.src == w.src
		}) {
			gone[k], changed = true, true
			if err := ufwDelete(ctx, t); err != nil {
				return err
			}
		}
	}
	if changed {
		if rules, err = readUFW(); err != nil {
			return err
		}
	}
	named, err := e.Docker.BridgeNames(ctx)
	if err != nil {
		return err
	}
	text := dockerRules(rules, ufwOpenByDefault(), named, foreignBridges(named))
	if text == e.fw.applied && nftLoaded(ctx) {
		return nil
	}
	if err := nftApply(ctx, text); err != nil {
		return err
	}
	e.fw.applied = text
	// Read again by deploy-firewall.service before Docker, when the machine boots.
	if err := os.WriteFile(e.bootPath()+".new", []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(e.bootPath()+".new", e.bootPath())
}

func (e *Engine) bootPath() string { return filepath.Join(e.Opts.DataDir, "firewall.nft") }

// kickFirewall requests a synchronization: a service may have just changed.
func (e *Engine) kickFirewall() {
	select {
	case e.fw.kick <- struct{}{}:
	default:
	}
}

func (e *Engine) firewallLoop() {
	first := true
	for {
		if firewallProblem() == "" { // ufw may be installed after Deploy
			e.fw.mu.Lock()
			if first {
				e.undoTrial()
				first = false
			}
			if e.fw.until.IsZero() {
				if err := e.syncFirewall(e.ctx); err != nil && e.ctx.Err() == nil {
					e.Log.Error("firewall not synchronized", "err", err)
				}
			}
			e.fw.mu.Unlock()
		}
		select {
		case <-e.ctx.Done():
			return
		case <-e.fw.kick:
			time.Sleep(300 * time.Millisecond) // changes often come in groups
		case <-time.After(10 * time.Second):
		}
	}
}

// closedPorts: ports published by a service but closed by the firewall.
func (e *Engine) closedPorts(ctx context.Context, p *Project, r *ServiceRow) []int {
	ports := servicePorts(p, r, false)
	if len(ports) == 0 || firewallProblem() != "" || !ufwEnabled() {
		return nil
	}
	rules, err := readUFW()
	if err != nil {
		return nil
	}
	var out []int
	for _, x := range ports {
		if a, _ := portAccess(rules, x.Port, x.Protocol, ufwOpenByDefault()); a == "closed" && !slices.Contains(out, x.Port) &&
			!slices.ContainsFunc(e.openings(ctx), func(o serviceOpening) bool { return o.ServiceID == r.ID && o.PortRef == x }) {
			out = append(out, x.Port)
		}
	}
	return out
}

// --- Ports in use ---

func isLoopback(ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && a.Unmap().IsLoopback()
}

type listener struct {
	port  int
	proto string
	local bool
	name  string
	self  bool
}

func listeners(ctx context.Context) ([]listener, error) {
	conns, err := gnet.ConnectionsWithContext(ctx, "inet")
	if err != nil {
		return nil, fmt.Errorf("server ports unreadable: %w", err)
	}
	names, out := map[int32]string{}, []listener{}
	for _, c := range conns {
		proto := "tcp"
		if c.Type == syscall.SOCK_DGRAM {
			proto = "udp"
		}
		if proto == "tcp" && c.Status != "LISTEN" || proto == "udp" && c.Raddr.Port != 0 || c.Laddr.Port == 0 {
			continue
		}
		n, ok := names[c.Pid]
		if !ok && c.Pid > 0 {
			if p, err := process.NewProcess(c.Pid); err == nil {
				n, _ = p.NameWithContext(ctx)
			}
			names[c.Pid] = n
		}
		out = append(out, listener{int(c.Laddr.Port), proto, isLoopback(c.Laddr.IP), n, c.Pid == int32(os.Getpid())})
	}
	return out, nil
}

// sshPorts: SSH ports, never to be closed.
func sshPorts(ctx context.Context) []int {
	list, _ := listeners(ctx)
	return sshAmong(ctx, list)
}

func sshAmong(ctx context.Context, list []listener) []int {
	set := map[int]bool{}
	for _, l := range list {
		// With socket activation, systemd is the one listening on port 22.
		if l.proto == "tcp" && !l.local && (strings.HasPrefix(l.name, "sshd") || l.name == "dropbear" || l.port == 22) {
			set[l.port] = true
		}
	}
	if len(set) > 0 && runtime.GOOS == "linux" {
		if out, err := command(ctx, "", "sshd", "-T"); err == nil {
			for l := range strings.Lines(out) {
				if v, ok := strings.CutPrefix(strings.TrimSpace(l), "port "); ok {
					if n, err := strconv.Atoi(v); err == nil {
						set[n] = true
					}
				}
			}
		}
	}
	out := []int{}
	for p := range set {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func (e *Engine) ports(ctx context.Context) ([]PortView, error) {
	list, err := listeners(ctx)
	if err != nil {
		return nil, err
	}
	all := map[PortRef]*PortView{}
	add := func(k PortRef, local bool, v PortView) {
		if old := all[k]; old != nil {
			old.LocalOnly = old.LocalOnly && local
			if old.Program == "" {
				old.Program = v.Program
			}
			return
		}
		v.PortRef, v.Listening, v.LocalOnly = k, true, local
		all[k] = &v
	}
	byID := map[string]ContainerView{}
	for _, v := range e.Containers(ctx) {
		byID[v.ID] = v
	}
	for _, c := range e.containers(ctx) {
		if c.State != "running" {
			continue
		}
		v := byID[c.ID]
		o := v.Origin
		if o != "service" && o != "proxy" && o != "interface" {
			o = "container"
		}
		for _, b := range c.Ports {
			if b.Host > 0 {
				add(PortRef{b.Host, b.Protocol}, isLoopback(b.IP), PortView{Origin: o, Program: c.Name, ContainerID: c.ID, ProjectID: v.ProjectID, ProjectName: v.ProjectName, ServiceID: v.ServiceID, ServiceName: v.ServiceName})
			}
		}
	}
	ssh := sshAmong(ctx, list)
	for _, l := range list {
		k := PortRef{l.port, l.proto}
		if l.name == "docker-proxy" && all[k] != nil {
			continue
		}
		v := PortView{Origin: "system", Program: l.name}
		if l.self {
			v.Origin, v.Program = "deploy", "deploy"
		}
		if l.proto == "tcp" && slices.Contains(ssh, l.port) {
			v.Origin, v.Required = "ssh", true
		}
		add(k, l.local, v)
	}
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range projects { // stopped services
		for _, r := range p.Rows {
			for _, ref := range servicePorts(p, r, false) {
				if all[ref] == nil {
					all[ref] = &PortView{PortRef: ref, Origin: "service", Program: r.Name, ProjectID: p.ID, ProjectName: p.Name, ServiceID: r.ID, ServiceName: r.Name}
				}
			}
		}
	}
	out := []PortView{}
	for _, v := range all {
		out = append(out, *v)
	}
	return out, nil
}

// --- Testing a port from this server ---

type PortTestIn struct {
	Host  string `json:"host"`
	Ports []int  `json:"ports"`
}

type PortTest struct {
	Port   int    `json:"port"`
	Status string `json:"status"` // open | refused | filtered
}

type PortTests struct {
	Results []PortTest `json:"results"`
}

func (e *Engine) TestPorts(ctx context.Context, in PortTestIn) (*PortTests, error) {
	if in.Host == "" || strings.ContainsAny(in.Host, " /[]") {
		return nil, apierr.BadField("host", "name or IP address expected")
	}
	if len(in.Ports) == 0 || len(in.Ports) > 100 {
		return nil, apierr.BadField("ports", "from 1 to 100 ports")
	}
	for _, p := range in.Ports {
		if p < 1 || p > 65535 {
			return nil, apierr.BadField("ports", "port between 1 and 65535")
		}
	}
	d := net.Dialer{Timeout: 4 * time.Second}
	if net.ParseIP(in.Host) == nil {
		if _, err := net.DefaultResolver.LookupHost(ctx, in.Host); err != nil {
			return nil, apierr.BadField("host", "name not found: %s", in.Host)
		}
	}
	out := &PortTests{Results: make([]PortTest, len(in.Ports))}
	var wg sync.WaitGroup
	for i, p := range in.Ports {
		wg.Go(func() {
			r := PortTest{p, "open"}
			c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(in.Host, strconv.Itoa(p)))
			if err == nil {
				_ = c.Close()
			} else if errors.Is(err, syscall.ECONNREFUSED) {
				r.Status = "refused"
			} else {
				r.Status = "filtered"
			}
			out.Results[i] = r
		})
	}
	wg.Wait()
	return out, ctx.Err()
}
