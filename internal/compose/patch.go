package compose

import (
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// The form sends simple fields; each one maps to a visible key of the compose file.
// Only the fields present are changed, `null` removes the key.

// Source of a service: Git repository, image or database.
type Source struct {
	Type       string `json:"type"` // git | image | database
	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Directory  string `json:"directory,omitempty"`
	Dockerfile string `json:"dockerfile,omitempty"`
	Target     string `json:"target,omitempty"`
	AccountID  string `json:"accountId,omitempty"`
	Image      string `json:"image,omitempty"`
	// database type (creation only)
	Engine   string `json:"engine,omitempty"`
	Version  string `json:"version,omitempty"`
	Database string `json:"database,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Volume   string `json:"volume,omitempty"`
}

type HealthIn struct {
	Command     string `json:"command"`
	Interval    string `json:"interval,omitempty"`
	Timeout     string `json:"timeout,omitempty"`
	StartPeriod string `json:"startPeriod,omitempty"`
	Retries     int    `json:"retries,omitempty"`
}

type DomainIn struct {
	Host  string `json:"host"`
	Port  int    `json:"port"`
	HTTPS *bool  `json:"https,omitempty"`
}

// EnvIn: a nil Value keeps the stored value.
type EnvIn struct {
	Key   string  `json:"key"`
	Value *string `json:"value"`
}

// FieldErr = rejected field.
type FieldErr struct{ Field, Message string }

func (e *FieldErr) Error() string { return e.Field + ": " + e.Message }

func fe(field, format string, a ...any) error { return &FieldErr{field, fmt.Sprintf(format, a...)} }

// Patch applies the form fields to the service and returns the keys it touched.
func (f *File) Patch(name string, in map[string]json.RawMessage) ([]string, error) {
	n := f.serviceNode(name)
	if n == nil {
		return nil, fe("service", "service not found")
	}
	if n.Kind == yaml.AliasNode { // a service written with an alias becomes a separate block
		n = resolve(n)
		f.SetService(name, n)
	}
	before := resolve(n)
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return patchOrder(keys[i]) < patchOrder(keys[j]) })
	for _, k := range keys {
		if err := f.patchKey(n, k, in[k]); err != nil {
			return nil, err
		}
	}
	after := resolve(n)
	changed := []string{}
	for _, k := range union(mapKeys(before), mapKeys(after)) {
		_, a := mapGet(before, k)
		_, b := mapGet(after, k)
		if canonical(a) != canonical(b) {
			changed = append(changed, k)
		}
	}
	return changed, nil
}

// patchOrder: writing order of the keys of a new service.
func patchOrder(k string) string {
	const order = "source command environment sharedEnv restart replicas dependsOn expose ports networks volumes healthcheck cpus memory domains redirects auto strategy"
	return fmt.Sprintf("%04d%s", (strings.Index(" "+order+" ", " "+k+" ")+5000)%5000, k)
}

func decode(raw json.RawMessage, field string, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fe(field, "invalid format")
	}
	return nil
}

func setOrDel(n *yaml.Node, key string, v any, del bool) {
	if del {
		mapDel(n, key)
		return
	}
	mapSet(n, key, toNode(v))
}

func (f *File) patchKey(n *yaml.Node, key string, raw json.RawMessage) error {
	null := string(raw) == "null"
	ext := func(k string, v any, del bool) {
		_, x := mapGet(n, "x-deploy")
		if x == nil || x.Kind != yaml.MappingNode {
			if del {
				return
			}
			x = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			mapSet(n, "x-deploy", x)
		}
		setOrDel(x, k, v, del)
		if len(x.Content) == 0 {
			mapDel(n, "x-deploy")
		}
	}
	text := func() (string, error) {
		var s *string
		if err := decode(raw, key, &s); err != nil || s == nil {
			return "", err
		}
		return strings.TrimSpace(*s), nil
	}
	list := func() ([]string, error) {
		var l []string
		err := decode(raw, key, &l)
		return l, err
	}
	switch key {
	case "source":
		var s Source
		if err := decode(raw, key, &s); err != nil {
			return err
		}
		switch s.Type {
		case "image":
			if strings.TrimSpace(s.Image) == "" {
				return fe("source.image", "missing image")
			}
			mapDel(n, "build")
			mapSet(n, "image", toNode(strings.TrimSpace(s.Image)))
			ext("git_account", nil, true)
		case "git":
			if _, _, _, ok := SplitGitContext(s.Repository); !ok {
				return fe("source.repository", "invalid repository address (https://…)")
			}
			ctx := GitContext(strings.SplitN(s.Repository, "#", 2)[0], s.Branch, s.Directory)
			var v any = ctx
			_, old := mapGet(n, "build")
			if old != nil && old.Kind == yaml.MappingNode { // keeps args, cache…
				mapSet(old, "context", toNode(ctx))
				setOrDel(old, "dockerfile", s.Dockerfile, s.Dockerfile == "" || s.Dockerfile == "Dockerfile")
				setOrDel(old, "target", s.Target, s.Target == "")
				v = old
			} else if (s.Dockerfile != "" && s.Dockerfile != "Dockerfile") || s.Target != "" {
				p := Pairs{{"context", ctx}}
				if s.Dockerfile != "" && s.Dockerfile != "Dockerfile" {
					p = append(p, [2]any{"dockerfile", s.Dockerfile})
				}
				if s.Target != "" {
					p = append(p, [2]any{"target", s.Target})
				}
				v = p
			}
			mapDel(n, "image")
			mapSet(n, "build", toNode(v))
			ext("git_account", s.AccountID, s.AccountID == "")
		default:
			return fe("source.type", "git or image expected")
		}
	case "command":
		s, err := text()
		if err != nil {
			return err
		}
		setOrDel(n, "command", Escape(s), s == "")
	case "environment":
		var vars []EnvIn
		if !null {
			if err := decode(raw, key, &vars); err != nil {
				return err
			}
		}
		return setEnv(n, vars)
	case "sharedEnv":
		var on bool
		if err := decode(raw, key, &on); err != nil {
			return err
		}
		setOrDel(n, "env_file", ".env", !on)
	case "restart":
		s, err := text()
		if err != nil {
			return err
		}
		setOrDel(n, "restart", s, s == "")
	case "replicas":
		var r int
		if !null {
			if err := decode(raw, key, &r); err != nil {
				return err
			}
			if r < 1 || r > 20 {
				return fe(key, "between 1 and 20")
			}
		}
		if _, d := mapGet(n, "deploy"); d != nil {
			mapDel(d, "replicas")
			if len(d.Content) == 0 {
				mapDel(n, "deploy")
			}
		}
		setOrDel(n, "scale", r, r <= 1)
	case "dependsOn":
		l, err := list()
		if err != nil {
			return err
		}
		_, old := mapGet(n, "depends_on")
		if old != nil && old.Kind == yaml.MappingNode { // keeps the existing conditions
			m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			for _, d := range l {
				if _, v := mapGet(old, d); v != nil {
					mapSet(m, d, v)
				} else {
					mapSet(m, d, toNode(map[string]any{"condition": "service_started"}))
				}
			}
			setOrDel(n, "depends_on", m, len(l) == 0)
			return nil
		}
		setOrDel(n, "depends_on", Flow(l), len(l) == 0)
	case "expose":
		var l []int
		if err := decode(raw, key, &l); err != nil {
			return err
		}
		s := Flow{}
		for _, p := range l {
			if !validPort(p) {
				return fe(key, "invalid port: %d", p)
			}
			s = append(s, strconv.Itoa(p))
		}
		setOrDel(n, "expose", s, len(s) == 0)
	case "ports":
		var l []Port
		if err := decode(raw, key, &l); err != nil {
			return err
		}
		s := []string{}
		for i, p := range l {
			if !validPort(p.Container) || !validPort(p.Host) {
				return fe(fmt.Sprintf("ports[%d]", i), "port between 1 and 65535")
			}
			t := fmt.Sprintf("%d:%d", p.Host, p.Container)
			if strings.Contains(p.IP, ":") {
				t = "[" + p.IP + "]:" + t
			} else if p.IP != "" && p.IP != "0.0.0.0" {
				t = p.IP + ":" + t
			}
			if strings.EqualFold(p.Protocol, "udp") {
				t += "/udp"
			}
			s = append(s, t)
		}
		setOrDel(n, "ports", s, len(s) == 0)
	case "networks":
		l, err := list()
		if err != nil {
			return err
		}
		setOrDel(n, "networks", Flow(l), len(l) == 0 || (len(l) == 1 && l[0] == "default"))
	case "volumes":
		var l []Mount
		if err := decode(raw, key, &l); err != nil {
			return err
		}
		s := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for i, m := range l {
			if !path.IsAbs(m.Target) {
				return fe(fmt.Sprintf("volumes[%d].target", i), "absolute path expected")
			}
			switch m.Type {
			case "tmpfs":
				s.Content = append(s.Content, toNode(Pairs{{"type", "tmpfs"}, {"target", m.Target}}))
				continue
			case "bind":
				if !path.IsAbs(m.Source) {
					return fe(fmt.Sprintf("volumes[%d].source", i), "absolute path expected")
				}
			case "", "volume":
				if m.Source != "" && !NameRe.MatchString(m.Source) {
					return fe(fmt.Sprintf("volumes[%d].source", i), "invalid volume name")
				}
				if m.Source != "" {
					f.AddTop("volumes", m.Source, false)
				}
			default:
				return fe(fmt.Sprintf("volumes[%d].type", i), "volume, bind or tmpfs")
			}
			t := m.Target
			if m.Source != "" {
				t = m.Source + ":" + t
			}
			if m.ReadOnly {
				t += ":ro"
			}
			s.Content = append(s.Content, toNode(Escape(t)))
		}
		setOrDel(n, "volumes", s, len(s.Content) == 0)
	case "healthcheck":
		if null {
			mapDel(n, "healthcheck")
			return nil
		}
		var h HealthIn
		if err := decode(raw, key, &h); err != nil {
			return err
		}
		if strings.TrimSpace(h.Command) == "" {
			return fe("healthcheck.command", "missing command")
		}
		_, old := mapGet(n, "healthcheck")
		if old == nil || old.Kind != yaml.MappingNode {
			old = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		// An unchanged command keeps its original form (["CMD", …]).
		if cur := (&parser{}); HealthCommand(cur.testOf(old)) != h.Command {
			mapSet(old, "test", toNode(Escape(h.Command)))
		}
		for _, d := range [][2]string{{"interval", h.Interval}, {"timeout", h.Timeout}, {"start_period", h.StartPeriod}} {
			if d[1] == "" {
				continue
			}
			if _, err := time.ParseDuration(d[1]); err != nil {
				return fe("healthcheck."+d[0], "invalid duration (30s, 1m)")
			}
			mapSet(old, d[0], toNode(d[1]))
		}
		if h.Retries > 0 {
			mapSet(old, "retries", toNode(h.Retries))
		}
		mapSet(n, "healthcheck", old)
	case "cpus":
		var c float64
		if !null {
			if err := decode(raw, key, &c); err != nil {
				return err
			}
			if c < 0 || (c > 0 && c < 0.01) {
				return fe(key, "at least 0.01")
			}
		}
		delLimit(n, "cpus")
		setOrDel(n, "cpus", c, c == 0)
	case "memory":
		s, err := text()
		if err != nil {
			return err
		}
		if v, ok := ParseBytes(s); s != "" && (!ok || v < 6<<20) {
			return fe(key, "invalid size (512m, 1g; at least 6 MB)")
		}
		delLimit(n, "memory")
		setOrDel(n, "mem_limit", s, s == "")
	case "domains":
		var l []DomainIn
		if err := decode(raw, key, &l); err != nil {
			return err
		}
		s := Flow{}
		for i, d := range l {
			v := Domain{Host: strings.ToLower(strings.TrimSpace(d.Host)), Port: d.Port, HTTPS: d.HTTPS == nil || *d.HTTPS}
			if !HostValid(v.Host) {
				return fe(fmt.Sprintf("domains[%d].host", i), "invalid domain: %s", d.Host)
			}
			if !validPort(v.Port) {
				return fe(fmt.Sprintf("domains[%d].port", i), "port between 1 and 65535")
			}
			s = append(s, v.String())
		}
		ext("domains", s, len(s) == 0)
	case "redirects":
		l, err := list()
		if err != nil {
			return err
		}
		ext("redirects", Flow(l), len(l) == 0)
	case "auto":
		var on bool
		if err := decode(raw, key, &on); err != nil {
			return err
		}
		ext("auto", true, !on)
	case "strategy":
		s, err := text()
		if err != nil {
			return err
		}
		ext("strategy", s, s == "")
	default:
		return fe(key, "unknown field")
	}
	return nil
}

func delLimit(n *yaml.Node, key string) {
	_, d := mapGet(n, "deploy")
	_, r := mapGet(d, "resources")
	_, l := mapGet(r, "limits")
	if l == nil {
		return
	}
	mapDel(l, key)
	if len(l.Content) == 0 {
		mapDel(r, "limits")
	}
	if len(r.Content) == 0 {
		mapDel(d, "resources")
	}
	if len(d.Content) == 0 {
		mapDel(n, "deploy")
	}
}

func (p *parser) testOf(h *yaml.Node) []string {
	_, t := mapGet(h, "test")
	if t == nil {
		return nil
	}
	if t.Kind == yaml.ScalarNode {
		return []string{"CMD-SHELL", Unescape(t.Value)}
	}
	return p.list(t, "")
}

// HealthCommand: command shown for a `test`.
func HealthCommand(test []string) string {
	if len(test) < 2 {
		return ""
	}
	if test[0] == "CMD-SHELL" {
		return test[1]
	}
	return strings.Join(test[1:], " ")
}

// --- Variables of a service ---

// EnvVars returns the variables as written (${…} references included).
func (f *File) EnvVars(name string) []EnvIn {
	return envOf(deref(f.serviceNode(name)))
}

func envOf(n *yaml.Node) []EnvIn {
	out := []EnvIn{}
	_, e := mapGet(resolve(n), "environment")
	if e == nil {
		return out
	}
	add := func(k string, v *string) {
		if v != nil {
			u := Unescape(*v)
			v = &u
		}
		out = append(out, EnvIn{k, v})
	}
	if e.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(e.Content); i += 2 {
			if e.Content[i+1].Tag == "!!null" {
				add(e.Content[i].Value, nil)
			} else {
				add(e.Content[i].Value, &e.Content[i+1].Value)
			}
		}
		return out
	}
	for _, c := range e.Content {
		k, v, ok := strings.Cut(c.Value, "=")
		if ok {
			add(k, &v)
		} else {
			add(k, nil)
		}
	}
	return out
}

func setEnv(n *yaml.Node, vars []EnvIn) error {
	old := map[string]EnvIn{}
	for _, v := range envOf(n) {
		old[v.Key] = v
	}
	_, cur := mapGet(resolve(n), "environment")
	m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	seen := map[string]bool{}
	for i, v := range vars {
		at := fmt.Sprintf("environment[%d]", i)
		if !envKeyRe.MatchString(v.Key) {
			return fe(at+".key", "invalid variable name: %s", v.Key)
		}
		if seen[v.Key] {
			return fe(at+".key", "%s is duplicated", v.Key)
		}
		seen[v.Key] = true
		o, had := old[v.Key]
		if v.Value == nil && !had {
			return fe(at+".value", "missing value")
		}
		if had && (v.Value == nil || (o.Value != nil && *o.Value == *v.Value)) {
			if _, on := mapGet(cur, v.Key); on != nil && cur.Kind == yaml.MappingNode { // unchanged: original form
				mapSet(m, v.Key, on)
				continue
			}
			v.Value = o.Value
		}
		if v.Value == nil {
			mapSet(m, v.Key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"})
			continue
		}
		mapSet(m, v.Key, toNode(Escape(*v.Value)))
	}
	if len(m.Content) == 0 {
		mapDel(n, "environment")
		return nil
	}
	mapSet(n, "environment", m)
	return nil
}

// NewService creates an empty service.
func (f *File) NewService(name string) {
	f.SetService(name, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"})
}

// SetRaw writes a key of a service with a Go value (databases, migrations).
func (f *File) SetRaw(service, key string, v any) {
	if n := f.serviceNode(service); n != nil {
		setOrDel(n, key, v, v == nil)
	}
}

// --- Merging an imported compose file ---

var wordChar = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-."

// Reference = a value of an imported service that contains the name of a renamed service.
type Reference struct {
	ID      string `json:"id"`
	Service string `json:"service"` // service holding the value (original name)
	Path    string `json:"path"`    // environment.DB_HOST, command…
	From    string `json:"from"`
	To      string `json:"to"`
	Target  string `json:"target"` // renamed service (original name)
}

// References looks for the renamed names in the variables and commands of the services.
func (f *File) References(renames map[string]string) []Reference {
	out := []Reference{}
	for _, svc := range f.ServiceNames() {
		f.eachRef(svc, renames, func(r Reference, n *yaml.Node) { out = append(out, r) })
	}
	return out
}

func (f *File) eachRef(svc string, renames map[string]string, found func(Reference, *yaml.Node)) {
	n := deref(f.serviceNode(svc))
	visit := func(where string, x *yaml.Node, prefix string) {
		if x == nil || x.Kind != yaml.ScalarNode {
			return
		}
		for _, old := range sortedKeys(renames) {
			if old == renames[old] {
				continue
			}
			if to := prefix + replaceWord(strings.TrimPrefix(x.Value, prefix), old, renames[old]); to != x.Value {
				found(Reference{ID: svc + "/" + where + "/" + old, Service: svc, Path: where, From: x.Value, To: to, Target: old}, x)
			}
		}
	}
	for _, key := range []string{"environment", "command", "entrypoint"} {
		_, v := mapGet(n, key)
		v = deref(v)
		if v == nil {
			continue
		}
		switch v.Kind {
		case yaml.ScalarNode:
			visit(key, v, "")
		case yaml.MappingNode:
			for i := 0; i+1 < len(v.Content); i += 2 {
				visit(key+"."+v.Content[i].Value, deref(v.Content[i+1]), "")
			}
		case yaml.SequenceNode:
			for i, c := range v.Content {
				where, prefix := fmt.Sprintf("%s[%d]", key, i), ""
				if c = deref(c); key == "environment" { // KEY=value: only the value matters
					k, _, _ := strings.Cut(c.Value, "=")
					where, prefix = key+"."+k, k+"="
				}
				visit(where, c, prefix)
			}
		}
	}
}

// replaceWord replaces a standalone host name ("db", "db:5432", "@db/") but not "mydb".
func replaceWord(s, old, name string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], old) {
			before := i == 0 || !strings.ContainsRune(wordChar, rune(s[i-1]))
			j := i + len(old)
			after := j == len(s) || !strings.ContainsRune(wordChar, rune(s[j]))
			if before && after {
				b.WriteString(name)
				i = j
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// Merge adds the services of src to f under their new names. skip: references to leave
// as they are. Duplicate volumes are renamed as `volumes` says.
func (f *File) Merge(src *File, services, volumes map[string]string, skip map[string]bool) {
	g := src.Clone()
	names := g.ServiceNames()
	for _, old := range names {
		// A single value may reference several renamed services.
		g.eachRef(old, services, func(r Reference, n *yaml.Node) {
			if !skip[r.ID] {
				n.Value = replaceKeep(n.Value, r, services[r.Target])
				if n.Tag != "!!str" {
					n.Tag = "!!str"
				}
			}
		})
	}
	// Rename in two passes: db → db-2 must not touch an existing db-2.
	for i, old := range names {
		g.RenameService(old, fmt.Sprintf("\x00%d", i))
	}
	for i, old := range names {
		g.RenameService(fmt.Sprintf("\x00%d", i), services[old])
	}
	for _, old := range names {
		n := resolve(g.serviceNode(services[old]))
		if _, v := mapGet(n, "volumes"); v != nil {
			for _, c := range v.Content {
				if c.Kind == yaml.MappingNode {
					if _, s := mapGet(c, "source"); s != nil && volumes[s.Value] != "" {
						s.Value = volumes[s.Value]
					}
				} else if a, b, ok := strings.Cut(c.Value, ":"); ok && volumes[a] != "" {
					c.Value = volumes[a] + ":" + b
				}
			}
		}
		f.SetService(services[old], n)
	}
	for _, v := range g.VolumeNames() {
		to := volumes[v]
		if to == "" {
			to = v
		}
		if k, _ := mapGet(f.section("volumes", false), to); k == nil {
			_, body := mapGet(g.section("volumes", false), v)
			mapSet(f.section("volumes", true), to, resolve(body))
		}
	}
	for _, n := range g.NetworkNames() {
		if k, _ := mapGet(f.section("networks", false), n); k == nil && n != "default" {
			_, body := mapGet(g.section("networks", false), n)
			mapSet(f.section("networks", true), n, resolve(body))
		}
	}
}

func replaceKeep(v string, r Reference, name string) string {
	prefix := ""
	if strings.HasPrefix(r.Path, "environment.") {
		if k := strings.TrimPrefix(r.Path, "environment.") + "="; strings.HasPrefix(v, k) {
			prefix = k
		}
	}
	return prefix + replaceWord(strings.TrimPrefix(v, prefix), r.Target, name)
}

// AbsoluteBuilds rewrites the relative `build: .` entries of a compose file from a Git repository.
func (f *File) AbsoluteBuilds(repo, branch, dir, account string) {
	for _, s := range f.ServiceNames() {
		n := deref(f.serviceNode(s))
		_, b := mapGet(n, "build")
		if b = deref(b); b == nil {
			continue
		}
		rel := b.Value
		if b.Kind == yaml.MappingNode {
			if rel = scalar(b, "context"); rel == "" {
				rel = "."
			}
		}
		if strings.Contains(rel, "://") {
			continue
		}
		ctx := GitContext(repo, branch, path.Join(dir, rel))
		if b.Kind == yaml.MappingNode {
			mapSet(b, "context", toNode(ctx))
		} else {
			mapSet(n, "build", toNode(ctx))
		}
		mapDel(n, "image") // `image` + `build`: the image is only the name of the result
		if account != "" {
			_, x := mapGet(n, "x-deploy")
			if x == nil {
				x = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				mapSet(n, "x-deploy", x)
			}
			if k, _ := mapGet(x, "git_account"); k == nil {
				mapSet(x, "git_account", toNode(account))
			}
		}
	}
}

// Prune removes the volumes and networks no service uses.
func (f *File) Prune() {
	usedV, usedN := map[string]bool{}, map[string]bool{}
	for _, s := range f.ServiceNames() {
		v, _ := f.Service(s, nil)
		for _, m := range v.Volumes {
			usedV[m.Source] = true
		}
		for _, n := range v.Networks {
			usedN[n] = true
		}
	}
	for _, v := range f.VolumeNames() {
		if !usedV[v] {
			f.RemoveTop("volumes", v)
		}
	}
	for _, n := range f.NetworkNames() {
		if !usedN[n] {
			f.RemoveTop("networks", n)
		}
	}
}

// CommandText: command as shown in the form.
func (f *File) CommandText(name string) string {
	_, c := mapGet(resolve(f.serviceNode(name)), "command")
	if c == nil {
		return ""
	}
	if c.Kind == yaml.ScalarNode {
		return Unescape(c.Value)
	}
	w := []string{}
	for _, x := range c.Content {
		v := Unescape(x.Value)
		if v == "" || strings.ContainsAny(v, " \t\n\"'\\") {
			v = "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
		}
		w = append(w, v)
	}
	return strings.Join(w, " ")
}

// MoveVolume replaces the `from` volume of a service with `to`, mounted on target.
func (f *File) MoveVolume(service, from, to, target string) error {
	n := deref(f.serviceNode(service))
	_, v := mapGet(n, "volumes")
	if v = deref(v); v == nil || v.Kind != yaml.SequenceNode {
		return fmt.Errorf("volume %s not found", from)
	}
	for i, c := range v.Content {
		c = deref(c)
		if c.Kind == yaml.MappingNode && scalar(c, "source") == from {
			mapSet(c, "source", toNode(to))
			mapSet(c, "target", toNode(target))
			return nil
		}
		if strings.HasPrefix(c.Value, from+":") {
			v.Content[i] = toNode(to + ":" + target)
			return nil
		}
	}
	return fmt.Errorf("volume %s not found", from)
}
