package compose

import (
	"encoding/json"
	"strings"
	"testing"
)

const sample = `# my project
name: demo
services:
  api:
    build: https://github.com/example/billing.git#main:api
    env_file: .env
    environment:
      PORT: 8080 # internal port
      DATABASE_URL: postgres://u:p@db:5432/app
      LITERAL: a$$b
    depends_on: [db]
    volumes:
      - uploads:/app/uploads
    blkio_config: { weight: 300 }
    x-deploy:
      domains: ["api.example.com:8080"]
      auto: true
  db:
    image: postgres:17
    volumes: ["pgdata:/var/lib/postgresql/data"]
volumes:
  pgdata:
  uploads:
`

func parse(t *testing.T, s string) *File {
	t.Helper()
	f, iss := Parse(s)
	if len(iss) > 0 {
		t.Fatalf("parse: %v", iss)
	}
	return f
}

func TestValidateOK(t *testing.T) {
	svcs, iss := parse(t, sample).Validate(map[string]string{"A": "b"})
	if e := Errors(iss); len(e) > 0 {
		t.Fatal(e)
	}
	if len(iss) != 1 || iss[0].Line != 14 {
		t.Fatalf("warning expected on blkio_config line 14: %v", iss)
	}
	a := svcs["api"]
	if a.Build.Branch != "main" || a.Build.Directory != "api" || !a.UsesShared || !a.Deploy.Auto || a.Deploy.Domains[0].Port != 8080 {
		t.Fatalf("%+v", a)
	}
	if *a.Env[2].Value != "a$b" {
		t.Fatal(*a.Env[2].Value)
	}
}

func TestValidateErrors(t *testing.T) {
	cases := map[string]string{
		"services:\n  a:\n    image: x\n    depends_on: [b]\n  b:\n    image: x\n    depends_on: [a]\n": "circular",
		"services:\n  a:\n    build: .\n":                                                                 "Git repository",
		"services:\n  a:\n    image: x\n    volumes: [v:/d]\n":                                            "not declared",
		"services:\n  a:\n    image: x\n    scale: 2\n    ports: ['80:80']\n":                             "replica",
		"services:\n  a:\n    image: x\n  a:\n    image: y\n":                                             "duplicate",
		"services:\n  a:\n\timage: x\n":                                                                   "unreadable",
		"services:\n  a:\n    command: x\n":                                                               "missing",
		"services:\n  a:\n    image: x\n    ports: ['80:80']\n  b:\n    image: x\n    ports: ['80:81']\n": "already opened",
		"services:\n  a:\n    image: ${X:?required}\n":                                                    "required",
	}
	for src, want := range cases {
		f, iss := Parse(src)
		if f != nil {
			_, iss = f.Validate(nil)
		}
		e := Errors(iss)
		if len(e) == 0 || !strings.Contains(e[0].Message, want) || e[0].Line == 0 {
			t.Errorf("%q: expected %q, got %v", src, want, e)
		}
	}
}

func TestPatchKeepsUnknownKeysAndComments(t *testing.T) {
	f := parse(t, sample)
	in := map[string]json.RawMessage{
		"memory": json.RawMessage(`"512m"`), "replicas": json.RawMessage(`2`),
		"domains":     json.RawMessage(`[{"host":"www.example.com","port":3000},{"host":"t.localhost","port":80,"https":false}]`),
		"environment": json.RawMessage(`[{"key":"PORT","value":null},{"key":"PW","value":"a$b${REF}"}]`),
		"volumes":     json.RawMessage(`[{"type":"volume","source":"fresh","target":"/data","readOnly":true}]`),
	}
	ch, err := f.Patch("api", in)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch) != 5 {
		t.Fatal(ch)
	}
	out := f.String()
	for _, w := range []string{"# my project", "# internal port", "blkio_config", "mem_limit: 512m", "PW: a$$b${REF}", "fresh:/data:ro", "\n  fresh:", "http://t.localhost:80", "auto: true"} {
		if !strings.Contains(out, w) {
			t.Errorf("%q missing from\n%s", w, out)
		}
	}
	if vars := f.EnvVars("api"); *vars[1].Value != "a$b${REF}" {
		t.Error(*vars[1].Value)
	}
	if ch, _ := f.Patch("api", map[string]json.RawMessage{"memory": json.RawMessage(`null`)}); len(ch) != 1 || strings.Contains(f.String(), "mem_limit") {
		t.Error("null must remove the key")
	}
	if _, err := f.Patch("api", map[string]json.RawMessage{"foo": json.RawMessage(`1`)}); err == nil {
		t.Error("unknown field accepted")
	}
}

func TestRenameAndMerge(t *testing.T) {
	f := parse(t, sample)
	f.RenameService("db", "postgres")
	if !strings.Contains(f.String(), "depends_on: [postgres]") {
		t.Fatal(f.String())
	}
	f = parse(t, sample)
	ren := map[string]string{"api": "api-2", "db": "db-2"}
	refs := f.References(ren)
	if len(refs) != 1 || refs[0].To != "postgres://u:p@db-2:5432/app" || refs[0].Path != "environment.DATABASE_URL" {
		t.Fatalf("%+v", refs)
	}
	dst := parse(t, sample)
	dst.Merge(f, ren, map[string]string{"pgdata": "pgdata-2", "uploads": "uploads-2"}, nil)
	if _, iss := dst.Validate(nil); len(Errors(iss)) != 1 { // the domain is a duplicate, the rest is fine
		t.Fatal(iss)
	}
	s := dst.String()
	for _, w := range []string{"@db-2:5432", "depends_on: [db-2]", "pgdata-2:/var/lib"} {
		if !strings.Contains(s, w) {
			t.Errorf("%q missing from\n%s", w, s)
		}
	}
}

func TestDiffApply(t *testing.T) {
	a := parse(t, sample)
	b := parse(t, strings.Replace(strings.Replace(sample, "postgres:17", "postgres:18", 1), "auto: true", "auto: false", 1)+"  extra:\n")
	d := Compare(a, b)
	if len(d) != 3 {
		t.Fatalf("%+v", d)
	}
	for _, x := range d {
		a.Apply(x, b)
	}
	if left := Compare(a, b); len(left) != 0 {
		t.Fatalf("%+v", left)
	}
}

func TestHash(t *testing.T) {
	a := parse(t, sample)
	b := parse(t, strings.Replace(sample, "api.example.com", "x.example.com", 1))
	if a.ServiceHash("api", nil, true) != b.ServiceHash("api", nil, true) {
		t.Error("a domain must not recreate the container")
	}
	if a.ServiceHash("api", nil, false) == b.ServiceHash("api", nil, false) {
		t.Error("a domain must count as a change")
	}
	if a.ServiceHash("api", nil, true) == a.ServiceHash("api", map[string]string{"X": "1"}, true) {
		t.Error("env_file: shared variables count")
	}
	if a.ServiceHash("db", nil, true) != a.ServiceHash("db", map[string]string{"X": "1"}, true) {
		t.Error("db does not use the shared variables")
	}
}

func TestAnchors(t *testing.T) {
	f := parse(t, "x-base: &b\n  restart: always\n  image: a\nservices:\n  a:\n    <<: *b\n  c:\n    <<: *b\n    image: z\n")
	s, iss := f.Validate(nil)
	if len(iss) > 0 || s["a"].Image != "a" || s["c"].Image != "z" || s["c"].Restart != "always" {
		t.Fatal(iss, s["a"], s["c"])
	}
	if strings.Contains(f.Block("a"), "*b") {
		t.Fatal(f.Block("a"))
	}
}

func TestSplitWords(t *testing.T) {
	w, err := SplitWords(`node worker.js --queue="a b" 'c d'`)
	if err != nil || len(w) != 4 || w[2] != "--queue=a b" || w[3] != "c d" {
		t.Fatal(w, err)
	}
	if _, err := SplitWords(`a "b`); err == nil {
		t.Fatal("unclosed quote accepted")
	}
}
