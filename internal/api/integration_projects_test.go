//go:build integration

package api

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProjects(t *testing.T) {
	t.Parallel()
	do(t, 400, "POST", "/projects", M{"name": ""})
	eq(t, "unknown field", str(do(t, 400, "POST", "/projects", M{"name": "x", "nope": "y"}), "code"), "validation_error")
	do(t, 404, "GET", "/projects/prj_unknown", nil)
	p := project(t, "Été shop", "")
	pp := "/projects/" + p
	eq(t, "name", str(do(t, 200, "PATCH", pp, M{"description": "Site"}), "name"), "Été shop")

	// creation + going live
	web1 := M{"name": "web", "source": M{"type": "image", "image": "nginx:alpine"}, "domains": L{M{"host": "web.example.com", "port": 80, "https": false}},
		"volumes": L{M{"type": "volume", "source": "site", "target": "/usr/share/nginx/html"}}, "environment": L{M{"key": "WORD", "value": "good$day"}}}
	who := M{"name": "who", "source": M{"type": "image", "image": "traefik/whoami:v1.10"}, "expose": L{80}, "dependsOn": L{"web"}, "domains": L{M{"host": "who.example.com", "port": 80, "https": false}}, "redirects": L{"www.who.example.com"}}
	do(t, 200, "POST", pp+"/services?dryRun=true", M{"services": L{web1, who}})
	eq(t, "dryRun creates nothing", len(services(t, p)), 0)
	c := do(t, 201, "POST", pp+"/services", M{"services": L{web1, who}, "deploy": true})
	j := wait(t, at(c, "job"), "succeeded")
	logs := list(do(t, 200, "GET", "/jobs/"+str(j, "id")+"/logs", nil), "items")
	if len(logs) < 2 {
		t.Fatalf("deployment logs: %v", logs)
	}
	next := do(t, 200, "GET", fmt.Sprintf("/jobs/%s/logs?after=%v", str(j, "id"), num(logs[0], "seq")), nil)
	eq(t, "logs after the first one", str(list(next, "items")[0], "message"), str(logs[1], "message"))
	eq(t, "author", str(j, "actor"), "sarah")
	s := services(t, p)
	w, h := str(s["web"], "id"), str(s["who"], "id")
	eventually(t, "services started", 10*time.Second, func() bool {
		s = services(t, p)
		return str(s["web"], "state") == "running" && str(s["who"], "state") == "running"
	})
	eq(t, "address", list(s["web"], "addresses")[0], "web:80")
	eventually(t, "nginx through Caddy", 10*time.Second, func() bool { n, b := fetch("web.example.com", "/"); return n == 200 && strings.Contains(b, "nginx") })
	n, b := fetch("www.who.example.com", "/x")
	if n != 308 && n != 301 || !strings.Contains(b, "who.example.com/x") {
		t.Errorf("redirect: %d %s", n, b)
	}
	d := do(t, 200, "GET", "/services/"+w, nil)
	eq(t, "dependents", str(d, "dependents", 0, "name"), "who")
	eq(t, "domain served", at(d, "domains", 0, "deployed"), true)
	eq(t, "nothing to deploy", len(list(do(t, 200, "GET", pp+"/changes", nil), "services")), 0)

	// fast stop of whoami, which ignores SIGTERM
	bl := str(do(t, 200, "GET", "/services/"+h+"/compose", nil), "compose")
	r := do(t, 200, "PUT", "/services/"+h+"/compose?deploy=true", M{"compose": bl + "  stop_grace_period: 1s\n"})
	wait(t, at(r, "job"), "succeeded")

	// changing only the domains keeps the container, but the new deployment is the live one
	box := str(find(list(do(t, 200, "GET", "/containers", nil), "items"), "serviceId", h), "id")
	r = do(t, 200, "PATCH", "/services/"+h+"?deploy=true", M{"domains": L{M{"host": "who.example.com", "port": 80, "https": false}, M{"host": "who2.example.com", "port": 80, "https": false}}})
	job := str(wait(t, at(r, "job"), "succeeded"), "id")
	eq(t, "container kept", str(find(list(do(t, 200, "GET", "/containers", nil), "items"), "serviceId", h), "id"), box)
	for i, x := range list(do(t, 200, "GET", "/deployments?service="+h, nil), "items") {
		eq(t, "live deployment", at(x, "inService"), str(x, "jobId") == job)
		if i < 2 {
			eq(t, "no way back to the same containers", at(x, "canRollback"), false)
		}
	}

	// without HTTPS here, the service knows when a proxy in front provides it
	req, _ := http.NewRequest("GET", web+"/", nil)
	for _, proto := range []string{"http", "https"} {
		req.Host = "who2.example.com"
		req.Header.Set("X-Forwarded-Proto", proto)
		req.Header.Set("X-Forwarded-For", "198.51.100.7")
		eventually(t, "scheme "+proto, 10*time.Second, func() bool {
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				return false
			}
			defer res.Body.Close()
			b, _ := io.ReadAll(res.Body)
			return strings.Contains(string(b), "X-Forwarded-Proto: "+proto+"\r") && !strings.Contains(string(b), "198.51.100.7")
		})
	}

	// conflicts
	do(t, 409, "POST", pp+"/services", M{"services": L{web1}})
	eq(t, "domain taken", str(do(t, 400, "PATCH", "/services/"+h, M{"domains": L{M{"host": "web.example.com", "port": 80}}}), "code"), "invalid_compose")
	z := project(t, "Neighbor", "")
	eq(t, "domain of another project", str(do(t, 409, "POST", "/projects/"+z+"/services", M{"services": L{M{"name": "a", "source": M{"type": "image", "image": "nginx:alpine"}, "domains": L{M{"host": "web.example.com", "port": 80}}}}}), "code"), "conflict")
	eq(t, "port of Caddy", str(do(t, 409, "POST", "/projects/"+z+"/services", M{"services": L{M{"name": "a", "source": M{"type": "image", "image": "nginx:alpine"}, "ports": L{M{"host": 443, "container": 80}}}}}), "code"), "conflict")
	do(t, 400, "PATCH", "/services/"+w, M{"dependsOn": L{"who"}}) // loop
	do(t, 400, "PATCH", "/services/"+w, M{"image": "x"})

	// variables
	v := do(t, 200, "GET", "/services/"+w+"/env", nil)
	eq(t, "masked variable", at(v, "variables", 0, "value"), nil)
	eq(t, "plain variable", str(do(t, 200, "GET", "/services/"+w+"/env?reveal=true", nil), "variables", 0, "value"), "good$day")
	do(t, 200, "PUT", pp+"/env", M{"variables": L{M{"key": "LEVEL", "value": "info"}, M{"key": "SECRET", "value": "s3cr$t"}}})
	do(t, 200, "PUT", pp+"/env", M{"variables": L{M{"key": "LEVEL", "value": "debug"}, M{"key": "SECRET", "value": nil}}})
	eq(t, "secret kept", str(do(t, 200, "GET", pp+"/env?reveal=true", nil), "variables", 1, "value"), "s3cr$t")
	r = do(t, 200, "PUT", "/services/"+w+"/env?deploy=true", M{"variables": L{M{"key": "WORD", "value": nil}, M{"key": "LVL", "value": "${LEVEL}"}}, "sharedEnv": true})
	wait(t, at(r, "job"), "succeeded")
	terminal(t, w, `echo "=$WORD=$LVL=$SECRET=$(stty size)="`, "=good$day=debug=s3cr$t=41 133=")
	do(t, 409, "GET", "/services/"+w+"/terminal?replica=4", nil)

	// save without deploying, revert
	do(t, 200, "PATCH", "/services/"+w+"?dryRun=true", M{"memory": "64m"})
	r = do(t, 200, "PATCH", "/services/"+w, M{"memory": "64m", "cpus": 0.5})
	eq(t, "recreated", at(r, "restart"), true)
	ch := do(t, 200, "GET", pp+"/changes", nil)
	eq(t, "one service changed", len(list(ch, "services")), 1)
	eq(t, "project changed", num(do(t, 200, "GET", pp, nil), "changes"), 1)
	do(t, 200, "POST", pp+"/changes/revert", nil)
	eq(t, "cancelled", len(list(do(t, 200, "GET", pp+"/changes", nil), "services")), 0)

	// replicas and project deployment
	do(t, 200, "PATCH", "/services/"+h, M{"replicas": 2})
	wait(t, do(t, 202, "POST", pp+"/deploy", nil), "succeeded")
	eq(t, "replicas", num(services(t, p)["who"], "runningReplicas"), 2)
	seen := map[string]bool{}
	for range 20 {
		if _, b := fetch("who.example.com", "/"); strings.Contains(b, "Hostname: ") {
			seen[strings.Fields(b)[1]] = true
		}
	}
	eq(t, "load balancing", len(seen), 2)

	// YAML
	cp := do(t, 200, "GET", pp+"/compose", nil)
	y := str(cp, "compose")
	e := do(t, 400, "PUT", pp+"/compose", M{"compose": y + "\n  bad: [\n"})
	if num(e, "details", 0, "line") == 0 {
		t.Errorf("error without a line: %v", e)
	}
	do(t, 409, "PUT", pp+"/compose?revision=1", M{"compose": y})
	do(t, 200, "PUT", fmt.Sprintf("%s/compose?revision=%v&dryRun=true", pp, at(cp, "revision")), M{"compose": y})
	bl = str(do(t, 200, "GET", "/services/"+h+"/compose", nil), "compose")
	r = do(t, 200, "PUT", "/services/"+h+"/compose?deploy=true", M{"compose": strings.Replace(bl, "who:", "me:", 1)})
	eq(t, "renamed", str(r, "service", "name"), "me")
	wait(t, at(r, "job"), "succeeded")
	// HTTPS: Caddy redirects HTTP before the "unknown" response
	r = do(t, 200, "PATCH", "/services/"+w+"?deploy=true", M{"domains": L{M{"host": "web.example.com", "port": 80, "https": false}, M{"host": "safe.example.com", "port": 80}}})
	eq(t, "domain without recreating the container", at(r, "restart"), false)
	wait(t, at(r, "job"), "succeeded")
	n, b = fetch("safe.example.com", "/x")
	eq(t, "HTTPS redirect", fmt.Sprint(n, b), "308https://safe.example.com/x")
	eq(t, "domain after renaming", first(fetch("who.example.com", "/")), 200)
	chk := do(t, 200, "POST", "/compose/validate", M{"compose": "services:\n  a:\n    image: nginx\n    depends_on: [b]\n"})
	eq(t, "unknown dependency", at(chk, "valid"), false)
	do(t, 200, "POST", "/compose/validate", M{"compose": y, "projectId": p})

	// stop, start
	wait(t, do(t, 202, "POST", pp+"/stop", nil), "succeeded")
	eventually(t, "stopped", 10*time.Second, func() bool { return str(services(t, p)["web"], "state") == "stopped" })
	wait(t, do(t, 202, "POST", "/services/"+h+"/start", nil), "succeeded")
	eventually(t, "dependency started too", 10*time.Second, func() bool { return str(services(t, p)["web"], "state") == "running" })
	eq(t, "everything already runs", str(do(t, 409, "POST", pp+"/start", nil), "code"), "nothing_to_do")
	wait(t, do(t, 202, "POST", "/services/"+h+"/stop", nil), "succeeded")
	wait(t, do(t, 202, "POST", pp+"/start", nil), "succeeded")
	wait(t, do(t, 202, "POST", pp+"/restart", nil), "succeeded")
	wait(t, do(t, 202, "POST", "/services/"+w+"/restart", nil), "succeeded")
	wait(t, do(t, 202, "POST", "/services/"+w+"/stop", nil), "succeeded")

	// webhook
	wait(t, do(t, 202, "POST", "/services/"+w+"/deploy", nil), "succeeded")
	hk := do(t, 200, "GET", "/services/"+w+"/webhook", nil)
	eq(t, "webhook address", str(hk, "url"), "https://api.example.com"+str(hk, "path"))
	do(t, 200, "POST", "/services/"+w+"/webhook/rotate", nil)
	do(t, 404, "POST", strings.TrimPrefix(str(hk, "path"), "/v1"), nil)
	hk = do(t, 200, "GET", "/services/"+w+"/webhook", nil)
	res := do(t, 200, "POST", strings.TrimPrefix(str(hk, "path"), "/v1"), nil)
	eq(t, "webhook", str(res, "status"), "queued")
	wait(t, M{"id": str(res, "jobId")}, "succeeded")

	// groups, volumes, networks
	g := do(t, 200, "PUT", pp+"/groups", M{"groups": L{M{"id": "", "name": "Public", "serviceIds": L{w}}}})
	gid := str(g, "groups", 0, "id")
	do(t, 200, "PATCH", "/services/"+h, M{"groupId": gid})
	eq(t, "group", len(list(do(t, 200, "GET", pp, nil), "groups", 0, "serviceIds")), 2)
	do(t, 201, "POST", pp+"/volumes", M{"name": "other"})
	eq(t, "volume in use", str(do(t, 409, "DELETE", pp+"/volumes/site", nil), "code"), "in_use")
	do(t, 204, "DELETE", pp+"/volumes/other", nil)
	eq(t, "volumes", len(list(do(t, 200, "GET", pp+"/volumes", nil), "items")), 1)
	do(t, 201, "POST", pp+"/networks", M{"name": "private"})
	do(t, 200, "GET", pp+"/networks", nil)
	do(t, 204, "DELETE", pp+"/networks/private", nil)

	// deletion
	wait(t, do(t, 202, "DELETE", "/services/"+h, nil), "succeeded")
	do(t, 404, "GET", "/services/"+h, nil)
	eq(t, "domain removed", first(fetch("who.example.com", "/")), 404)
	wait(t, do(t, 202, "DELETE", pp+"?volumes=true", nil), "succeeded")
	do(t, 404, "GET", pp, nil)
	eq(t, "nothing left in Docker", sh(t, "docker ps -aq --filter label=deploy.project="+p+"; docker volume ls -q --filter label=deploy.project="+p+"; docker network ls -q --filter label=deploy.project="+p), "")
}

func first(n int, _ string) int { return n }

// Failures, rollback, restart loops, shared networks, import.
func TestFailures(t *testing.T) {
	t.Parallel()
	p := project(t, "Failures", "services:\n  api:\n    image: traefik/whoami:v1.10\n    restart: unless-stopped\n    x-deploy:\n      domains: [\"http://api.example.com:80\"]\n")
	pp := "/projects/" + p
	wait(t, do(t, 202, "POST", pp+"/deploy", nil), "succeeded")
	id := str(services(t, p)["api"], "id")
	v1 := str(do(t, 200, "GET", "/deployments?service="+id, nil), "items", 0, "id")

	// a crashing version does not replace the one that works
	r := do(t, 200, "PATCH", "/services/"+id+"?deploy=true", M{"source": M{"type": "image", "image": "alpine:3.21"}, "command": "sh -c 'echo ERROR: boom; exit 3'"})
	wait(t, at(r, "job"), "failed")
	eq(t, "old version online", first(fetch("api.example.com", "/")), 200)
	s := services(t, p)["api"]
	eq(t, "state", str(s, "state"), "running")
	eq(t, "last deployment", str(s, "lastDeployment", "status"), "failed")
	r = do(t, 200, "PATCH", "/services/"+id+"?deploy=true", M{"source": M{"type": "image", "image": "registry.invalid/x:1"}, "command": nil})
	wait(t, at(r, "job"), "failed")
	do(t, 200, "POST", pp+"/changes/revert", nil)
	r = do(t, 200, "PATCH", "/services/"+id+"?deploy=true", M{"source": M{"type": "image", "image": "traefik/whoami:latest"}})
	wait(t, at(r, "job"), "succeeded")
	d := do(t, 200, "GET", "/deployments/"+v1, nil)
	eq(t, "rollback possible", at(d, "canRollback"), true)
	wait(t, do(t, 202, "POST", "/deployments/"+v1+"/rollback", nil), "succeeded")
	eq(t, "previous image", str(do(t, 200, "GET", "/services/"+id, nil), "deployment", "image"), "traefik/whoami:v1.10")
	pg := do(t, 200, "GET", "/deployments?project="+p+"&limit=2", nil)
	eq(t, "page", len(list(pg, "items")), 2)
	eq(t, "next page", len(list(do(t, 200, "GET", "/deployments?project="+p+"&limit=200&after="+str(pg, "nextCursor"), nil), "items")), 3)

	// health, waiting for a dependency, cancellation
	y := `services:
  slow:
    image: nginx:alpine
    healthcheck: { test: "test -f /tmp/ok", interval: 1s, timeout: 1s, retries: 100, start_period: 60s }
  after:
    image: traefik/whoami:v1.10
    depends_on: { slow: { condition: service_healthy } }
`
	q := project(t, "Pending", y)
	j := do(t, 202, "POST", "/projects/"+q+"/deploy", nil)
	eventually(t, "waiting", 15*time.Second, func() bool { return str(services(t, q)["after"], "state") == "waiting" })
	eq(t, "waiter", at(services(t, q)["after"], "waitingFor", 0), "slow")
	eq(t, "busy", str(do(t, 409, "POST", "/projects/"+q+"/deploy", nil), "code"), "busy")
	do(t, 200, "POST", "/jobs/"+str(j, "id")+"/cancel", nil)
	wait(t, j, "cancelled")
	j = do(t, 202, "POST", "/projects/"+q+"/deploy", nil)
	eventually(t, "slow container", 15*time.Second, func() bool { return strings.Contains(sh(t, "docker ps --format '{{.Names}}'"), "pending-slow") })
	sh(t, "docker exec $(docker ps -qf name=pending-slow | head -1) touch /tmp/ok")
	stream(t, "/jobs/"+str(j, "id")+"/stream", 40*time.Second, nil, func(ev, _ string, v any) bool {
		switch ev {
		case "job":
			schemaOK(t, "Job", v)
		case "log":
			schemaOK(t, "JobLog", v)
		}
		return ev == "end"
	})
	wait(t, j, "succeeded")

	// a service that crashes after it started
	z := project(t, "Loop", "services:\n  b:\n    image: alpine:3.21\n    restart: always\n    command: sh -c 'sleep 7; exit 2'\n  finished:\n    image: alpine:3.21\n    command: echo ok\n    restart: \"no\"\n")
	wait(t, do(t, 202, "POST", "/projects/"+z+"/deploy", nil), "succeeded")
	eq(t, "done", str(services(t, z)["finished"], "state"), "completed")
	eventually(t, "restarts counted", 30*time.Second, func() bool { return num(services(t, z)["b"], "restartCount") > 0 })
	sh(t, "docker kill $(docker ps -qf name=failures-api)")
	eventually(t, "stop seen", 15*time.Second, func() bool {
		st := str(services(t, p)["api"], "state")
		return st == "crashed" || st == "failed"
	})
}

func TestImportAndNetworks(t *testing.T) {
	t.Parallel()
	a := project(t, "Import A", "services:\n  db:\n    image: redis:7-alpine\n")
	y := "services:\n  db:\n    image: redis:7-alpine\n    networks: [default, common]\n  app:\n    image: traefik/whoami:v1.10\n    depends_on: [db]\n    environment:\n      DB_HOST: db\n      DB_URL: redis://db:6379/0\n      TOKEN: ${TOKEN}\nnetworks:\n  common: { external: true }\n"
	pv := do(t, 200, "POST", "/projects/"+a+"/import/preview", M{"compose": y})
	eq(t, "new name", str(find(list(pv, "services"), "name", "db"), "newName"), "db-2")
	eq(t, "replacements", len(list(pv, "replacements")), 2)
	eq(t, "missing variable", at(pv, "missingVariables", 0), "TOKEN")
	c := do(t, 201, "POST", "/projects/"+a+"/import", M{"compose": y, "groupName": "Imported", "deploy": true, "env": L{M{"key": "TOKEN", "value": "abc"}}})
	wait(t, at(c, "job"), "succeeded")
	s := services(t, a)
	eq(t, "services", len(s), 3)
	env := do(t, 200, "GET", "/services/"+str(s["app"], "id")+"/env?reveal=true", nil)
	eq(t, "reference fixed", str(find(list(env, "variables"), "key", "DB_URL"), "value"), "redis://db-2:6379/0")
	n := find(list(do(t, 200, "GET", "/networks", nil), "items"), "name", "common")
	eq(t, "shared address", at(n, "services", 0, "addresses", 0), "db-2:6379")
	eq(t, "network in use", str(do(t, 409, "DELETE", "/networks/common", nil), "code"), "in_use")
	do(t, 201, "POST", "/networks", M{"name": "free"})
	do(t, 409, "POST", "/networks", M{"name": "free"})
	do(t, 204, "DELETE", "/networks/free", nil)
	// two projects talk over the shared network
	b := project(t, "Import B", "services:\n  cli:\n    image: redis:7-alpine\n    command: sleep 600\n    networks: [common]\nnetworks:\n  common: { external: true }\n")
	wait(t, do(t, 202, "POST", "/projects/"+b+"/deploy", nil), "succeeded")
	terminal(t, str(services(t, b)["cli"], "id"), "redis-cli -h db-2 ping | tr A-Z a-z", "pong")
	do(t, 409, "PUT", "/projects/"+b+"/compose", M{"compose": "services:\n  cli:\n    image: redis:7-alpine\n    networks: [missing]\nnetworks:\n  missing: { external: true }\n"})
}

func TestLogsAndMetrics(t *testing.T) {
	t.Parallel()
	p := project(t, "Logs", "services:\n  chatty:\n    image: alpine:3.21\n    command: sh -c 'echo \"ERROR first failure\"; i=0; while true; do i=$$((i+1)); echo \"line $$i\"; sleep 0.5; done'\n")
	wait(t, do(t, 202, "POST", "/projects/"+p+"/deploy", nil), "succeeded")
	id := str(services(t, p)["chatty"], "id")
	eventually(t, "logs", 15*time.Second, func() bool { return len(list(do(t, 200, "GET", "/logs?service="+id, nil), "items")) > 5 })
	e := do(t, 200, "GET", "/logs?service="+id+"&level=error", nil)
	eq(t, "error", str(e, "items", 0, "message"), "ERROR first failure")
	eq(t, "search", len(list(do(t, 200, "GET", "/logs?project="+p+"&search="+url.QueryEscape("FIRST"), nil), "items")), 1)
	l := do(t, 200, "GET", "/logs?service="+id+"&limit=3", nil)
	eq(t, "page", len(list(l, "items")), 3)
	o := do(t, 200, "GET", "/logs?service="+id+"&limit=2&before="+str(l, "items", 0, "cursor"), nil)
	if a, b := str(o, "items", 1, "timestamp"), str(l, "items", 0, "timestamp"); a >= b {
		t.Errorf("page order: %s then %s", a, b)
	}
	cur := str(l, "items", 2, "cursor")
	got := 0
	stream(t, "/logs/stream?service="+id+"&after="+cur, 15*time.Second, nil, func(ev, _ string, v any) bool {
		if ev == "lines" {
			schemaOK(t, "LogLine", at(v, 0))
			got += len(v.([]any))
		}
		return got > 3
	})
	if b := string(do(t, 200, "GET", "/logs/download?service="+id, nil).([]byte)); !strings.Contains(b, "ERROR chatty ERROR first failure") {
		t.Errorf("download: %.300s", b)
	}
	eq(t, "histogram", num(do(t, 200, "GET", "/logs/histogram?service="+id+"&level=error&buckets=10", nil), "total"), 1)
	do(t, 400, "GET", "/logs?level=grave", nil)
	// Caddy logs the very first ones, before it has its settings.
	if n := len(list(do(t, 200, "GET", "/logs?search=received%20request", nil), "items")); n > 4 {
		t.Errorf("calls of Deploy to Caddy fill the logs: %d lines", n)
	}
	recent := 0
	stream(t, "/metrics/stream", 15*time.Second, nil, func(ev, _ string, v any) bool {
		if ev == "recent" {
			for _, p := range v.([]any) {
				schemaOK(t, "LivePoint", p)
				recent++
			}
		}
		if ev != "metrics" {
			return false
		}
		schemaOK(t, "Live", v)
		x := find(list(v, "services"), "id", id)
		return x != nil && num(x, "memoryBytes") > 0
	})
	eq(t, "last 30 seconds sent first", recent, 31)
	eventually(t, "metrics recorded", 40*time.Second, func() bool {
		for _, x := range list(do(t, 200, "GET", "/services/"+id+"/metrics", nil), "points") {
			if at(x, "memoryBytes") != nil {
				return true
			}
		}
		return false
	})
	do(t, 200, "GET", "/server/metrics?step=60", nil)
	ct := find(list(do(t, 200, "GET", "/containers", nil), "items"), "serviceId", id)
	do(t, 200, "GET", "/containers/"+str(ct, "id"), nil)
}
