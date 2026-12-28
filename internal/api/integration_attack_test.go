//go:build integration

package api

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Attack attempts on a real server: nothing must be read, changed or executed.

const serverData = "/var/lib/deploy-core"

// raw sends a request as is, without a key and without cleaning the address.
func raw(t testing.TB, req string) string {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, req)
	b, _ := io.ReadAll(c)
	return string(b)
}

func TestAttackNoKey(t *testing.T) {
	t.Parallel()
	for _, r := range []string{
		"GET /v1/../v1/projects HTTP/1.1\r\n", "GET /v1/health/../projects HTTP/1.1\r\n", "GET /v1/health/%2e%2e/projects HTTP/1.1\r\n",
		"GET //v1/projects HTTP/1.1\r\n", "GET /v1/projects/ HTTP/1.1\r\n", "GET /v1%2fprojects HTTP/1.1\r\n", "HEAD /v1/projects HTTP/1.1\r\n", "OPTIONS /v1/projects HTTP/1.1\r\nOrigin: https://evil.example.com\r\n",
		"GET http://deploy.sock/v1/projects HTTP/1.1\r\n", "GET /v1/projects HTTP/1.1\r\nX-Forwarded-For: 127.0.0.1\r\nX-Real-IP: 127.0.0.1\r\n",
		"GET /v1/projects HTTP/1.1\r\nX-Original-URL: /v1/health\r\nX-HTTP-Method-Override: GET\r\n", "GET /v1/health HTTP/1.1\r\nX-Rewrite-URL: /v1/projects\r\nX-Original-URL: /v1/projects\r\n",
		"GET /v1/services/x/terminal HTTP/1.1\r\nUpgrade: websocket\r\nConnection: upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n",
		"GET /docs/../../../.." + serverData + "/api-key HTTP/1.1\r\n", "GET /docs/..%2f..%2f..%2fetc%2fpasswd HTTP/1.1\r\n", "GET /docs/%5c..%5c..%5capi-key HTTP/1.1\r\n",
		"POST /v1/projects HTTP/1.1\r\nTransfer-Encoding: chunked\r\nContent-Length: 4\r\n", "CONNECT 127.0.0.1:2019 HTTP/1.1\r\n",
	} {
		out := raw(t, r+"Host: x\r\nConnection: close\r\n\r\n")
		line, _, _ := strings.Cut(out, "\r\n")
		open := strings.HasPrefix(r, "GET /v1/health HTTP")
		if strings.Contains(out, "\"items\"") || strings.Contains(out, "root:x") || strings.Contains(out, apiKey) || strings.Contains(out, "Access-Control-Allow") || strings.Contains(line, " 101 ") || strings.Contains(line, " 200 ") != open {
			t.Errorf("%q: %.300s", r, out)
		}
	}
	// Smuggling: the second request hidden in a rejected body must not go through.
	out := raw(t, "GET /v1/health HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\nGET /v1/projects HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	if !strings.Contains(out, "401 Unauthorized") || strings.Contains(out, "\"items\"") {
		t.Errorf("chained requests: %s", out)
	}
	eq(t, "socket permissions", sh(t, "stat -c '%a %u' "+serverData+"/deploy.sock"), "600 0")
	eq(t, "folder permissions", sh(t, "stat -c '%a %u' "+serverData), "700 0")
	eq(t, "secrets permissions", sh(t, "cd "+serverData+" && stat -c '%a' secret.key api-key deploy.db* logs.db* | sort -u"), "600")
}

func TestAttackFromContainer(t *testing.T) {
	t.Parallel()
	p := project(t, "Attack container", "services:\n  web:\n    image: nginx:alpine\n    x-deploy: {domains: [\"http://atk.example.com:80\"]}\n")
	wait(t, do(t, 202, "POST", "/projects/"+p+"/deploy", M{}), "succeeded")
	id := str(services(t, p)["web"], "id")
	proxyIP := strings.Fields(sh(t, "docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' deploy-caddy"))
	gateway := inside(t, id, "ip route | awk '/default/{print $3}'")
	for _, ip := range proxyIP {
		for _, u := range []string{"http://" + ip + ":2019/config/", "http://" + ip + ":2019/id/x"} {
			if out := inside(t, id, "wget -T 3 -qO- "+u+" 2>&1 || echo closed"); !strings.Contains(out, "closed") {
				t.Errorf("Caddy admin reachable from a container: %.200s", out)
			}
		}
	}
	if out := inside(t, id, "wget -T 3 -qO- http://"+gateway+":7070/v1/projects 2>&1 || true"); !strings.Contains(out, "401") {
		t.Errorf("API from a container: %.200s", out)
	}
	if out := inside(t, id, "env; ls /var/run/docker.sock "+serverData+" 2>&1 || true"); strings.Contains(out, "DEPLOY_") || strings.Contains(out, "secret.key") {
		t.Errorf("the container sees Deploy: %.300s", out)
	}
	// The Host header and paths lead neither to the API nor to Caddy's admin.
	for _, h := range []string{"127.0.0.1:2019", "localhost:7070", "deploy-caddy:2019", "x"} {
		if st, body := fetch(h, "/v1/projects"); st == 200 || strings.Contains(body, "apps") {
			t.Errorf("Host %s: %d %.200s", h, st, body)
		}
	}
}

// With a key, ids and filters remain data: no path, no SQL, no option.
func TestAttackInputs(t *testing.T) {
	t.Parallel()
	bad := []string{"..%2f..%2f..%2fetc%2fpasswd", "%2e%2e", "..%2fimages%2fjson", "x%2fjson%3fsize=1", "%00", "'%20OR%201=1%20--", "--help", "%0d%0aX-Evil:1", "$(id)", "x%3Bid"}
	n := 0
	for _, rt := range Routes {
		if !strings.Contains(rt.Path, "{") || strings.Contains(rt.Path, "/stream") {
			continue
		}
		for _, b := range bad {
			p := rt.Path
			for i := strings.Index(p, "{"); i >= 0; i = strings.Index(p, "{") {
				p = p[:i] + b + p[strings.Index(p, "}")+1:]
			}
			var body any
			if rt.Method != "GET" && rt.Method != "DELETE" {
				body = M{}
			}
			res, err := (&http.Client{Timeout: 30 * time.Second}).Do(request(t, rt.Method, p, body))
			if err != nil {
				t.Errorf("%s %s: %v", rt.Method, p, err)
				continue
			}
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			n++
			if res.StatusCode < 400 || res.StatusCode >= 500 || res.Header.Get("X-Evil") != "" {
				t.Errorf("%s %s: %d %.200s", rt.Method, p, res.StatusCode, raw)
			}
		}
	}
	t.Logf("%d malicious requests cleanly rejected", n)
	for _, q := range []string{"/jobs?project=%27%20OR%201=1--&status=%27)%20OR%201=1--", "/deployments?service=x%27%20UNION%20SELECT%201--", "/logs?project=%27%20OR%201=1--&search=%25%27%20OR%201=1--", "/backups/runs?plan=%27%20OR%201=1--"} {
		eq(t, q, len(list(do(t, 200, "GET", q, nil), "items")), 0)
	}
	// Repositories and branches: no server file, no command, no git option.
	for _, r := range []string{"file://" + serverData, "ext::sh -c 'touch /tmp/pwned'", "--upload-pack=touch /tmp/pwned", "/etc", "ssh://-oProxyCommand=id/x/y", "https://-oProxyCommand=id/x/y", "http://127.0.0.1:3000/dev/app.git\n--config=x"} {
		res, _ := http.DefaultClient.Do(request(t, "POST", "/git/inspect", M{"repository": r}))
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if strings.Contains(string(b), `"accessible":true`) || res.StatusCode >= 500 {
			t.Errorf("repository %q: %d %s", r, res.StatusCode, b)
		}
	}
	// Domains: nothing escapes to the Caddy configuration or to a shell.
	p := project(t, "Attack values", "")
	for _, h := range []string{"a.example.com; touch /tmp/pwned", "{env.PATH}", "$(id).example.com", "a.example.com\n:2019", "../../x", "`id`.example.com", "a.example.com/x"} {
		do(t, 400, "POST", "/projects/"+p+"/services", M{"services": L{M{"name": "a", "source": M{"type": "image", "image": "nginx:alpine"}, "domains": L{M{"host": h, "port": 80, "https": false}}}}})
	}
	for _, i := range []string{"--privileged", "nginx;id", "-v/:/x", "../x"} {
		do(t, 400, "POST", "/projects/"+p+"/services", M{"services": L{M{"name": "a", "source": M{"type": "image", "image": i}}}})
	}
	req := request(t, "GET", "/server", nil)
	req.Header.Set("X-Deploy-Actor", url.QueryEscape("x\r\nSet-Cookie: a=b\x00"))
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 200 || res.Header.Get("Set-Cookie") != "" {
		t.Errorf("X-Deploy-Actor: %v", err)
	}
	eq(t, "no command executed", sh(t, "ls /tmp/pwned 2>/dev/null; docker exec deploy-caddy ls /tmp/pwned 2>/dev/null; true"), "")
}

// A booby-trapped repository reads nothing on the server and runs nothing on it.
func TestAttackRepository(t *testing.T) {
	t.Parallel()
	giteaDo(t, "DELETE", "/repos/dev/trap", nil)
	giteaDo(t, "POST", "/user/repos", M{"name": "trap", "auto_init": true, "default_branch": "main"})
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("clone", "-q", strings.Replace(gitea, "://", "://dev:devpass123@", 1)+"/dev/trap.git", ".")
	put := func(name, body string) {
		t.Helper()
		f := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, name string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	secret := serverData + "/api-key"
	link(secret, "Dockerfile")
	link(serverData, "link")
	link(secret, "compose.yaml")
	put("copy/Dockerfile", "FROM alpine:3.21\nCOPY . /ctx\nRUN ls -la /ctx; cat /ctx/vol 2>&1 || true; env\n")
	link(secret, "copy/vol")
	link(secret, "copy/.dockerignore")
	put("args/Dockerfile", "FROM alpine:3.21\nARG DOCKER_HOST\nRUN echo host=$DOCKER_HOST\n")
	// A hidden bare repository: git must not read its configuration.
	put("args/HEAD", "ref: refs/heads/main\n")
	put("args/config", "[core]\n\trepositoryformatversion = 0\n\tbare = true\n\tfsmonitor = touch /tmp/pwned\n\tpager = touch /tmp/pwned\n\tsshCommand = touch /tmp/pwned\n")
	put("args/objects/x", "")
	put("args/refs/x", "")
	put(".gitattributes", "* filter=pwned diff=pwned\n")
	put(".gitconfig", "[filter \"pwned\"]\n\tsmudge = touch /tmp/pwned\n")
	put(".gitmodules", "[submodule \"m\"]\n\tpath = m\n\turl = file://"+serverData+"\n\tupdate = !touch /tmp/pwned\n")
	run("add", "-A")
	run("-c", "user.name=x", "-c", "user.email=x@example.com", "commit", "-qm", "trap")
	run("push", "-q", "origin", "HEAD:main")

	key := sh(t, "cat "+secret)
	const repo = "http://127.0.0.1:3000/dev/trap.git"
	in := do(t, 200, "POST", "/git/inspect", M{"repository": repo})
	if s := fmt.Sprint(in); strings.Contains(s, key) {
		t.Error("the repository analysis read a file of the server")
	}
	p := project(t, "Trap", "")
	if s := fmt.Sprint(do(t, 400, "POST", "/projects/"+p+"/import/preview", M{"git": M{"accountId": "", "repository": repo, "branch": "main", "path": "compose.yaml"}})); strings.Contains(s, key) {
		t.Error("the import read a file of the server")
	}
	const context = repo + "#main:"
	for name, c := range map[string]struct{ build, want string }{
		"file":   {`{context: "` + repo + `#main"}`, "failed"},
		"folder": {`{context: "` + context + `link"}`, "failed"},
		"copy":   {`{context: "` + context + `copy"}`, "succeeded"},
		// These values go to the build, never to the docker command itself.
		"args": {`{context: "` + context + `args", args: {LD_PRELOAD: /tmp/x.so, DOCKER_HOST: "tcp://203.0.113.10:1", PATH: /no/where, DOCKER_CONFIG: /no/where}}`, "succeeded"},
	} {
		p := project(t, "Trap "+name, "services:\n  a:\n    command: sleep 600\n    build: "+c.build+"\n")
		id := str(do(t, 202, "POST", "/projects/"+p+"/deploy", M{}), "id")
		status := ""
		eventually(t, "build "+name, 150*time.Second, func() bool {
			status = str(do(t, 200, "GET", "/jobs/"+id, nil), "status")
			return status != "queued" && status != "running"
		})
		logs := fmt.Sprint(do(t, 200, "GET", "/jobs/"+id+"/logs", nil), do(t, 200, "GET", "/jobs/"+id, nil))
		if status != c.want {
			t.Errorf("%s: %s instead of %s: %.1500s", name, status, c.want, logs)
		}
		if strings.Contains(logs, key) || strings.Contains(logs, "secret.key") {
			t.Errorf("%s: a file of the server was read", name)
		}
	}
	eq(t, "no command executed", sh(t, "ls /tmp/pwned 2>/dev/null; true"), "")
}
