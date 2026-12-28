package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	spec "deploy-core/api"
	"deploy-core/internal/core"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/proxy"
	"deploy-core/internal/secrets"
	"deploy-core/internal/store"
)

// testServer starts the API without Docker, with a known key.
func testServer(t *testing.T) (*httptest.Server, *core.Engine) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "deploy.db"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := secrets.LoadOrCreate(filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	obs, err := core.OpenObserver(filepath.Join(dir, "logs.db"), 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(dir, "missing.sock"))
	d, err := dockerx.New()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithCancel(context.Background())
	e, err := core.New(ctx, st, d, proxy.New(d, proxy.Config{}, log), box, log, obs, core.Options{DataDir: dir, Version: "0.0.0", Contract: spec.Contract})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAPIKey(ctx, "key_test", "good-key", 0); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(New(e, Options{Docs: true}, log).Handler())
	srv.Config.ConnContext = LocalConn
	srv.Start()
	t.Cleanup(func() { srv.Close(); cancel(); d.Close(); obs.Close(); st.Close() })
	return srv, e
}

func ask(t *testing.T, srv *httptest.Server, method, path, key, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", key)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%s %s: protection headers missing", method, path)
	}
	return res.StatusCode, string(b)
}

// The only open routes. Adding one here must be a deliberate choice.
var openRoutes = map[string]bool{"GET /health": true, "POST /hooks/{token}": true}

func TestNoKeyNoAccess(t *testing.T) {
	srv, _ := testServer(t)
	param := regexp.MustCompile(`\{\w+\}`)
	for _, rt := range Routes {
		name := rt.Method + " " + rt.Path
		if rt.Open != openRoutes[name] {
			t.Errorf("%s: open without a key, or open route now closed", name)
		}
		if openRoutes[name] {
			continue
		}
		for _, key := range []string{"", "Bearer ", "Bearer wrong", "good-key", "Basic good-key", "Bearer good-key2", "Bearer ' OR 1=1 --"} {
			if st, body := ask(t, srv, rt.Method, "/v1"+param.ReplaceAllString(rt.Path, "x"), key, "{}"); st != 401 || !strings.Contains(body, `"unauthorized"`) {
				t.Errorf("%s with %q: %d %s", name, key, st, body)
			}
		}
	}
	if st, _ := ask(t, srv, "GET", "/v1/projects", "Bearer good-key", ""); st != 200 {
		t.Errorf("good key rejected: %d", st)
	}
	// A key in the address would end up in proxy logs: it does not count.
	if st, _ := ask(t, srv, "GET", "/v1/projects?key=good-key&token=good-key", "", ""); st != 401 {
		t.Errorf("key accepted in the address: %d", st)
	}
	for _, p := range []string{"/", "/v1", "/v1/", "/v1/../data/api-key", "/docs/../../secret.key", "/docs/..%2f..%2fsecret.key", "/debug/pprof/", "//v1//projects"} {
		if st, body := ask(t, srv, "GET", p, "", ""); st < 300 || strings.Contains(body, "good-key") {
			t.Errorf("%s: %d", p, st)
		}
	}
}

func TestHookWithoutToken(t *testing.T) {
	srv, _ := testServer(t)
	// Answers before receiving the announced body: nothing is read without a valid token.
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "POST /v1/hooks/unknown HTTP/1.1\r\nHost: x\r\nContent-Length: 20000000\r\nExpect: 100-continue\r\n\r\n")
	b := make([]byte, 64)
	n, _ := c.Read(b)
	if !strings.HasPrefix(string(b[:n]), "HTTP/1.1 404") {
		t.Errorf("response: %q", b[:n])
	}
}

// Without a key, announcing a body without sending it does not hold the connection open.
func TestSlowBodyWithoutKey(t *testing.T) {
	srv, _ := testServer(t)
	for _, path := range []string{"/v1/projects", "/v1/hooks/unknown"} {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, "POST "+path+" HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n{")
		_ = c.SetReadDeadline(time.Now().Add(refusedTime + 3*time.Second))
		if b, err := io.ReadAll(c); err != nil || !strings.HasPrefix(string(b), "HTTP/1.1 40") {
			t.Errorf("%s: %v %.80q", path, err, b)
		}
	}
}

func TestBodyLimits(t *testing.T) {
	srv, _ := testServer(t)
	for body, want := range map[string]int{
		`{"name":"` + strings.Repeat("a", maxBody) + `"}`: 413,
		`{"name":"a","admin":true}`:                       400,
		`{"name":"a"} {"name":"b"}`:                       400,
		`[`:                                               400,
		"":                                                400,
	} {
		if st, _ := ask(t, srv, "POST", "/v1/projects", "Bearer good-key", body); st != want {
			t.Errorf("%s: %d instead of %d", body[:min(len(body), 30)], st, want)
		}
	}
}

// A stored secret never goes to an address other than its own.
func TestSavedSecretsStayHome(t *testing.T) {
	srv, _ := testServer(t)
	leaked := ""
	thief := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked += r.Header.Get("Authorization")
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(401)
	}))
	defer thief.Close()
	const key = "Bearer good-key"
	host := strings.TrimPrefix(thief.URL, "http://")
	for _, c := range []struct {
		method, path, body string
		status             int
	}{
		{"PUT", "/registries/r1", `{"url":"registry.example.com","username":"u","password":"secret-1"}`, 201},
		{"POST", "/registries/test", `{"id":"r1","url":"` + host + `","username":"u"}`, 200},
		{"PUT", "/registries/r1", `{"url":"` + host + `","username":"u"}`, 400},
		{"PUT", "/registries/r1", `{"url":"registry.example.com","username":"u2"}`, 200},
		{"PUT", "/git/accounts/g1", `{"provider":"gitea","url":"https://git.example.com","token":"secret-2"}`, 201},
		{"PUT", "/git/accounts/g1", `{"provider":"gitea","url":"` + thief.URL + `"}`, 400},
		{"PUT", "/git/accounts/g1", `{"provider":"gitea","url":"https://git.example.com","name":"other"}`, 200},
		{"PUT", "/backups/destinations/d1", `{"endpoint":"https://s3.example.com","bucket":"abc","accessKey":"k","secretKey":"secret-3"}`, 201},
		{"POST", "/backups/destinations/test", `{"id":"d1","endpoint":"` + thief.URL + `","bucket":"abc","accessKey":"k"}`, 400},
		{"PUT", "/backups/destinations/d1", `{"endpoint":"` + thief.URL + `","bucket":"abc","accessKey":"k"}`, 400},
	} {
		if st, body := ask(t, srv, c.method, "/v1"+c.path, key, c.body); st != c.status {
			t.Errorf("%s %s %s: %d %s", c.method, c.path, c.body, st, body)
		} else if strings.Contains(body, "secret-") {
			t.Errorf("%s %s returns a secret: %s", c.method, c.path, body)
		}
	}
	for _, p := range []string{"/registries", "/git/accounts", "/backups/destinations"} {
		if _, body := ask(t, srv, "GET", "/v1"+p, key, ""); strings.Contains(body, "secret-") {
			t.Errorf("%s returns a secret", p)
		}
	}
	if strings.Contains(leaked, "dTpzZWNyZXQtMQ") || strings.Contains(leaked, "secret-") { // u:secret-1
		t.Errorf("secret sent elsewhere: %s", leaked)
	}
}

// Routes accepted from any interface: needed to update one side or the other, never to drive.
var stableRoutes = map[string]bool{"GET /health": true, "GET /server": true, "GET /jobs/{id}": true, "GET /jobs/{id}/logs": true, "GET /jobs/{id}/stream": true,
	"POST /git/push": true, "GET /updates": true, "POST /updates": true, "GET /interface": true, "POST /interface/update": true}

func TestIncompatibleInterface(t *testing.T) {
	srv, _ := testServer(t)
	param := regexp.MustCompile(`\{\w+\}`)
	from := func(contract, method, path string) (int, string) {
		req, _ := http.NewRequestWithContext(t.Context(), method, srv.URL+"/v1"+path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer good-key")
		req.Header.Set("X-Deploy-Contract", contract)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return res.StatusCode, string(b)
	}
	var major, minor int
	if _, err := fmt.Sscanf(spec.Contract, "%d.%d", &major, &minor); err != nil {
		t.Fatal(err)
	}
	for _, rt := range Routes {
		name := rt.Method + " " + rt.Path
		if rt.Stable != stableRoutes[name] {
			t.Errorf("%s: stable route added or removed", name)
		}
		if rt.Stable {
			continue
		}
		for _, v := range []string{fmt.Sprintf("%d.%d", major, minor+1), fmt.Sprintf("%d.0", major+1), fmt.Sprintf("%d.99", major-1), "x", "1"} {
			if st, body := from(v, rt.Method, param.ReplaceAllString(rt.Path, "x")); st != 409 || !strings.Contains(body, `"incompatible_version"`) {
				t.Errorf("%s from %s: %d %s", name, v, st, body)
			}
		}
	}
	for v, want := range map[string]int{spec.Contract: 200, fmt.Sprintf("%d.0", major): 200, "": 200} {
		if st, body := from(v, "GET", "/projects"); st != want {
			t.Errorf("from %q: %d %s", v, st, body)
		}
	}
	if st, _ := from("99.0", "GET", "/server"); st != 200 {
		t.Errorf("server unreadable from another version: %d", st)
	}
}
