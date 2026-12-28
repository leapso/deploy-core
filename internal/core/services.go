package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/store"
)

type SourceView struct {
	Type       string `json:"type"` // git | image
	Image      string `json:"image,omitempty"`
	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Directory  string `json:"directory,omitempty"`
	Dockerfile string `json:"dockerfile,omitempty"`
	Target     string `json:"target,omitempty"`
	AccountID  string `json:"accountId,omitempty"`
}

type DomainView struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	HTTPS    bool   `json:"https"`
	URL      string `json:"url"`
	Deployed bool   `json:"deployed"` // already served by Caddy
}

type DatabaseRef struct {
	Engine  string `json:"engine"`
	Version string `json:"version"`
}

// ServiceView = one line of `GET /services`.
type ServiceView struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	ProjectID   string       `json:"projectId"`
	ProjectName string       `json:"projectName"`
	GroupID     string       `json:"groupId,omitempty"`
	Type        string       `json:"type"` // app | database
	Database    *DatabaseRef `json:"database"`
	Source      SourceView   `json:"source"`
	ServiceState
	Changed        bool           `json:"changed"` // settings saved but not deployed
	Removed        bool           `json:"removed"` // removed from the compose file, deleted at the next deployment
	Addresses      []string       `json:"addresses"`
	Domains        []DomainView   `json:"domains"`
	Ports          []compose.Port `json:"ports"`
	CPUPercent     *float64       `json:"cpuPercent"`
	MemoryBytes    *int64         `json:"memoryBytes"`
	MemoryLimit    int64          `json:"memoryLimitBytes"`
	Update         *ImageUpdate   `json:"imageUpdate"`
	LastDeployment *Deployment    `json:"lastDeployment"`
	CreatedAt      time.Time      `json:"createdAt"`
}

type HealthView struct {
	Command     string `json:"command"`
	Interval    string `json:"interval"`
	Timeout     string `json:"timeout"`
	StartPeriod string `json:"startPeriod"`
	Retries     int    `json:"retries"`
}

// ServiceConfig = the saved settings, in the form accepted by PATCH.
type ServiceConfig struct {
	Source      SourceView      `json:"source"`
	Auto        bool            `json:"auto"`
	Command     string          `json:"command"`
	Restart     string          `json:"restart"`
	Replicas    int             `json:"replicas"`
	DependsOn   []string        `json:"dependsOn"`
	Expose      []int           `json:"expose"`
	Ports       []compose.Port  `json:"ports"`
	Domains     []DomainView    `json:"domains"`
	Redirects   []string        `json:"redirects"`
	Volumes     []compose.Mount `json:"volumes"`
	Networks    []string        `json:"networks"`
	Healthcheck *HealthView     `json:"healthcheck"`
	CPUs        float64         `json:"cpus"`
	MemoryBytes int64           `json:"memoryBytes"`
	Strategy    string          `json:"strategy"`
	SharedEnv   bool            `json:"sharedEnv"`
}

type ServiceDetail struct {
	ServiceView
	Revision     int             `json:"revision"`
	Config       *ServiceConfig  `json:"config"` // null if the service was removed from the compose file
	Dependents   []ServiceRef    `json:"dependents"`
	Containers   []ContainerView `json:"containers"`
	Deployment   *Deployment     `json:"deployment"` // live version
	Warnings     []Warning       `json:"warnings"`
	StopRequired bool            `json:"stopRequired"` // the old version is stopped before the new one (port or volume)
}

func sourceView(s *compose.Service) SourceView {
	if s == nil {
		return SourceView{Type: "image"}
	}
	if b := s.Build; b != nil {
		return SourceView{Type: "git", Repository: b.Repository, Branch: b.Branch, Directory: b.Directory, Dockerfile: b.Dockerfile, Target: b.Target, AccountID: s.Deploy.GitAccount}
	}
	return SourceView{Type: "image", Image: s.Image}
}

// addresses: name and ports of the service on its network ("api:8080").
func (e *Engine) addresses(ctx context.Context, r *ServiceRow, s *compose.Service) []string {
	set := map[int]bool{}
	for _, p := range s.Expose {
		set[p] = true
	}
	for _, d := range s.Deploy.Domains {
		set[d.Port] = true
	}
	for _, p := range s.Ports {
		set[p.Container] = true
	}
	if len(set) == 0 {
		if db := databaseOf(s); db != nil {
			set[db.Port] = true
		} else if r.DeploymentID != "" {
			if cs := serviceContainers(e.containers(ctx), r.ID, r.DeploymentID); len(cs) > 0 {
				for _, p := range cs[0].Ports {
					set[p.Container] = true
				}
			}
		}
	}
	out := []string{}
	for _, p := range slices.Sorted(maps.Keys(set)) {
		out = append(out, fmt.Sprintf("%s:%d", s.Name, p))
	}
	return out
}

func (d domainSet) view(list []compose.Domain) []DomainView {
	out := []DomainView{}
	for _, x := range list {
		out = append(out, DomainView{x.Host, x.Port, x.HTTPS, siteURL(x.Host, x.HTTPS), d[x.Host]})
	}
	return out
}

type domainSet map[string]bool

func (e *Engine) serviceView(ctx context.Context, p *Project, r *ServiceRow, st ServiceState, last map[string]*Deployment) ServiceView {
	spec := p.Specs[r.Name]
	served := domainSet{}
	var dep *compose.Service
	if r.Deployed() {
		_, dep = p.deployedFile(r)
	}
	if dep != nil {
		for _, d := range dep.Deploy.Domains {
			served[d.Host] = true
		}
	}
	if r.Removed || spec == nil {
		spec = dep
	}
	v := ServiceView{ID: r.ID, Name: r.Name, ProjectID: p.ID, ProjectName: p.Name, GroupID: p.groupOf(r.ID), Type: "app", Source: sourceView(spec), ServiceState: st,
		Changed: p.changed(r), Removed: r.Removed, Addresses: []string{}, Domains: []DomainView{}, Ports: []compose.Port{}, Update: r.Update, LastDeployment: last[r.ID], CreatedAt: r.CreatedAt}
	if spec != nil {
		v.Addresses, v.Domains, v.Ports, v.MemoryLimit = e.addresses(ctx, r, spec), served.view(spec.Deploy.Domains), spec.Ports, spec.MemoryBytes
		if db := databaseOf(spec); db != nil {
			v.Type, v.Database = "database", &DatabaseRef{db.Engine, db.Version}
		}
	}
	if r.DeploymentID != "" {
		for _, c := range serviceContainers(e.containers(ctx), r.ID, r.DeploymentID) {
			if u := e.usage.get(c.ID); u != nil && c.State == "running" {
				if v.CPUPercent == nil {
					v.CPUPercent, v.MemoryBytes = new(float64), new(int64)
				}
				*v.CPUPercent += u.CPUPercent
				*v.MemoryBytes += u.MemoryUsedBytes
			}
		}
	}
	return v
}

// Services lists the services of a project, or of the whole server.
func (e *Engine) Services(ctx context.Context, projectID string, states []string) ([]ServiceView, error) {
	var list []*Project
	if projectID != "" {
		p, err := e.Project(ctx, projectID)
		if err != nil {
			return nil, err
		}
		list = []*Project{p}
	} else {
		var err error
		if list, err = e.Projects(ctx); err != nil {
			return nil, err
		}
	}
	last, err := e.lastDeployments(ctx)
	if err != nil {
		return nil, err
	}
	out := []ServiceView{}
	for _, p := range list {
		st := e.states(ctx, p)
		for _, r := range p.ordered() {
			if len(states) > 0 && !slices.Contains(states, st[r.ID].State) {
				continue
			}
			out = append(out, e.serviceView(ctx, p, r, st[r.ID], last))
		}
	}
	return out, nil
}

// ordered: services in file order, then those that were removed from it.
func (p *Project) ordered() []*ServiceRow {
	out := []*ServiceRow{}
	for _, n := range p.File.ServiceNames() {
		if r := p.Row(n); r != nil {
			out = append(out, r)
		}
	}
	for _, r := range p.Rows {
		if r.Removed {
			out = append(out, r)
		}
	}
	return out
}

func (e *Engine) ServiceDetail(ctx context.Context, id string) (*ServiceDetail, error) {
	p, r, err := e.Service(ctx, id)
	if err != nil {
		return nil, err
	}
	last, err := e.lastDeployments(ctx)
	if err != nil {
		return nil, err
	}
	d := &ServiceDetail{ServiceView: e.serviceView(ctx, p, r, e.states(ctx, p)[r.ID], last), Revision: p.Revision, Dependents: []ServiceRef{}, Containers: []ContainerView{}, Warnings: []Warning{}}
	names, cur := e.serviceNames(ctx)
	for _, c := range serviceContainers(e.containers(ctx), r.ID, "") {
		d.Containers = append(d.Containers, e.containerView(c, names, cur))
	}
	if r.DeploymentID != "" {
		if x, err := e.Deployment(ctx, r.DeploymentID); err == nil {
			d.Deployment = x
		}
	}
	if s := p.Specs[r.Name]; s != nil && !r.Removed {
		d.Config = p.config(r, s, d.Domains)
		d.StopRequired = stopFirst(s)
		for _, w := range warnings(p.Issues) {
			if w.Path == "services."+r.Name || strings.HasPrefix(w.Path, "services."+r.Name+".") {
				d.Warnings = append(d.Warnings, w)
			}
		}
	}
	for _, n := range p.dependents(r.Name) {
		d.Dependents = append(d.Dependents, ServiceRef{p.Row(n).ID, n})
	}
	return d, nil
}

func (p *Project) dependents(name string) []string {
	return p.users(func(s *compose.Service) bool {
		return slices.ContainsFunc(s.DependsOn, func(d compose.Dependency) bool { return d.Service == name })
	})
}

func (p *Project) config(r *ServiceRow, s *compose.Service, domains []DomainView) *ServiceConfig {
	c := &ServiceConfig{Source: sourceView(s), Auto: s.Deploy.Auto, Command: p.File.CommandText(r.Name), Restart: s.Restart, Replicas: s.Replicas, DependsOn: []string{},
		Expose: s.Expose, Ports: s.Ports, Domains: domains, Redirects: s.Deploy.Redirects, Volumes: s.Volumes, Networks: s.Networks, CPUs: s.CPUs, MemoryBytes: s.MemoryBytes,
		Strategy: s.Deploy.Strategy, SharedEnv: s.UsesShared}
	if c.Redirects == nil {
		c.Redirects = []string{}
	}
	for _, d := range s.DependsOn {
		c.DependsOn = append(c.DependsOn, d.Service)
	}
	if h := s.Healthcheck; h != nil {
		c.Healthcheck = &HealthView{compose.HealthCommand(h.Test), h.Interval.String(), h.Timeout.String(), h.StartPeriod.String(), h.Retries}
	}
	return c
}

// --- Creation ---

type BackupIn struct {
	DestinationID string `json:"destinationId"`
	Frequency     string `json:"frequency"`
	Time          string `json:"time"`
	Weekday       *int   `json:"weekday"`
	MonthDay      *int   `json:"monthDay"`
	RetentionDays int    `json:"retentionDays"`
}

type createItem struct {
	name, group string
	backup      *BackupIn
	fields      map[string]json.RawMessage
}

func fieldError(prefix string, err error) error {
	if f, ok := err.(*compose.FieldErr); ok {
		return apierr.BadField(prefix+f.Field, "%s", f.Message)
	}
	if ae, ok := err.(*apierr.Error); ok {
		c := *ae
		c.Details = slices.Clone(ae.Details)
		for i := range c.Details {
			if c.Details[i].Line == 0 && !strings.HasPrefix(c.Details[i].Field, "services.") {
				c.Details[i].Field = prefix + c.Details[i].Field
			}
		}
		return &c
	}
	return err
}

// CreateServices adds one or more services to the compose file.
func (e *Engine) CreateServices(ctx context.Context, projectID string, items []map[string]json.RawMessage, deploy, dryRun bool) (*Project, []string, *Job, error) {
	if len(items) == 0 || len(items) > 30 {
		return nil, nil, nil, apierr.BadField("services", "between 1 and 30 services")
	}
	parsed, err := parseItems(items)
	if err != nil {
		return nil, nil, nil, err
	}
	p, ids, err := e.addServices(ctx, projectID, parsed, dryRun)
	if err != nil || dryRun || !deploy {
		return p, ids, nil, err
	}
	job, err := e.Deploy(ctx, DeployRequest{ProjectID: p.ID, ServiceIDs: ids, Trigger: "create"})
	return p, ids, job, err
}

func parseItems(items []map[string]json.RawMessage) ([]createItem, error) {
	parsed := []createItem{}
	for i, raw := range items {
		it := createItem{fields: map[string]json.RawMessage{}}
		for k, v := range raw {
			var err error
			switch k {
			case "name":
				err = json.Unmarshal(v, &it.name)
			case "groupId":
				if string(v) != "null" {
					err = json.Unmarshal(v, &it.group)
				}
			case "backup":
				err = json.Unmarshal(v, &it.backup)
			default:
				it.fields[k] = v
			}
			if err != nil {
				return nil, apierr.BadField(fmt.Sprintf("services[%d].%s", i, k), "invalid format")
			}
		}
		if !compose.NameRe.MatchString(it.name) {
			return nil, apierr.BadField(fmt.Sprintf("services[%d].name", i), "invalid name: lowercase letters, digits and hyphens")
		}
		if it.fields["source"] == nil {
			return nil, apierr.BadField(fmt.Sprintf("services[%d].source", i), "missing source")
		}
		parsed = append(parsed, it)
	}
	return parsed, nil
}

// addServices saves the services and their backup routines.
func (e *Engine) addServices(ctx context.Context, projectID string, parsed []createItem, dryRun bool) (*Project, []string, error) {
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	p, err := e.Project(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	f := p.File.Clone()
	names := []string{}
	for i, it := range parsed {
		pre := fmt.Sprintf("services[%d].", i)
		if f.HasService(it.name) {
			return nil, nil, &apierr.Error{Status: 409, Code: "name_taken", Message: it.name + " already exists in this project", Details: []apierr.Field{{Field: pre + "name", Message: "name already taken"}}}
		}
		if it.group != "" && !slices.ContainsFunc(p.Groups, func(g Group) bool { return g.ID == it.group }) {
			return nil, nil, apierr.BadField(pre+"groupId", "unknown group")
		}
		var src compose.Source
		if err := json.Unmarshal(it.fields["source"], &src); err != nil {
			return nil, nil, apierr.BadField(pre+"source", "invalid format")
		}
		f.NewService(it.name)
		if src.Type == "database" {
			delete(it.fields, "source")
			if err := newDatabase(f, it.name, src); err != nil {
				return nil, nil, fieldError(pre, err)
			}
		} else if it.fields["restart"] == nil {
			it.fields["restart"] = json.RawMessage(`"unless-stopped"`)
		}
		if _, err := f.Patch(it.name, it.fields); err != nil {
			return nil, nil, fieldError(pre, err)
		}
		if it.backup != nil {
			if err := e.checkPlan(ctx, planFrom(it.backup)); err != nil {
				return nil, nil, fieldError(pre+"backup.", err)
			}
		}
		names = append(names, it.name)
	}
	what := "Service " + names[0] + " created"
	if len(names) > 1 {
		what = fmt.Sprintf("%d services created", len(names))
	}
	o := saveOpts{dryRun: dryRun, message: what}
	if _, err := e.saveLocked(ctx, p, f.String(), o); err != nil || dryRun {
		return p, nil, err
	}
	for _, it := range parsed {
		if it.group != "" {
			p.moveToGroup(p.Row(it.name).ID, it.group)
		}
	}
	if err := e.St.Exec(ctx, `UPDATE projects SET groups_json = ? WHERE id = ?`, store.JSON(p.Groups), p.ID); err != nil {
		return nil, nil, err
	}
	svcIDs := []string{}
	for _, it := range parsed {
		r := p.Row(it.name)
		svcIDs = append(svcIDs, r.ID)
		if it.backup == nil {
			continue
		}
		base := planFrom(it.backup)
		base.ProjectID, base.ServiceID = p.ID, r.ID
		if databaseOf(p.Specs[it.name]) != nil {
			base.Kind = "database"
			if _, err := e.insertPlan(ctx, base); err != nil {
				return nil, nil, err
			}
			continue
		}
		for _, m := range p.Specs[it.name].Volumes { // one routine per volume
			if m.Type == "volume" && m.Source != "" {
				pl := *base
				pl.Kind, pl.Volume = "volume", m.Source
				if _, err := e.insertPlan(ctx, &pl); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	return p, svcIDs, nil
}

// --- Changes ---

type PatchResult struct {
	Keys    []string // changed compose keys
	Restart bool     // the container will have to be recreated
	Job     *Job
}

// rename changes the name of a service in the compose file and records it for saving.
func (o *saveOpts) rename(f *compose.File, old, name string) error {
	if name == old {
		return nil
	}
	if f.HasService(name) {
		return apierr.Conflict("name_taken", "%s already exists in this project", name)
	}
	f.RenameService(old, name)
	o.renames = map[string]string{old: name}
	return nil
}

// PatchService changes the settings. deploy: applies them right away.
func (e *Engine) PatchService(ctx context.Context, id string, in map[string]json.RawMessage, revision int, deploy, dryRun bool) (*PatchResult, error) {
	return e.changeService(ctx, id, revision, deploy, dryRun, func(p *Project, r *ServiceRow, f *compose.File, o *saveOpts) ([]string, error) {
		name := r.Name
		if raw, ok := in["name"]; ok {
			if err := json.Unmarshal(raw, &name); err != nil || !compose.NameRe.MatchString(name) {
				return nil, apierr.BadField("name", "invalid name: lowercase letters, digits and hyphens")
			}
			delete(in, "name")
			if err := o.rename(f, r.Name, name); err != nil {
				return nil, err
			}
		}
		if raw, ok := in["groupId"]; ok {
			var g *string
			if err := json.Unmarshal(raw, &g); err != nil {
				return nil, apierr.BadField("groupId", "invalid format")
			}
			if g == nil {
				g = new(string)
			}
			if *g != "" && !slices.ContainsFunc(p.Groups, func(x Group) bool { return x.ID == *g }) {
				return nil, apierr.BadField("groupId", "unknown group")
			}
			delete(in, "groupId")
			o.groupID, o.inGroup = *g, []string{name}
		}
		keys, err := f.Patch(name, in)
		if err != nil {
			return nil, fieldError("", err)
		}
		if o.renames != nil {
			keys = append([]string{"name"}, keys...)
		}
		return keys, nil
	})
}

// PutServiceCompose replaces the YAML block of the service (the name may change).
func (e *Engine) PutServiceCompose(ctx context.Context, id, text string, revision int, deploy, dryRun bool) (*PatchResult, error) {
	name, node, iss := compose.ParseBlock(text)
	if len(iss) > 0 {
		return nil, composeError(iss)
	}
	return e.changeService(ctx, id, revision, deploy, dryRun, func(p *Project, r *ServiceRow, f *compose.File, o *saveOpts) ([]string, error) {
		if err := o.rename(f, r.Name, name); err != nil {
			return nil, err
		}
		before := f.Clone()
		f.SetService(name, node)
		if s, _ := f.Service(name, p.Vars()); s != nil { // a volume named in the block is declared automatically
			for _, m := range s.Volumes {
				if m.Type == "volume" && m.Source != "" && compose.NameRe.MatchString(m.Source) {
					f.AddTop("volumes", m.Source, false)
				}
			}
		}
		keys := []string{}
		for _, d := range compose.CompareService(before, f, name) {
			keys = append(keys, d.Key)
		}
		return keys, nil
	})
}

func (e *Engine) SetServiceEnv(ctx context.Context, id string, vars []compose.EnvIn, shared *bool, revision int, deploy bool) (*PatchResult, error) {
	if vars == nil {
		vars = []compose.EnvIn{}
	}
	raw, _ := json.Marshal(vars)
	in := map[string]json.RawMessage{"environment": raw}
	if shared != nil {
		in["sharedEnv"] = json.RawMessage(store.JSON(*shared))
	}
	return e.PatchService(ctx, id, in, revision, deploy, false)
}

func (e *Engine) changeService(ctx context.Context, id string, revision int, deploy, dryRun bool, edit func(*Project, *ServiceRow, *compose.File, *saveOpts) ([]string, error)) (*PatchResult, error) {
	res := &PatchResult{}
	var pid string
	if err := func() error {
		e.projectMu.Lock()
		defer e.projectMu.Unlock()
		p, r, err := e.savedService(ctx, id)
		if err != nil {
			return err
		}
		pid = p.ID
		f := p.File.Clone()
		o := saveOpts{revision: revision, dryRun: dryRun, message: "Settings of " + r.Name + " saved"}
		if res.Keys, err = edit(p, r, f, &o); err != nil {
			return err
		}
		name := r.Name
		if n := o.renames[name]; n != "" {
			name = n
		}
		res.Restart = !r.Deployed() || f.ServiceHash(name, p.Vars(), true) != p.deployedRuntime(r) || name != r.DeployedName
		_, err = e.saveLocked(ctx, p, f.String(), o)
		return err
	}(); err != nil || dryRun {
		return res, err
	}
	if deploy {
		job, err := e.Deploy(ctx, DeployRequest{ProjectID: pid, ServiceIDs: []string{id}, Trigger: "config", KeepCode: true})
		if err != nil {
			return nil, err
		}
		res.Job = job
	}
	return res, nil
}

func (p *Project) deployedRuntime(r *ServiceRow) string {
	f, _ := p.deployedFile(r)
	return f.ServiceHash(r.DeployedName, varMap(r.env), true)
}

// DeleteService removes the service from the compose file and deletes its containers. Its volumes stay.
func (e *Engine) DeleteService(ctx context.Context, id string) (*Job, error) {
	p, r, err := e.Service(ctx, id)
	if err != nil {
		return nil, err
	}
	return e.StartJob(ctx, JobSpec{Type: "delete", Title: "Delete " + r.Name, ProjectID: p.ID, ServiceIDs: []string{id}, Locks: p.lockKeys(id),
		Steps: []Step{{ID: "config", Label: "Remove from compose"}, {ID: "containers", Label: "Delete containers"}}}, func(ctx context.Context, j *JobRun) error {
		if err := j.Do(ctx, "config", func() error {
			if r.Removed {
				return nil
			}
			_, err := e.editCompose(ctx, p.ID, "Service "+r.Name+" removed", func(p *Project, f *compose.File) error {
				if r = p.RowByID(id); r == nil {
					return apierr.NotFound("service")
				}
				f.RemoveService(r.Name)
				f.RemoveDependency(r.Name)
				return nil
			})
			return err
		}); err != nil {
			return err
		}
		return j.Do(ctx, "containers", func() error { return e.dropService(ctx, j, p.ID, id, r.Name) })
	})
}

func (e *Engine) removeContainers(ctx context.Context, j *JobRun, service string, list []dockerx.ContainerInfo) error {
	for _, c := range list {
		j.Info(service, "Deleting %s", c.Name)
		_ = e.Docker.Stop(ctx, c.ID, 10*time.Second)
		if err := e.Docker.Remove(ctx, c.ID); err != nil {
			return err
		}
	}
	return nil
}

// dropService deletes the containers, then the row, of a service removed from the compose file.
func (e *Engine) dropService(ctx context.Context, j *JobRun, projectID, id, name string) error {
	list, err := e.Docker.ServiceContainers(ctx, id)
	if err != nil {
		return err
	}
	e.removeRoutes(ctx, id)
	if err := e.removeContainers(ctx, j, name, list); err != nil {
		return err
	}
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	for _, q := range []string{`DELETE FROM backup_plans WHERE service_id = ? AND kind = 'database'`, `DELETE FROM services WHERE id = ?`} {
		if err := e.St.Exec(ctx, q, id); err != nil {
			return err
		}
	}
	e.markDirty()
	if p, err := e.Project(ctx, projectID); err == nil {
		p.cleanGroups()
		_ = e.St.Exec(ctx, `UPDATE projects SET groups_json = ? WHERE id = ?`, store.JSON(p.Groups), projectID)
		_ = e.removeProjectNetworks(ctx, projectID, p)
	}
	e.syncProxy(ctx)
	e.Emit(ctx, Event{Type: "service.deleted", Severity: "warning", ProjectID: projectID, ServiceID: id, Message: "Service " + name + " deleted"})
	return nil
}

// --- Start, stop, restart ---

// Power acts on the live containers without recreating anything. action: start | stop | restart.
func (e *Engine) Power(ctx context.Context, projectID string, only []string, action string) (*Job, error) {
	p, err := e.Project(ctx, projectID)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, id := range only {
		want[id] = true
	}
	st := e.states(ctx, p)
	rows := []*ServiceRow{}
	for _, r := range p.startOrder() {
		if r.DeploymentID == "" || (len(only) > 0 && !want[r.ID]) {
			continue
		}
		if len(only) == 0 { // whole project: only the services concerned
			down := r.Stopped || st[r.ID].State == "crashed" || st[r.ID].State == "completed"
			if action == "start" && !down || action != "start" && r.Stopped {
				continue
			}
		}
		rows = append(rows, r)
	}
	if action == "start" && len(only) > 0 { // a stopped dependency is started with the service
		rows = p.withStoppedDeps(rows)
	}
	if len(rows) == 0 {
		if len(only) > 0 {
			return nil, apierr.Conflict("not_deployed", "this service has not been deployed yet")
		}
		return nil, apierr.Conflict("nothing_to_do", "no service at %s", map[string]string{"start": "start", "stop": "stop", "restart": "restart"}[action])
	}
	if action == "stop" {
		slices.Reverse(rows)
	}
	verb := map[string]string{"start": "Start ", "stop": "Stop ", "restart": "Restart "}[action]
	title := verb + rows[0].Name
	if len(only) == 0 {
		title = verb + p.Name
	}
	steps, idsList := []Step{}, []string{}
	for _, r := range rows {
		steps = append(steps, Step{ID: r.ID, Label: r.Name, ServiceID: r.ID})
		idsList = append(idsList, r.ID)
	}
	return e.StartJob(ctx, JobSpec{Type: action, Title: title, ProjectID: p.ID, ServiceIDs: idsList, Steps: steps, Locks: p.lockKeys(idsList...)}, func(ctx context.Context, j *JobRun) error {
		var first error
		for _, r := range rows {
			err := j.Do(ctx, r.ID, func() error { return e.power(ctx, j, p, r, action) })
			if err != nil && first == nil {
				first = fmt.Errorf("%s: %w", r.Name, err)
				if ctx.Err() != nil {
					return err
				}
			}
		}
		e.markDirty()
		return first
	})
}

func (e *Engine) power(ctx context.Context, j *JobRun, p *Project, r *ServiceRow, action string) error {
	e.forgetLoop(r.ID)
	_, spec := p.deployedFile(r)
	if spec == nil {
		return fmt.Errorf("live configuration unreadable: redeploy the service")
	}
	list, err := e.Docker.ServiceContainers(ctx, r.ID)
	if err != nil {
		return err
	}
	cs := serviceContainers(list, r.ID, r.DeploymentID)
	if err := e.St.Exec(ctx, `UPDATE services SET stopped = ? WHERE id = ?`, action == "stop", r.ID); err != nil {
		return err
	}
	if action != "stop" && len(cs) < spec.Replicas { // container deleted by hand: recreated identically
		j.Info(r.Name, "Missing container: recreating the live version")
		return e.recreate(ctx, j, p, r)
	}
	for _, c := range cs {
		switch action {
		case "stop":
			j.Info(r.Name, "Stopping %s", c.Name)
			err = e.Docker.Stop(ctx, c.ID, grace(spec))
		case "start":
			if err = e.waitDeps(ctx, j, r.ID, p, spec, nil); err == nil {
				j.Info(r.Name, "Starting %s", c.Name)
				err = e.Docker.Start(ctx, c.ID)
			}
		case "restart":
			j.Info(r.Name, "Restarting %s", c.Name)
			err = e.Docker.Restart(ctx, c.ID, grace(spec))
		}
		if err != nil {
			return err
		}
	}
	e.markDirty()
	if action == "stop" {
		return nil
	}
	ids := []string{}
	for _, c := range cs {
		ids = append(ids, c.ID)
	}
	return e.waitAll(ctx, j, r.Name, ids, spec)
}

// startOrder sorts the services: a dependency goes before those waiting for it.
func (p *Project) startOrder() []*ServiceRow {
	out, seen := []*ServiceRow{}, map[string]bool{}
	var visit func(r *ServiceRow)
	visit = func(r *ServiceRow) {
		if r == nil || seen[r.ID] {
			return
		}
		seen[r.ID] = true
		if s := p.Specs[r.Name]; s != nil && !r.Removed {
			for _, d := range s.DependsOn {
				visit(p.Row(d.Service))
			}
		}
		out = append(out, r)
	}
	for _, r := range p.ordered() {
		visit(r)
	}
	return out
}

func (p *Project) withStoppedDeps(rows []*ServiceRow) []*ServiceRow {
	want := map[string]bool{}
	var add func(r *ServiceRow, root bool)
	add = func(r *ServiceRow, root bool) {
		if r == nil || want[r.ID] || r.DeploymentID == "" || (!root && !r.Stopped) {
			return
		}
		want[r.ID] = true
		if s := p.Specs[r.Name]; s != nil {
			for _, d := range s.DependsOn {
				add(p.Row(d.Service), false)
			}
		}
	}
	for _, r := range rows {
		add(r, true)
	}
	out := []*ServiceRow{}
	for _, r := range p.startOrder() {
		if want[r.ID] {
			out = append(out, r)
		}
	}
	return out
}

// TerminalContainer: live container of a service (replica starts at 1).
func (e *Engine) TerminalContainer(ctx context.Context, id string, replica int) (*ServiceRow, *dockerx.ContainerInfo, error) {
	_, r, err := e.Service(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if r.DeploymentID != "" {
		for _, c := range serviceContainers(e.containers(ctx), id, r.DeploymentID) {
			if c.State == "running" && (replica == 0 || replicaOf(c) == replica) {
				return r, &c, nil
			}
		}
	}
	return nil, nil, apierr.Conflict("not_running", "%s is not started", r.Name)
}
