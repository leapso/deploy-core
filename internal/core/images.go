package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/ids"
	"deploy-core/internal/store"

	"github.com/distribution/reference"
)

// ImageUpdate = a more recent image exists under the same tag.
type ImageUpdate struct {
	Image     string    `json:"image"`
	Digest    string    `json:"digest"`
	CheckedAt time.Time `json:"checkedAt"`
}

// --- Registries ---

type Quota struct {
	Limit     int `json:"limit"`
	Remaining int `json:"remaining"`
	Hours     int `json:"windowHours"`
}

type Registry struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	URL       string       `json:"url"` // ghcr.io, registry.example.com/team
	Username  string       `json:"username"`
	Shared    bool         `json:"shared"`
	Active    bool         `json:"active"` // false: a registry of this server has the same address and takes precedence
	Status    string       `json:"status"` // unknown | ok | error | expired
	Error     string       `json:"error,omitempty"`
	ExpiresAt *time.Time   `json:"expiresAt"`
	CheckedAt *time.Time   `json:"checkedAt"`
	Quota     *Quota       `json:"quota"`
	UsedBy    []ServiceRef `json:"usedBy"`
	CreatedAt time.Time    `json:"createdAt"`
	UpdatedAt time.Time    `json:"updatedAt"`
	password  string
}

// normalizeRegistry: "https://index.docker.io/v1/" → "docker.io".
func normalizeRegistry(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	s = strings.Trim(s, "/")
	switch strings.SplitN(s, "/", 2)[0] {
	case "index.docker.io", "registry-1.docker.io", "hub.docker.com", "registry.hub.docker.com":
		s = "docker.io"
	}
	u, err := url.Parse("https://" + s)
	return s, err == nil && u.Host != "" && u.User == nil && u.RawQuery == "" && !strings.ContainsAny(s, " \t@")
}

const registryCols = `id, name, url, username, password_enc, shared, expires_at, status, error, checked_at, quota_json, created_at, updated_at`

func (e *Engine) scanRegistry(sc store.Scanner) (*Registry, error) {
	var r Registry
	var pw []byte
	var exp, chk sql.NullString
	var quota, c, u string
	if err := sc.Scan(&r.ID, &r.Name, &r.URL, &r.Username, &pw, &r.Shared, &exp, &r.Status, &r.Error, &chk, &quota, &c, &u); err != nil {
		return nil, err
	}
	var err error
	r.password, err = e.unseal(pw)
	r.ExpiresAt, r.CheckedAt, r.CreatedAt, r.UpdatedAt, r.UsedBy = store.TimePtr(exp), store.TimePtr(chk), store.Time(c), store.Time(u), []ServiceRef{}
	if quota != "" {
		q := fromJSON[Quota](quota)
		r.Quota = &q
	}
	if r.ExpiresAt != nil && time.Now().After(*r.ExpiresAt) {
		r.Status = "expired"
	}
	return &r, err
}

func (e *Engine) registries(ctx context.Context) ([]*Registry, error) {
	return store.Query(ctx, e.St.DB, e.scanRegistry, `SELECT `+registryCols+` FROM registries ORDER BY shared, name COLLATE NOCASE`)
}

// registryFor picks the credentials of an image: most specific address first; for the
// same address, the registry of the server goes before the shared one.
func registryFor(list []*Registry, image string) *Registry {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return nil
	}
	full := reference.Domain(named) + "/" + reference.Path(named)
	var best *Registry
	for _, r := range list {
		if full != r.URL && !strings.HasPrefix(full, r.URL+"/") {
			continue
		}
		if best == nil || len(r.URL) > len(best.URL) || len(r.URL) == len(best.URL) && best.Shared && !r.Shared {
			best = r
		}
	}
	return best
}

func (e *Engine) Registries(ctx context.Context) ([]*Registry, error) {
	list, err := e.registries(ctx)
	if err != nil {
		return nil, err
	}
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range list {
		r.Active = !slices.ContainsFunc(list, func(o *Registry) bool { return o != r && o.URL == r.URL && !o.Shared && r.Shared })
	}
	for _, p := range projects {
		for _, n := range p.File.ServiceNames() {
			if s, row := p.Specs[n], p.Row(n); s != nil && row != nil && s.Image != "" {
				if r := registryFor(list, s.Image); r != nil {
					r.UsedBy = append(r.UsedBy, ServiceRef{row.ID, n})
				}
			}
		}
	}
	return list, nil
}

type RegistryIn struct {
	ID        string     `json:"id"` // test of a saved registry
	Name      string     `json:"name"`
	URL       string     `json:"url"`
	Username  string     `json:"username"`
	Password  *string    `json:"password"` // null: keep the stored one
	Shared    bool       `json:"shared"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

func (e *Engine) PutRegistry(ctx context.Context, id string, in RegistryIn) (*Registry, bool, error) {
	if !ids.Shared.MatchString(id) {
		return nil, false, apierr.BadField("id", "invalid ID")
	}
	u, ok := normalizeRegistry(in.URL)
	if !ok {
		return nil, false, apierr.BadField("url", "invalid address (example: ghcr.io)")
	}
	if in.Name = strings.TrimSpace(in.Name); in.Name == "" {
		in.Name = u
	}
	old, err := store.Get(ctx, e.St.DB, e.scanRegistry, `SELECT `+registryCols+` FROM registries WHERE id = ?`, id)
	created := err == store.ErrNotFound
	if err != nil && !created {
		return nil, false, err
	}
	pw := ""
	if in.Password != nil {
		pw = *in.Password
	} else if !created {
		if old.URL != u && old.password != "" { // the password would go to another server
			return nil, false, apierr.BadField("password", "the address changed: enter the password again")
		}
		pw = old.password
	}
	if in.Username != "" && pw == "" {
		return nil, false, apierr.BadField("password", "missing password or token")
	}
	now := store.TS(store.Now())
	if err := e.St.Exec(ctx, `INSERT INTO registries (id, name, url, username, password_enc, shared, expires_at, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name = excluded.name, url = excluded.url, username = excluded.username, password_enc = excluded.password_enc, shared = excluded.shared,
		expires_at = excluded.expires_at, status = 'unknown', error = '', updated_at = excluded.updated_at`,
		id, in.Name, u, in.Username, e.seal(pw), in.Shared, store.TSPtr(in.ExpiresAt), now, now); err != nil {
		return nil, false, err
	}
	e.Emit(ctx, Event{Type: "registry.saved", Message: "Registry " + in.Name + " saved"})
	go e.checkRegistry(id)
	list, err := e.Registries(ctx)
	if err != nil {
		return nil, false, err
	}
	return list[slices.IndexFunc(list, func(r *Registry) bool { return r.ID == id })], created, nil
}

func (e *Engine) DeleteRegistry(ctx context.Context, id string) error {
	list, err := e.Registries(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(r *Registry) bool { return r.ID == id })
	if i < 0 {
		return apierr.NotFound("registry")
	}
	if u := list[i].UsedBy; len(u) > 0 {
		return inUse("registry", u, refName)
	}
	if err := e.St.Exec(ctx, `DELETE FROM registries WHERE id = ?`, id); err != nil {
		return err
	}
	e.Emit(ctx, Event{Type: "registry.deleted", Message: "Registry " + list[i].Name + " removed"})
	return nil
}

// TestResult = result of a connection test.
type TestResult struct {
	OK        bool       `json:"ok"`
	Message   string     `json:"message"`
	LatencyMs int64      `json:"latencyMs"`
	Quota     *Quota     `json:"quota,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

func (e *Engine) TestRegistry(ctx context.Context, in RegistryIn) (*TestResult, error) {
	u, ok := normalizeRegistry(in.URL)
	pw := ""
	if in.ID != "" {
		r, err := store.Get(ctx, e.St.DB, e.scanRegistry, `SELECT `+registryCols+` FROM registries WHERE id = ?`, in.ID)
		if err == nil {
			if in.URL == "" {
				u, ok, in.Username = r.URL, true, r.Username
			}
			if u == r.URL { // never sent to an address other than its own
				pw = r.password
			}
		} else if in.URL == "" {
			return nil, nf(err, "registry")
		}
	}
	if !ok {
		return nil, apierr.BadField("url", "invalid address (example: ghcr.io)")
	}
	if in.Password != nil {
		pw = *in.Password
	}
	t := time.Now()
	q, err := registryLogin(ctx, u, in.Username, pw)
	res := &TestResult{OK: err == nil, Message: "connection successful", LatencyMs: time.Since(t).Milliseconds(), Quota: q}
	if err != nil {
		res.Message = err.Error()
	}
	if in.ID != "" && in.URL == "" {
		e.noteRegistry(in.ID, q, err)
	}
	return res, nil
}

func (e *Engine) noteRegistry(id string, q *Quota, err error) {
	st, msg, quota := "ok", "", ""
	if err != nil {
		st, msg = "error", err.Error()
	}
	if q != nil {
		quota = store.JSON(q)
	}
	_ = e.St.Exec(context.Background(), `UPDATE registries SET status = ?, error = ?, quota_json = ?, checked_at = ? WHERE id = ?`, st, msg, quota, store.TS(store.Now()), id)
}

func (e *Engine) checkRegistry(id string) {
	ctx, cancel := detached(30 * time.Second)
	defer cancel()
	r, err := store.Get(ctx, e.St.DB, e.scanRegistry, `SELECT `+registryCols+` FROM registries WHERE id = ?`, id)
	if err != nil {
		return
	}
	q, err := registryLogin(ctx, r.URL, r.Username, r.password)
	if err != nil && r.Status == "ok" {
		e.Emit(ctx, Event{Type: "registry.error", Severity: "error", Message: "The registry " + r.Name + " refuses the connection"}, map[string]any{"registryId": id, "error": err.Error()})
	}
	e.noteRegistry(id, q, err)
}

// --- Registry client (Docker Registry API v2) ---

type regClient struct {
	host, repo, user, pass, scheme string
	token                          string
	hdr                            http.Header // headers of the last response
}

var regHTTP = &http.Client{Timeout: 20 * time.Second}

func newRegClient(host, repo, user, pass string) *regClient {
	c := &regClient{host: host, repo: repo, user: user, pass: pass, scheme: "https"}
	if host == "docker.io" {
		c.host = "registry-1.docker.io"
	}
	// Docker talks to local registries in clear text, we do the same.
	if h := strings.SplitN(host, ":", 2)[0]; h == "localhost" || h == "127.0.0.1" {
		c.scheme = "http"
	}
	return c
}

type regError struct {
	status int
	msg    string
}

func (e *regError) Error() string { return e.msg }

const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

func (c *regClient) do(ctx context.Context, method, path string) ([]byte, error) {
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, c.scheme+"://"+c.host+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", manifestTypes)
		req.Header.Set("User-Agent", "deploy")
		if c.token != "" {
			req.Header.Set("Authorization", c.token)
		}
		resp, err := regHTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("registry unreachable: %w", err)
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		c.hdr = resp.Header
		switch {
		case resp.StatusCode == 401 && try == 0:
			if err := c.authenticate(ctx, resp.Header.Get("WWW-Authenticate")); err != nil {
				return nil, err
			}
			continue
		case resp.StatusCode == 401 || resp.StatusCode == 403:
			return nil, &regError{resp.StatusCode, "access denied by the registry"}
		case resp.StatusCode == 404:
			return nil, &regError{404, "image not found"}
		case resp.StatusCode == 429:
			return nil, &regError{429, "too many downloads: registry limit reached"}
		case resp.StatusCode >= 300:
			return nil, &regError{resp.StatusCode, fmt.Sprintf("the registry responds %d", resp.StatusCode)}
		}
		return b, nil
	}
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

func (c *regClient) authenticate(ctx context.Context, h string) error {
	basic := ""
	if c.user != "" || c.pass != "" {
		basic = "Basic " + base64.StdEncoding.EncodeToString([]byte(c.user+":"+c.pass))
	}
	if !strings.HasPrefix(strings.ToLower(h), "bearer") {
		if basic == "" {
			return &regError{401, "this registry requires signing in"}
		}
		c.token = basic
		return nil
	}
	p := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(h, -1) {
		p[m[1]] = m[2]
	}
	u, err := url.Parse(p["realm"])
	if err != nil || u.Host == "" || (u.Scheme != "https" && c.scheme == "https") {
		return &regError{502, "unreadable authentication response"}
	}
	q := u.Query()
	q.Set("service", p["service"])
	if c.repo != "" {
		q.Set("scope", "repository:"+c.repo+":pull")
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return err
	}
	if basic != "" {
		req.Header.Set("Authorization", basic)
	}
	resp, err := regHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("registry unreachable: %w", err)
	}
	defer resp.Body.Close()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return &regError{resp.StatusCode, "credentials rejected by the registry"}
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return &regError{502, "unreadable authentication response"}
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	c.token = "Bearer " + t.Token
	return nil
}

// registryLogin checks credentials; also gives the Docker Hub quota.
func registryLogin(ctx context.Context, address, user, pass string) (*Quota, error) {
	host := strings.SplitN(address, "/", 2)[0]
	if host == "docker.io" {
		c := newRegClient(host, "ratelimitpreview/test", user, pass)
		if _, err := c.do(ctx, "HEAD", "/v2/ratelimitpreview/test/manifests/latest"); err != nil {
			return nil, err
		}
		return c.quota(), nil
	}
	c := newRegClient(host, "", user, pass)
	_, err := c.do(ctx, "GET", "/v2/")
	return nil, err
}

func (c *regClient) quota() *Quota {
	get := func(h string) (int, int) { // "100;w=21600"
		a, b, _ := strings.Cut(c.hdr.Get(h), ";w=")
		n, err := strconv.Atoi(a)
		if err != nil {
			return -1, 0
		}
		w, _ := strconv.Atoi(b)
		return n, w / 3600
	}
	l, w := get("RateLimit-Limit")
	r, _ := get("RateLimit-Remaining")
	if l < 0 || r < 0 {
		return nil
	}
	return &Quota{l, r, w}
}

// ImageInspect = response of `POST /images/inspect`.
type ImageInspect struct {
	Image      string   `json:"image"`
	Exists     bool     `json:"exists"`
	Message    string   `json:"message"`
	Name       string   `json:"name"` // suggested service name
	Tag        string   `json:"tag"`
	Digest     string   `json:"digest"`
	Ports      []int    `json:"ports"`
	Registry   string   `json:"registry"`
	RegistryID string   `json:"registryId,omitempty"`
	Compatible bool     `json:"compatible"` // exists for the processor of this server
	Database   string   `json:"databaseEngine,omitempty"`
	Volumes    []string `json:"volumes"` // declared by the image: data to keep
}

type imageConfig struct {
	Config struct {
		ExposedPorts map[string]any `json:"ExposedPorts"`
		Volumes      map[string]any `json:"Volumes"`
	} `json:"config"`
}

func (e *Engine) InspectImage(ctx context.Context, image string) (*ImageInspect, error) {
	named, err := reference.ParseNormalizedNamed(strings.TrimSpace(image))
	if err != nil {
		return nil, apierr.BadField("image", "invalid image name")
	}
	named = reference.TagNameOnly(named)
	ref := "latest"
	if t, ok := named.(reference.Tagged); ok {
		ref = t.Tag()
	}
	out := &ImageInspect{Image: reference.FamiliarString(named), Tag: ref, Registry: reference.Domain(named), Ports: []int{}, Volumes: []string{}, Compatible: true}
	if d, ok := named.(reference.Digested); ok {
		ref = d.Digest().String()
	}
	out.Name = Slug(reference.Path(named)[strings.LastIndex(reference.Path(named), "/")+1:])
	out.Database = engineOfImage(out.Image)
	list, err := e.registries(ctx)
	if err != nil {
		return nil, err
	}
	c := newRegClient(out.Registry, reference.Path(named), "", "")
	if r := registryFor(list, out.Image); r != nil {
		c.user, c.pass, out.RegistryID = r.Username, r.password, r.ID
	}
	if err := c.describe(ctx, ref, out); err != nil {
		// Image only present on this server (built by hand).
		if i := e.Docker.Image(ctx, out.Image); i != nil {
			out.Exists, out.Digest, out.Ports, out.Message = true, i.Digest, i.Ports, "image present on this server, missing from the registry"
			return out, nil
		}
		out.Message = err.Error()
	}
	return out, nil
}

func (c *regClient) describe(ctx context.Context, ref string, out *ImageInspect) error {
	base := "/v2/" + c.repo + "/"
	b, err := c.do(ctx, "GET", base+"manifests/"+ref)
	if err != nil {
		return err
	}
	out.Exists, out.Digest = true, c.hdr.Get("Docker-Content-Digest")
	var m struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS   string `json:"os"`
				Arch string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	if len(m.Manifests) > 0 {
		pick := ""
		for _, x := range m.Manifests {
			if x.Platform.OS == "linux" && x.Platform.Arch == runtime.GOARCH && pick == "" {
				pick = x.Digest
			}
		}
		if pick == "" {
			out.Compatible, out.Message = false, "this image doesn't exist for this server's processor ("+runtime.GOARCH+")"
			return nil
		}
		if b, err = c.do(ctx, "GET", base+"manifests/"+pick); err != nil {
			return nil
		}
		_ = json.Unmarshal(b, &m)
	}
	if m.Config.Digest == "" {
		return nil
	}
	if b, err = c.do(ctx, "GET", base+"blobs/"+m.Config.Digest); err != nil {
		return nil
	}
	var cfg imageConfig
	_ = json.Unmarshal(b, &cfg)
	for p := range cfg.Config.ExposedPorts {
		if n, err := strconv.Atoi(strings.SplitN(p, "/", 2)[0]); err == nil {
			out.Ports = append(out.Ports, n)
		}
	}
	for v := range cfg.Config.Volumes {
		out.Volumes = append(out.Volumes, v)
	}
	sort.Ints(out.Ports)
	sort.Strings(out.Volumes)
	return nil
}

// --- Download ---

type ImagePull struct {
	ID         int64     `json:"id"`
	Timestamp  time.Time `json:"timestamp"`
	Image      string    `json:"image"`
	Registry   string    `json:"registry"`
	Service    string    `json:"service,omitempty"`
	OK         bool      `json:"ok"`
	Error      string    `json:"error,omitempty"`
	DurationMs int64     `json:"durationMs"`
}

func (e *Engine) ImagePulls(ctx context.Context, limit int) ([]ImagePull, error) {
	return store.Query(ctx, e.St.DB, func(sc store.Scanner) (ImagePull, error) {
		var p ImagePull
		var ts string
		err := sc.Scan(&p.ID, &ts, &p.Image, &p.Registry, &p.Service, &p.OK, &p.Error, &p.DurationMs)
		p.Timestamp = store.Time(ts)
		return p, err
	}, `SELECT id, ts, image, registry, service, ok, error, duration_ms FROM image_pulls ORDER BY id DESC LIMIT ?`, limit)
}

func (e *Engine) pull(ctx context.Context, image, service string, logf func(string)) error {
	list, err := e.registries(ctx)
	if err != nil {
		return err
	}
	domain := "docker.io"
	if n, err := reference.ParseNormalizedNamed(image); err == nil {
		domain = reference.Domain(n)
	}
	auth := ""
	if r := registryFor(list, image); r != nil && r.Username+r.password != "" {
		server := domain
		if domain == "docker.io" {
			server = hubAuth
		}
		if auth, err = dockerx.EncodeAuth(server, r.Username, r.password); err != nil {
			return err
		}
	}
	t := time.Now()
	err = e.Docker.Pull(ctx, image, auth, logf)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if ctx.Err() == nil {
		_ = e.St.Exec(ctx, `INSERT INTO image_pulls (ts, image, registry, service, ok, error, duration_ms) VALUES (?,?,?,?,?,?,?)`, store.TS(t), image, domain, service, err == nil, msg, time.Since(t).Milliseconds())
	}
	return err
}

// hubAuth: name of Docker Hub in Docker credentials.
const hubAuth = "https://index.docker.io/v1/"

// resolveImage prepares the image of a deployment and returns its local id.
func (e *Engine) resolveImage(ctx context.Context, j *JobRun, p *Project, u *unit) (string, error) {
	d, name := u.dep, u.row.Name
	reuse := func(from *Deployment) (string, bool, error) {
		if e.Docker.Image(ctx, from.imageID) == nil {
			if from.ImageDigest == "" || from.Repository != "" {
				return "", false, nil
			}
			n, err := reference.ParseNormalizedNamed(from.Image)
			if err != nil {
				return "", false, nil
			}
			j.Info(name, "Downloading %s at the original version", from.Image)
			if err := e.pull(ctx, reference.TrimNamed(n).Name()+"@"+from.ImageDigest, name, func(l string) { j.Info(name, "%s", l) }); err != nil {
				return "", false, err
			}
		}
		d.sameCode(from)
		return from.imageID, true, nil
	}
	if u.req.Rollback != nil {
		j.Info(name, "Back to the version from %s", u.req.Rollback.CreatedAt.In(e.Location(ctx)).Format("02/01/2006 15:04"))
		id, ok, err := reuse(u.req.Rollback)
		if err == nil && !ok {
			err = fmt.Errorf("this version's image is no longer on the server")
		}
		return id, err
	}
	if u.req.KeepCode && u.row.DeploymentID != "" {
		if _, old := p.deployedFile(u.row); old != nil && old.Image == u.spec.Image && reflect.DeepEqual(old.Build, u.spec.Build) {
			if cur, err := e.Deployment(ctx, u.row.DeploymentID); err == nil {
				if id, ok, err := reuse(cur); ok || err != nil {
					j.Info(name, "Same code, new settings")
					return id, err
				}
			}
		}
	}
	if u.spec.Build != nil {
		return e.build(ctx, j, p, u)
	}
	img := u.spec.Image
	d.Image = img
	local := e.Docker.Image(ctx, img)
	if local != nil && (u.spec.PullPolicy == "never" || u.spec.PullPolicy == "missing" || u.spec.PullPolicy == "if_not_present") {
		j.Info(name, "Image %s already present", img)
	} else {
		j.Info(name, "Downloading %s", img)
		if err := e.pull(ctx, img, name, func(l string) { j.Info(name, "%s", l) }); err != nil {
			if local == nil || ctx.Err() != nil {
				return "", fmt.Errorf("can't download %s: %w", img, err)
			}
			j.Warn(name, "Can't download (%s): using the image already present", err)
		}
		local = e.Docker.Image(ctx, img)
	}
	if local == nil {
		return "", fmt.Errorf("image %s not found after the download", img)
	}
	d.imageID, d.ImageDigest = local.ID, local.Digest
	return local.ID, nil
}

// --- Image updates ---

// checkImageUpdates compares the live digest with the one of the registry.
func (e *Engine) checkImageUpdates(ctx context.Context) {
	projects, err := e.Projects(ctx)
	if err != nil {
		return
	}
	regs, err := e.registries(ctx)
	if err != nil {
		return
	}
	last := map[string]string{} // image → remote digest (one request per image)
	for _, p := range projects {
		for _, r := range p.Rows {
			if r.DeploymentID == "" || r.Removed {
				continue
			}
			_, s := p.deployedFile(r)
			if s == nil || s.Image == "" || strings.Contains(s.Image, "@") {
				continue
			}
			var cur string
			if e.St.DB.QueryRowContext(ctx, `SELECT image_digest FROM deployments WHERE id = ?`, r.DeploymentID).Scan(&cur) != nil || cur == "" {
				continue
			}
			remote, known := last[s.Image]
			if !known {
				remote = e.remoteDigest(ctx, regs, s.Image)
				last[s.Image] = remote
			}
			if remote == "" {
				continue
			}
			val := ""
			if remote != cur {
				val = store.JSON(ImageUpdate{s.Image, remote, store.Now()})
				if r.Update == nil || r.Update.Digest != remote {
					e.Emit(ctx, Event{Type: "service.image_update", ProjectID: p.ID, ServiceID: r.ID, Message: "New image available for " + r.Name}, map[string]any{"image": s.Image, "digest": remote})
				}
			}
			_ = e.St.Exec(ctx, `UPDATE services SET update_json = ? WHERE id = ? AND deployment_id = ?`, val, r.ID, r.DeploymentID)
		}
	}
}

func (e *Engine) remoteDigest(ctx context.Context, regs []*Registry, image string) string {
	n, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return ""
	}
	tag := "latest"
	if t, ok := n.(reference.Tagged); ok {
		tag = t.Tag()
	}
	c := newRegClient(reference.Domain(n), reference.Path(n), "", "")
	if r := registryFor(regs, image); r != nil {
		c.user, c.pass = r.Username, r.password
	}
	// HEAD does not count towards the Docker Hub quota.
	if _, err := c.do(ctx, "HEAD", "/v2/"+c.repo+"/manifests/"+tag); err != nil {
		return ""
	}
	return c.hdr.Get("Docker-Content-Digest")
}
