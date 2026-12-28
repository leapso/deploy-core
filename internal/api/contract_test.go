package api

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	spec "deploy-core/api"
	"deploy-core/internal/core"

	"github.com/getkin/kin-openapi/openapi3"
)

// These tests compare the code (Routes and Go types) with api/openapi.yaml: a route, a
// parameter or a field changed on one side only fails the suite.

func loadSpec(t testing.TB) *openapi3.T {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromData(spec.OpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.Validate(t.Context(), openapi3.DisableExamplesValidation()); err != nil {
		t.Fatal(err)
	}
	return doc
}

type node = map[string]any

// schemas describes the Go types as OpenAPI schemas.
type schemas struct {
	all   map[string]node
	types map[string]reflect.Type
}

var generic = regexp.MustCompile(`^Page\[.*\.(\w+)\]$`)

func (g *schemas) name(t reflect.Type) string {
	if m := generic.FindStringSubmatch(t.Name()); m != nil {
		return m[1] + "List"
	}
	return t.Name()
}

func (g *schemas) of(t reflect.Type) node {
	switch t {
	case reflect.TypeFor[time.Time]():
		return node{"type": "string", "format": "date-time"}
	case reflect.TypeFor[json.RawMessage]():
		return node{"nullable": true}
	}
	switch t.Kind() {
	case reflect.Pointer:
		n := g.of(t.Elem())
		if r, ok := n["$ref"]; ok {
			return node{"nullable": true, "allOf": []node{{"$ref": r}}}
		}
		n["nullable"] = true
		return n
	case reflect.String:
		return node{"type": "string"}
	case reflect.Bool:
		return node{"type": "boolean"}
	case reflect.Int, reflect.Int64, reflect.Uint16:
		return node{"type": "integer"}
	case reflect.Float64:
		return node{"type": "number"}
	case reflect.Slice:
		return node{"type": "array", "items": g.of(t.Elem())}
	case reflect.Map:
		return node{"type": "object", "additionalProperties": g.of(t.Elem())}
	case reflect.Interface:
		return node{"nullable": true}
	case reflect.Struct:
		n := g.name(t)
		if old, ok := g.types[n]; ok {
			if old != t {
				panic(fmt.Sprintf("two types named %s: %s and %s", n, old, t))
			}
		} else {
			g.types[n] = t
			o := node{"type": "object"}
			g.all[n] = o
			props, req := node{}, []string{}
			g.fields(t, props, &req)
			sort.Strings(req)
			o["properties"], o["required"] = props, req
		}
		return node{"$ref": "#/components/schemas/" + n}
	}
	panic("unhandled type: " + t.String())
}

func (g *schemas) fields(t reflect.Type, props node, req *[]string) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if f.Anonymous && tag == "" {
			g.fields(f.Type, props, req)
			continue
		}
		if !f.IsExported() || tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if name == "" {
			panic("field without a JSON name: " + t.String() + "." + f.Name)
		}
		props[name] = g.of(f.Type)
		if !strings.Contains(opts, "omitempty") {
			*req = append(*req, name)
		}
	}
}

func isJSON(v any) bool {
	switch v.(type) {
	case nil, eventStream, textFile, binary, websock:
		return false
	}
	return true
}

// shape keeps only the parts of a schema the code knows about.
func shape(r *openapi3.SchemaRef) string {
	if r == nil {
		return "-"
	}
	if r.Ref != "" {
		return r.Ref[strings.LastIndex(r.Ref, "/")+1:]
	}
	s := r.Value
	out := ""
	if s.Type != nil {
		out = strings.Join(*s.Type, ",")
	}
	if s.Format != "" {
		out += ":" + s.Format
	}
	if len(s.AllOf) == 1 {
		out = shape(s.AllOf[0])
	}
	if s.Items != nil {
		out += "[" + shape(s.Items) + "]"
	}
	if s.AdditionalProperties.Schema != nil {
		out += "{" + shape(s.AdditionalProperties.Schema) + "}"
	}
	if s.Nullable {
		out += "?"
	}
	return out
}

func goShape(n node) string {
	if r, ok := n["$ref"].(string); ok {
		return r[strings.LastIndex(r, "/")+1:]
	}
	out, _ := n["type"].(string)
	if f, ok := n["format"].(string); ok {
		out += ":" + f
	}
	if a, ok := n["allOf"].([]node); ok {
		out = goShape(a[0])
	}
	if i, ok := n["items"].(node); ok {
		out += "[" + goShape(i) + "]"
	}
	if a, ok := n["additionalProperties"].(node); ok {
		out += "{" + goShape(a) + "}"
	}
	if n["nullable"] == true {
		out += "?"
	}
	return out
}

func newSchemas() (*schemas, map[string]bool) {
	g := &schemas{map[string]node{}, map[string]reflect.Type{}}
	for _, r := range Routes {
		if isJSON(r.In) {
			g.of(reflect.TypeOf(r.In))
		}
	}
	input := map[string]bool{}
	for n := range g.all {
		input[n] = true
	}
	for _, r := range Routes {
		if isJSON(r.Out) {
			g.of(reflect.TypeOf(r.Out))
		}
	}
	g.of(reflect.TypeFor[core.Live]()) // content of GET /metrics/stream
	g.of(reflect.TypeFor[core.LivePoint]())
	return g, input
}

func contentType(v any) string {
	switch v.(type) {
	case eventStream:
		return "text/event-stream"
	case textFile:
		return "text/plain"
	case binary:
		return "application/octet-stream"
	}
	return "application/json"
}

// status = normal response announced by a route.
func (r *Route) okStatus() int {
	switch {
	case r.Status != 0:
		return r.Status
	case r.Out == nil:
		return 204
	}
	return 200
}

func TestContractRoutes(t *testing.T) {
	doc := loadSpec(t)
	seen := map[string]bool{}
	ids := map[string]bool{}
	for _, r := range Routes {
		at := r.Method + " " + r.Path
		if seen[at] {
			t.Errorf("%s: declared twice", at)
		}
		seen[at] = true
		p := doc.Paths.Value(r.Path)
		if p == nil || p.GetOperation(r.Method) == nil {
			t.Errorf("%s: missing from openapi.yaml", at)
			continue
		}
		op := p.GetOperation(r.Method)
		if op.OperationID == "" || ids[op.OperationID] || op.Summary == "" || len(op.Tags) != 1 {
			t.Errorf("%s: fix its operationId, summary or section", at)
		}
		ids[op.OperationID] = true
		if isOpen := op.Security != nil && len(*op.Security) == 0; isOpen != r.Open {
			t.Errorf("%s: open (security: []) in the spec or in the code, not in both", at)
		}
		q := []string{}
		for _, x := range append(slices.Clone(p.Parameters), op.Parameters...) {
			if x.Value.In == "query" {
				q = append(q, x.Value.Name)
			}
		}
		want := strings.Fields(r.Query)
		sort.Strings(q)
		sort.Strings(want)
		if !slices.Equal(q, want) {
			t.Errorf("%s: parameters %v in the spec, %v in the code", at, q, want)
		}
		g := &schemas{map[string]node{}, map[string]reflect.Type{}}
		in, got := "-", "-"
		if isJSON(r.In) {
			in = goShape(g.of(reflect.TypeOf(r.In)))
		}
		if op.RequestBody != nil && op.RequestBody.Value.Content.Get("application/json") != nil {
			got = shape(op.RequestBody.Value.Content.Get("application/json").Schema)
		}
		if in != got && r.Path != "/hooks/{token}" {
			t.Errorf("%s: body %s in the spec, %s in the code", at, got, in)
		}
		res := op.Responses.Status(r.okStatus())
		if res == nil {
			t.Errorf("%s: response %d missing from the spec", at, r.okStatus())
			continue
		}
		if r.Out == nil || r.okStatus() == 101 {
			continue
		}
		mt := res.Value.Content[contentType(r.Out)]
		if mt == nil {
			t.Errorf("%s: response %s missing", at, contentType(r.Out))
		} else if isJSON(r.Out) {
			if a, b := shape(mt.Schema), goShape(g.of(reflect.TypeOf(r.Out))); a != b {
				t.Errorf("%s: response %s in the spec, %s in the code", at, a, b)
			}
		}
	}
	for path, p := range doc.Paths.Map() {
		for m := range p.Operations() {
			if !seen[m+" "+path] {
				t.Errorf("%s %s: in openapi.yaml but not in the code", m, path)
			}
		}
	}
}

func TestContractSchemas(t *testing.T) {
	doc := loadSpec(t)
	g, input := newSchemas()
	extra := map[string]bool{"Error": true}
	for n, want := range g.all {
		ref := doc.Components.Schemas[n]
		if ref == nil {
			t.Errorf("%s: schema missing from openapi.yaml", n)
			continue
		}
		got, props := ref.Value, want["properties"].(node)
		for k, v := range props {
			if got.Properties[k] == nil {
				t.Errorf("%s.%s: missing from openapi.yaml", n, k)
			} else if a, b := shape(got.Properties[k]), goShape(v.(node)); a != b {
				t.Errorf("%s.%s: %s in the spec, %s in the code", n, k, a, b)
			}
		}
		for k := range got.Properties {
			if props[k] == nil {
				t.Errorf("%s.%s: in openapi.yaml but not in the code", n, k)
			}
		}
		if !input[n] { // fields always present in responses
			a := slices.Clone(got.Required)
			sort.Strings(a)
			if b := want["required"].([]string); !slices.Equal(a, b) {
				t.Errorf("%s: fields always present %v in the spec, %v in the code", n, a, b)
			}
		}
	}
	for n := range doc.Components.Schemas {
		if g.all[n] == nil && !extra[n] {
			t.Errorf("%s: unused schema in openapi.yaml", n)
		}
	}
}
