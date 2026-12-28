//go:build integration

package api

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	spec "deploy-core/api"
)

// These tests restart Deploy or clean Docker: they only run with DEPLOY_TEST_SERVER=1,
// once the others are done.
func serverOnly(t *testing.T) {
	if os.Getenv("DEPLOY_TEST_SERVER") == "" {
		t.Skip("DEPLOY_TEST_SERVER not set")
	}
}

func alive(t testing.TB, version string) {
	t.Helper()
	time.Sleep(700 * time.Millisecond)
	eventually(t, "Deploy "+version, 60*time.Second, func() bool {
		res, err := http.Get(base + "/v1/health")
		if err != nil {
			return false
		}
		res.Body.Close()
		return str(do(t, 200, "GET", "/health", nil), "version") == version
	})
}

func TestServerSettings(t *testing.T) {
	serverOnly(t)
	res, err := http.Get(base + "/v1/projects")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	eq(t, "without a key", res.StatusCode, 401)
	s := do(t, 200, "GET", "/server", nil)
	eq(t, "address", at(s, "publicIps", 0), "203.0.113.10")
	x := do(t, 200, "PATCH", "/server/settings", M{"timezone": "Europe/Paris", "versionsKept": 2})
	eq(t, "timezone", str(x, "timezone"), "Europe/Paris")
	do(t, 400, "PATCH", "/server/settings", M{"timezone": "Mars/Base"})
	do(t, 400, "PATCH", "/server/settings", M{"concurrentDeploys": 9})

	// keyless local access, administrator only
	if o := sh(t, "wget -qO- --header 'x: y' http://127.0.0.1:7070/docs | head -c 15; stat -c %a /var/lib/deploy-core/deploy.sock"); o != "<!doctype html>\n600" && !strings.HasSuffix(o, "600") {
		t.Errorf("local access: %s", o)
	}
	e := do(t, 200, "GET", "/events?limit=5", nil)
	eq(t, "events", len(list(e, "items")), 5)
	seq := num(e, "lastSeq")
	stream(t, "/events/stream", 15*time.Second, func() { do(t, 200, "PATCH", "/server/settings", M{"versionsKept": 3}) }, func(ev, id string, v any) bool {
		if ev == "event" {
			schemaOK(t, "Event", v)
			return num(v, "seq") > seq
		}
		return false
	})
	eq(t, "catch-up", len(list(do(t, 200, "GET", "/events?after="+strconv.FormatInt(int64(seq), 10), nil), "items")) > 0, true)
	do(t, 200, "GET", "/jobs?type=deploy&status=succeeded&limit=2", nil)

	k := do(t, 200, "POST", "/server/api-key/rotate", nil)
	do(t, 200, "GET", "/server", nil) // the old key still works
	keyMu.Lock()
	apiKey = str(k, "apiKey")
	keyMu.Unlock()
	do(t, 200, "GET", "/server", nil)
	eq(t, "key file", sh(t, "cat /var/lib/deploy-core/api-key"), str(k, "apiKey"))
	eventually(t, "operations of the other tests finished", 2*time.Minute, func() bool { // otherwise the restart is refused (busy)
		return find(list(do(t, 200, "GET", "/jobs", nil), "items"), "status", "running") == nil
	})
	do(t, 204, "POST", "/server/restart", nil)
	alive(t, "0.1.0")
	do(t, 200, "GET", "/server", nil)
}

func TestServerContainers(t *testing.T) {
	serverOnly(t)
	sh(t, "docker rm -f outside >/dev/null 2>&1; docker run -d --name outside nginx:alpine")
	get := func(name string) any { return find(list(do(t, 200, "GET", "/containers", nil), "items"), "name", name) }
	eventually(t, "container seen", 10*time.Second, func() bool { return get("outside") != nil })
	id := str(get("outside"), "id")
	eq(t, "origin", str(get("outside"), "origin"), "external")
	do(t, 200, "POST", "/containers/"+id+"/stop", nil)
	do(t, 200, "POST", "/containers/"+id+"/start", nil)
	do(t, 200, "POST", "/containers/"+id+"/restart", nil)
	do(t, 200, "GET", "/containers/"+id, nil)
	do(t, 204, "DELETE", "/containers/"+id, nil)
	caddy := str(get("deploy-caddy"), "id")
	do(t, 409, "POST", "/containers/"+caddy+"/stop", nil)
	do(t, 409, "DELETE", "/containers/"+caddy, nil)
	do(t, 200, "POST", "/containers/"+caddy+"/restart", nil)
	do(t, 404, "GET", "/containers/missing", nil)
	do(t, 200, "GET", "/domains", nil)
	do(t, 200, "POST", "/domains/www.example.com/check", nil)
}

func TestServerInterface(t *testing.T) {
	serverOnly(t)
	do(t, 409, "POST", "/interface/update", nil)
	sh(t, "docker run -d --name deploy-ui --label deploy.interface.port=80 -e CUSTOM=yes -v ui-data:/data traefik/whoami:v1.10")
	defer sh(t, "docker rm -f deploy-ui; docker volume rm ui-data")
	eventually(t, "interface seen", 10*time.Second, func() bool { return at(do(t, 200, "GET", "/interface", nil), "installed") == true })
	do(t, 200, "PUT", "/interface", M{"domain": "deploy.example.com", "https": false})
	eventually(t, "interface published", 10*time.Second, func() bool { return first(fetch("deploy.example.com", "/")) == 200 })
	p := project(t, "Taken", "")
	do(t, 409, "POST", "/projects/"+p+"/services", M{"services": L{M{"name": "a", "source": M{"type": "image", "image": "nginx:alpine"}, "domains": L{M{"host": "deploy.example.com", "port": 80}}}}})
	wait(t, do(t, 202, "POST", "/interface/update", M{"image": "traefik/whoami:latest"}), "succeeded")
	eventually(t, "interface replaced", 10*time.Second, func() bool { return first(fetch("deploy.example.com", "/")) == 200 })
	eq(t, "image", str(do(t, 200, "GET", "/interface", nil), "image"), "traefik/whoami:latest")
	eq(t, "configuration kept", sh(t, "docker inspect deploy-ui --format '{{range .Config.Env}}{{println .}}{{end}}{{range .Mounts}}{{.Name}}{{end}}' | grep -c 'CUSTOM=yes\\|ui-data'"), "2")
	wait(t, do(t, 202, "POST", "/interface/update", M{"image": "alpine:3.21"}), "failed")
	// An interface this server could not answer is refused before the current one is touched.
	for _, contract := range []string{"0.9", "1.999"} {
		sh(t, "echo 'FROM traefik/whoami:latest' | docker build -q --label deploy.interface.contract="+contract+" -t ui-test:x -")
		x := wait(t, do(t, 202, "POST", "/interface/update", M{"image": "ui-test:x"}), "failed")
		if !strings.Contains(str(x, "error"), "update") {
			t.Errorf("contract %s: %s", contract, str(x, "error"))
		}
		eq(t, "interface kept", str(do(t, 200, "GET", "/interface", nil), "image"), "traefik/whoami:latest")
	}
	eventually(t, "back to the old one", 20*time.Second, func() bool { return first(fetch("deploy.example.com", "/")) == 200 })
	do(t, 200, "PUT", "/interface", M{"domain": nil})
}

func TestServerUpdate(t *testing.T) {
	serverOnly(t)
	p := project(t, "Witness", "services:\n  w:\n    image: nginx:alpine\n    x-deploy: { domains: [\"http://witness.example.com:80\"] }\n")
	wait(t, do(t, 202, "POST", "/projects/"+p+"/deploy", nil), "succeeded")
	do(t, 200, "GET", "/updates", nil)
	// The interface installed here could not drive this version: it is not installed.
	sh(t, "docker rm -f deploy-ui 2>/dev/null; docker run -d --name deploy-ui --label deploy.interface.contract="+spec.Contract+" traefik/whoami:latest; cp /work/updates/major.json /work/updates/latest.json")
	eventually(t, "incompatible version refused", 10*time.Second, func() bool {
		return strings.Contains(str(do(t, 200, "GET", "/updates?refresh=true", nil), "reason"), "update the interface first")
	})
	do(t, 409, "POST", "/updates", nil)
	sh(t, "cp /work/updates/good.json /work/updates/latest.json")
	u := do(t, 200, "GET", "/updates?refresh=true", nil)
	eq(t, "available", at(u, "installable"), true)
	j := do(t, 202, "POST", "/updates", M{"version": "0.1.1"})
	alive(t, "0.1.1")
	wait(t, j, "succeeded")
	eq(t, "service untouched", first(fetch("witness.example.com", "/")), 200)

	sh(t, "cp /work/updates/corrupt.json /work/updates/latest.json")
	do(t, 200, "GET", "/updates?refresh=true", nil)
	wait(t, do(t, 202, "POST", "/updates", nil), "failed")

	sh(t, "cp /work/updates/broken.json /work/updates/latest.json")
	do(t, 200, "GET", "/updates?refresh=true", nil)
	j = do(t, 202, "POST", "/updates", nil)
	time.Sleep(3 * time.Second) // version 0.1.2 stops at startup
	alive(t, "0.1.1")
	x := wait(t, j, "failed")
	if !strings.Contains(str(x, "error"), "0.1.2") {
		t.Errorf("error: %s", str(x, "error"))
	}
	eq(t, "project kept", str(do(t, 200, "GET", "/projects/"+p, nil), "name"), "Witness")
}

func TestServerZCleanup(t *testing.T) {
	serverOnly(t)
	sh(t, "docker rm -f old 2>/dev/null; docker volume create orphan; docker volume create orphan2; docker run --name old alpine:3.21 true")
	p := project(t, "Kept", "services:\n  w:\n    image: nginx:alpine\n    volumes: [\"v:/data\"]\nvolumes:\n  v:\n")
	wait(t, do(t, 202, "POST", "/projects/"+p+"/deploy", nil), "succeeded")
	wait(t, do(t, 202, "POST", "/projects/"+p+"/stop", nil), "succeeded")
	wait(t, do(t, 202, "POST", "/cleanup/scan", nil), "succeeded")
	c := do(t, 200, "GET", "/cleanup", nil)
	vols := find(list(c, "scan", "groups"), "item", "volumes")
	o := find(list(vols, "entries"), "name", "orphan")
	if o == nil {
		t.Fatalf("orphan volume not found: %v", vols)
	}
	do(t, 400, "POST", "/cleanup", M{"items": L{"volumes"}})
	do(t, 400, "PUT", "/cleanup/schedule", M{"enabled": true, "frequency": "weekly", "time": "04:00", "weekday": 7, "items": L{"volumes"}})
	s := do(t, 200, "PUT", "/cleanup/schedule", M{"enabled": true, "frequency": "weekly", "time": "04:00", "weekday": 7, "items": L{"images", "logs"}, "olderThanDays": 14})
	if at(s, "nextRunAt") == nil {
		t.Error("next run missing")
	}
	do(t, 200, "PUT", "/cleanup/schedule", M{"enabled": false, "frequency": "weekly", "time": "04:00", "weekday": 7, "items": L{"images"}})
	r := wait(t, do(t, 202, "POST", "/cleanup", M{"items": L{"containers", "buildCache", "logs"}, "volumes": L{str(o, "id")}}), "succeeded")
	eq(t, "result", at(r, "result", "freedBytes") != nil, true)
	eq(t, "volumes", sh(t, "docker volume ls -q | grep '^orphan' | tr '\\n' ' '"), "orphan2")
	eq(t, "container outside Deploy kept", sh(t, "docker ps -aq -f name=^old$ | wc -l; docker rm old >/dev/null"), "1")
	wait(t, do(t, 202, "POST", "/projects/"+p+"/start", nil), "succeeded")
	sh(t, "docker volume rm orphan2; printf 'FROM alpine:3.21\\nRUN echo x > /x\\n' | docker build -q -t useless:1 -")
	sh(t, "printf 'FROM alpine:3.21\\nRUN echo y > /y\\n' | docker build -q -t useless:2 -")
	wait(t, do(t, 202, "POST", "/cleanup/scan", nil), "succeeded")
	img := func(name string) string {
		return str(find(list(find(list(do(t, 200, "GET", "/cleanup", nil), "scan", "groups"), "item", "images"), "entries"), "name", name), "id")
	}
	keptID := strings.TrimSpace(sh(t, "docker image inspect -f '{{.Id}}' caddy:2-alpine"))
	wait(t, do(t, 202, "POST", "/cleanup", M{"images": L{img("useless:2"), keptID}}), "succeeded")
	if l := sh(t, "docker images --format '{{.Repository}}:{{.Tag}}'"); strings.Contains(l, "useless:2") || !strings.Contains(l, "useless:1") || !strings.Contains(l, "caddy:2-alpine") {
		t.Errorf("only the chosen image must go:\n%s", l)
	}
	do(t, 400, "POST", "/cleanup", M{"images": L{}})
	sh(t, "printf 'FROM alpine:3.21\\nRUN dd if=/dev/urandom of=/f bs=1M count=20\\n' | docker build -q -t useless:3 -")
	wait(t, do(t, 202, "POST", "/cleanup/scan", nil), "succeeded")
	shown := num(find(list(find(list(do(t, 200, "GET", "/cleanup", nil), "scan", "groups"), "item", "images"), "entries"), "name", "useless:3"), "bytes")
	r = wait(t, do(t, 202, "POST", "/cleanup", M{"items": L{"buildCache"}, "images": L{img("useless:3")}}), "succeeded")
	if n := num(r, "result", "freedBytes"); shown < 20e6 || n < shown*0.9 || n > shown*1.1 {
		t.Errorf("a layer in both the image and the build cache must count once: %.0f shown, %v", shown, at(r, "result"))
	}
	t.Logf("shown %.0f, result %v", shown, at(r, "result"))
	wait(t, do(t, 202, "POST", "/cleanup", M{"items": L{"images"}}), "succeeded")
	left := sh(t, "docker images --format '{{.Repository}}:{{.Tag}}'")
	if strings.Contains(left, "useless") || !strings.Contains(left, "nginx:alpine") || !strings.Contains(left, "caddy:2-alpine") {
		t.Errorf("remaining images:\n%s", left)
	}
}
