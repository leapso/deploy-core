//go:build integration

package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/getkin/kin-openapi/openapi3"
)

// Tests on a real, isolated Docker (see scripts/integration.sh). Every request and every
// response is compared with openapi.yaml; TestMain lists the routes never exercised.

var (
	base    = env("DEPLOY_TEST_URL", "http://127.0.0.1:17070")
	web     = env("DEPLOY_TEST_WEB", "http://127.0.0.1:18080")
	gitea   = env("DEPLOY_TEST_GITEA", "http://127.0.0.1:13000")
	sandbox = env("DEPLOY_TEST_SANDBOX", "deploy-test-dind")
	keyMu   sync.RWMutex
	apiKey  = os.Getenv("DEPLOY_TEST_KEY")
	hitMu   sync.Mutex
	hits    = map[string]int{}
	once    sync.Once
	doc     *openapi3.T
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type M = map[string]any
type L = []any

func matchRoute(method, path string) *Route {
	path, _, _ = strings.Cut(path, "?")
	a := strings.Split(path, "/")
	var best *Route
	for i := range Routes {
		r := &Routes[i]
		b := strings.Split(r.Path, "/")
		if r.Method != method || len(a) != len(b) {
			continue
		}
		ok, vars := true, false
		for j := range a {
			if strings.HasPrefix(b[j], "{") {
				vars = true
			} else if a[j] != b[j] {
				ok = false
			}
		}
		if ok && (best == nil || !vars) {
			best = r
		}
	}
	return best
}

func request(t testing.TB, method, path string, body any) *http.Request {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+"/v1"+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	keyMu.RLock()
	req.Header.Set("Authorization", "Bearer "+apiKey)
	keyMu.RUnlock()
	req.Header.Set("X-Deploy-Actor", "sarah")
	return req
}

func plain(v any) any {
	b, _ := json.Marshal(v)
	var x any
	_ = json.Unmarshal(b, &x)
	return x
}

func hit(r *Route) { hitMu.Lock(); hits[r.Method+" "+r.Path]++; hitMu.Unlock() }

// do sends a request, requires the expected status and checks the response against the contract.
func do(t testing.TB, want int, method, path string, body any) any {
	t.Helper()
	once.Do(func() { doc = loadSpec(t) })
	rt := matchRoute(method, path)
	if rt == nil {
		t.Fatalf("%s %s: unknown route", method, path)
	}
	op := doc.Paths.Value(rt.Path).GetOperation(method)
	if want < 300 && body != nil && op.RequestBody != nil {
		if err := op.RequestBody.Value.Content.Get("application/json").Schema.Value.VisitJSON(plain(body)); err != nil {
			t.Errorf("%s %s: body outside the contract: %v", method, path, err)
		}
	}
	res, err := (&http.Client{Timeout: 90 * time.Second}).Do(request(t, method, path, body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		t.Fatalf("%s %s: %d instead of %d: %s", method, path, res.StatusCode, want, raw)
	}
	if want < 300 {
		hit(rt)
	}
	if len(raw) == 0 {
		return nil
	}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s %s: unreadable JSON: %s", method, path, raw)
	}
	r := op.Responses.Status(want)
	if r == nil {
		if want < 300 {
			t.Fatalf("%s %s: status %d missing from the contract", method, path, want)
		}
		r = op.Responses.Default()
	}
	if err := r.Value.Content.Get("application/json").Schema.Value.VisitJSON(v, openapi3.MultiErrors()); err != nil {
		t.Errorf("%s %s: response outside the contract: %.900v", method, path, err)
	}
	return v
}

// at reads a path: at(v, "items", 0, "name").
func at(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(M)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

func str(v any, path ...any) string  { s, _ := at(v, path...).(string); return s }
func num(v any, path ...any) float64 { n, _ := at(v, path...).(float64); return n }
func list(v any, path ...any) []any  { l, _ := at(v, path...).([]any); return l }

func find(l []any, k, v string) any {
	for _, x := range l {
		if str(x, k) == v {
			return x
		}
	}
	return nil
}

func eq(t testing.TB, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: %v instead of %v", what, got, want)
	}
}

// wait waits for a job to end and requires the given result.
func wait(t testing.TB, job any, want string) any {
	t.Helper()
	id := str(job, "id")
	if id == "" {
		t.Fatalf("no job: %v", job)
	}
	for end := time.Now().Add(150 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		j := do(t, 200, "GET", "/jobs/"+id, nil)
		switch s := str(j, "status"); s {
		case "queued", "running":
		default:
			if s != want {
				logs := ""
				for _, l := range list(do(t, 200, "GET", "/jobs/"+id+"/logs", nil), "items") {
					logs += "\n    " + str(l, "message")
				}
				t.Fatalf("job %q %s instead of %s: %s%s", str(j, "title"), s, want, str(j, "error"), logs)
			}
			return j
		}
	}
	t.Fatalf("job %s too long: %v", id, do(t, 200, "GET", "/jobs/"+id, nil))
	return nil
}

func eventually(t testing.TB, what string, d time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("%s: did not happen within %s", what, d)
}

// sh runs a command in the isolated Docker.
func sh(t testing.TB, cmd string) string {
	t.Helper()
	out, err := exec.Command("docker", "exec", sandbox, "sh", "-c", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", cmd, err, out)
	}
	return strings.TrimSpace(string(out))
}

// inside runs a script in the live container of a service.
func inside(t testing.TB, service, script string) string {
	t.Helper()
	b := base64.StdEncoding.EncodeToString([]byte(script))
	return sh(t, "echo "+b+" | base64 -d | docker exec -i $(docker ps -qf label=deploy.service="+service+" | head -1) sh")
}

func project(t testing.TB, name string, compose string) string {
	t.Helper()
	if old := find(list(do(t, 200, "GET", "/projects", nil), "items"), "name", name); old != nil { // left over from a previous run
		wait(t, do(t, 202, "DELETE", "/projects/"+str(old, "id")+"?volumes=true", nil), "succeeded")
	}
	b := M{"name": name}
	if compose != "" {
		b["compose"] = compose
	}
	id := str(do(t, 201, "POST", "/projects", b), "id")
	t.Cleanup(func() {
		if t.Failed() && os.Getenv("DEPLOY_TEST_KEEP") != "" {
			return
		}
		res, err := http.DefaultClient.Do(request(t, "DELETE", "/projects/"+id+"?volumes=true", nil))
		if err == nil {
			res.Body.Close()
		}
	})
	return id
}

func services(t testing.TB, project string) map[string]any {
	t.Helper()
	m := map[string]any{}
	for _, s := range list(do(t, 200, "GET", "/services?project="+project, nil), "items") {
		m[str(s, "name")] = s
	}
	return m
}

func fetch(host, path string) (int, string) {
	req, _ := http.NewRequest("GET", web+path, nil)
	req.Host = host
	res, err := (&http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if l := res.Header.Get("Location"); l != "" {
		b = []byte(l)
	}
	return res.StatusCode, string(b)
}

// stream reads an SSE stream until f returns true. f receives (event, id, data).
func stream(t testing.TB, path string, d time.Duration, start func(), f func(string, string, any) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	req := request(t, "GET", path, nil).WithContext(ctx)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("%s: %d", path, res.StatusCode)
	}
	if start != nil {
		start()
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 8<<20)
	ev, id := "", ""
	for sc.Scan() {
		l := sc.Text()
		if v, ok := strings.CutPrefix(l, "event: "); ok {
			ev, id = v, ""
		} else if v, ok := strings.CutPrefix(l, "id: "); ok {
			id = v
		} else if v, ok := strings.CutPrefix(l, "data: "); ok {
			var x any
			_ = json.Unmarshal([]byte(v), &x)
			if f(ev, id, x) {
				hit(matchRoute("GET", path))
				return
			}
		}
	}
	t.Fatalf("%s: the expected event did not arrive", path)
}

func schemaOK(t testing.TB, name string, v any) {
	t.Helper()
	once.Do(func() { doc = loadSpec(t) })
	if err := doc.Components.Schemas[name].Value.VisitJSON(v, openapi3.MultiErrors()); err != nil {
		t.Errorf("%s outside the contract: %.600v", name, err)
	}
}

func terminal(t testing.TB, service, cmd, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	h := request(t, "GET", "/x", nil).Header
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/v1/services/"+service+"/terminal?cols=100&rows=30", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":133,"rows":41}`))
	_ = ws.Write(ctx, websocket.MessageBinary, []byte(cmd+"\n"))
	out := ""
	for !strings.Contains(out, want) {
		_, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("terminal: %v after %q", err, out)
		}
		out += string(b)
	}
	hit(matchRoute("GET", "/services/x/terminal"))
}

func TestMain(m *testing.M) {
	code := m.Run()
	if f := os.Getenv("DEPLOY_TEST_HITS"); f != "" { // groups are separate processes
		if w, err := os.OpenFile(f, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			for k := range hits {
				_, _ = w.WriteString(k + "\n")
			}
			_ = w.Close()
		}
		all, _ := os.ReadFile(f)
		for _, k := range strings.Fields(strings.ReplaceAll(string(all), " ", "\x00")) {
			hits[strings.ReplaceAll(k, "\x00", " ")]++
		}
	}
	miss := []string{}
	for _, r := range Routes {
		if hits[r.Method+" "+r.Path] == 0 {
			miss = append(miss, r.Method+" "+r.Path)
		}
	}
	fmt.Printf("%d routes tried out of %d\n", len(Routes)-len(miss), len(Routes))
	if len(miss) > 0 {
		sort.Strings(miss)
		fmt.Printf("never tried successfully:\n  %s\n", strings.Join(miss, "\n  "))
		if os.Getenv("DEPLOY_TEST_ALL") != "" {
			code = 1
		}
	}
	os.Exit(code)
}
