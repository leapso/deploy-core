package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/ids"
	"deploy-core/internal/store"
)

// Var = a shared variable of a project.
type Var struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Group = visual grouping of services, without technical effect.
type Group struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	ServiceIDs []string `json:"serviceIds"`
}

// GitLink = compose.yaml tracked in a repository.
type GitLink struct {
	AccountID  string     `json:"accountId,omitempty"`
	Repository string     `json:"repository"`
	Branch     string     `json:"branch"`
	Path       string     `json:"path"`
	CheckedAt  *time.Time `json:"checkedAt"`
	Error      string     `json:"error,omitempty"`
}

// ServiceRow = what the database keeps about a service (its configuration is in the compose file).
type ServiceRow struct {
	ID, ProjectID, Name string
	Removed, Stopped    bool
	DeployedName        string
	block               string // live YAML block
	env                 []Var  // shared variables of the live container
	DeployedHash        string
	DeploymentID        string
	HookToken           string
	Update              *ImageUpdate
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

func (r *ServiceRow) Deployed() bool { return r.block != "" }

// Project = a loaded project: saved compose file, variables, services.
type Project struct {
	ID, Name, Description string
	Revision              int
	Groups                []Group
	Git                   *GitLink
	GitChanges            int
	CreatedAt, UpdatedAt  time.Time

	Compose string        // saved text
	File    *compose.File // the same, parsed
	Env     []Var
	Specs   map[string]*compose.Service // saved services, by name
	Issues  []compose.Issue
	Rows    []*ServiceRow

	depTop  string // volumes and networks of the last deployment
	depEnv  []Var  // variables of the last full deployment
	hasDep  bool
	gitBase string
}

func varMap(l []Var) map[string]string {
	m := make(map[string]string, len(l))
	for _, v := range l {
		m[v.Key] = v.Value
	}
	return m
}

func (p *Project) Vars() map[string]string { return varMap(p.Env) }

// Row finds a service present in the compose file by its name.
func (p *Project) Row(name string) *ServiceRow {
	for _, r := range p.Rows {
		if r.Name == name && !r.Removed {
			return r
		}
	}
	return nil
}

func (p *Project) RowByID(id string) *ServiceRow {
	for _, r := range p.Rows {
		if r.ID == id {
			return r
		}
	}
	return nil
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// Slug: name usable by Docker ("My Website" → "my-website").
func Slug(s string) string {
	s = strings.NewReplacer("é", "e", "è", "e", "ê", "e", "ë", "e", "à", "a", "â", "a", "î", "i", "ï", "i", "ô", "o", "ö", "o", "ù", "u", "û", "u", "ü", "u", "ç", "c").Replace(strings.ToLower(s))
	s = strings.Trim(slugRe.ReplaceAllString(s, "-"), "-")
	if s = strings.Trim(short(s, 30), "-"); s == "" {
		return "project"
	}
	return s
}

// --- Docker names ---

func (p *Project) volumeName(f *compose.File, name string) string {
	if t := f.Volume(name); t != nil {
		if t.Real != "" {
			return t.Real
		}
		if t.External {
			return name
		}
	}
	return "deploy-" + strings.ToLower(strings.TrimPrefix(p.ID, "prj_")) + "-" + name
}

func (p *Project) networkName(f *compose.File, name string) (docker string, shared bool) {
	if t := f.Network(name); t != nil {
		if t.External {
			if t.Real != "" {
				return t.Real, true
			}
			return name, true
		}
		if t.Real != "" {
			return t.Real, false
		}
	}
	n := "deploy-" + strings.ToLower(strings.TrimPrefix(p.ID, "prj_"))
	if name != "default" {
		n += "-" + name
	}
	return n, false
}

// deployedFile rebuilds the live file for a service.
func (p *Project) deployedFile(r *ServiceRow) (*compose.File, *compose.Service) {
	f, iss := compose.Parse(p.depTop)
	if len(iss) > 0 {
		f, _ = compose.Parse("")
	}
	name, node, iss := compose.ParseBlock(r.block)
	if len(iss) > 0 {
		return f, nil
	}
	f.SetService(name, node)
	s, _ := f.Service(name, varMap(r.env))
	return f, s
}

// --- Reading ---

const projectCols = `id, name, description, compose_enc, revision, env_enc, deployed_top_enc, deployed_env_enc, groups_json, git_json, git_base_enc, git_changes, created_at, updated_at`

func (e *Engine) scanProject(sc store.Scanner) (*Project, error) {
	var p Project
	var comp, env, top, denv, base []byte
	var groups, git, c, u string
	if err := sc.Scan(&p.ID, &p.Name, &p.Description, &comp, &p.Revision, &env, &top, &denv, &groups, &git, &base, &p.GitChanges, &c, &u); err != nil {
		return nil, err
	}
	var err error
	open := func(b []byte) string {
		s, e2 := e.unseal(b)
		if e2 != nil {
			err = e2
		}
		return s
	}
	p.Compose, p.depTop, p.gitBase = open(comp), open(top), open(base)
	p.Env, p.depEnv, p.hasDep = parseVars(open(env)), parseVars(open(denv)), len(denv) > 0
	if err != nil {
		return nil, err
	}
	p.Groups = fromJSON[[]Group](groups)
	if git != "" {
		g := fromJSON[GitLink](git)
		p.Git = &g
	}
	p.CreatedAt, p.UpdatedAt = store.Time(c), store.Time(u)
	return &p, nil
}

func parseVars(s string) []Var {
	if s == "" {
		return []Var{}
	}
	return fromJSON[[]Var](s)
}

const serviceCols = `id, project_id, name, removed, stopped, deployed_name, deployed_enc, deployed_env_enc, deployed_hash, deployment_id, hook_token, update_json, created_at, updated_at`

func (e *Engine) scanService(sc store.Scanner) (*ServiceRow, error) {
	var r ServiceRow
	var block, env []byte
	var upd, c, u string
	if err := sc.Scan(&r.ID, &r.ProjectID, &r.Name, &r.Removed, &r.Stopped, &r.DeployedName, &block, &env, &r.DeployedHash, &r.DeploymentID, &r.HookToken, &upd, &c, &u); err != nil {
		return nil, err
	}
	var err error
	if r.block, err = e.unseal(block); err != nil {
		return nil, err
	}
	s, err := e.unseal(env)
	if err != nil {
		return nil, err
	}
	r.env = parseVars(s)
	if upd != "" {
		v := fromJSON[ImageUpdate](upd)
		r.Update = &v
	}
	r.CreatedAt, r.UpdatedAt = store.Time(c), store.Time(u)
	return &r, nil
}

func (e *Engine) finishLoad(p *Project) *Project {
	f, iss := compose.Parse(p.Compose)
	if f == nil { // should not happen: the text is checked before being saved
		p.File, _ = compose.Parse("")
		p.Issues, p.Specs = iss, map[string]*compose.Service{}
		return p
	}
	p.File = f
	p.Specs, p.Issues = f.Validate(p.Vars())
	return p
}

func (e *Engine) Project(ctx context.Context, id string) (*Project, error) {
	p, err := store.Get(ctx, e.St.DB, e.scanProject, `SELECT `+projectCols+` FROM projects WHERE id = ?`, id)
	if err != nil {
		return nil, nf(err, "project")
	}
	if p.Rows, err = store.Query(ctx, e.St.DB, e.scanService, `SELECT `+serviceCols+` FROM services WHERE project_id = ? ORDER BY created_at, id`, id); err != nil {
		return nil, err
	}
	return e.finishLoad(p), nil
}

func (e *Engine) Projects(ctx context.Context) ([]*Project, error) {
	list, err := store.Query(ctx, e.St.DB, e.scanProject, `SELECT `+projectCols+` FROM projects ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	rows, err := store.Query(ctx, e.St.DB, e.scanService, `SELECT `+serviceCols+` FROM services ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	for _, p := range list {
		for _, r := range rows {
			if r.ProjectID == p.ID {
				p.Rows = append(p.Rows, r)
			}
		}
		e.finishLoad(p)
	}
	return list, nil
}

// Service loads a service and its project.
func (e *Engine) Service(ctx context.Context, id string) (*Project, *ServiceRow, error) {
	var pid string
	if err := e.St.DB.QueryRowContext(ctx, `SELECT project_id FROM services WHERE id = ?`, id).Scan(&pid); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil, apierr.NotFound("service")
		}
		return nil, nil, err
	}
	p, err := e.Project(ctx, pid)
	if err != nil {
		return nil, nil, err
	}
	r := p.RowByID(id)
	if r == nil {
		return nil, nil, apierr.NotFound("service")
	}
	return p, r, nil
}

// savedService rejects a service removed from the compose file (waiting for deletion).
func (e *Engine) savedService(ctx context.Context, id string) (*Project, *ServiceRow, error) {
	p, r, err := e.Service(ctx, id)
	if err == nil && r.Removed {
		return nil, nil, apierr.Conflict("service_removed", "%s was removed from the compose file: it will be deleted at the next deployment", r.Name)
	}
	return p, r, err
}

// --- Saving ---

type saveOpts struct {
	renames        map[string]string // old name → new
	env            *[]Var
	revision       int  // expected revision (0: no check)
	createNetworks bool // creates the unknown shared networks (import)
	groupID        string
	inGroup        []string // services to put in groupID
	gitBase        *string
	dryRun         bool
	message        string
	acceptIssues   bool // back to a state already live: no conflict check
}

func composeError(iss []compose.Issue) error {
	er := &apierr.Error{Status: 400, Code: "invalid_compose", Message: "the compose file contains errors"}
	for _, i := range iss {
		er.Details = append(er.Details, apierr.Field{Field: i.Path, Message: i.Message, Line: i.Line, Column: i.Column})
	}
	if len(iss) == 1 {
		er.Message = iss[0].Message
	}
	return er
}

// revisionCheck: someone else saved in the meantime.
func (p *Project) revisionCheck(rev int) error {
	if rev != 0 && rev != p.Revision {
		return apierr.Conflict("revision_changed", "the project was changed in the meantime (revision %d, yours is %d)", p.Revision, rev)
	}
	return nil
}

// saveLocked saves a new compose file. projectMu must be held.
func (e *Engine) saveLocked(ctx context.Context, p *Project, text string, o saveOpts) ([]compose.Issue, error) {
	if err := p.revisionCheck(o.revision); err != nil {
		return nil, err
	}
	f, iss := compose.Parse(text)
	if f == nil {
		return nil, composeError(iss)
	}
	env := p.Env
	if o.env != nil {
		env = *o.env
	}
	specs, iss := f.Validate(varMap(env))
	if bad := compose.Errors(iss); len(bad) > 0 {
		return iss, composeError(bad)
	}
	if !o.acceptIssues {
		if err := e.conflicts(ctx, p, f, specs, o); err != nil {
			return iss, err
		}
	}
	if o.dryRun {
		return iss, nil
	}
	now := store.TS(store.Now())
	names := f.ServiceNames()
	err := e.St.Tx(ctx, func(tx *sql.Tx) error {
		// Renames first, through a temporary name (two names can be swapped).
		for old, name := range o.renames {
			if r := p.Row(old); r != nil && old != name {
				r.Name = name
				if _, err := tx.ExecContext(ctx, `UPDATE services SET name = ?, updated_at = ? WHERE id = ?`, "\x00"+r.ID, now, r.ID); err != nil {
					return err
				}
			}
		}
		for _, r := range p.Rows {
			if _, err := tx.ExecContext(ctx, `UPDATE services SET name = ? WHERE id = ? AND name != ?`, r.Name, r.ID, r.Name); err != nil {
				return err
			}
		}
		keep := map[string]bool{}
		for _, n := range names {
			keep[n] = true
			if p.Row(n) != nil {
				continue
			}
			if i := slices.IndexFunc(p.Rows, func(r *ServiceRow) bool { return r.Removed && r.Name == n }); i >= 0 { // back in the file
				p.Rows[i].Removed = false
				if _, err := tx.ExecContext(ctx, `UPDATE services SET removed = 0, updated_at = ? WHERE id = ?`, now, p.Rows[i].ID); err != nil {
					return err
				}
				continue
			}
			r := &ServiceRow{ID: ids.New(ids.Service), ProjectID: p.ID, Name: n, HookToken: ids.Token(24), CreatedAt: store.Now(), UpdatedAt: store.Now()}
			if _, err := tx.ExecContext(ctx, `INSERT INTO services (id, project_id, name, hook_token, created_at, updated_at) VALUES (?,?,?,?,?,?)`, r.ID, p.ID, n, r.HookToken, now, now); err != nil {
				return err
			}
			p.Rows = append(p.Rows, r)
		}
		var left []*ServiceRow
		for _, r := range p.Rows {
			if !keep[r.Name] && !r.Removed {
				if !r.Deployed() { // never live: nothing to keep
					if _, err := tx.ExecContext(ctx, `DELETE FROM services WHERE id = ?`, r.ID); err != nil {
						return err
					}
					continue
				}
				r.Removed = true
				if _, err := tx.ExecContext(ctx, `UPDATE services SET removed = 1, updated_at = ? WHERE id = ?`, now, r.ID); err != nil {
					return err
				}
			}
			left = append(left, r)
		}
		p.Rows = left
		for _, n := range o.inGroup {
			if r := p.Row(n); r != nil {
				p.moveToGroup(r.ID, o.groupID)
			}
		}
		p.cleanGroups()
		p.Compose, p.Env, p.Revision = text, env, p.Revision+1
		if o.gitBase != nil {
			p.gitBase = *o.gitBase
		}
		var base []byte
		if p.gitBase != "" {
			base = e.seal(p.gitBase)
		}
		_, err := tx.ExecContext(ctx, `UPDATE projects SET compose_enc = ?, env_enc = ?, revision = ?, groups_json = ?, git_base_enc = ?, updated_at = ? WHERE id = ?`,
			e.seal(text), e.seal(store.JSON(env)), p.Revision, store.JSON(p.Groups), base, now, p.ID)
		return err
	})
	if err != nil {
		return iss, err
	}
	e.finishLoad(p)
	if o.message == "" {
		o.message = "Configuration of " + p.Name + " saved"
	}
	e.Emit(ctx, Event{Type: "project.saved", ProjectID: p.ID, Message: o.message}, map[string]any{"revision": p.Revision})
	return iss, nil
}

func (p *Project) moveToGroup(serviceID, group string) {
	for i := range p.Groups {
		g := &p.Groups[i]
		g.ServiceIDs = slices.DeleteFunc(g.ServiceIDs, func(s string) bool { return s == serviceID })
		if g.ID == group {
			g.ServiceIDs = append(g.ServiceIDs, serviceID)
		}
	}
}

func (p *Project) cleanGroups() {
	if p.Groups == nil {
		p.Groups = []Group{}
	}
	for i := range p.Groups {
		p.Groups[i].ServiceIDs = slices.DeleteFunc(p.Groups[i].ServiceIDs, func(s string) bool { r := p.RowByID(s); return r == nil || r.Removed })
		if p.Groups[i].ServiceIDs == nil {
			p.Groups[i].ServiceIDs = []string{}
		}
	}
}

func (p *Project) groupOf(serviceID string) string {
	for _, g := range p.Groups {
		if slices.Contains(g.ServiceIDs, serviceID) {
			return g.ID
		}
	}
	return ""
}

type claim struct{ service, field string }

// claims: server ports, domains and names on shared networks of a project.
func (p *Project) claims(f *compose.File, specs map[string]*compose.Service) map[string]claim {
	out := map[string]claim{}
	for _, name := range f.ServiceNames() {
		s := specs[name]
		if s == nil {
			continue
		}
		pre := "services." + name
		for _, pt := range s.Ports {
			if pt.Host != 0 {
				out[fmt.Sprintf("port:%d/%s", pt.Host, pt.Protocol)] = claim{name, pre + ".ports"}
			}
		}
		for _, d := range s.Deploy.Domains {
			out["host:"+d.Host] = claim{name, pre + ".x-deploy.domains"}
		}
		for _, r := range s.Deploy.Redirects {
			out["host:"+r] = claim{name, pre + ".x-deploy.redirects"}
		}
		if a := s.Deploy.GitAccount; a != "" {
			out["git:"+a+"/"+name] = claim{name, pre + ".x-deploy.git_account"}
		}
		for _, n := range s.Networks {
			if dn, shared := p.networkName(f, n); shared {
				out["net:"+dn+"/"+name] = claim{name, pre + ".networks"}
			}
		}
	}
	return out
}

// conflicts rejects what is already taken on the server. Only new requests are
// checked: an old conflict does not block other changes.
func (e *Engine) conflicts(ctx context.Context, p *Project, f *compose.File, specs map[string]*compose.Service, o saveOpts) error {
	want := p.claims(f, specs)
	if p.File != nil {
		for k, old := range p.claims(p.File, p.Specs) {
			if c, ok := want[k]; ok && (c.service == old.service || o.renames[old.service] == c.service) {
				delete(want, k)
			}
		}
	}
	er := &apierr.Error{Status: 409, Code: "conflict"}
	add := func(c claim, format string, a ...any) {
		er.Details = append(er.Details, apierr.Field{Field: c.field, Message: fmt.Sprintf(format, a...)})
	}
	others, err := e.Projects(ctx)
	if err != nil {
		return err
	}
	taken := map[string]string{}
	for _, q := range others {
		if q.ID == p.ID {
			continue
		}
		for k, c := range q.claims(q.File, q.Specs) {
			taken[k] = c.service + " (" + q.Name + ")"
		}
	}
	if d := e.St.Setting(ctx, "interface.domain", ""); d != "" {
		taken["host:"+d] = "the Deploy interface"
	}
	for _, c := range e.containers(ctx) {
		if e.Docker.Mine(c.Labels) || c.State != "running" {
			continue
		}
		for _, pt := range c.Ports {
			if k := fmt.Sprintf("port:%d/%s", pt.Host, pt.Protocol); pt.Host != 0 && taken[k] == "" {
				taken[k] = "the container " + c.Name
			}
		}
	}
	for k, c := range want {
		kind, v, _ := strings.Cut(k, ":")
		by := taken[k]
		switch {
		case kind == "port":
			num, proto, _ := strings.Cut(v, "/")
			for _, r := range e.Opts.ReservedPorts {
				if proto == "tcp" && fmt.Sprint(r) == num {
					by = "Deploy"
				}
			}
			if by != "" {
				add(c, "port %s is already used by %s", num, by)
			}
		case kind == "host" && by != "":
			add(c, "the domain %s is already used by %s", v, by)
		case kind == "net" && by != "":
			net, name, _ := strings.Cut(v, "/")
			add(c, "%s already has the name %s on the network %s", by, name, net)
		case kind == "git":
			id, _, _ := strings.Cut(v, "/")
			var ae *apierr.Error
			if _, err := e.gitAccount(ctx, id); errors.As(err, &ae) {
				add(c, "the Git account %s doesn't exist on this server", id)
			} else if err != nil {
				return err
			}
		}
	}
	// Unknown shared networks.
	for _, n := range f.NetworkNames() {
		dn, shared := p.networkName(f, n)
		if !shared || e.sharedNetworkExists(ctx, dn) {
			continue
		}
		if !o.createNetworks {
			add(claim{"", "networks." + n}, "the shared network %s doesn't exist on this server", dn)
		} else if !o.dryRun {
			if err := e.CreateNetwork(ctx, dn); err != nil {
				return err
			}
		}
	}
	if len(er.Details) == 0 {
		return nil
	}
	slices.SortFunc(er.Details, func(a, b apierr.Field) int { return strings.Compare(a.Field+a.Message, b.Field+b.Message) })
	er.Message = er.Details[0].Message
	return er
}

// --- Views ---

type ProjectSummary struct {
	Services int            `json:"services"`
	States   map[string]int `json:"states"`
	State    string         `json:"state"` // worst state of the project
}

type ProjectView struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Revision    int       `json:"revision"`
	Groups      []Group   `json:"groups"`
	Git         *GitLink  `json:"git"`
	GitChanges  int       `json:"gitChanges"`
	Changes     int       `json:"changes"` // services to redeploy
	Changed     []string  `json:"changedServiceIds"`
	SharedEnv   int       `json:"sharedVariables"`
	Volumes     int       `json:"volumes"`
	Networks    int       `json:"networks"`
	Warnings    []Warning `json:"warnings"`
	ProjectSummary
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Warning: compose key kept but not applied, questionable value…
type Warning struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

func warnings(iss []compose.Issue) []Warning {
	out := []Warning{}
	for _, i := range iss {
		if i.Level == "warning" {
			out = append(out, Warning{i.Path, i.Line, i.Message})
		}
	}
	return out
}

func (e *Engine) ProjectView(ctx context.Context, p *Project) ProjectView {
	v := ProjectView{ID: p.ID, Name: p.Name, Description: p.Description, Revision: p.Revision, Groups: p.Groups, Git: p.Git, GitChanges: p.GitChanges,
		Changed: []string{}, SharedEnv: len(p.Env), Volumes: len(p.File.VolumeNames()), Networks: len(p.File.NetworkNames()), Warnings: warnings(p.Issues),
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt}
	if v.Groups == nil {
		v.Groups = []Group{}
	}
	for _, r := range p.Rows {
		if p.changed(r) {
			v.Changed = append(v.Changed, r.ID)
		}
	}
	v.Changes = len(v.Changed)
	v.ProjectSummary = summarize(e.states(ctx, p))
	return v
}

// stateRank: from the most serious to the most harmless.
var stateRank = []string{"crashed", "failed", "unhealthy", "degraded", "deploying", "waiting", "starting", "running", "completed", "stopped", "not_deployed"}

func summarize(st map[string]ServiceState) ProjectSummary {
	s := ProjectSummary{States: map[string]int{}, State: "empty"}
	for _, x := range st {
		s.Services++
		s.States[x.State]++
	}
	for _, k := range stateRank {
		if s.States[k] > 0 {
			s.State = k
			break
		}
	}
	return s
}

// changed: the saved configuration differs from the live one.
func (p *Project) changed(r *ServiceRow) bool {
	if r.Removed {
		return true
	}
	if !r.Deployed() {
		return true
	}
	return r.DeployedName != r.Name || p.File.ServiceHash(r.Name, p.Vars(), false) != r.DeployedHash
}

// --- Creation, change, deletion ---

func checkProjectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if n := len([]rune(name)); n == 0 || n > 60 {
		return "", apierr.BadField("name", "name from 1 to 60 characters")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", apierr.BadField("name", "character not allowed")
		}
	}
	return name, nil
}

type ProjectCreate struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Compose     string `json:"compose"`
	Env         []Var  `json:"env"`
}

func (e *Engine) CreateProject(ctx context.Context, in ProjectCreate) (*Project, error) {
	name, err := checkProjectName(in.Name)
	if err != nil {
		return nil, err
	}
	env, err := checkVars(in.Env, "env")
	if err != nil {
		return nil, err
	}
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	now := store.Now()
	p := &Project{ID: ids.New(ids.Project), Name: name, Description: strings.TrimSpace(in.Description), Groups: []Group{}, Env: []Var{}, CreatedAt: now, UpdatedAt: now}
	if err := e.St.Exec(ctx, `INSERT INTO projects (id, name, description, compose_enc, env_enc, created_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
		p.ID, name, p.Description, e.seal(""), e.seal("[]"), store.TS(now), store.TS(now)); err != nil {
		if store.IsUnique(err) {
			return nil, apierr.Conflict("name_taken", "a project is already named %s", name)
		}
		return nil, err
	}
	e.finishLoad(p)
	p.Revision = 1
	if in.Compose != "" || len(env) > 0 {
		if _, err := e.saveLocked(ctx, p, in.Compose, saveOpts{env: &env, createNetworks: true, message: "Project " + name + " created"}); err != nil {
			_ = e.St.Exec(context.WithoutCancel(ctx), `DELETE FROM projects WHERE id = ?`, p.ID)
			return nil, err
		}
	} else {
		e.Emit(ctx, Event{Type: "project.created", ProjectID: p.ID, Message: "Project " + name + " created"})
	}
	return p, nil
}

func checkVars(in []Var, field string) ([]Var, error) {
	seen, out := map[string]bool{}, []Var{}
	for i, v := range in {
		at := fmt.Sprintf("%s[%d].key", field, i)
		if !compose.EnvKeyValid(v.Key) {
			return nil, apierr.BadField(at, "invalid variable name: %s", v.Key)
		}
		if seen[v.Key] {
			return nil, apierr.BadField(at, "%s is duplicated", v.Key)
		}
		seen[v.Key] = true
		out = append(out, v)
	}
	return out, nil
}

type ProjectPatch struct {
	Name        *string
	Description *string
	SetGit      bool
	Git         *GitLink
}

func (e *Engine) UpdateProject(ctx context.Context, id string, in ProjectPatch) (*Project, error) {
	var fetched *string
	if in.SetGit && in.Git != nil { // outside the lock: network access
		g, text, err := e.checkGitLink(ctx, *in.Git)
		if err != nil {
			return nil, err
		}
		in.Git, fetched = &g, &text
	}
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, err
	}
	if in.Name != nil {
		if p.Name, err = checkProjectName(*in.Name); err != nil {
			return nil, err
		}
	}
	if in.Description != nil {
		p.Description = strings.TrimSpace(*in.Description)
	}
	git, base := "", []byte(nil)
	if in.SetGit {
		p.Git, p.GitChanges, p.gitBase = in.Git, 0, ""
		if in.Git != nil {
			// Base = what both files have in common: the rest appears as differences.
			p.gitBase = firstBase(p.Compose)
			p.GitChanges = len(gitDiffs(p, *fetched))
		}
	}
	if p.Git != nil {
		git = store.JSON(p.Git)
	}
	if p.gitBase != "" {
		base = e.seal(p.gitBase)
	}
	p.UpdatedAt = store.Now()
	if err := e.St.Exec(ctx, `UPDATE projects SET name = ?, description = ?, git_json = ?, git_base_enc = ?, git_changes = ?, updated_at = ? WHERE id = ?`,
		p.Name, p.Description, git, base, p.GitChanges, store.TS(p.UpdatedAt), id); err != nil {
		if store.IsUnique(err) {
			return nil, apierr.Conflict("name_taken", "a project is already named %s", p.Name)
		}
		return nil, err
	}
	e.Emit(ctx, Event{Type: "project.updated", ProjectID: id, Message: "Project " + p.Name + " updated"})
	return p, nil
}

func (e *Engine) SetGroups(ctx context.Context, id string, groups []Group) (*Project, error) {
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, err
	}
	seen, gids := map[string]bool{}, map[string]bool{}
	for i := range groups {
		g := &groups[i]
		if g.Name = strings.TrimSpace(g.Name); g.Name == "" || len([]rune(g.Name)) > 60 {
			return nil, apierr.BadField(fmt.Sprintf("groups[%d].name", i), "name from 1 to 60 characters")
		}
		if g.ID == "" {
			g.ID = "grp_" + ids.Token(6)
		}
		if gids[g.ID] || !ids.Shared.MatchString(g.ID) {
			return nil, apierr.BadField(fmt.Sprintf("groups[%d].id", i), "invalid or duplicate ID")
		}
		gids[g.ID] = true
		for j, s := range g.ServiceIDs {
			r := p.RowByID(s)
			if r == nil || r.Removed || seen[s] {
				return nil, apierr.BadField(fmt.Sprintf("groups[%d].serviceIds[%d]", i, j), "unknown service or already in a group")
			}
			seen[s] = true
		}
	}
	p.Groups = groups
	p.cleanGroups()
	if err := e.St.Exec(ctx, `UPDATE projects SET groups_json = ?, updated_at = ? WHERE id = ?`, store.JSON(p.Groups), store.TS(store.Now()), id); err != nil {
		return nil, err
	}
	e.Emit(ctx, Event{Type: "project.updated", ProjectID: id, Message: "Groups of " + p.Name + " updated"})
	return p, nil
}

// DeleteProject stops and deletes the whole project (job).
func (e *Engine) DeleteProject(ctx context.Context, id string, volumes bool) (*Job, error) {
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, err
	}
	steps := []Step{{ID: "containers", Label: "Delete containers"}, {ID: "networks", Label: "Delete networks"}}
	if volumes {
		steps = append(steps, Step{ID: "volumes", Label: "Delete volumes and their data"})
	}
	return e.StartJob(ctx, JobSpec{Type: "delete", Title: "Delete project " + p.Name, ProjectID: id, Steps: steps, Locks: p.lockKeys()}, func(ctx context.Context, j *JobRun) error {
		p, err := e.Project(ctx, id)
		if err != nil {
			return err
		}
		if err := j.Do(ctx, "containers", func() error {
			list, err := e.Docker.List(ctx)
			if err != nil {
				return err
			}
			list = slices.DeleteFunc(list, func(c dockerx.ContainerInfo) bool {
				return !e.Docker.Mine(c.Labels) || c.Labels[dockerx.LabelProject] != id
			})
			return e.removeContainers(ctx, j, "", list)
		}); err != nil {
			return err
		}
		if err := j.Do(ctx, "networks", func() error { return e.removeProjectNetworks(ctx, id, nil) }); err != nil {
			return err
		}
		if volumes {
			if err := j.Do(ctx, "volumes", func() error {
				names, err := e.ownedVolumes(ctx, id)
				if err != nil {
					return err
				}
				for _, n := range names {
					j.Info("", "Deleting volume %s", n)
					if err := e.Docker.RemoveVolume(ctx, n); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		e.projectMu.Lock()
		err = e.St.Tx(ctx, func(tx *sql.Tx) error {
			for _, q := range []string{`DELETE FROM backup_plans WHERE project_id = ?`, `DELETE FROM projects WHERE id = ?`} {
				if _, err := tx.ExecContext(ctx, q, id); err != nil {
					return err
				}
			}
			return nil
		})
		e.projectMu.Unlock()
		if err != nil {
			return err
		}
		e.syncProxy(ctx)
		e.markDirty()
		e.Emit(ctx, Event{Type: "project.deleted", Severity: "warning", ProjectID: id, Message: "Project " + p.Name + " deleted"}, map[string]any{"volumes": volumes})
		return nil
	})
}

func (p *Project) lockKeys(only ...string) []string {
	out := []string{}
	for _, r := range p.Rows {
		if len(only) == 0 || slices.Contains(only, r.ID) {
			out = append(out, "service:"+r.ID)
		}
	}
	return out
}

// --- Shared variables ---

func (e *Engine) SetProjectEnv(ctx context.Context, id string, in []compose.EnvIn, revision int) (*Project, error) {
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, err
	}
	old := p.Vars()
	vars := []Var{}
	for i, v := range in {
		o, had := old[v.Key]
		if v.Value == nil && !had {
			return nil, apierr.BadField(fmt.Sprintf("variables[%d].value", i), "missing value")
		}
		if v.Value != nil {
			o = *v.Value
		}
		vars = append(vars, Var{v.Key, o})
	}
	if vars, err = checkVars(vars, "variables"); err != nil {
		return nil, err
	}
	_, err = e.saveLocked(ctx, p, p.Compose, saveOpts{env: &vars, revision: revision, message: "Shared variables of " + p.Name + " saved"})
	return p, err
}

// --- Compose ---

func (e *Engine) PutCompose(ctx context.Context, id, text string, revision int, dryRun bool) (*Project, []compose.Issue, error) {
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	iss, err := e.saveLocked(ctx, p, text, saveOpts{revision: revision, dryRun: dryRun, message: "compose.yaml of " + p.Name + " saved"})
	return p, iss, err
}

// ValidateCompose checks a YAML, with the variables and conflicts of a project if given.
func (e *Engine) ValidateCompose(ctx context.Context, projectID, text string, env []Var) ([]compose.Issue, *compose.File, map[string]*compose.Service, error) {
	f, iss := compose.Parse(text)
	if f == nil {
		return iss, nil, nil, nil
	}
	p := &Project{ID: "", Env: env}
	if projectID != "" {
		var err error
		if p, err = e.Project(ctx, projectID); err != nil {
			return nil, nil, nil, err
		}
		if env != nil {
			p.Env = env
		}
	}
	specs, iss := f.Validate(p.Vars())
	if len(compose.Errors(iss)) == 0 {
		err := e.conflicts(ctx, p, f, specs, saveOpts{dryRun: true})
		if ae, ok := err.(*apierr.Error); ok {
			for _, d := range ae.Details {
				line, col := f.Position(d.Field)
				iss = append(iss, compose.Issue{Level: "error", Line: line, Column: col, Path: d.Field, Message: d.Message})
			}
		} else if err != nil {
			return nil, nil, nil, err
		}
	}
	return iss, f, specs, nil
}

// --- Undeployed changes ---

type ServiceChange struct {
	ServiceID    string       `json:"serviceId"`
	Name         string       `json:"name"`
	DeployedName string       `json:"deployedName,omitempty"`
	Change       string       `json:"change"` // added | removed | changed
	Restart      bool         `json:"restart"`
	Keys         []KeyChange  `json:"keys"`
	SharedVars   []VarsChange `json:"sharedVariables"`
}

// KeyChange: variable values are never given (from and to are null).
type KeyChange struct {
	Key    string  `json:"key"`
	Change string  `json:"change"`
	From   *string `json:"from"`
	To     *string `json:"to"`
}

type VarsChange struct {
	Key    string `json:"key"`
	Change string `json:"change"`
}

type Changes struct {
	Revision int             `json:"revision"`
	Services []ServiceChange `json:"services"`
}

func varsDiff(a, b map[string]string) []VarsChange {
	out := []VarsChange{}
	for k, v := range b {
		if o, ok := a[k]; !ok {
			out = append(out, VarsChange{k, "added"})
		} else if o != v {
			out = append(out, VarsChange{k, "changed"})
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			out = append(out, VarsChange{k, "removed"})
		}
	}
	slices.SortFunc(out, func(x, y VarsChange) int { return strings.Compare(x.Key, y.Key) })
	return out
}

func envMap(f *compose.File, name string) map[string]string {
	m := map[string]string{}
	for _, v := range f.EnvVars(name) {
		if v.Value == nil {
			m[v.Key] = "\x00"
		} else {
			m[v.Key] = *v.Value
		}
	}
	return m
}

func (e *Engine) Changes(p *Project) Changes {
	out := Changes{Revision: p.Revision, Services: []ServiceChange{}}
	for _, r := range p.Rows {
		if !p.changed(r) {
			continue
		}
		c := ServiceChange{ServiceID: r.ID, Name: r.Name, DeployedName: r.DeployedName, Change: "changed", Restart: true, Keys: []KeyChange{}, SharedVars: []VarsChange{}}
		switch {
		case r.Removed:
			c.Change = "removed"
		case !r.Deployed():
			c.Change = "added"
		default:
			old, _ := p.deployedFile(r)
			cur := p.File.Clone()
			// Compared under the same name.
			if r.DeployedName != r.Name {
				cur.RenameService(r.Name, r.DeployedName)
			}
			for _, d := range compose.CompareService(old, cur, r.DeployedName) {
				if d.Key == "environment" {
					for _, v := range varsDiff(envMap(old, r.DeployedName), envMap(cur, r.DeployedName)) {
						c.Keys = append(c.Keys, KeyChange{Key: "environment." + v.Key, Change: v.Change})
					}
					continue
				}
				c.Keys = append(c.Keys, KeyChange{Key: d.Key, Change: d.Change, From: &d.From, To: &d.To})
			}
			if s := p.Specs[r.Name]; s != nil {
				c.SharedVars = varsDiff(varMap(r.env), p.Vars())
				if !s.UsesShared { // only ${…} references matter
					used := p.File.SharedRefs(r.Name)
					c.SharedVars = slices.DeleteFunc(c.SharedVars, func(v VarsChange) bool { return !used[v.Key] })
				}
			}
			c.Restart = r.DeployedName != r.Name || old.ServiceHash(r.DeployedName, varMap(r.env), true) != cur.ServiceHash(r.DeployedName, p.Vars(), true)
		}
		out.Services = append(out.Services, c)
	}
	return out
}

// Revert restores the compose file and variables to the live state.
func (e *Engine) Revert(ctx context.Context, id string, revision int) (*Project, error) {
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, err
	}
	attempted, err := e.attempted(ctx, id)
	if err != nil {
		return nil, err
	}
	f, renames := p.File.Clone(), map[string]string{}
	for _, r := range p.Rows {
		if !r.Deployed() {
			if !attempted[r.ID] { // added and never started
				f.RemoveService(r.Name)
				f.RemoveDependency(r.Name)
			}
			continue
		}
		if !r.Removed && !p.changed(r) {
			continue
		}
		name, node, iss := compose.ParseBlock(r.block)
		if len(iss) > 0 {
			return nil, composeError(iss)
		}
		if !r.Removed && name != r.Name {
			f.RenameService(r.Name, name)
			renames[r.Name] = name
		}
		f.SetService(name, node)
	}
	if top, iss := compose.Parse(p.depTop); len(iss) == 0 && p.depTop != "" {
		for _, d := range compose.Compare(f, top) {
			if d.Scope == "service" || (d.Change == "removed" && d.Scope != "top") {
				continue // an added volume stays as long as a service not started yet uses it
			}
			f.Apply(d, top)
		}
		f.Prune()
	}
	env := p.Env
	if p.hasDep {
		env = p.depEnv
	}
	text := f.String()
	_, err = e.saveLocked(ctx, p, text, saveOpts{env: &env, revision: revision, renames: renames, acceptIssues: true, message: "Changes to " + p.Name + " discarded"})
	return p, err
}

// attempted: services a deployment was already tried for.
func (e *Engine) attempted(ctx context.Context, projectID string) (map[string]bool, error) {
	l, err := store.Query(ctx, e.St.DB, store.String,
		`SELECT DISTINCT service_id FROM deployments WHERE project_id = ?`, projectID)
	m := map[string]bool{}
	for _, s := range l {
		m[s] = true
	}
	return m, err
}

// ComposeCheck = response of `POST /compose/validate`.
type ComposeCheck struct {
	Valid    bool             `json:"valid"`
	Issues   []compose.Issue  `json:"issues"`
	Services []ComposeService `json:"services"`
	Volumes  []string         `json:"volumes"`
	Networks []string         `json:"networks"`
}

type ComposeService struct {
	Name      string         `json:"name"`
	Source    SourceView     `json:"source"`
	Database  *DatabaseRef   `json:"database"`
	Ports     []compose.Port `json:"ports"`
	Domains   []string       `json:"domains"`
	DependsOn []string       `json:"dependsOn"`
}

func (e *Engine) CheckCompose(ctx context.Context, projectID, text string, env []Var) (*ComposeCheck, error) {
	iss, f, specs, err := e.ValidateCompose(ctx, projectID, text, env)
	if err != nil {
		return nil, err
	}
	out := &ComposeCheck{Valid: len(compose.Errors(iss)) == 0, Issues: append([]compose.Issue{}, iss...), Services: []ComposeService{}, Volumes: []string{}, Networks: []string{}}
	if f == nil {
		return out, nil
	}
	out.Volumes, out.Networks = append(out.Volumes, f.VolumeNames()...), append(out.Networks, f.NetworkNames()...)
	for _, n := range f.ServiceNames() {
		s := specs[n]
		if s == nil {
			continue
		}
		c := ComposeService{Name: n, Source: sourceView(s), Ports: append([]compose.Port{}, s.Ports...), Domains: []string{}, DependsOn: []string{}}
		if db := databaseOf(s); db != nil {
			c.Database = &DatabaseRef{db.Engine, db.Version}
		}
		for _, d := range s.Deploy.Domains {
			c.Domains = append(c.Domains, d.Host)
		}
		for _, d := range s.DependsOn {
			c.DependsOn = append(c.DependsOn, d.Service)
		}
		out.Services = append(out.Services, c)
	}
	return out, nil
}
