package compose

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"
)

// Service = a service of the compose file, variables replaced and values normalized.
type Service struct {
	Name            string            `json:"name"`
	Image           string            `json:"image,omitempty"`
	PullPolicy      string            `json:"-"`
	Build           *Build            `json:"build,omitempty"`
	Command         []string          `json:"command"`
	Entrypoint      []string          `json:"entrypoint"`
	UsesShared      bool              `json:"-"` // env_file: .env
	Env             []Var             `json:"-"`
	Restart         string            `json:"restart"`
	Replicas        int               `json:"replicas"`
	DependsOn       []Dependency      `json:"dependsOn"`
	Expose          []int             `json:"expose"`
	Ports           []Port            `json:"ports"`
	Networks        []string          `json:"networks"`
	Volumes         []Mount           `json:"volumes"`
	Healthcheck     *Healthcheck      `json:"healthcheck"`
	CPUs            float64           `json:"cpus"`
	MemoryBytes     int64             `json:"memoryBytes"`
	User            string            `json:"-"`
	WorkingDir      string            `json:"-"`
	Hostname        string            `json:"-"`
	Platform        string            `json:"-"`
	StopSignal      string            `json:"-"`
	StopGrace       time.Duration     `json:"-"`
	Labels          map[string]string `json:"-"`
	Sysctls         map[string]string `json:"-"`
	CapAdd          []string          `json:"-"`
	CapDrop         []string          `json:"-"`
	Devices         []string          `json:"-"`
	ExtraHosts      []string          `json:"-"`
	DNS             []string          `json:"-"`
	SecurityOpt     []string          `json:"-"`
	GroupAdd        []string          `json:"-"`
	Privileged      bool              `json:"-"`
	ReadOnly        bool              `json:"-"`
	Init            bool              `json:"-"`
	TTY             bool              `json:"-"`
	StdinOpen       bool              `json:"-"`
	ShmBytes        int64             `json:"-"`
	PidsLimit       int64             `json:"-"`
	Deploy          Ext               `json:"-"`
	NetworkAliases  map[string][]string
	HealthcheckNone bool `json:"-"`
}

// Var = an environment variable (nil Value: taken from the shared variables).
type Var struct {
	Key   string
	Value *string
}

// Build = image built from a Git repository (`https://host/x/y.git#branch:folder`).
type Build struct {
	Repository string            `json:"repository"`
	Branch     string            `json:"branch"`
	Directory  string            `json:"directory"`
	Dockerfile string            `json:"dockerfile"`
	Target     string            `json:"target"`
	Args       map[string]string `json:"args,omitempty"`
}

type Dependency struct {
	Service   string `json:"service"`
	Condition string `json:"condition"` // service_started | service_healthy | service_completed_successfully
}

type Port struct {
	Host      int    `json:"host"`
	Container int    `json:"container"`
	Protocol  string `json:"protocol"`
	IP        string `json:"ip,omitempty"`
}

type Mount struct {
	Type      string `json:"type"` // volume | bind | tmpfs
	Source    string `json:"source"`
	Target    string `json:"target"`
	ReadOnly  bool   `json:"readOnly"`
	SizeBytes int64  `json:"-"`
}

type Healthcheck struct {
	Test        []string      `json:"test"`
	Interval    time.Duration `json:"-"`
	Timeout     time.Duration `json:"-"`
	StartPeriod time.Duration `json:"-"`
	Retries     int           `json:"retries"`
}

// Ext = the `x-deploy` extension of a service.
type Ext struct {
	Domains    []Domain
	Redirects  []string
	Auto       bool   // redeployment on every push, or on every webhook call
	GitAccount string // Git account used to read the repository
	Strategy   string // start-first | stop-first ("": chosen from the ports and volumes)
}

type Domain struct {
	Host  string `json:"host"`
	Port  int    `json:"port"`
	HTTPS bool   `json:"https"`
}

func (d Domain) String() string {
	p := ""
	if !d.HTTPS {
		p = "http://"
	}
	return fmt.Sprintf("%s%s:%d", p, d.Host, d.Port)
}

var (
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
	hostRe   = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	gitRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
)

// EnvKeyValid tells whether a variable name is accepted.
func EnvKeyValid(k string) bool { return envKeyRe.MatchString(k) }

// HostValid tells whether a domain name is accepted.
func HostValid(h string) bool { return len(h) <= 253 && hostRe.MatchString(h) }

// ignored: keys understood but without effect here.
var ignored = map[string]string{
	"container_name": "the container name is chosen by Deploy",
	"logging":        "log rotation is managed by Deploy",
	"profiles":       "profiles are not used",
	"links":          "services already reach each other by name",
}

type parser struct {
	issues []Issue
	vars   map[string]string
}

func (p *parser) add(level string, n *yaml.Node, path, format string, a ...any) {
	l, c := 0, 0
	if n != nil {
		l, c = n.Line, n.Column
	}
	p.issues = append(p.issues, Issue{level, l, c, path, fmt.Sprintf(format, a...)})
}
func (p *parser) err(n *yaml.Node, path, format string, a ...any) {
	p.add("error", n, path, format, a...)
}

// Service reads a service with the shared variables `vars`.
func (f *File) Service(name string, vars map[string]string) (*Service, []Issue) {
	n := f.serviceNode(name)
	if n == nil {
		return nil, []Issue{{Level: "error", Path: "services." + name, Message: "service not found"}}
	}
	p := &parser{vars: vars}
	s := p.service(name, n)
	return s, p.issues
}

func (p *parser) service(name string, raw *yaml.Node) *Service {
	pre := "services." + name
	s := &Service{Name: name, Restart: "no", Replicas: 1, Labels: map[string]string{}, Sysctls: map[string]string{}, NetworkAliases: map[string][]string{},
		DependsOn: []Dependency{}, Expose: []int{}, Ports: []Port{}, Volumes: []Mount{}, Networks: []string{"default"}}
	if !NameRe.MatchString(name) {
		p.err(raw, pre, `invalid service name: lowercase letters, digits, "-", "_" and "."`)
	}
	if deref(raw).Kind != yaml.MappingNode {
		p.err(raw, pre, "the service must contain keys")
		return s
	}
	n := resolve(raw)
	interpolateNode(n, p.vars, pre, func(n *yaml.Node, path, msg string) { p.err(n, path, "%s", msg) })
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		at := pre + "." + k.Value
		if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
			continue
		}
		switch k.Value {
		case "image":
			s.Image = strings.TrimSpace(p.str(v, at))
			if s.Image == "" {
				break
			}
			if _, err := reference.ParseNormalizedNamed(s.Image); err != nil {
				p.err(v, at, "invalid image name")
			}
		case "build":
			s.Build = p.build(v, at)
		case "command":
			s.Command = p.command(v, at)
		case "entrypoint":
			s.Entrypoint = p.command(v, at)
		case "env_file":
			for _, x := range p.list(v, at) {
				if strings.TrimPrefix(x, "./") == ".env" {
					s.UsesShared = true
				} else {
					p.err(v, at, `only ".env" (the project's shared variables) is possible, not "%s"`, x)
				}
			}
		case "environment":
			s.Env = p.env(v, at)
		case "restart":
			s.Restart = strings.Split(p.str(v, at), ":")[0]
			switch s.Restart {
			case "no", "always", "unless-stopped", "on-failure":
			case "false":
				s.Restart = "no"
			default:
				p.err(v, at, "possible values: no, on-failure, unless-stopped, always")
			}
		case "scale":
			s.Replicas = p.num(v, at, 1, 20)
		case "deploy":
			p.deploy(s, v, at)
		case "depends_on":
			s.DependsOn = p.depends(v, at)
		case "expose":
			for _, x := range p.list(v, at) {
				if c, err := strconv.Atoi(strings.SplitN(x, "/", 2)[0]); err == nil && validPort(c) {
					s.Expose = append(s.Expose, c)
				} else {
					p.err(v, at, "invalid port: %s", x)
				}
			}
		case "ports":
			s.Ports = p.ports(v, at)
		case "networks":
			s.Networks = nil
			if v.Kind == yaml.MappingNode {
				for _, net := range mapKeys(v) {
					s.Networks = append(s.Networks, net)
					_, o := mapGet(v, net)
					if _, al := mapGet(o, "aliases"); al != nil {
						s.NetworkAliases[net] = p.list(al, at+"."+net+".aliases")
					}
				}
			} else {
				s.Networks = p.list(v, at)
			}
		case "volumes":
			s.Volumes = append(p.volumes(v, at), s.Volumes...)
		case "tmpfs":
			for _, x := range p.list(v, at) {
				s.Volumes = append(s.Volumes, Mount{Type: "tmpfs", Target: strings.SplitN(x, ":", 2)[0]})
			}
		case "healthcheck":
			s.Healthcheck, s.HealthcheckNone = p.health(v, at)
		case "cpus":
			s.CPUs = p.cpus(v, at)
		case "mem_limit":
			s.MemoryBytes = p.bytes(v, at)
		case "shm_size":
			s.ShmBytes = p.bytes(v, at)
		case "pids_limit":
			s.PidsLimit = int64(p.num(v, at, -1, 1<<22))
		case "user":
			s.User = p.str(v, at)
		case "working_dir":
			s.WorkingDir = p.str(v, at)
		case "hostname":
			s.Hostname = p.str(v, at)
		case "platform":
			s.Platform = p.str(v, at)
		case "stop_signal":
			s.StopSignal = p.str(v, at)
		case "stop_grace_period":
			s.StopGrace = p.duration(v, at)
		case "pull_policy":
			s.PullPolicy = p.str(v, at)
		case "labels":
			s.Labels = p.strMap(v, at)
			for l := range s.Labels {
				if strings.HasPrefix(l, "deploy.") {
					p.err(v, at, `"deploy.*" labels are reserved`)
				}
			}
		case "sysctls":
			s.Sysctls = p.strMap(v, at)
		case "cap_add":
			s.CapAdd = p.list(v, at)
		case "cap_drop":
			s.CapDrop = p.list(v, at)
		case "devices":
			s.Devices = p.list(v, at)
		case "extra_hosts":
			if v.Kind == yaml.MappingNode {
				for h, ip := range p.strMap(v, at) {
					s.ExtraHosts = append(s.ExtraHosts, h+":"+ip)
				}
			} else {
				for _, x := range p.list(v, at) {
					s.ExtraHosts = append(s.ExtraHosts, strings.Replace(x, "=", ":", 1))
				}
			}
		case "dns":
			s.DNS = p.list(v, at)
		case "security_opt":
			s.SecurityOpt = p.list(v, at)
		case "group_add":
			s.GroupAdd = p.list(v, at)
		case "privileged":
			s.Privileged = p.boolean(v, at)
		case "read_only":
			s.ReadOnly = p.boolean(v, at)
		case "init":
			s.Init = p.boolean(v, at)
		case "tty":
			s.TTY = p.boolean(v, at)
		case "stdin_open":
			s.StdinOpen = p.boolean(v, at)
		case "x-deploy":
			s.Deploy = p.ext(v, at)
		default:
			if why, ok := ignored[k.Value]; ok {
				p.add("warning", k, at, `"%s" is not applied: %s`, k.Value, why)
			} else if !strings.HasPrefix(k.Value, "x-") {
				p.add("warning", k, at, `"%s" is kept but not applied by Deploy`, k.Value)
			}
		}
	}
	if s.Image == "" && s.Build == nil {
		p.err(raw, pre, "missing image or repository")
	}
	if s.Replicas > 1 && len(s.Ports) > 0 {
		p.err(raw, pre+".ports", "only one replica is possible with an open port")
	}
	if len(s.Networks) == 0 {
		s.Networks = []string{"default"}
	}
	return s
}

func validPort(n int) bool { return n >= 1 && n <= 65535 }

func (p *parser) str(n *yaml.Node, path string) string {
	if n.Kind != yaml.ScalarNode {
		p.err(n, path, "a simple value is expected")
		return ""
	}
	return n.Value
}

func (p *parser) boolean(n *yaml.Node, path string) bool {
	switch strings.ToLower(p.str(n, path)) {
	case "true", "yes", "on":
		return true
	case "false", "no", "off", "":
	default:
		p.err(n, path, "true or false expected")
	}
	return false
}

func (p *parser) num(n *yaml.Node, path string, min, max int) int {
	v, err := strconv.Atoi(strings.TrimSpace(p.str(n, path)))
	if err != nil || v < min || v > max {
		p.err(n, path, "number between %d and %d expected", min, max)
		return min
	}
	return v
}

// list accepts a single value or a list.
func (p *parser) list(n *yaml.Node, path string) []string {
	if n.Kind == yaml.ScalarNode {
		return []string{n.Value}
	}
	if n.Kind != yaml.SequenceNode {
		p.err(n, path, "a list is expected")
		return nil
	}
	out := []string{}
	for i, c := range n.Content {
		if c.Kind != yaml.ScalarNode {
			if v := scalar(c, "path"); v != "" { // env_file: [{path: .env}]
				out = append(out, v)
				continue
			}
			p.err(c, fmt.Sprintf("%s[%d]", path, i), "a simple value is expected")
			continue
		}
		out = append(out, c.Value)
	}
	return out
}

// strMap accepts a mapping or a "key=value" list.
func (p *parser) strMap(n *yaml.Node, path string) map[string]string {
	out := map[string]string{}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if v := n.Content[i+1]; v.Tag != "!!null" {
				out[n.Content[i].Value] = p.str(v, path+"."+n.Content[i].Value)
			} else {
				out[n.Content[i].Value] = ""
			}
		}
		return out
	}
	for _, x := range p.list(n, path) {
		k, v, _ := strings.Cut(x, "=")
		out[k] = v
	}
	return out
}

func (p *parser) env(n *yaml.Node, path string) []Var {
	var out []Var
	add := func(at *yaml.Node, k string, v *string) {
		if !envKeyRe.MatchString(k) {
			p.err(at, path, "invalid variable name: %s", k)
			return
		}
		out = append(out, Var{k, v})
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if v.Tag == "!!null" {
				add(k, k.Value, nil)
				continue
			}
			s := p.str(v, path+"."+k.Value)
			add(k, k.Value, &s)
		}
		return out
	}
	for _, x := range p.list(n, path) {
		k, v, ok := strings.Cut(x, "=")
		if ok {
			add(n, k, &v)
		} else {
			add(n, k, nil)
		}
	}
	return out
}

func (p *parser) command(n *yaml.Node, path string) []string {
	if n.Kind == yaml.SequenceNode {
		return p.list(n, path)
	}
	w, err := SplitWords(p.str(n, path))
	if err != nil {
		p.err(n, path, "%s", err)
	}
	return w
}

// SplitWords splits a command like a shell (quotes, escapes).
func SplitWords(s string) ([]string, error) {
	out, cur, in := []string{}, strings.Builder{}, false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case quote == '"':
			if c == '"' {
				quote = 0
			} else if c == '\\' && i+1 < len(s) && strings.IndexByte(`"\$`+"`", s[i+1]) >= 0 {
				i++
				cur.WriteByte(s[i])
			} else {
				cur.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, in = c, true
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			in = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unclosed quote in the command")
	}
	if in {
		out = append(out, cur.String())
	}
	return out, nil
}

func (p *parser) duration(n *yaml.Node, path string) time.Duration {
	v := p.str(n, path)
	if _, err := strconv.Atoi(v); err == nil {
		v += "s"
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		p.err(n, path, "invalid duration: write for example 30s or 1m30s")
	}
	return d
}

var bytesRe = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)\s*([bkmgt]?)i?b?$`)

// ParseBytes reads "512m", "1g", "1024".
func ParseBytes(s string) (int64, bool) {
	m := bytesRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	mult := map[string]float64{"": 1, "b": 1, "k": 1 << 10, "m": 1 << 20, "g": 1 << 30, "t": 1 << 40}[strings.ToLower(m[2])]
	return int64(f * mult), true
}

func (p *parser) bytes(n *yaml.Node, path string) int64 {
	v, ok := ParseBytes(p.str(n, path))
	if !ok || (v > 0 && v < 6<<20) {
		p.err(n, path, "invalid size: write for example 512m or 1g (at least 6 MB)")
	}
	return v
}

func (p *parser) cpus(n *yaml.Node, path string) float64 {
	v, err := strconv.ParseFloat(p.str(n, path), 64)
	if err != nil || v < 0 || (v > 0 && v < 0.01) {
		p.err(n, path, "invalid number of CPUs (0.5, 1, 2…)")
		return 0
	}
	return v
}

func (p *parser) deploy(s *Service, n *yaml.Node, path string) {
	if _, r := mapGet(n, "replicas"); r != nil {
		s.Replicas = p.num(r, path+".replicas", 1, 20)
	}
	_, res := mapGet(n, "resources")
	_, lim := mapGet(res, "limits")
	if _, v := mapGet(lim, "cpus"); v != nil {
		s.CPUs = p.cpus(v, path+".resources.limits.cpus")
	}
	if _, v := mapGet(lim, "memory"); v != nil {
		s.MemoryBytes = p.bytes(v, path+".resources.limits.memory")
	}
}

func (p *parser) depends(n *yaml.Node, path string) []Dependency {
	out := []Dependency{}
	if n.Kind != yaml.MappingNode {
		for _, x := range p.list(n, path) {
			out = append(out, Dependency{x, "service_started"})
		}
		return out
	}
	for _, k := range mapKeys(n) {
		_, v := mapGet(n, k)
		c := scalar(v, "condition")
		switch c {
		case "":
			c = "service_started"
		case "service_started", "service_healthy", "service_completed_successfully":
		default:
			p.err(v, path+"."+k, "unknown condition: %s", c)
		}
		out = append(out, Dependency{k, c})
	}
	return out
}

func (p *parser) ports(n *yaml.Node, path string) []Port {
	out := []Port{}
	if n.Kind != yaml.SequenceNode {
		p.err(n, path, "a list is expected")
		return out
	}
	for i, c := range n.Content {
		at := fmt.Sprintf("%s[%d]", path, i)
		if c.Kind == yaml.MappingNode {
			pt := Port{Protocol: scalar(c, "protocol"), IP: scalar(c, "host_ip")}
			pt.Container, _ = strconv.Atoi(scalar(c, "target"))
			pt.Host, _ = strconv.Atoi(scalar(c, "published"))
			if pt.Protocol == "" {
				pt.Protocol = "tcp"
			}
			if pt.Protocol != "tcp" && pt.Protocol != "udp" {
				p.err(c, at, "unknown protocol: tcp or udp")
				continue
			}
			if !validPort(pt.Container) || (pt.Host != 0 && !validPort(pt.Host)) || (pt.IP != "" && net.ParseIP(pt.IP) == nil) {
				p.err(c, at, "invalid port")
				continue
			}
			out = append(out, pt)
			continue
		}
		list, msg := ParsePort(p.str(c, at))
		if msg != "" {
			p.err(c, at, "%s", msg)
		}
		out = append(out, list...)
	}
	for i, pt := range out {
		if pt.Host == 0 {
			p.add("warning", n, path, "port %d has no server-side port: it changes at every start", pt.Container)
		}
		for _, o := range out[:i] {
			if pt.Host != 0 && o.Host == pt.Host && o.Protocol == pt.Protocol {
				p.err(n, path, "port %d is opened twice", pt.Host)
			}
		}
	}
	return out
}

// ParsePort reads "8080:80", "127.0.0.1:8080:80/tcp", "80", "8000-8002:8000-8002".
func ParsePort(s string) ([]Port, string) {
	bad := "invalid port: write server:container, for example 8080:80"
	proto := "tcp"
	if a, b, ok := strings.Cut(s, "/"); ok {
		s, proto = a, strings.ToLower(b)
	}
	if proto != "tcp" && proto != "udp" {
		return nil, "unknown protocol: tcp or udp"
	}
	ip := ""
	if strings.HasPrefix(s, "[") {
		a, b, ok := strings.Cut(s[1:], "]:")
		if !ok {
			return nil, bad
		}
		ip, s = a, b
	}
	parts := strings.Split(s, ":")
	if len(parts) == 3 && ip == "" {
		ip, parts = parts[0], parts[1:]
	}
	if len(parts) > 2 || (ip != "" && net.ParseIP(ip) == nil) {
		return nil, bad
	}
	rng := func(x string) (int, int, bool) {
		a, b, ok := strings.Cut(x, "-")
		lo, err := strconv.Atoi(a)
		hi := lo
		if ok && err == nil {
			hi, err = strconv.Atoi(b)
		}
		return lo, hi, err == nil && validPort(lo) && validPort(hi) && hi >= lo && hi-lo < 1000
	}
	clo, chi, ok := rng(parts[len(parts)-1])
	if !ok {
		return nil, bad
	}
	hlo := 0
	if len(parts) == 2 && parts[0] != "" {
		var hhi int
		if hlo, hhi, ok = rng(parts[0]); !ok || hhi-hlo != chi-clo {
			return nil, bad
		}
	}
	out := []Port{}
	for i := 0; i <= chi-clo; i++ {
		h := 0
		if hlo > 0 {
			h = hlo + i
		}
		out = append(out, Port{Host: h, Container: clo + i, Protocol: proto, IP: ip})
	}
	return out, ""
}

func (p *parser) volumes(n *yaml.Node, pre string) []Mount {
	out := []Mount{}
	if n.Kind != yaml.SequenceNode {
		p.err(n, pre, "a list is expected")
		return out
	}
	seen := map[string]bool{}
	for i, c := range n.Content {
		at := fmt.Sprintf("%s[%d]", pre, i)
		var m Mount
		if c.Kind == yaml.MappingNode {
			m = Mount{Type: scalar(c, "type"), Source: scalar(c, "source"), Target: scalar(c, "target"), ReadOnly: scalar(c, "read_only") == "true"}
			if m.Type == "" {
				m.Type = "volume"
			}
			if _, t := mapGet(c, "tmpfs"); t != nil {
				m.SizeBytes, _ = ParseBytes(scalar(t, "size"))
			}
		} else {
			parts := strings.Split(p.str(c, at), ":")
			switch len(parts) {
			case 1:
				m = Mount{Type: "volume", Target: parts[0]}
			case 2, 3:
				m = Mount{Type: "volume", Source: parts[0], Target: parts[1]}
				if len(parts) == 3 {
					for _, o := range strings.Split(parts[2], ",") {
						m.ReadOnly = m.ReadOnly || o == "ro"
					}
				}
			default:
				p.err(c, at, "invalid volume: write name:/path or /folder:/path")
				continue
			}
			if strings.HasPrefix(m.Source, "/") || strings.HasPrefix(m.Source, ".") || strings.HasPrefix(m.Source, "~") {
				m.Type = "bind"
			}
		}
		switch m.Type {
		case "volume":
			if m.Source == "" {
				p.add("warning", c, at, "unnamed volume: its data is lost at every deployment")
			}
		case "bind":
			if !path.IsAbs(m.Source) {
				p.err(c, at, "the server folder must be an absolute path (%s)", m.Source)
			}
		case "tmpfs":
			m.Source = ""
		default:
			p.err(c, at, "unsupported volume type: %s", m.Type)
		}
		target := path.Clean(m.Target)
		if !path.IsAbs(target) || target == "/" {
			p.err(c, at, "the path in the container must be absolute")
		} else if seen[target] {
			p.err(c, at, "%s is mounted twice", m.Target)
		}
		seen[target] = true
		out = append(out, m)
	}
	return out
}

func (p *parser) health(n *yaml.Node, at string) (*Healthcheck, bool) {
	if n.Kind != yaml.MappingNode {
		p.err(n, at, "keys are expected (test, interval, retries…)")
		return nil, false
	}
	if scalar(n, "disable") == "true" {
		return nil, true
	}
	h := &Healthcheck{Interval: 30 * time.Second, Timeout: 30 * time.Second, Retries: 3}
	for _, k := range mapKeys(n) {
		_, v := mapGet(n, k)
		switch k {
		case "test":
			if v.Kind == yaml.ScalarNode {
				h.Test = []string{"CMD-SHELL", v.Value}
				break
			}
			h.Test = p.list(v, at+".test")
			if len(h.Test) > 0 && h.Test[0] == "NONE" {
				return nil, true
			}
			if len(h.Test) < 2 || (h.Test[0] != "CMD" && h.Test[0] != "CMD-SHELL") {
				p.err(v, at+".test", "the list must start with CMD or CMD-SHELL")
			}
		case "interval":
			h.Interval = p.duration(v, at+".interval")
		case "timeout":
			h.Timeout = p.duration(v, at+".timeout")
		case "start_period":
			h.StartPeriod = p.duration(v, at+".start_period")
		case "retries":
			h.Retries = p.num(v, at+".retries", 1, 1000)
		}
	}
	if len(h.Test) == 0 || strings.TrimSpace(strings.Join(h.Test[1:], "")) == "" {
		p.err(n, at+".test", "missing check command")
		return nil, false
	}
	return h, false
}

func (p *parser) build(n *yaml.Node, at string) *Build {
	b := &Build{Dockerfile: "Dockerfile", Args: map[string]string{}}
	ctx, where := "", n
	if n.Kind == yaml.MappingNode {
		ctx = scalar(n, "context")
		if _, v := mapGet(n, "context"); v != nil {
			where = v
		}
		if d := scalar(n, "dockerfile"); d != "" {
			b.Dockerfile = d
		}
		b.Target = scalar(n, "target")
		if _, a := mapGet(n, "args"); a != nil {
			b.Args = p.strMap(a, at+".args")
		}
		if k, _ := mapGet(n, "dockerfile_inline"); k != nil {
			p.err(k, at, "dockerfile_inline is not supported")
		}
	} else {
		ctx = p.str(n, at)
	}
	repo, branch, dir, ok := SplitGitContext(ctx)
	if !ok {
		p.err(where, at, `"%s" is not a Git repository: write https://host/account/project.git#branch:folder`, ctx)
		return b
	}
	b.Repository, b.Branch, b.Directory = repo, branch, dir
	if branch != "" && (!gitRefRe.MatchString(branch) || strings.Contains(branch, "..")) {
		p.err(where, at, "invalid branch name: %s", branch)
	}
	for _, f := range [][2]string{{"folder", dir}, {"Dockerfile", b.Dockerfile}} {
		if path.IsAbs(f[1]) || strings.HasPrefix(path.Clean(f[1]), "..") {
			p.err(where, at, "%s: the path must stay inside the repository", f[0])
		}
	}
	return b
}

// SplitGitContext splits "https://host/x/y.git#branch:folder".
func SplitGitContext(ctx string) (repo, branch, dir string, ok bool) {
	repo, frag, _ := strings.Cut(strings.TrimSpace(ctx), "#")
	branch, dir, _ = strings.Cut(frag, ":")
	u, err := url.Parse(repo)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") == "" || u.User != nil {
		return "", "", "", false
	}
	return repo, branch, strings.Trim(dir, "/"), true
}

// GitContext is the inverse of SplitGitContext.
func GitContext(repo, branch, dir string) string {
	dir = strings.Trim(path.Clean("/"+dir), "/")
	switch {
	case branch == "" && dir == "":
		return repo
	case dir == "":
		return repo + "#" + branch
	}
	return repo + "#" + branch + ":" + dir
}

func (p *parser) ext(n *yaml.Node, at string) Ext {
	var e Ext
	if n.Kind != yaml.MappingNode {
		p.err(n, at, "keys are expected (domains, redirects, auto)")
		return e
	}
	for _, k := range mapKeys(n) {
		_, v := mapGet(n, k)
		where := at + "." + k
		switch k {
		case "domains":
			for _, x := range p.list(v, where) {
				d, msg := ParseDomain(x)
				if msg != "" {
					p.err(v, where, "%s", msg)
					continue
				}
				e.Domains = append(e.Domains, d)
			}
		case "redirects":
			for _, x := range p.list(v, where) {
				if x = strings.ToLower(x); !HostValid(x) {
					p.err(v, where, "invalid domain: %s", x)
					continue
				}
				e.Redirects = append(e.Redirects, x)
			}
		case "auto":
			e.Auto = p.boolean(v, where)
		case "git_account":
			e.GitAccount = p.str(v, where)
		case "strategy":
			if e.Strategy = p.str(v, where); e.Strategy != "start-first" && e.Strategy != "stop-first" {
				p.err(v, where, "possible values: start-first, stop-first")
			}
		default:
			p.add("warning", v, where, `"%s" is not an x-deploy option`, k)
		}
	}
	if len(e.Redirects) > 0 && len(e.Domains) == 0 {
		p.err(n, at+".redirects", "a redirect needs at least one domain")
	}
	return e
}

// ParseDomain reads "api.example.com:8080" ("http://…": without HTTPS).
func ParseDomain(s string) (Domain, string) {
	d := Domain{HTTPS: true}
	s = strings.ToLower(strings.TrimSpace(s))
	if r, ok := strings.CutPrefix(s, "http://"); ok {
		s, d.HTTPS = r, false
	} else {
		s = strings.TrimPrefix(s, "https://")
	}
	host, port, ok := strings.Cut(s, ":")
	if !ok {
		return d, "missing container port: write " + host + ":8080"
	}
	n, err := strconv.Atoi(port)
	if err != nil || !validPort(n) {
		return d, "invalid port: " + port
	}
	if !HostValid(host) {
		return d, "invalid domain: " + host
	}
	d.Host, d.Port = host, n
	return d, ""
}

// Validate checks the whole file: each service, then their links.
func (f *File) Validate(vars map[string]string) (map[string]*Service, []Issue) {
	p := &parser{vars: vars}
	services := map[string]*Service{}
	for _, k := range mapKeys(f.root) {
		kn, v := mapGet(f.root, k)
		switch k {
		case "services", "volumes", "networks":
			if v.Kind != yaml.MappingNode && v.Tag != "!!null" && v.Kind != yaml.AliasNode {
				p.err(v, k, `"%s" must contain keys`, k)
			}
		case "name", "version":
		case "secrets", "configs", "include":
			p.err(kn, k, `"%s" is not supported`, k)
		default:
			if !strings.HasPrefix(k, "x-") {
				p.add("warning", kn, k, `"%s" is kept but not applied by Deploy`, k)
			}
		}
	}
	names := f.ServiceNames()
	for _, name := range names {
		services[name] = p.service(name, f.serviceNode(name))
	}
	for _, sec := range []string{"volumes", "networks"} {
		for _, n := range mapKeys(f.section(sec, false)) {
			if k, _ := mapGet(f.section(sec, false), n); !NameRe.MatchString(n) {
				p.err(k, sec+"."+n, `invalid name: lowercase letters, digits, "-", "_" and "."`)
			}
		}
	}
	hostPorts, hosts := map[string]string{}, map[string]string{}
	for _, name := range names {
		s, raw := services[name], f.serviceNode(name)
		pre := "services." + name
		at := func(key string) *yaml.Node {
			if k, _ := mapGet(raw, key); k != nil {
				return k
			}
			return raw
		}
		for _, d := range s.DependsOn {
			if d.Service == name {
				p.err(at("depends_on"), pre+".depends_on", "%s can't depend on itself", name)
			} else if services[d.Service] == nil {
				p.err(at("depends_on"), pre+".depends_on", "the service %s doesn't exist in this project", d.Service)
			}
		}
		for _, m := range s.Volumes {
			if m.Type == "volume" && m.Source != "" && f.Volume(m.Source) == nil {
				p.err(at("volumes"), pre+".volumes", "the volume %s is not declared in the volumes section", m.Source)
			}
		}
		for _, n := range s.Networks {
			if n != "default" && f.Network(n) == nil {
				p.err(at("networks"), pre+".networks", "the network %s is not declared in the networks section", n)
			}
		}
		for _, pt := range s.Ports {
			k := fmt.Sprintf("%d/%s", pt.Host, pt.Protocol)
			if o, ok := hostPorts[k]; ok && pt.Host != 0 && o != name {
				p.err(at("ports"), pre+".ports", "port %d is already opened by %s", pt.Host, o)
			}
			hostPorts[k] = name
		}
		all := append([]string{}, s.Deploy.Redirects...)
		for _, d := range s.Deploy.Domains {
			all = append(all, d.Host)
		}
		for _, h := range all {
			if o, ok := hosts[h]; ok {
				p.err(at("x-deploy"), pre+".x-deploy.domains", "the domain %s is already used by %s", h, o)
			}
			hosts[h] = name
		}
	}
	if c := cycle(services, names); c != nil {
		n := f.serviceNode(c[0])
		if k, _ := mapGet(n, "depends_on"); k != nil {
			n = k
		}
		p.err(n, "services."+c[0]+".depends_on", "circular dependencies: %s", strings.Join(c, " → "))
	}
	return services, p.issues
}

func cycle(services map[string]*Service, names []string) []string {
	state := map[string]int{}
	var stack []string
	var visit func(string) []string
	visit = func(n string) []string {
		state[n] = 1
		stack = append(stack, n)
		for _, d := range services[n].DependsOn {
			if services[d.Service] == nil || d.Service == n {
				continue
			}
			if state[d.Service] == 1 {
				for i, s := range stack {
					if s == d.Service {
						return append(append([]string{}, stack[i:]...), d.Service)
					}
				}
			}
			if state[d.Service] == 0 {
				if c := visit(d.Service); c != nil {
					return c
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[n] = 2
		return nil
	}
	for _, n := range names {
		if state[n] == 0 {
			if c := visit(n); c != nil {
				return c
			}
		}
	}
	return nil
}

// Errors keeps only the errors.
func Errors(iss []Issue) []Issue {
	out := []Issue{}
	for _, i := range iss {
		if i.Level == "error" {
			out = append(out, i)
		}
	}
	return out
}

// ServiceHash: fingerprint of a service. runtime excludes x-deploy (domains, auto):
// changing a domain reloads the proxy without recreating the container.
func (f *File) ServiceHash(name string, vars map[string]string, runtime bool) string {
	n := resolve(f.serviceNode(name))
	if n == nil {
		return ""
	}
	if runtime {
		mapDel(n, "x-deploy")
		mapDel(n, "depends_on") // the startup order does not change the container either
	}
	raw := canonical(n)
	interpolateNode(n, vars, "", func(*yaml.Node, string, string) {})
	parts := []string{raw, canonical(n)}
	p := &parser{vars: vars}
	s := p.service(name, f.serviceNode(name))
	if s.UsesShared {
		for _, k := range sortedKeys(vars) {
			parts = append(parts, k, vars[k])
		}
	}
	for _, v := range s.Env { // variables taken by name only
		if v.Value == nil {
			parts = append(parts, v.Key, vars[v.Key])
		}
	}
	for _, m := range s.Volumes {
		if t := f.Volume(m.Source); m.Type == "volume" && t != nil {
			parts = append(parts, m.Source, t.Raw)
		}
	}
	for _, x := range s.Networks {
		if t := f.Network(x); t != nil {
			parts = append(parts, x, t.Raw)
		}
	}
	return Hash(parts...)
}
