// Package compose reads, checks and edits the compose.yaml of a project.
//
// The file is handled as a YAML tree (yaml.Node): keys unknown to Deploy, order and
// comments are preserved when the form changes
// a value.
package compose

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Issue = a problem found in the file (line and column start at 1).
type Issue struct {
	Level   string `json:"level"` // error | warning
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

// File = a parsed compose.yaml.
type File struct {
	doc  *yaml.Node
	root *yaml.Node
}

var (
	NameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	yamlLine = regexp.MustCompile(`line (\d+)`)
)

// Parse reads the YAML. An empty file is an empty project.
func Parse(text string) (*File, []Issue) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		line := 1
		if m := yamlLine.FindStringSubmatch(err.Error()); m != nil {
			line, _ = strconv.Atoi(m[1])
		}
		return nil, []Issue{{Level: "error", Line: line, Column: 1, Message: "unreadable YAML: " + strings.TrimPrefix(err.Error(), "yaml: ")}}
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		*root = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", HeadComment: root.HeadComment}
	}
	if root.Kind != yaml.MappingNode {
		return nil, []Issue{{Level: "error", Line: root.Line, Column: root.Column, Message: "the file must start with keys (services, volumes, networks)"}}
	}
	if iss := duplicates(root, ""); len(iss) > 0 {
		return nil, iss
	}
	if err := checkAliases(root, map[*yaml.Node]bool{}, new(int)); err != nil {
		return nil, []Issue{{Level: "error", Line: 1, Column: 1, Message: err.Error()}}
	}
	f := &File{doc: &doc, root: root}
	return f, nil
}

// checkAliases rejects recursive anchors and alias "bombs".
func checkAliases(n *yaml.Node, stack map[*yaml.Node]bool, count *int) error {
	if *count++; *count > 200000 {
		return fmt.Errorf("file too complex (too many aliases)")
	}
	if n.Kind == yaml.AliasNode {
		if stack[n.Alias] {
			return fmt.Errorf("recursive anchor: %s", n.Value)
		}
		stack[n.Alias] = true
		defer delete(stack, n.Alias)
		return checkAliases(n.Alias, stack, count)
	}
	for _, c := range n.Content {
		if err := checkAliases(c, stack, count); err != nil {
			return err
		}
	}
	return nil
}

func duplicates(n *yaml.Node, path string) []Issue {
	var out []Issue
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if seen[k.Value] && k.Value != "<<" {
				out = append(out, Issue{"error", k.Line, k.Column, join(path, k.Value), k.Value + " is duplicated"})
			}
			seen[k.Value] = true
			out = append(out, duplicates(n.Content[i+1], join(path, k.Value))...)
		}
		return out
	}
	for i, c := range n.Content {
		out = append(out, duplicates(c, fmt.Sprintf("%s[%d]", path, i))...)
	}
	return out
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	return a + "." + b
}

// String writes the file back (2-space indentation).
func (f *File) String() string { return encode(f.doc) }

func encode(n *yaml.Node) string {
	if n.Kind == yaml.DocumentNode && len(n.Content) == 1 && len(n.Content[0].Content) == 0 {
		return ""
	}
	var b bytes.Buffer
	e := yaml.NewEncoder(&b)
	e.SetIndent(2)
	_ = e.Encode(n)
	_ = e.Close()
	return b.String()
}

// Clone copies the file.
func (f *File) Clone() *File { g, _ := Parse(f.String()); return g }

// --- Mapping access ---

func deref(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

func mapGet(m *yaml.Node, key string) (k, v *yaml.Node) {
	m = deref(m)
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i], m.Content[i+1]
		}
	}
	return nil, nil
}

func mapKeys(m *yaml.Node) []string {
	m = deref(m)
	out := []string{}
	if m == nil || m.Kind != yaml.MappingNode {
		return out
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		out = append(out, m.Content[i].Value)
	}
	return out
}

func mapSet(m *yaml.Node, key string, v *yaml.Node) {
	if k, old := mapGet(m, key); k != nil {
		if v.LineComment == "" {
			v.LineComment = old.LineComment
		}
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i] == k {
				m.Content[i+1] = v
			}
		}
		return
	}
	if m.Style == yaml.FlowStyle && len(m.Content) == 0 {
		m.Style = 0 // `services: {}` becomes a readable block
	}
	kn := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	// x-deploy stays last in a service.
	if n := len(m.Content); n >= 2 && m.Content[n-2].Value == "x-deploy" && key != "x-deploy" {
		m.Content = append(m.Content[:n-2:n-2], kn, v, m.Content[n-2], m.Content[n-1])
		return
	}
	m.Content = append(m.Content, kn, v)
}

func mapDel(m *yaml.Node, key string) bool {
	for i := 0; m != nil && i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i:i], m.Content[i+2:]...)
			return true
		}
	}
	return false
}

// section returns `services`, `volumes` or `networks` (created if create).
func (f *File) section(name string, create bool) *yaml.Node {
	_, v := mapGet(f.root, name)
	if v != nil && v.Kind == yaml.MappingNode {
		return v
	}
	if !create {
		return deref(v)
	}
	v = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	mapSet(f.root, name, v)
	return v
}

func (f *File) ServiceNames() []string { return mapKeys(f.section("services", false)) }
func (f *File) VolumeNames() []string  { return mapKeys(f.section("volumes", false)) }
func (f *File) NetworkNames() []string { return mapKeys(f.section("networks", false)) }

func (f *File) HasService(name string) bool {
	k, _ := mapGet(f.section("services", false), name)
	return k != nil
}

func (f *File) serviceNode(name string) *yaml.Node {
	_, v := mapGet(f.section("services", false), name)
	return v
}

// resolve expands aliases and `<<` merges (deep copy).
func resolve(n *yaml.Node) *yaml.Node {
	n = deref(n)
	if n == nil {
		return nil
	}
	c := *n
	c.Anchor, c.Alias, c.Content = "", nil, nil
	if n.Kind != yaml.MappingNode {
		for _, x := range n.Content {
			c.Content = append(c.Content, resolve(x))
		}
		return &c
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "<<" {
			k := *n.Content[i]
			c.Content = append(c.Content, &k, resolve(n.Content[i+1]))
		}
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "<<" {
			continue
		}
		src := deref(n.Content[i+1])
		list := []*yaml.Node{src}
		if src.Kind == yaml.SequenceNode {
			list = src.Content
		}
		for _, s := range list {
			r := resolve(s)
			for j := 0; r != nil && r.Kind == yaml.MappingNode && j+1 < len(r.Content); j += 2 {
				if k, _ := mapGet(&c, r.Content[j].Value); k == nil {
					c.Content = append(c.Content, r.Content[j], r.Content[j+1])
				}
			}
		}
	}
	return &c
}

// Block returns the block of a service, name included (`api:\n  image: …`), aliases expanded.
func (f *File) Block(name string) string {
	n := f.serviceNode(name)
	if n == nil {
		return ""
	}
	return encode(&yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, resolve(n)}})
}

// ParseBlock reads a `name:\n  image: …` block (exactly one service expected).
func ParseBlock(text string) (string, *yaml.Node, []Issue) {
	f, iss := Parse(text)
	if len(iss) > 0 {
		return "", nil, iss
	}
	if len(f.root.Content) != 2 {
		return "", nil, []Issue{{Level: "error", Line: 1, Column: 1, Message: "only one service is expected"}}
	}
	v := f.root.Content[1]
	if v.Kind != yaml.MappingNode {
		return "", nil, []Issue{{Level: "error", Line: v.Line, Column: v.Column, Message: "the service must contain keys"}}
	}
	return f.root.Content[0].Value, v, nil
}

// SetService adds or replaces a service.
func (f *File) SetService(name string, block *yaml.Node) {
	mapSet(f.section("services", true), name, block)
}

func (f *File) RemoveService(name string) {
	mapDel(f.section("services", false), name)
}

// RemoveDependency removes a dependency from every service (deleted service).
func (f *File) RemoveDependency(name string) {
	for _, s := range f.ServiceNames() {
		f.editDeps(s, func(d string) string {
			if d == name {
				return ""
			}
			return d
		})
	}
}

// RenameService changes the name and updates the depends_on entries.
func (f *File) RenameService(old, name string) {
	k, _ := mapGet(f.section("services", false), old)
	if k == nil {
		return
	}
	k.Value = name
	for _, s := range f.ServiceNames() {
		f.editDeps(s, func(d string) string {
			if d == old {
				return name
			}
			return d
		})
	}
}

func (f *File) editDeps(service string, edit func(string) string) {
	sv := deref(f.serviceNode(service))
	_, d := mapGet(sv, "depends_on")
	d = deref(d)
	if d == nil {
		return
	}
	var out []*yaml.Node
	step := 1
	if d.Kind == yaml.MappingNode {
		step = 2
	}
	for i := 0; i+step <= len(d.Content); i += step {
		n := d.Content[i]
		if n.Value = edit(n.Value); n.Value != "" {
			out = append(out, d.Content[i:i+step]...)
		}
	}
	if d.Content = out; len(out) == 0 {
		mapDel(sv, "depends_on")
	}
}

// AddTop declares an entry of `volumes` or `networks` if it is missing.
func (f *File) AddTop(section, name string, external bool) {
	s := f.section(section, true)
	if k, _ := mapGet(s, name); k != nil {
		return
	}
	v := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: ""}
	if external {
		v = toNode(map[string]any{"external": true})
	}
	mapSet(s, name, v)
}

func (f *File) RemoveTop(section, name string) {
	s := f.section(section, false)
	if mapDel(s, name) && len(s.Content) == 0 {
		mapDel(f.root, section)
	}
}

// Top describes an entry of `volumes` or `networks`.
type Top struct {
	Name     string // name in the file
	Real     string // explicit `name:`
	External bool
	Internal bool
	Driver   string
	Opts     map[string]string
	Raw      string
}

func (f *File) top(section, name string) *Top {
	k, v := mapGet(f.section(section, false), name)
	if k == nil {
		return nil
	}
	t := &Top{Name: name, Opts: map[string]string{}}
	v = resolve(v)
	t.Raw = encode(v)
	t.Real = scalar(v, "name")
	t.Driver = scalar(v, "driver")
	t.Internal = scalar(v, "internal") == "true"
	if _, e := mapGet(v, "external"); e != nil {
		t.External = e.Kind == yaml.MappingNode || e.Value == "true"
		if n := scalar(e, "name"); n != "" {
			t.Real = n
		}
	}
	if _, o := mapGet(v, "driver_opts"); o != nil {
		for _, k := range mapKeys(o) {
			t.Opts[k] = scalar(o, k)
		}
	}
	return t
}

func (f *File) Volume(name string) *Top  { return f.top("volumes", name) }
func (f *File) Network(name string) *Top { return f.top("networks", name) }

func scalar(m *yaml.Node, key string) string {
	if _, v := mapGet(m, key); v != nil && deref(v).Kind == yaml.ScalarNode && deref(v).Tag != "!!null" {
		return deref(v).Value
	}
	return ""
}

// TopLevel returns the file without its services (volumes, networks, extensions).
func (f *File) TopLevel() string {
	g := f.Clone()
	mapDel(g.root, "services")
	return g.String()
}

// --- Conversions ---

// toNode converts a Go value to a YAML node (sorted keys, except Pairs).
func toNode(v any) *yaml.Node {
	switch x := v.(type) {
	case *yaml.Node:
		return x
	case Pairs:
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, p := range x {
			n.Content = append(n.Content, toNode(p[0]), toNode(p[1]))
		}
		return n
	case Flow:
		n := toNode([]string(x))
		n.Style = yaml.FlowStyle
		return n
	}
	var n yaml.Node
	_ = n.Encode(v)
	return &n
}

// Pairs = mapping whose order is preserved. Flow = list on one line.
type Pairs [][2]any
type Flow []string

// canonical returns a stable form (JSON, sorted keys) of a node.
func canonical(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	var v any
	if err := resolve(n).Decode(&v); err != nil {
		return encode(resolve(n))
	}
	b, err := json.Marshal(jsonable(v))
	if err != nil {
		return encode(resolve(n))
	}
	return string(b)
}

func jsonable(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k := range x {
			x[k] = jsonable(x[k])
		}
	case map[any]any:
		m := map[string]any{}
		for k, y := range x {
			m[fmt.Sprint(k)] = jsonable(y)
		}
		return m
	case []any:
		for i := range x {
			x[i] = jsonable(x[i])
		}
	}
	return v
}

// Hash computes a short fingerprint.
func Hash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:", len(p))
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// --- Differences ---

// Diff = a key that changes. From/To are YAML excerpts ("" = missing).
type Diff struct {
	ID      string `json:"id"`
	Scope   string `json:"scope"`             // service | volume | network | top
	Service string `json:"service,omitempty"` // name of the service, volume or network
	Key     string `json:"key,omitempty"`     // empty: the whole element
	Change  string `json:"change"`            // added | removed | changed
	From    string `json:"from"`
	To      string `json:"to"`
}

func snippet(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	return strings.TrimRight(encode(resolve(n)), "\n")
}

func makeDiff(scope, service, key string, a, b *yaml.Node) *Diff {
	if canonical(a) == canonical(b) && (a == nil) == (b == nil) {
		return nil
	}
	d := &Diff{ID: strings.Join([]string{scope, service, key}, "/"), Scope: scope, Service: service, Key: key, Change: "changed", From: snippet(a), To: snippet(b)}
	if a == nil {
		d.Change = "added"
	} else if b == nil {
		d.Change = "removed"
	}
	return d
}

func union(a, b []string) []string {
	seen, out := map[string]bool{}, []string{}
	for _, k := range append(append([]string{}, a...), b...) {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// Compare lists what changes from a to b, key by key.
func Compare(a, b *File) []Diff {
	out := []Diff{}
	add := func(d *Diff) {
		if d != nil {
			out = append(out, *d)
		}
	}
	for _, name := range union(a.ServiceNames(), b.ServiceNames()) {
		x, y := a.serviceNode(name), b.serviceNode(name)
		if x == nil || y == nil {
			add(makeDiff("service", name, "", x, y))
			continue
		}
		out = append(out, CompareService(a, b, name)...)
	}
	for _, s := range [][2]string{{"volumes", "volume"}, {"networks", "network"}} {
		sa, sb := a.section(s[0], false), b.section(s[0], false)
		for _, name := range union(mapKeys(sa), mapKeys(sb)) {
			_, vx := mapGet(sa, name)
			_, vy := mapGet(sb, name)
			add(makeDiff(s[1], name, "", vx, vy))
		}
	}
	for _, k := range union(mapKeys(a.root), mapKeys(b.root)) {
		if k == "services" || k == "volumes" || k == "networks" || k == "version" || k == "name" {
			continue
		}
		_, vx := mapGet(a.root, k)
		_, vy := mapGet(b.root, k)
		add(makeDiff("top", "", k, vx, vy))
	}
	return out
}

// Apply copies into f the value src gives to the element designated by d.
func (f *File) Apply(d Diff, src *File) {
	switch d.Scope {
	case "service":
		n := src.serviceNode(d.Service)
		if d.Key == "" {
			if n == nil {
				f.RemoveService(d.Service)
			} else {
				f.SetService(d.Service, resolve(n))
			}
			return
		}
		dst := f.serviceNode(d.Service)
		if dst == nil {
			return
		}
		if dst.Kind == yaml.AliasNode {
			dst = resolve(dst)
			f.SetService(d.Service, dst)
		}
		if _, v := mapGet(resolve(n), d.Key); v == nil {
			mapDel(dst, d.Key)
		} else {
			mapSet(dst, d.Key, v)
		}
	case "volume", "network":
		_, v := mapGet(src.section(d.Scope+"s", false), d.Service)
		if v == nil {
			f.RemoveTop(d.Scope+"s", d.Service)
		} else {
			mapSet(f.section(d.Scope+"s", true), d.Service, resolve(v))
		}
	case "top":
		_, v := mapGet(src.root, d.Key)
		if v == nil {
			mapDel(f.root, d.Key)
		} else {
			mapSet(f.root, d.Key, resolve(v))
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CompareService compares a single service, key by key.
func CompareService(a, b *File, name string) []Diff {
	out := []Diff{}
	x, y := resolve(a.serviceNode(name)), resolve(b.serviceNode(name))
	for _, k := range union(mapKeys(x), mapKeys(y)) {
		_, vx := mapGet(x, k)
		_, vy := mapGet(y, k)
		if d := makeDiff("service", name, k, vx, vy); d != nil {
			out = append(out, *d)
		}
	}
	return out
}

// SharedRefs lists the shared variables referenced (${NAME}) by a service, or taken
// by name only.
func (f *File) SharedRefs(name string) map[string]bool {
	out := map[string]bool{}
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		if n.Kind == yaml.ScalarNode {
			for _, m := range varRe.FindAllStringSubmatch(strings.ReplaceAll(n.Value, "$$", ""), -1) {
				out[m[1]] = true
			}
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(resolve(f.serviceNode(name)))
	for _, v := range f.EnvVars(name) {
		if v.Value == nil {
			out[v.Key] = true
		}
	}
	return out
}

var varRe = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)`)

// Position returns the line of a path ("services.api.ports"), 1 if not found.
func (f *File) Position(path string) (int, int) {
	n, line, col := f.root, 1, 1
	for path != "" {
		found := false
		for i := 0; n != nil && n.Kind == yaml.MappingNode && i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if path == k.Value || strings.HasPrefix(path, k.Value+".") {
				line, col, found = k.Line, k.Column, true
				path = strings.TrimPrefix(strings.TrimPrefix(path, k.Value), ".")
				n = deref(n.Content[i+1])
				break
			}
		}
		if !found {
			break
		}
	}
	return line, col
}
