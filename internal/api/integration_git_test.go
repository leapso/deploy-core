//go:build integration

package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const repoURL = "http://127.0.0.1:3000/dev/app.git"

func giteaDo(t testing.TB, method, path string, body any) any {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, gitea+"/api/v1"+path, bytes.NewReader(b))
	req.SetBasicAuth("dev", "devpass123")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 && method != "DELETE" {
		t.Fatalf("gitea %s %s: %d %s", method, path, res.StatusCode, raw)
	}
	var v any
	_ = json.Unmarshal(raw, &v)
	return v
}

func commit(t testing.TB, file, content string) string {
	t.Helper()
	b := M{"content": base64.StdEncoding.EncodeToString([]byte(content)), "message": "update " + file, "branch": "main"}
	method := "POST"
	if l, ok := giteaDo(t, "GET", "/repos/dev/app/contents?ref=main", nil).([]any); ok {
		if f := find(l, "name", file); f != nil {
			method, b["sha"] = "PUT", str(f, "sha")
		}
	}
	return str(giteaDo(t, method, "/repos/dev/app/contents/"+file, b), "commit", "sha")
}

func TestGit(t *testing.T) {
	t.Parallel()
	giteaDo(t, "DELETE", "/repos/dev/app", nil)
	giteaDo(t, "POST", "/user/repos", M{"name": "app", "private": true, "auto_init": true, "default_branch": "main"})
	commit(t, "index.html", "version one")
	commit(t, "Dockerfile", "FROM nginx:alpine AS base\nARG VERSION=x\nCOPY index.html /usr/share/nginx/html/\nEXPOSE 80\nFROM base AS prod\nRUN echo built\n")
	tok := str(giteaDo(t, "POST", "/users/dev/tokens", M{"name": time.Now().String(), "scopes": L{"read:repository", "read:user"}}), "sha1")

	eq(t, "private repository", at(do(t, 200, "POST", "/git/inspect", M{"repository": repoURL}), "accessible"), false)
	// private repository without an account in the compose file
	bare := "services:\n  site:\n    build: " + repoURL + "#main\n"
	n := project(t, "No account", bare)
	failure := func(want string) {
		t.Helper()
		if msg := str(wait(t, do(t, 202, "POST", "/projects/"+n+"/deploy", M{}), "failed"), "error"); !strings.Contains(msg, want) {
			t.Errorf("error: %s", msg)
		}
	}
	failure("no Git account is connected for 127.0.0.1:3000")
	do(t, 201, "PUT", "/git/accounts/aaa", M{"provider": "gitea", "name": "Aaa", "url": "http://127.0.0.1:3000", "token": "wrong"})
	failure("none of the connected Git accounts has access")
	unknown := strings.Replace(bare, "#main\n", "#main\n    x-deploy:\n      git_account: nobody\n", 1)
	chk := do(t, 200, "POST", "/compose/validate", M{"compose": unknown})
	eq(t, "unknown account", str(chk, "issues", 0, "message"), "the Git account nobody doesn't exist on this server")
	eq(t, "its line", num(chk, "issues", 0, "line"), 5)
	do(t, 409, "POST", "/projects", M{"name": "Unknown account", "compose": unknown})
	do(t, 201, "PUT", "/git/accounts/acc", M{"provider": "gitea", "name": "Dev", "url": "http://127.0.0.1:3000", "token": tok})
	do(t, 200, "PUT", "/git/accounts/acc", M{"provider": "gitea", "name": "Gitea", "url": "http://127.0.0.1:3000", "token": nil})
	eq(t, "search", str(do(t, 200, "GET", "/git/accounts/acc/repositories?search=ap", nil), "items", 0, "name"), "dev/app")
	// another account can read it too and comes first by name: the one of the address is used
	giteaDo(t, "DELETE", "/admin/users/other?purge=true", nil)
	giteaDo(t, "POST", "/admin/users", M{"username": "other", "email": "other@example.com", "password": "devpass123", "must_change_password": false})
	giteaDo(t, "PUT", "/repos/dev/app/collaborators/other", M{"permission": "read"})
	otherTok := str(giteaDo(t, "POST", "/users/other/tokens", M{"name": "t", "scopes": L{"read:repository", "read:user"}}), "sha1")
	do(t, 201, "PUT", "/git/accounts/aab", M{"provider": "gitea", "name": "Aab", "url": "http://127.0.0.1:3000", "token": otherTok})
	for i := 0; i < 50; i++ { // names are read in the background
		l := list(do(t, 200, "GET", "/git/accounts", nil), "items")
		if str(find(l, "id", "acc"), "status") == "ok" && str(find(l, "id", "aab"), "status") == "ok" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	found := wait(t, do(t, 202, "POST", "/projects/"+n+"/deploy", M{}), "succeeded")
	raw, _ := json.Marshal(do(t, 200, "GET", "/jobs/"+str(found, "id")+"/logs", nil))
	if !strings.Contains(string(raw), "with the Git account Gitea") || strings.Contains(string(raw), tok) {
		t.Errorf("log of the account found: %s", raw)
	}
	do(t, 200, "POST", "/compose/validate", M{"compose": strings.Replace(unknown, "nobody", "aaa", 1)})
	p2 := project(t, "Wrong account", strings.Replace(unknown, "nobody", "aaa", 1))
	if msg := str(wait(t, do(t, 202, "POST", "/projects/"+p2+"/deploy", M{}), "failed"), "error"); !strings.Contains(msg, "the Git account Aaa has no access") {
		t.Errorf("error: %s", msg)
	}
	for _, x := range []string{n, p2} {
		wait(t, do(t, 202, "DELETE", "/projects/"+x, nil), "succeeded")
	}
	do(t, 204, "DELETE", "/git/accounts/aaa", nil)
	do(t, 204, "DELETE", "/git/accounts/aab", nil)
	in := do(t, 200, "POST", "/git/inspect", M{"accountId": "acc", "repository": repoURL})
	eq(t, "accessible", at(in, "accessible"), true)
	eq(t, "port found", num(in, "dockerfiles", 0, "ports", 0), 80)
	eq(t, "stages", len(list(in, "dockerfiles", 0, "targets")), 2)

	p := project(t, "From Git", "")
	c := do(t, 201, "POST", "/projects/"+p+"/services", M{"deploy": true, "services": L{M{"name": "site", "auto": true, "domains": L{M{"host": "git.example.com", "port": 80, "https": false}},
		"source": M{"type": "git", "repository": repoURL, "branch": "main", "accountId": "acc", "target": "prod"}}}})
	wait(t, at(c, "job"), "succeeded")
	id := str(c, "services", 0, "id")
	eq(t, "page", second(fetch("git.example.com", "/")), "version one")
	eq(t, "account in use", str(do(t, 409, "DELETE", "/git/accounts/acc", nil), "code"), "in_use")
	do(t, 200, "GET", "/git/accounts", nil)

	// push
	sha := commit(t, "index.html", "version two")
	r := do(t, 200, "POST", "/git/push", M{"repository": "https://127.0.0.1:3000/dev/app", "branch": "other", "commit": M{"sha": sha}})
	eq(t, "other branch", len(list(r, "jobs")), 0)
	do(t, 200, "PATCH", "/services/"+id, M{"environment": L{M{"key": "NOT_YET", "value": "1"}}}) // saved, not deployed
	r = do(t, 200, "POST", "/git/push", M{"repository": "http://127.0.0.1:3000/dev/app", "branch": "main", "commit": M{"sha": sha, "message": "update", "author": "Paul"}})
	wait(t, at(r, "jobs", 0), "succeeded")
	eq(t, "new page", second(fetch("git.example.com", "/")), "version two")
	d := at(do(t, 200, "GET", "/deployments?service="+id, nil), "items", 0)
	eq(t, "commit", str(d, "commitSha"), sha)
	eq(t, "undeployed setting kept aside", num(do(t, 200, "GET", "/projects/"+p, nil), "changes"), 1)
	if e := inside(t, id, "env"); strings.Contains(e, "NOT_YET") {
		t.Error("the push deployed an unconfirmed setting")
	}
	// a failing build
	commit(t, "Dockerfile", "FROM nginx:alpine\nRUN exit 7\n")
	hk := do(t, 200, "GET", "/services/"+id+"/webhook", nil)
	eq(t, "webhook other branch", str(do(t, 200, "POST", strings.TrimPrefix(str(hk, "path"), "/v1"), M{"ref": "refs/heads/other"}), "status"), "ignored")
	w := do(t, 200, "POST", strings.TrimPrefix(str(hk, "path"), "/v1"), M{"ref": "refs/heads/main"})
	j := wait(t, M{"id": str(w, "jobId")}, "failed")
	eq(t, "still online", second(fetch("git.example.com", "/")), "version two")
	if strings.Contains(sh(t, "cat /work/core.log"), tok) || strings.Contains(str(j, "error"), tok) {
		t.Error("token visible in the logs")
	}

	// compose tracked in the repository
	commit(t, "compose.yaml", "services:\n  web:\n    image: nginx:alpine\n    environment: { A: \"1\" }\n")
	q := project(t, "Tracked", "")
	pv := do(t, 200, "POST", "/projects/"+q+"/import/preview", M{"git": M{"accountId": "acc", "repository": repoURL, "branch": "main", "path": "compose.yaml"}})
	eq(t, "service found", str(pv, "services", 0, "name"), "web")
	do(t, 201, "POST", "/projects/"+q+"/import", M{"git": M{"accountId": "acc", "repository": repoURL, "branch": "main", "path": "compose.yaml"}})
	do(t, 409, "GET", "/projects/"+q+"/git-changes", nil)
	do(t, 200, "PATCH", "/projects/"+q, M{"git": M{"accountId": "acc", "repository": repoURL, "branch": "main", "path": "compose.yaml"}})
	eq(t, "identical", len(list(do(t, 200, "GET", "/projects/"+q+"/git-changes", nil), "changes")), 0)
	commit(t, "compose.yaml", "services:\n  web:\n    image: nginx:alpine\n    environment: { A: \"2\" }\n    mem_limit: 64m\n  cache:\n    image: redis:7-alpine\n")
	g := do(t, 200, "GET", "/projects/"+q+"/git-changes", nil)
	l := list(g, "changes")
	eq(t, "differences", len(l), 3)
	it := M{}
	for _, x := range l {
		it[str(x, "id")] = "apply"
		if str(x, "key") == "mem_limit" {
			it[str(x, "id")] = "ignore"
		}
	}
	res := do(t, 200, "POST", "/projects/"+q+"/git-changes/resolve", M{"commit": str(g, "commit", "sha"), "items": it})
	eq(t, "applied", num(res, "applied"), 2)
	eq(t, "remaining", num(res, "remaining"), 0)
	y := str(do(t, 200, "GET", "/projects/"+q+"/compose", nil), "compose")
	if !strings.Contains(y, "cache:") || strings.Contains(y, "mem_limit") {
		t.Errorf("merged compose file:\n%s", y)
	}
	eq(t, "ignored difference", len(list(do(t, 200, "GET", "/projects/"+q+"/git-changes", nil), "changes")), 0)
	do(t, 200, "PATCH", "/projects/"+q, M{"git": nil})
	wait(t, do(t, 202, "DELETE", "/projects/"+p, nil), "succeeded")
	do(t, 204, "DELETE", "/git/accounts/acc", nil)
}

func second(_ int, s string) string { return strings.TrimSpace(s) }

func TestImages(t *testing.T) {
	t.Parallel()
	sh(t, "docker tag traefik/whoami:v1.10 127.0.0.1:5000/team/who:1 && docker push -q 127.0.0.1:5000/team/who:1")
	x := do(t, 200, "POST", "/images/inspect", M{"image": "127.0.0.1:5000/team/who:1"})
	eq(t, "exists", at(x, "exists"), true)
	eq(t, "name", str(x, "name"), "who")
	eq(t, "port", num(x, "ports", 0), 80)
	eq(t, "missing", at(do(t, 200, "POST", "/images/inspect", M{"image": "127.0.0.1:5000/team/who:99"}), "exists"), false)
	do(t, 201, "PUT", "/registries/loc", M{"name": "Local", "url": "127.0.0.1:5000", "username": "u", "password": "p"})
	do(t, 200, "PUT", "/registries/loc", M{"name": "Local registry", "url": "127.0.0.1:5000", "username": "u", "password": nil})
	eq(t, "test", at(do(t, 200, "POST", "/registries/test", M{"id": "loc"}), "ok"), true)
	eq(t, "wrong address", at(do(t, 200, "POST", "/registries/test", M{"url": "registry.invalid", "username": "a", "password": "b"}), "ok"), false)
	p := project(t, "Registry", "services:\n  w:\n    image: 127.0.0.1:5000/team/who:1\n")
	wait(t, do(t, 202, "POST", "/projects/"+p+"/deploy", M{"refresh": true}), "succeeded")
	eq(t, "used", str(do(t, 409, "DELETE", "/registries/loc", nil), "code"), "in_use")
	eq(t, "used by", str(find(list(do(t, 200, "GET", "/registries", nil), "items"), "id", "loc"), "usedBy", 0, "name"), "w")
	if len(list(do(t, 200, "GET", "/images/pulls", nil), "items")) == 0 {
		t.Error("no pulled image recorded")
	}
	wait(t, do(t, 202, "DELETE", "/projects/"+p, nil), "succeeded")
	do(t, 204, "DELETE", "/registries/loc", nil)
}
