package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/ids"
	"deploy-core/internal/store"

	"github.com/docker/docker/api/types/registry"
)

// --- Git accounts ---

type GitAccount struct {
	ID        string       `json:"id"`
	Provider  string       `json:"provider"` // github | gitlab | gitea
	Name      string       `json:"name"`
	URL       string       `json:"url"`
	Shared    bool         `json:"shared"`
	Status    string       `json:"status"` // unknown | ok | error | expired
	Error     string       `json:"error,omitempty"`
	ExpiresAt *time.Time   `json:"expiresAt"`
	CheckedAt *time.Time   `json:"checkedAt"`
	UsedBy    []ServiceRef `json:"usedBy"`
	CreatedAt time.Time    `json:"createdAt"`
	UpdatedAt time.Time    `json:"updatedAt"`
	token     string
	login     string // on the Git server; empty until the first check
}

const gitCols = `id, provider, name, url, token_enc, shared, expires_at, status, error, checked_at, created_at, updated_at, login`

func (e *Engine) scanGit(sc store.Scanner) (*GitAccount, error) {
	var a GitAccount
	var tok []byte
	var exp, chk sql.NullString
	var c, u string
	if err := sc.Scan(&a.ID, &a.Provider, &a.Name, &a.URL, &tok, &a.Shared, &exp, &a.Status, &a.Error, &chk, &c, &u, &a.login); err != nil {
		return nil, err
	}
	var err error
	a.token, err = e.unseal(tok)
	a.ExpiresAt, a.CheckedAt, a.CreatedAt, a.UpdatedAt, a.UsedBy = store.TimePtr(exp), store.TimePtr(chk), store.Time(c), store.Time(u), []ServiceRef{}
	if a.ExpiresAt != nil && time.Now().After(*a.ExpiresAt) {
		a.Status = "expired"
	}
	return &a, err
}

func (e *Engine) gitAccount(ctx context.Context, id string) (*GitAccount, error) {
	a, err := store.Get(ctx, e.St.DB, e.scanGit, `SELECT `+gitCols+` FROM git_accounts WHERE id = ?`, id)
	return a, nf(err, "Git account")
}

func (e *Engine) GitAccounts(ctx context.Context) ([]*GitAccount, error) {
	list, err := store.Query(ctx, e.St.DB, e.scanGit, `SELECT `+gitCols+` FROM git_accounts ORDER BY shared, name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		for _, n := range p.File.ServiceNames() {
			if s, r := p.Specs[n], p.Row(n); s != nil && r != nil && s.Build != nil {
				for _, a := range list {
					if a.ID == s.Deploy.GitAccount {
						a.UsedBy = append(a.UsedBy, ServiceRef{r.ID, n})
					}
				}
			}
		}
	}
	return list, nil
}

type GitAccountIn struct {
	Provider  string     `json:"provider"`
	Name      string     `json:"name"`
	URL       string     `json:"url"`
	Token     *string    `json:"token"` // null: keep the stored one
	Shared    bool       `json:"shared"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

func (e *Engine) PutGitAccount(ctx context.Context, id string, in GitAccountIn) (*GitAccount, bool, error) {
	if !ids.Shared.MatchString(id) {
		return nil, false, apierr.BadField("id", "invalid ID")
	}
	def := map[string]string{"github": "https://github.com", "gitlab": "https://gitlab.com", "gitea": ""}
	d, ok := def[in.Provider]
	if !ok {
		return nil, false, apierr.BadField("provider", "github, gitlab or gitea")
	}
	if in.URL == "" {
		in.URL = d
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(in.URL), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return nil, false, apierr.BadField("url", "invalid address (example: https://gitlab.example.com)")
	}
	old, err := e.gitAccount(ctx, id)
	created := err != nil
	var ae *apierr.Error
	if err != nil && !errors.As(err, &ae) {
		return nil, false, err
	}
	tok := ""
	if in.Token != nil {
		tok = strings.TrimSpace(*in.Token)
	} else if !created {
		if old.URL != u.String() { // the token would go to another server
			return nil, false, apierr.BadField("token", "the address changed: enter the token again")
		}
		tok = old.token
	}
	if tok == "" {
		return nil, false, apierr.BadField("token", "missing token")
	}
	if in.Name = strings.TrimSpace(in.Name); in.Name == "" {
		in.Name = u.Host
	}
	now := store.TS(store.Now())
	if err := e.St.Exec(ctx, `INSERT INTO git_accounts (id, provider, name, url, token_enc, shared, expires_at, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET provider = excluded.provider, name = excluded.name, url = excluded.url, token_enc = excluded.token_enc, shared = excluded.shared,
		expires_at = excluded.expires_at, status = CASE WHEN status = 'ok' THEN 'ok' ELSE 'unknown' END, error = '', updated_at = excluded.updated_at`,
		id, in.Provider, in.Name, u.String(), e.seal(tok), in.Shared, store.TSPtr(in.ExpiresAt), now, now); err != nil {
		return nil, false, err
	}
	if created { // the regular renewal of a token does not fill the journal
		e.Emit(ctx, Event{Type: "git.account_saved", Message: "Git account " + in.Name + " connected"})
	}
	go e.checkGitAccount(id)
	a, err := e.gitAccount(ctx, id)
	return a, created, err
}

func (e *Engine) DeleteGitAccount(ctx context.Context, id string) error {
	list, err := e.GitAccounts(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(a *GitAccount) bool { return a.ID == id })
	if i < 0 {
		return apierr.NotFound("Git account")
	}
	if u := list[i].UsedBy; len(u) > 0 {
		return inUse("account", u, refName)
	}
	if err := e.St.Exec(ctx, `DELETE FROM git_accounts WHERE id = ?`, id); err != nil {
		return err
	}
	e.Emit(ctx, Event{Type: "git.account_deleted", Message: "Git account " + list[i].Name + " removed"})
	return nil
}

func (a *GitAccount) apiBase() string {
	switch a.Provider {
	case "github":
		if a.URL == "https://github.com" {
			return "https://api.github.com"
		}
		return a.URL + "/api/v3"
	case "gitlab":
		return a.URL + "/api/v4"
	}
	return a.URL + "/api/v1"
}

func (a *GitAccount) get(ctx context.Context, path string, v any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", a.apiBase()+path, nil)
	if err != nil {
		return nil, err
	}
	scheme := "Bearer "
	if a.Provider == "gitea" {
		scheme = "token "
	}
	req.Header.Set("Authorization", scheme+a.token)
	req.Header.Set("User-Agent", "deploy")
	resp, err := regHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s unreachable", a.URL)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	switch {
	case resp.StatusCode == 401:
		return resp.Header, fmt.Errorf("token rejected or expired")
	case resp.StatusCode == 403:
		return resp.Header, fmt.Errorf("insufficient permissions for this token")
	case resp.StatusCode >= 300:
		return resp.Header, fmt.Errorf("%s responds %d", a.URL, resp.StatusCode)
	}
	return resp.Header, json.Unmarshal(b, v)
}

// installation: token of a GitHub App (it does not represent a person).
func (a *GitAccount) installation() bool { return strings.HasPrefix(a.token, "ghs_") }

func (e *Engine) checkGitAccount(id string) {
	ctx, cancel := detached(30 * time.Second)
	defer cancel()
	a, err := e.gitAccount(ctx, id)
	if err != nil {
		return
	}
	type user struct {
		Login    string `json:"login"`
		Username string `json:"username"` // GitLab
	}
	var me struct {
		user
		Repositories []struct {
			Owner user `json:"owner"`
		} `json:"repositories"`
	}
	p := "/user"
	if a.installation() {
		p = "/installation/repositories?per_page=1"
	}
	h, err := a.get(ctx, p, &me)
	st, msg, exp, login := "ok", "", a.ExpiresAt, a.login
	if me.Login != "" {
		login = me.Login
	} else if me.Username != "" {
		login = me.Username
	} else if len(me.Repositories) > 0 {
		login = me.Repositories[0].Owner.Login
	}
	if err != nil {
		st, msg = "error", err.Error()
		if a.Status == "ok" {
			e.Emit(ctx, Event{Type: "git.account_error", Severity: "error", Message: "The Git account " + a.Name + " is no longer responding"}, map[string]any{"accountId": id, "error": msg})
		}
	} else if v := h.Get("github-authentication-token-expiration"); v != "" {
		for _, l := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
			if t, err := time.Parse(l, v); err == nil {
				exp = &t
				break
			}
		}
	} else if a.Provider == "gitlab" {
		var t struct {
			ExpiresAt string `json:"expires_at"`
		}
		if _, err := a.get(ctx, "/personal_access_tokens/self", &t); err == nil {
			if d, err := time.Parse("2006-01-02", t.ExpiresAt); err == nil {
				exp = &d
			}
		}
	}
	_ = e.St.Exec(ctx, `UPDATE git_accounts SET status = ?, error = ?, checked_at = ?, expires_at = ?, login = ? WHERE id = ?`, st, msg, store.TS(store.Now()), store.TSPtr(exp), login, id)
}

type Repository struct {
	Name          string     `json:"name"` // account/project
	URL           string     `json:"url"`
	Private       bool       `json:"private"`
	DefaultBranch string     `json:"defaultBranch"`
	Description   string     `json:"description"`
	UpdatedAt     *time.Time `json:"updatedAt"`
}

func (e *Engine) Repositories(ctx context.Context, id, search string, limit int) ([]Repository, error) {
	a, err := e.gitAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	fail := func(err error) error { return apierr.New(502, "git_error", "%s", err) }
	out := []Repository{}
	match := func(n string) bool { return strings.Contains(strings.ToLower(n), strings.ToLower(search)) }
	if a.Provider == "gitlab" {
		var l []struct {
			Path        string     `json:"path_with_namespace"`
			URL         string     `json:"http_url_to_repo"`
			Visibility  string     `json:"visibility"`
			Branch      string     `json:"default_branch"`
			Description string     `json:"description"`
			At          *time.Time `json:"last_activity_at"`
		}
		q := url.Values{"membership": {"true"}, "order_by": {"last_activity_at"}, "per_page": {strconv.Itoa(min(limit, 100))}, "search": {search}, "search_namespaces": {"true"}}
		if _, err := a.get(ctx, "/projects?"+q.Encode(), &l); err != nil {
			return nil, fail(err)
		}
		for _, r := range l {
			out = append(out, Repository{r.Path, r.URL, r.Visibility != "public", r.Branch, r.Description, r.At})
		}
		return out, nil
	}
	type repo struct {
		Name        string     `json:"full_name"`
		URL         string     `json:"clone_url"`
		Private     bool       `json:"private"`
		Branch      string     `json:"default_branch"`
		Description string     `json:"description"`
		Pushed      *time.Time `json:"pushed_at"`
		Updated     *time.Time `json:"updated_at"`
	}
	for page := 1; page <= 10 && len(out) < limit; page++ {
		var l []repo
		var err error
		switch {
		case a.Provider == "gitea":
			_, err = a.get(ctx, fmt.Sprintf("/user/repos?limit=50&page=%d", page), &l)
		case a.installation():
			var w struct {
				Repositories []repo `json:"repositories"`
			}
			_, err = a.get(ctx, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), &w)
			l = w.Repositories
		default:
			_, err = a.get(ctx, fmt.Sprintf("/user/repos?per_page=100&sort=pushed&page=%d", page), &l)
		}
		if err != nil {
			return nil, fail(err)
		}
		if len(l) == 0 {
			break
		}
		for _, r := range l {
			at := r.Pushed
			if at == nil {
				at = r.Updated
			}
			if match(r.Name) {
				out = append(out, Repository{r.Name, r.URL, r.Private, r.Branch, r.Description, at})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Repository) int {
		if a.UpdatedAt == nil || b.UpdatedAt == nil {
			return 0
		}
		return b.UpdatedAt.Compare(*a.UpdatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// --- Git command ---

// baseEnv: what launched commands receive from the environment of Deploy, nothing else.
func baseEnv(more ...string) []string {
	env := []string{}
	for _, k := range append(more, "PATH", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR") {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func (a *GitAccount) origin() string { return origin(a.URL) }

// serves: the repository is on the server of this account.
func (a *GitAccount) serves(repo string) bool {
	return origin(repo) != "" && origin(repo) == a.origin()
}

func origin(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// gitEnv: no prompt, no other protocol, machine settings ignored. The token goes
// through the environment: it appears neither in the arguments nor on disk.
func gitEnv(repo string, a *GitAccount) []string {
	env := append(baseEnv(), "HOME=/nonexistent", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https:http", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "LC_ALL=C")
	if a == nil {
		return env
	}
	// The token is only sent to the server of the account.
	if !a.serves(repo) {
		return env
	}
	user := "oauth2"
	if a.Provider == "github" {
		user = "x-access-token"
	}
	h := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+a.token))
	return append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http."+a.origin()+"/.extraHeader", "GIT_CONFIG_VALUE_0="+h)
}

// limited keeps the output of a command without letting it fill the memory.
type limited struct {
	buf  bytes.Buffer // not embedded: its ReadFrom method would bypass the limit
	full bool
}

func (b *limited) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 16<<20 {
		b.full = true
		return 0, io.ErrShortWrite
	}
	return b.buf.Write(p)
}

func git(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	cmd.WaitDelay = 5 * time.Second
	var out, errb limited
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if out.full {
			return "", fmt.Errorf("file or repository too large")
		}
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("git is not installed on the server")
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", gitError(errb.buf.String())
	}
	return out.buf.String(), nil
}

var errNoAccess = errors.New("repository not found or access denied")

func gitError(s string) error {
	l := strings.ToLower(s)
	switch {
	case strings.Contains(l, "remote branch") && strings.Contains(l, "not found"):
		return fmt.Errorf("this branch doesn't exist in the repository")
	case strings.Contains(l, "authentication failed"), strings.Contains(l, "could not read username"), strings.Contains(l, "not found"), strings.Contains(l, "403"):
		return errNoAccess
	case strings.Contains(l, "could not resolve host"), strings.Contains(l, "failed to connect"), strings.Contains(l, "couldn't connect"), strings.Contains(l, "timed out"):
		return fmt.Errorf("Git server unreachable")
	}
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return fmt.Errorf("git: %s", short(lines[len(lines)-1], 300))
}

func (e *Engine) accountOrNil(ctx context.Context, id string) (*GitAccount, error) {
	if id == "" {
		return nil, nil
	}
	a, err := e.gitAccount(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("the Git account used no longer exists on this server")
	}
	return a, nil
}

// repoAccount gives the account that reads a repository: the one of the settings, otherwise the one
// whose name is in the address, otherwise none if it is public, otherwise any account that has access to it.
func (e *Engine) repoAccount(ctx context.Context, repo, id string) (*GitAccount, error) {
	reads := func(a *GitAccount) error {
		_, err := git(ctx, gitEnv(repo, a), "ls-remote", "--", repo, "HEAD")
		return err
	}
	if id != "" {
		a, err := e.accountOrNil(ctx, id)
		if err != nil {
			return nil, err
		}
		if err = reads(a); errors.Is(err, errNoAccess) {
			err = fmt.Errorf("repository not found, or the Git account %s has no access to it", a.Name)
		}
		return a, err
	}
	list, err := store.Query(ctx, e.St.DB, e.scanGit, `SELECT `+gitCols+` FROM git_accounts ORDER BY shared, name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	list = candidates(list, repo)
	for _, a := range list {
		if err := reads(a); !errors.Is(err, errNoAccess) {
			return a, err
		}
	}
	if len(list) == 1 { // only the public access
		return nil, fmt.Errorf("repository not found, or private: no Git account is connected for %s", strings.TrimPrefix(strings.TrimPrefix(origin(repo), "https://"), "http://"))
	}
	return nil, fmt.Errorf("repository not found, or none of the connected Git accounts has access to it")
}

// candidates sorts what can read a repository: the accounts named in its address, public access (nil), the other accounts of this server.
func candidates(list []*GitAccount, repo string) []*GitAccount {
	owner, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(repo, origin(repo)), "/"), "/")
	first, others := []*GitAccount{}, []*GitAccount{nil}
	for _, a := range list {
		switch {
		case !a.serves(repo):
		case owner != "" && (strings.EqualFold(owner, a.login) || strings.EqualFold(owner, a.Name)):
			first = append(first, a)
		default:
			others = append(others, a)
		}
	}
	return append(first, others...)
}

func (e *Engine) tmpDir(prefix string) (string, error) {
	base := filepath.Join(e.Opts.DataDir, "tmp")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(base, prefix)
}

type Commit struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Author  string `json:"author"`
}

func headCommit(ctx context.Context, env []string, dir string) (Commit, error) {
	out, err := git(ctx, env, "-C", dir, "log", "-1", "--format=%H%n%an%n%s")
	l := strings.SplitN(strings.TrimSpace(out), "\n", 3)
	for len(l) < 3 {
		l = append(l, "")
	}
	return Commit{l[0], l[2], l[1]}, err
}

// --- Build ---

func (e *Engine) build(ctx context.Context, j *JobRun, p *Project, u *unit) (string, error) {
	b, d, name := u.spec.Build, u.dep, u.row.Name
	acc, err := e.repoAccount(ctx, b.Repository, u.spec.Deploy.GitAccount)
	if err != nil {
		return "", err
	}
	if acc != nil && u.spec.Deploy.GitAccount == "" {
		j.Info(name, "Reading the repository with the Git account %s", acc.Name)
	}
	dir, err := e.tmpDir("build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	src, env := filepath.Join(dir, "src"), gitEnv(b.Repository, acc)
	args := []string{"clone", "--quiet", "--depth", "1", "--single-branch", "--recurse-submodules", "--shallow-submodules"}
	label := "the default branch"
	if b.Branch != "" {
		args, label = append(args, "--branch", b.Branch), b.Branch
	}
	j.Info(name, "Fetching %s (%s)", b.Repository, label)
	d.Repository, d.Branch = b.Repository, b.Branch
	if _, err := git(ctx, env, append(args, "--", b.Repository, src)...); err != nil {
		return "", err
	}
	c, err := headCommit(ctx, env, src)
	if err != nil {
		return "", err
	}
	d.CommitSHA, d.CommitMessage, d.CommitAuthor = c.SHA, c.Message, c.Author
	if d.Branch == "" {
		out, _ := git(ctx, env, "-C", src, "rev-parse", "--abbrev-ref", "HEAD")
		d.Branch = strings.TrimSpace(out)
	}
	e.saveDeployment(d)
	j.Info(name, "Commit %s: %s", short(c.SHA, 7), c.Message)

	// A symbolic link of the repository must not lead out of the folder.
	root, err := filepath.EvalSymlinks(src)
	if err != nil {
		return "", err
	}
	inside := func(p string) (string, error) {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			return "", err
		}
		if r != root && !strings.HasPrefix(r, root+string(filepath.Separator)) {
			return "", fmt.Errorf("path outside the repository")
		}
		return r, nil
	}
	ctxDir, err := inside(filepath.Join(src, filepath.FromSlash(b.Directory)))
	if err != nil {
		return "", fmt.Errorf("folder %s not found in the repository", b.Directory)
	}
	file, err := inside(filepath.Join(ctxDir, filepath.FromSlash(b.Dockerfile)))
	if err != nil {
		return "", fmt.Errorf("%s not found in the repository", path.Join(b.Directory, b.Dockerfile))
	}
	_ = os.RemoveAll(filepath.Join(src, ".git"))
	tag := Slug(p.Name) + "-" + Slug(name) + ":" + short(c.SHA, 7)
	regs, err := e.registries(ctx)
	if err != nil {
		return "", err
	}
	auths := map[string]registry.AuthConfig{}
	for i := len(regs) - 1; i >= 0; i-- { // those of the server last: they win
		host := strings.SplitN(regs[i].URL, "/", 2)[0]
		if host == "docker.io" {
			host = hubAuth
		}
		if regs[i].Username != "" {
			auths[host] = registry.AuthConfig{Username: regs[i].Username, Password: regs[i].password, ServerAddress: host}
		}
	}
	labels := e.Docker.Labels("image", dockerx.LabelProject, p.ID, dockerx.LabelService, u.row.ID)
	j.Info(name, "Building %s", tag)
	logf := func(l string) {
		if l = cleanLine(l); strings.TrimSpace(l) != "" {
			j.Info(name, "%s", l)
		}
	}
	if e.hasBuildx(ctx) {
		err = e.buildCLI(ctx, dir, ctxDir, file, tag, b, labels, auths, logf)
	} else {
		rel, _ := filepath.Rel(ctxDir, file)
		if strings.HasPrefix(rel, "..") {
			return "", fmt.Errorf("the Dockerfile must be in the build folder (or install docker-buildx)")
		}
		tarball := tarDir(ctxDir)
		defer tarball.Close()
		err = e.Docker.Build(ctx, tarball, dockerx.BuildOptions{Dockerfile: filepath.ToSlash(rel), Tag: tag, Target: b.Target, Args: b.Args, Labels: labels, Auths: auths}, logf)
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("build failed: %w", err)
	}
	img := e.Docker.Image(ctx, tag)
	if img == nil {
		return "", fmt.Errorf("image %s not found after the build", tag)
	}
	d.Image, d.imageID = tag, img.ID
	return img.ID, nil
}

func (e *Engine) hasBuildx(ctx context.Context) bool {
	return exec.CommandContext(ctx, "docker", "buildx", "version").Run() == nil
}

var buildErrRe = regexp.MustCompile(`^(#\d+ )?ERROR: `)

func (e *Engine) buildCLI(ctx context.Context, tmp, dir, file, tag string, b *compose.Build, labels map[string]string, auths map[string]registry.AuthConfig, logf func(string)) error {
	// Temporary Docker configuration: only the credentials needed.
	conf := filepath.Join(tmp, "docker")
	if err := os.MkdirAll(conf, 0o700); err != nil {
		return err
	}
	a := map[string]map[string]string{}
	for h, x := range auths {
		a[h] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(x.Username + ":" + x.Password))}
	}
	if err := os.WriteFile(filepath.Join(conf, "config.json"), []byte(store.JSON(map[string]any{"auths": a})), 0o600); err != nil {
		return err
	}
	orig := os.Getenv("DOCKER_CONFIG")
	if orig == "" {
		h, _ := os.UserHomeDir()
		orig = filepath.Join(h, ".docker")
	}
	if _, err := os.Stat(filepath.Join(orig, "cli-plugins")); err == nil {
		_ = os.Symlink(filepath.Join(orig, "cli-plugins"), filepath.Join(conf, "cli-plugins"))
	}
	args := []string{"buildx", "build", "--load", "--progress", "plain", "--pull", "-t", tag, "-f", file}
	for k, v := range labels {
		args = append(args, "--label", k+"="+v)
	}
	if b.Target != "" {
		args = append(args, "--target", b.Target)
	}
	// Nothing coming from the project enters the environment: LD_PRELOAD or PATH would
	// apply to the docker command itself.
	for k, v := range b.Args {
		args = append(args, "--build-arg", k+"="+v)
	}
	// buildx would run git in the cloned files, whose configuration is not safe.
	env := append(baseEnv("HOME", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "SSH_AUTH_SOCK"),
		"DOCKER_CONFIG="+conf, "DOCKER_HOST="+e.Docker.Raw().DaemonHost(), "BUILDX_GIT_INFO=false", "GIT_DIR=/nonexistent")
	cmd := exec.CommandContext(ctx, "docker", append(args, dir)...)
	cmd.Env, cmd.WaitDelay = env, 5*time.Second
	last := ""
	out := dockerx.NewLineWriter(func(l string) {
		logf(l)
		if strings.Contains(l, "ERROR") || strings.HasPrefix(l, "error") {
			last = l
		}
	})
	cmd.Stdout, cmd.Stderr = out, out // the same one: a single goroutine writes to it
	err := cmd.Run()
	out.Flush()
	if err != nil && last != "" {
		return errors.New(short(buildErrRe.ReplaceAllString(last, ""), 400))
	}
	return err
}

// --- Repository analysis ---

type DockerfileInfo struct {
	Path       string   `json:"path"`      // api/Dockerfile
	Directory  string   `json:"directory"` // api
	Dockerfile string   `json:"dockerfile"`
	Targets    []string `json:"targets"`
	Ports      []int    `json:"ports"`
}

type ComposeInfo struct {
	Path     string   `json:"path"`
	Services []string `json:"services"`
	Error    string   `json:"error,omitempty"`
}

type RepoInspect struct {
	Repository    string           `json:"repository"`
	Accessible    bool             `json:"accessible"`
	Message       string           `json:"message"`
	Name          string           `json:"name"`
	DefaultBranch string           `json:"defaultBranch"`
	Branch        string           `json:"branch"`
	Branches      []string         `json:"branches"`
	Commit        *Commit          `json:"commit"`
	Dockerfiles   []DockerfileInfo `json:"dockerfiles"`
	ComposeFiles  []ComposeInfo    `json:"composeFiles"`
}

var composeRe = regexp.MustCompile(`(^|/)(docker-)?compose([.-][a-zA-Z0-9_-]+)?\.ya?ml$`)

func cleanRepo(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "://") && strings.Count(s, "/") >= 2 && !strings.HasPrefix(s, "git@") {
		s = "https://" + s
	}
	r, _, _, ok := compose.SplitGitContext(s)
	if !ok {
		return "", apierr.BadField("repository", "invalid repository address (https://…)")
	}
	return strings.TrimRight(r, "/"), nil
}

func (e *Engine) InspectRepo(ctx context.Context, accountID, repo, branch string) (*RepoInspect, error) {
	repo, err := cleanRepo(repo)
	if err != nil {
		return nil, err
	}
	var acc *GitAccount
	if accountID != "" {
		if acc, err = e.gitAccount(ctx, accountID); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out := &RepoInspect{Repository: repo, Name: Slug(strings.TrimSuffix(path.Base(repo), ".git")), Branches: []string{}, Dockerfiles: []DockerfileInfo{}, ComposeFiles: []ComposeInfo{}}
	env := gitEnv(repo, acc)
	refs, err := git(ctx, env, "ls-remote", "--symref", "--", repo, "HEAD", "refs/heads/*")
	if err != nil {
		out.Message = err.Error()
		return out, nil
	}
	out.Accessible = true
	for _, l := range strings.Split(refs, "\n") {
		if r, ok := strings.CutPrefix(l, "ref: refs/heads/"); ok {
			out.DefaultBranch, _, _ = strings.Cut(r, "\t")
		} else if _, b, ok := strings.Cut(l, "\trefs/heads/"); ok {
			out.Branches = append(out.Branches, b)
		}
	}
	if len(out.Branches) == 0 {
		out.Message = "the repository is empty"
		return out, nil
	}
	if out.Branch = branch; branch == "" {
		out.Branch = out.DefaultBranch
	}
	if !slices.Contains(out.Branches, out.Branch) {
		out.Message = "this branch doesn't exist in the repository"
		return out, nil
	}
	r, err := e.openRepo(ctx, repo, out.Branch, acc)
	if err != nil {
		out.Message = err.Error()
		return out, nil
	}
	defer r.close()
	out.Commit = &r.commit
	for _, f := range r.files {
		base := path.Base(f)
		if strings.Count(f, "/") > 5 || strings.Contains(f, "node_modules/") {
			continue
		}
		if len(out.Dockerfiles) < 30 && (base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") && !strings.HasSuffix(base, ".dockerignore") || strings.HasSuffix(base, ".Dockerfile")) {
			d := DockerfileInfo{Path: f, Directory: strings.TrimSuffix(path.Dir(f), "."), Dockerfile: base, Targets: []string{}, Ports: []int{}}
			if t, err := r.read(ctx, f); err == nil {
				d.Targets, d.Ports = parseDockerfile(t)
			}
			out.Dockerfiles = append(out.Dockerfiles, d)
		}
		if len(out.ComposeFiles) < 10 && composeRe.MatchString(f) {
			c := ComposeInfo{Path: f, Services: []string{}}
			if t, err := r.read(ctx, f); err != nil {
				c.Error = err.Error()
			} else if cf, iss := compose.Parse(t); cf == nil {
				c.Error = iss[0].Message
			} else {
				c.Services = cf.ServiceNames()
			}
			out.ComposeFiles = append(out.ComposeFiles, c)
		}
	}
	return out, nil
}

// repoView = repository cloned without its files (downloaded on read).
type repoView struct {
	dir    string
	env    []string
	commit Commit
	files  []string
}

func (e *Engine) openRepo(ctx context.Context, repo, branch string, acc *GitAccount) (*repoView, error) {
	dir, err := e.tmpDir("git-")
	if err != nil {
		return nil, err
	}
	r := &repoView{dir: dir, env: gitEnv(repo, acc)}
	args := []string{"clone", "--quiet", "--depth", "1", "--single-branch", "--no-checkout", "--filter=blob:none"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	if _, err = git(ctx, r.env, append(args, "--", repo, dir)...); err == nil {
		if r.commit, err = headCommit(ctx, r.env, dir); err == nil {
			var out string
			out, err = git(ctx, r.env, "-C", dir, "ls-tree", "-r", "-z", "--name-only", "HEAD")
			r.files = strings.Split(strings.TrimRight(out, "\x00"), "\x00")
		}
	}
	if err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

func (r *repoView) read(ctx context.Context, file string) (string, error) {
	if !slices.Contains(r.files, file) {
		return "", fmt.Errorf("%s not found in the repository", file)
	}
	return git(ctx, r.env, "-C", r.dir, "show", "HEAD:"+file)
}

func (r *repoView) close() { _ = os.RemoveAll(r.dir) }

var fromRe = regexp.MustCompile(`(?i)^\s*FROM\s+.*\s+AS\s+([A-Za-z0-9_.-]+)\s*$`)

func parseDockerfile(s string) ([]string, []int) {
	targets, ports := []string{}, []int{}
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimRight(l, "\r")
		if m := fromRe.FindStringSubmatch(l); m != nil {
			targets = append(targets, m[1])
		}
		if f := strings.Fields(l); len(f) > 1 && strings.EqualFold(f[0], "EXPOSE") {
			for _, x := range f[1:] {
				if n, err := strconv.Atoi(strings.SplitN(x, "/", 2)[0]); err == nil && !slices.Contains(ports, n) {
					ports = append(ports, n)
				}
			}
		}
	}
	return targets, ports
}

// --- Pushes and webhooks ---

type Push struct {
	Repository    string `json:"repository"`
	Branch        string `json:"branch"`
	DefaultBranch string `json:"defaultBranch"`
	Commit        Commit `json:"commit"`
}

type PushResult struct {
	Jobs     []*Job   `json:"jobs"`
	Projects []string `json:"checkedProjectIds"` // projects whose compose file follows this repository
}

// sameRepo compares two addresses regardless of protocol, .git and case.
func sameRepo(a, b string) bool {
	n := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		if r, ok := strings.CutPrefix(s, "git@"); ok {
			s = strings.Replace(r, ":", "/", 1)
		}
		if _, r, ok := strings.Cut(s, "://"); ok {
			s = r
		}
		if i := strings.LastIndex(strings.SplitN(s, "/", 2)[0], "@"); i >= 0 {
			s = s[i+1:]
		}
		return strings.TrimSuffix(strings.TrimRight(s, "/"), ".git")
	}
	return n(a) == n(b)
}

func branchMatch(want string, p Push) bool {
	return want == p.Branch || want == "" && (p.DefaultBranch == "" || p.DefaultBranch == p.Branch)
}

// GitPush redeploys the services that follow this repository and branch.
func (e *Engine) GitPush(ctx context.Context, in Push) (*PushResult, error) {
	if in.Repository == "" {
		return nil, apierr.BadField("repository", "missing repository")
	}
	in.Branch = strings.TrimPrefix(in.Branch, "refs/heads/")
	if in.Branch == "" {
		return nil, apierr.BadField("branch", "missing branch")
	}
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	if in.Commit.Author != "" && Actor(ctx) == "" {
		ctx = WithActor(ctx, in.Commit.Author)
	}
	out := &PushResult{Jobs: []*Job{}, Projects: []string{}}
	for _, p := range projects {
		if p.Git != nil && sameRepo(p.Git.Repository, in.Repository) && branchMatch(p.Git.Branch, in) {
			out.Projects = append(out.Projects, p.ID)
			go e.checkGitLinkChanges(p.ID)
		}
		list := []string{}
		for _, r := range p.Rows {
			saved := p.Specs[r.Name]
			if r.Removed || r.Stopped || !r.Deployed() || saved == nil || !saved.Deploy.Auto {
				continue
			}
			_, s := p.deployedFile(r)
			if s != nil && s.Build != nil && sameRepo(s.Build.Repository, in.Repository) && branchMatch(s.Build.Branch, in) && !e.queued(r.ID) {
				list = append(list, r.ID)
			}
		}
		if len(list) == 0 {
			continue
		}
		job, err := e.Deploy(ctx, DeployRequest{ProjectID: p.ID, ServiceIDs: list, Trigger: "push", InServiceConfig: true, Queue: true})
		if err != nil {
			return nil, err
		}
		out.Jobs = append(out.Jobs, job)
	}
	return out, nil
}

// queued: a deployment is already waiting for its turn, it will take the latest code.
func (e *Engine) queued(serviceID string) bool {
	return slices.ContainsFunc(e.activeJobs(), func(j Job) bool {
		return j.Status == StQueued && j.Type == "deploy" && slices.Contains(j.ServiceIDs, serviceID)
	})
}

type HookResult struct {
	Status string `json:"status"` // queued | ignored
	Reason string `json:"reason,omitempty"`
	JobID  string `json:"jobId,omitempty"`
}

// HookService returns the service a webhook token belongs to.
func (e *Engine) HookService(ctx context.Context, token string) (*Project, *ServiceRow, error) {
	var id string
	if err := e.St.DB.QueryRowContext(ctx, `SELECT id FROM services WHERE hook_token = ? AND removed = 0`, token).Scan(&id); err != nil {
		return nil, nil, apierr.NotFound("webhook")
	}
	return e.Service(ctx, id)
}

// Hook: deployment webhook of a service.
func (e *Engine) Hook(ctx context.Context, p *Project, r *ServiceRow, body []byte) (*HookResult, error) {
	var in struct { // GitHub, GitLab or Gitea push
		Ref  string `json:"ref"`
		Repo struct {
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
	}
	_ = json.Unmarshal(body, &in)
	s := p.Specs[r.Name]
	if r.Deployed() {
		_, s = p.deployedFile(r)
	}
	if in.Ref != "" && s != nil && s.Build != nil {
		b, ok := strings.CutPrefix(in.Ref, "refs/heads/")
		if !ok || !branchMatch(s.Build.Branch, Push{Branch: b, DefaultBranch: in.Repo.DefaultBranch}) {
			return &HookResult{Status: "ignored", Reason: "other branch"}, nil
		}
	}
	if r.Stopped {
		return &HookResult{Status: "ignored", Reason: "service stopped"}, nil
	}
	if e.queued(r.ID) {
		return &HookResult{Status: "ignored", Reason: "a deployment is already waiting"}, nil
	}
	job, err := e.Deploy(ctx, DeployRequest{ProjectID: p.ID, ServiceIDs: []string{r.ID}, Trigger: "webhook", InServiceConfig: true, Queue: true})
	if err != nil {
		return nil, err
	}
	return &HookResult{Status: "queued", JobID: job.ID}, nil
}

func (e *Engine) RotateHook(ctx context.Context, id string) (string, error) {
	_, r, err := e.Service(ctx, id)
	if err != nil {
		return "", err
	}
	t := ids.Token(24)
	if err := e.St.Exec(ctx, `UPDATE services SET hook_token = ? WHERE id = ?`, t, id); err != nil {
		return "", err
	}
	e.Emit(ctx, Event{Type: "service.webhook_rotated", ProjectID: r.ProjectID, ServiceID: id, Message: "Webhook of " + r.Name + " renewed"})
	return t, nil
}
