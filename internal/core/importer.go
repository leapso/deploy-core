package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/ids"
	"deploy-core/internal/store"
)

// --- Compose file tracked in a repository ---

type GitFile struct {
	AccountID  string `json:"accountId"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Path       string `json:"path"`
}

// fetchCompose reads a compose file in a repository; its `build: ./api` become Git addresses.
func (e *Engine) fetchCompose(ctx context.Context, g GitFile) (string, Commit, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	acc, err := e.accountOrNil(ctx, g.AccountID)
	if err != nil {
		return "", Commit{}, err
	}
	r, err := e.openRepo(ctx, g.Repository, g.Branch, acc)
	if err != nil {
		return "", Commit{}, err
	}
	defer r.close()
	text, err := r.read(ctx, g.Path)
	if err != nil {
		return "", Commit{}, err
	}
	f, iss := compose.Parse(text)
	if f == nil {
		return "", Commit{}, fmt.Errorf("%s, line %d: %s", g.Path, iss[0].Line, iss[0].Message)
	}
	dir := ""
	if i := strings.LastIndex(g.Path, "/"); i >= 0 {
		dir = g.Path[:i]
	}
	f.AbsoluteBuilds(g.Repository, g.Branch, dir, g.AccountID)
	return f.String(), r.commit, nil
}

// readGitFile normalizes the address given by the user, then reads the compose file.
func (e *Engine) readGitFile(ctx context.Context, g GitFile) (GitFile, string, error) {
	repo, err := cleanRepo(g.Repository)
	if err != nil {
		return g, "", fieldError("git.", err)
	}
	g.Repository, g.Path = repo, strings.Trim(g.Path, "/ ")
	if g.Path == "" {
		g.Path = "compose.yaml"
	}
	text, _, err := e.fetchCompose(ctx, g)
	if err != nil {
		return g, "", apierr.BadField("git", "%s", err)
	}
	return g, text, nil
}

func (e *Engine) checkGitLink(ctx context.Context, g GitLink) (GitLink, string, error) {
	file, text, err := e.readGitFile(ctx, GitFile{g.AccountID, g.Repository, g.Branch, g.Path})
	if err != nil {
		return g, "", err
	}
	t := store.Now()
	g.Repository, g.Path, g.CheckedAt, g.Error = file.Repository, file.Path, &t, ""
	return g, text, nil
}

// firstBase: the base is the last repository version applied or ignored. When linking, the
// compose file of Deploy stands in for it: everything that differs from the repository is offered.
func firstBase(current string) string {
	if current == "" {
		return "services: {}\n"
	}
	return current
}

// gitDiffs: what the repository changed since the base and Deploy does not have. Changes
// made in Deploy are not reported.
func gitDiffs(p *Project, remote string) []compose.Diff {
	out := []compose.Diff{}
	base, _ := compose.Parse(p.gitBase)
	rf, _ := compose.Parse(remote)
	if base == nil || rf == nil {
		return out
	}
	moved := map[string]bool{}
	for _, d := range compose.Compare(base, rf) {
		moved[d.ID] = true
	}
	for _, d := range compose.Compare(p.File, rf) {
		if moved[d.ID] || d.Scope == "service" && moved["service/"+d.Service+"/"] {
			out = append(out, d)
		}
	}
	return out
}

type GitChanges struct {
	Link    *GitLink       `json:"git"`
	Commit  Commit         `json:"commit"`
	Changes []compose.Diff `json:"changes"`
}

func (e *Engine) GitChanges(ctx context.Context, id string) (*GitChanges, error) {
	p, text, c, err := e.fetchProjectGit(ctx, id)
	if err != nil {
		return nil, err
	}
	return &GitChanges{p.Git, c, gitDiffs(p, text)}, nil
}

// fetchProjectGit reads the linked repository and records the number of differences.
func (e *Engine) fetchProjectGit(ctx context.Context, id string) (*Project, string, Commit, error) {
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, "", Commit{}, err
	}
	if p.Git == nil {
		return nil, "", Commit{}, apierr.Conflict("no_git_link", "this project doesn't follow a repository's compose file")
	}
	g := *p.Git
	text, c, ferr := e.fetchCompose(ctx, GitFile{g.AccountID, g.Repository, g.Branch, g.Path})
	if ctx.Err() != nil {
		return nil, "", c, ctx.Err()
	}
	t := store.Now()
	g.CheckedAt, g.Error = &t, ""
	n := p.GitChanges
	if ferr != nil {
		g.Error = ferr.Error()
	} else {
		n = len(gitDiffs(p, text))
	}
	_ = e.St.Exec(ctx, `UPDATE projects SET git_json = ?, git_changes = ? WHERE id = ? AND git_json != ''`, store.JSON(g), n, id)
	if n > 0 && p.GitChanges == 0 && ferr == nil {
		e.Emit(ctx, Event{Type: "project.git_changes", Severity: "warning", ProjectID: id, Message: "The compose file of " + p.Name + " changed in Git"}, map[string]any{"changes": n, "commitSha": c.SHA})
	}
	p.Git, p.GitChanges = &g, n
	if ferr != nil {
		return nil, "", c, apierr.New(502, "git_error", "%s", ferr)
	}
	return p, text, c, nil
}

func (e *Engine) checkGitLinkChanges(id string) {
	ctx, cancel := detached(2 * time.Minute)
	defer cancel()
	if _, _, _, err := e.fetchProjectGit(ctx, id); err != nil {
		e.Log.Warn("git link", "project", id, "err", err)
	}
}

type GitResolve struct {
	Commit string            `json:"commit"` // commit shown to the person
	Items  map[string]string `json:"items"`  // difference id → apply | ignore
}

func (e *Engine) ResolveGit(ctx context.Context, id string, in GitResolve) (*Project, int, error) {
	if len(in.Items) == 0 {
		return nil, 0, apierr.BadField("items", "no difference chosen")
	}
	_, text, c, err := e.fetchProjectGit(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if in.Commit != "" && in.Commit != c.SHA {
		return nil, 0, apierr.Conflict("git_changed", "the repository changed again: review the differences")
	}
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	remote, _ := compose.Parse(text)
	base, _ := compose.Parse(p.gitBase)
	if base == nil {
		return nil, 0, apierr.Conflict("no_git_link", "this project no longer follows a repository's compose file")
	}
	f, n := p.File.Clone(), 0
	diffs := gitDiffs(p, text)
	for k, act := range in.Items {
		i := slices.IndexFunc(diffs, func(d compose.Diff) bool { return d.ID == k })
		if i < 0 {
			return nil, 0, apierr.BadField("items", "unknown difference: %s", k)
		}
		if act != "apply" && act != "ignore" {
			return nil, 0, apierr.BadField("items", "apply or ignore expected for %s", k)
		}
	}
	for _, d := range diffs { // in file order
		act := in.Items[d.ID]
		if act == "" {
			continue
		}
		if act == "apply" {
			f.Apply(d, remote)
			n++
		}
		// Applied or ignored, the difference has been seen: the base joins the repository.
		if d.Scope == "service" && d.Key != "" && !base.HasService(d.Service) {
			d.Key = ""
		}
		base.Apply(d, remote)
	}
	b := base.String()
	if b == "" {
		b = "services: {}\n"
	}
	if n > 0 {
		if _, err := e.saveLocked(ctx, p, f.String(), saveOpts{gitBase: &b, message: "Compose of " + p.Name + " updated from Git"}); err != nil {
			return nil, 0, err
		}
	} else if err := e.St.Exec(ctx, `UPDATE projects SET git_base_enc = ? WHERE id = ?`, e.seal(b), id); err != nil {
		return nil, 0, err
	}
	p.gitBase = b
	p.GitChanges = len(gitDiffs(p, text))
	return p, n, e.St.Exec(ctx, `UPDATE projects SET git_changes = ? WHERE id = ?`, p.GitChanges, id)
}

// --- Import ---

type ImportIn struct {
	Compose string            `json:"compose"`
	Git     *GitFile          `json:"git"` // instead of compose
	Env     []Var             `json:"env"`
	Names   map[string]string `json:"names"`   // service → new name
	Volumes map[string]string `json:"volumes"` // volume → new name
	Skip    []string          `json:"skipReplacements"`
	GroupID string            `json:"groupId"`
	Group   string            `json:"groupName"` // creates a group
	Deploy  bool              `json:"deploy"`
}

type ImportName struct {
	Name     string `json:"name"`
	NewName  string `json:"newName"`
	Conflict bool   `json:"conflict"` // name already taken in the project
}

type ImportVar struct {
	Key      string `json:"key"`
	Conflict bool   `json:"conflict"` // already defined with another value: the one of the project is kept
}

type ImportPreview struct {
	Services     []ImportName        `json:"services"`
	Volumes      []ImportName        `json:"volumes"`
	Networks     []string            `json:"sharedNetworksToCreate"`
	Replacements []compose.Reference `json:"replacements"`
	Variables    []ImportVar         `json:"variables"`
	Missing      []string            `json:"missingVariables"` // referenced but defined nowhere
	Issues       []compose.Issue     `json:"issues"`
	Conflicts    []apierr.Field      `json:"conflicts"` // ports and domains already taken
	Compose      string              `json:"compose"`   // result of the merge
	file         *compose.File
	env          []Var
}

func freeName(want string, taken map[string]bool) string {
	n := want
	for i := 2; taken[n]; i++ {
		n = fmt.Sprintf("%s-%d", want, i)
	}
	taken[n] = true
	return n
}

func (e *Engine) preview(ctx context.Context, p *Project, in ImportIn, text string) (*ImportPreview, error) {
	src, iss := compose.Parse(text)
	if src == nil {
		return nil, composeError(iss)
	}
	names := src.ServiceNames()
	if len(names) == 0 {
		return nil, apierr.BadField("compose", "no services in this compose file")
	}
	out := &ImportPreview{Services: []ImportName{}, Volumes: []ImportName{}, Networks: []string{}, Replacements: []compose.Reference{}, Variables: []ImportVar{}, Missing: []string{}, Issues: []compose.Issue{}, Conflicts: []apierr.Field{}}
	rename := func(field string, list, existing []string, asked map[string]string) (map[string]string, []ImportName, error) {
		taken, m, view := map[string]bool{}, map[string]string{}, []ImportName{}
		for _, n := range existing {
			taken[n] = true
		}
		for k, v := range asked {
			if !slices.Contains(list, k) {
				return nil, nil, apierr.BadField(field, "%s is not in the imported compose file", k)
			}
			if !compose.NameRe.MatchString(v) {
				return nil, nil, apierr.BadField(field+"."+k, "invalid name: %s", v)
			}
			if taken[v] {
				return nil, nil, apierr.BadField(field+"."+k, "%s is already taken", v)
			}
			taken[v], m[k] = true, v
		}
		for _, n := range list {
			c := slices.Contains(existing, n)
			if m[n] == "" {
				m[n] = freeName(n, taken)
			}
			view = append(view, ImportName{n, m[n], c})
		}
		return m, view, nil
	}
	svc, view, err := rename("names", names, p.File.ServiceNames(), in.Names)
	if err != nil {
		return nil, err
	}
	out.Services = view
	vol, view, err := rename("volumes", src.VolumeNames(), p.File.VolumeNames(), in.Volumes)
	if err != nil {
		return nil, err
	}
	out.Volumes = view
	out.Replacements = src.References(svc)
	skip := map[string]bool{}
	for _, s := range in.Skip {
		skip[s] = true
	}
	if out.env, err = checkVars(in.Env, "env"); err != nil {
		return nil, err
	}
	cur := p.Vars()
	merged := slices.Clone(p.Env)
	for _, v := range out.env {
		o, had := cur[v.Key]
		out.Variables = append(out.Variables, ImportVar{v.Key, had && o != v.Value})
		if !had {
			merged = append(merged, v)
		}
	}
	out.env = merged
	vars := varMap(merged)
	miss := map[string]bool{}
	for _, n := range names {
		for k := range src.SharedRefs(n) {
			if _, ok := vars[k]; !ok && !miss[k] {
				miss[k] = true
				out.Missing = append(out.Missing, k)
			}
		}
	}
	slices.Sort(out.Missing)
	out.file = p.File.Clone()
	out.file.Merge(src, svc, vol, skip)
	out.Compose = out.file.String()
	specs, iss := out.file.Validate(vars)
	out.Issues = append(out.Issues, iss...)
	for _, n := range out.file.NetworkNames() {
		if dn, shared := p.networkName(out.file, n); shared && !e.sharedNetworkExists(ctx, dn) {
			out.Networks = append(out.Networks, dn)
		}
	}
	if err := e.conflicts(ctx, p, out.file, specs, saveOpts{dryRun: true, createNetworks: true}); err != nil {
		ae, ok := err.(*apierr.Error)
		if !ok {
			return nil, err
		}
		out.Conflicts = ae.Details
	}
	return out, nil
}

func (e *Engine) importText(ctx context.Context, in ImportIn) (string, error) {
	if in.Git == nil {
		if strings.TrimSpace(in.Compose) == "" {
			return "", apierr.BadField("compose", "missing compose file")
		}
		return in.Compose, nil
	}
	_, text, err := e.readGitFile(ctx, *in.Git)
	return text, err
}

func (e *Engine) ImportPreview(ctx context.Context, id string, in ImportIn) (*ImportPreview, error) {
	text, err := e.importText(ctx, in)
	if err != nil {
		return nil, err
	}
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, err
	}
	return e.preview(ctx, p, in, text)
}

func (e *Engine) Import(ctx context.Context, id string, in ImportIn) (*Project, []string, *Job, error) {
	text, err := e.importText(ctx, in)
	if err != nil {
		return nil, nil, nil, err
	}
	p, list, err := func() (*Project, []string, error) {
		e.projectMu.Lock()
		defer e.projectMu.Unlock()
		p, err := e.Project(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		v, err := e.preview(ctx, p, in, text)
		if err != nil {
			return nil, nil, err
		}
		o := saveOpts{env: &v.env, createNetworks: true, groupID: in.GroupID, message: fmt.Sprintf("%d services imported into %s", len(v.Services), p.Name)}
		if in.GroupID != "" && !slices.ContainsFunc(p.Groups, func(g Group) bool { return g.ID == in.GroupID }) {
			return nil, nil, apierr.BadField("groupId", "unknown group")
		}
		if n := strings.TrimSpace(in.Group); n != "" && in.GroupID == "" {
			o.groupID = "grp_" + ids.Token(6)
			p.Groups = append(p.Groups, Group{ID: o.groupID, Name: short(n, 60), ServiceIDs: []string{}})
		}
		for _, s := range v.Services {
			if o.groupID != "" {
				o.inGroup = append(o.inGroup, s.NewName)
			}
		}
		if _, err := e.saveLocked(ctx, p, v.file.String(), o); err != nil {
			return nil, nil, err
		}
		list := []string{}
		for _, s := range v.Services {
			list = append(list, p.Row(s.NewName).ID)
		}
		return p, list, nil
	}()
	if err != nil {
		return nil, nil, nil, err
	}
	var job *Job
	if in.Deploy {
		job, err = e.Deploy(ctx, DeployRequest{ProjectID: id, ServiceIDs: list, Trigger: "import"})
	}
	return p, list, job, err
}
