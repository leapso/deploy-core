package core

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Reading and writing ufw rules, and copying them in front of the ports published by Docker.
//
// Docker redirects a published port to its container without going through ufw. The nftables
// table "deploy" therefore applies the same rules to that traffic, on the port requested on the server.

var ufwDir = "/etc/ufw"

const (
	fwTable = "inet deploy"
	fwMark  = "deploy" // comment of the rules added by Deploy, followed by the service if any
	anyone  = "any"
)

// ufwTuple = a rule as ufw stores it in user.rules and user6.rules.
type ufwTuple struct {
	action, proto, dport, dst, sport, src string
	app, iface, comment                   string
	out, route, v6                        bool
}

func hexText(s string) string {
	b, err := hex.DecodeString(s)
	if err != nil {
		return ""
	}
	return string(b)
}

func parseTuples(text string, v6 bool) []ufwTuple {
	var out []ufwTuple
	for l := range strings.Lines(text) {
		l, ok := strings.CutPrefix(strings.TrimSpace(l), "### tuple ### ")
		if !ok {
			continue
		}
		f := strings.Fields(l)
		t := ufwTuple{v6: v6}
		if n := len(f) - 1; n > 0 && strings.HasPrefix(f[n], "comment=") {
			t.comment, f = hexText(f[n][8:]), f[:n]
		}
		if len(f) != 7 && len(f) != 9 {
			continue
		}
		t.action, t.proto, t.dport, t.dst, t.sport, t.src = f[0], f[1], f[2], f[3], f[4], f[5]
		if len(f) == 9 && f[6] != "-" {
			t.app = strings.ReplaceAll(f[6], "%20", " ")
		}
		t.action, t.route = strings.CutPrefix(t.action, "route:")
		t.action, _, _ = strings.Cut(t.action, "_") // allow_log…
		dir, iface, _ := strings.Cut(f[len(f)-1], "_")
		t.iface, t.out = iface, dir == "out"
		for _, a := range []*string{&t.dst, &t.src} {
			if *a == "0.0.0.0/0" || *a == "::/0" {
				*a = anyone
			}
		}
		out = append(out, t)
	}
	return out
}

func readUFW() ([]ufwTuple, error) {
	a, err := os.ReadFile(filepath.Join(ufwDir, "user.rules"))
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(ufwDir, "user6.rules"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return append(parseTuples(string(a), false), parseTuples(string(b), true)...), nil
}

func ufwSetting(file, key string) string {
	b, _ := os.ReadFile(file)
	v := ""
	for l := range strings.Lines(string(b)) {
		if s, ok := strings.CutPrefix(strings.TrimSpace(l), key+"="); ok {
			v = strings.Trim(s, `"'`)
		}
	}
	return strings.ToLower(v)
}

func ufwEnabled() bool { return ufwSetting(filepath.Join(ufwDir, "ufw.conf"), "ENABLED") == "yes" }

// ufwOpenByDefault: the administrator chose to let in what has no rule.
func ufwOpenByDefault() bool {
	return ufwSetting("/etc/default/ufw", "DEFAULT_INPUT_POLICY") == "accept"
}

// plain: simple inbound rule, without a specific interface or destination address.
func (t ufwTuple) plain() bool {
	return !t.route && !t.out && t.iface == "" && t.dst == anyone && t.sport == anyone
}

func (t ufwTuple) allows() bool { return t.action == "allow" || t.action == "limit" }

// covers tells whether the rule concerns this port; alone, whether it concerns only this one.
func (t ufwTuple) covers(port int, proto string) (yes, alone bool) {
	if t.proto != anyone && t.proto != proto {
		return false, false
	}
	if t.dport == anyone {
		return true, false
	}
	parts := strings.Split(t.dport, ",")
	for _, p := range parts {
		lo, hi, isRange := strings.Cut(p, ":")
		a, _ := strconv.Atoi(lo)
		b := a
		if isRange {
			b, _ = strconv.Atoi(hi)
		}
		if a <= port && port <= b {
			return true, len(parts) == 1 && !isRange
		}
	}
	return false, false
}

// portAccess: who can reach this port according to the rules, in their order.
func portAccess(rules []ufwTuple, port int, proto string, openByDefault bool) (string, []string) {
	open, src := false, []string{}
	for _, v6 := range []bool{false, true} {
		decided := false
		for _, t := range rules {
			if yes, _ := t.covers(port, proto); t.v6 != v6 || !t.plain() || !yes {
				continue
			}
			if t.src == anyone {
				open, decided = open || t.allows(), true
				break
			}
			if t.allows() && !slices.Contains(src, t.src) {
				src = append(src, t.src)
			}
		}
		open = open || !decided && openByDefault
	}
	switch {
	case open:
		return "open", []string{}
	case len(src) > 0:
		return "limited", src
	}
	return "closed", src
}

// --- Changes ---

func ufwArgs(action, proto, dport, src string) []string {
	a := []string{action, "from", src, "to", "any", "port", dport}
	if proto != anyone {
		a = append(a, "proto", proto)
	}
	return a
}

func ufwRun(ctx context.Context, args ...string) error {
	_, err := command(ctx, "", "ufw", args...)
	return err
}

func ufwAdd(ctx context.Context, port int, proto, src, comment string) error {
	return ufwRun(ctx, append(ufwArgs("allow", proto, strconv.Itoa(port), src), "comment", comment)...)
}

func ufwDelete(ctx context.Context, t ufwTuple) error {
	if t.app != "" {
		return ufwRun(ctx, "delete", t.action, "from", t.src, "to", "any", "app", t.app)
	}
	return ufwRun(ctx, append([]string{"delete"}, ufwArgs(t.action, t.proto, t.dport, t.src)...)...)
}

var errWideRule = errors.New("broader rule")

// ufwSetPort replaces everything concerning this port. Without a source, it is closed.
// A rule that also covers other ports is rewritten for them.
func ufwSetPort(ctx context.Context, port int, proto string, sources []string, comment string) error {
	rules, err := readUFW()
	if err != nil {
		return err
	}
	var old []ufwTuple
	for _, t := range rules {
		yes, _ := t.covers(port, proto)
		if !yes || !t.plain() {
			continue
		}
		if t.dport == anyone || strings.Contains(t.dport, ":") {
			if t.allows() && !slices.Contains(sources, t.src) && !slices.Contains(sources, anyone) {
				return fmt.Errorf("%w: %s", errWideRule, strings.Join(ufwArgs(t.action, t.proto, t.dport, t.src), " "))
			}
			continue
		}
		old = append(old, t)
	}
	for _, s := range sources { // first: the port is never closed between two rules
		if err := ufwAdd(ctx, port, proto, s, comment); err != nil {
			return err
		}
	}
	done := map[string]bool{}
	for _, t := range old {
		_, alone := t.covers(port, proto)
		same := alone && t.app == "" && t.proto == proto && t.action == "allow" && slices.Contains(sources, t.src)
		k := strings.Join(append(ufwArgs(t.action, t.proto, t.dport, t.src), t.app), " ")
		if same || done[k] {
			continue
		}
		done[k] = true
		for _, p := range strings.Split(t.dport, ",") {
			for _, pr := range []string{"tcp", "udp"} {
				if (t.proto == anyone || t.proto == pr) && (p != strconv.Itoa(port) || pr != proto) {
					a := ufwArgs(t.action, pr, p, t.src)
					if t.comment != "" {
						a = append(a, "comment", strings.ReplaceAll(t.comment, "'", ""))
					}
					if err := ufwRun(ctx, a...); err != nil {
						return err
					}
				}
			}
		}
		if err := ufwDelete(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

// --- Ports published by Docker ---

var dockerBridge = regexp.MustCompile(`^br-[0-9a-f]{12}$`)

// foreignBridges: bridges named "br-…" that do not come from Docker (e.g. br-lan).
func foreignBridges(docker []string) []string {
	var out []string
	list, _ := net.Interfaces()
	for _, i := range list {
		if strings.HasPrefix(i.Name, "br-") && !dockerBridge.MatchString(i.Name) && !slices.Contains(docker, i.Name) {
			out = append(out, i.Name)
		}
	}
	return out
}

// dockerRules writes the full table; it replaces the previous one in one go.
// Connections already open follow the rules too: closing a port cuts them.
func dockerRules(rules []ufwTuple, openByDefault bool, named, foreign []string) string {
	var b strings.Builder
	line := func(f string, a ...any) { fmt.Fprintf(&b, "\t\t"+f+"\n", a...) }
	bridges := func(jump string) { // Docker interfaces
		names := []string{`"docker0"`, `"docker_gwbridge"`}
		for _, n := range named {
			names = append(names, strconv.Quote(n))
		}
		line("%s { %s } %s", strings.Fields(jump)[0], strings.Join(names, ", "), strings.Fields(jump)[1])
		except := ""
		for _, n := range foreign {
			except += fmt.Sprintf("%s != %q ", strings.Fields(jump)[0], n)
		}
		line(`%s%s "br-*" %s`, except, strings.Fields(jump)[0], strings.Fields(jump)[1])
	}
	b.WriteString("table " + fwTable + "\ndelete table " + fwTable + "\ntable " + fwTable + " {\n\tchain access {\n")
	for _, t := range rules {
		if t.route || t.out {
			continue
		}
		var m []string
		if t.iface != "" {
			m = append(m, fmt.Sprintf("iifname %q", strings.Replace(t.iface, "+", "*", 1)))
		}
		fam := "ip"
		if m = append(m, "meta nfproto ipv4"); t.v6 {
			fam, m[len(m)-1] = "ip6", "meta nfproto ipv6"
		}
		if t.src != anyone {
			m = append(m, fam+" saddr "+t.src)
		}
		if t.dst != anyone {
			m = append(m, "ct original "+fam+" daddr "+t.dst)
		}
		if t.proto == anyone {
			m = append(m, "meta l4proto { tcp, udp }")
		} else if t.proto == "tcp" || t.proto == "udp" {
			m = append(m, "meta l4proto "+t.proto)
		} else {
			continue
		}
		set := func(p string) string {
			return "{ " + strings.ReplaceAll(strings.ReplaceAll(p, ":", "-"), ",", ", ") + " }"
		}
		if t.sport != anyone {
			m = append(m, "th sport "+set(t.sport))
		}
		if t.dport != anyone {
			m = append(m, "ct original proto-dst "+set(t.dport))
		}
		verdict := "drop"
		if t.allows() {
			verdict = "accept"
		}
		line("%s %s", strings.Join(m, " "), verdict)
	}
	if !openByDefault {
		line("drop")
	}
	b.WriteString("\t}\n\tchain published {\n")
	line("ct direction reply accept")
	bridges("iifname accept")
	bridges("oifname goto-access")
	b.WriteString("\t}\n\tchain ports {\n")
	line("type filter hook forward priority -1; policy accept;")
	line("ct status dnat jump published")
	b.WriteString("\t}\n}\n")
	return strings.ReplaceAll(b.String(), "goto-access", "goto access")
}

const noDockerRules = "table " + fwTable + "\ndelete table " + fwTable + "\n"

func nftApply(ctx context.Context, rules string) error {
	_, err := command(ctx, rules, "nft", "-f", "-")
	return err
}

func nftLoaded(ctx context.Context) bool {
	_, err := command(ctx, "", "nft", "list", "chain", "inet", "deploy", "ports")
	return err == nil
}

// --- Tools ---

func command(ctx context.Context, stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Env = append(os.Environ(), "LC_ALL=C")
	c.Stdin = strings.NewReader(stdin)
	out, err := c.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w: %s", name, err, short(strings.TrimSpace(string(out)), 300))
	}
	return string(out), nil
}

func firewallProblem() string {
	if runtime.GOOS != "linux" {
		return "The firewall can only be set on a Linux server"
	}
	if os.Geteuid() != 0 {
		return "Deploy doesn't have administrator rights on this server"
	}
	for _, p := range [][2]string{{"ufw", "ufw"}, {"nft", "nftables"}} {
		if _, err := exec.LookPath(p[0]); err != nil {
			return fmt.Sprintf(`%s is missing on this server: install the "ufw" and "nftables" packages`, p[1])
		}
	}
	return ""
}

func parseSource(s string) (string, error) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(s); err == nil && a.Zone() == "" {
		return a.Unmap().String(), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil || p.Addr().Is4In6() || p.Bits() == 0 {
		return "", errors.New("invalid address")
	}
	return p.Masked().String(), nil
}
