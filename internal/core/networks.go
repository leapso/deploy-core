package core

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/store"
)

// --- Shared networks ---

type NetworkMember struct {
	ServiceID   string   `json:"serviceId"`
	ServiceName string   `json:"serviceName"`
	ProjectID   string   `json:"projectId"`
	ProjectName string   `json:"projectName"`
	Addresses   []string `json:"addresses"` // api:8080
	State       string   `json:"state"`
}

type SharedNetwork struct {
	Name      string          `json:"name"`
	Managed   bool            `json:"managed"` // created with Deploy (otherwise by another Docker command)
	CreatedAt *time.Time      `json:"createdAt"`
	Services  []NetworkMember `json:"services"`
}

func (e *Engine) networkRows(ctx context.Context) (map[string]time.Time, error) {
	m := map[string]time.Time{}
	_, err := store.Query(ctx, e.St.DB, func(sc store.Scanner) (string, error) {
		var n, t string
		err := sc.Scan(&n, &t)
		m[n] = store.Time(t)
		return n, err
	}, `SELECT name, created_at FROM networks`)
	return m, err
}

func (e *Engine) sharedNetworkExists(ctx context.Context, name string) bool {
	if m, err := e.networkRows(ctx); err == nil {
		if _, ok := m[name]; ok {
			return true
		}
	}
	list, _ := e.Docker.Networks(ctx)
	return slices.ContainsFunc(list, func(n dockerx.NetworkInfo) bool { return n.Name == name && !e.projectNetwork(n) && !builtin(n.Name) })
}

func builtin(n string) bool { return n == "bridge" || n == "host" || n == "none" }

func (e *Engine) projectNetwork(n dockerx.NetworkInfo) bool {
	return n.Labels[dockerx.LabelProject] != ""
}

func (e *Engine) SharedNetworks(ctx context.Context) ([]SharedNetwork, error) {
	rows, err := e.networkRows(ctx)
	if err != nil {
		return nil, err
	}
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	members := map[string][]NetworkMember{}
	for _, p := range projects {
		var st map[string]ServiceState
		for _, name := range p.File.ServiceNames() {
			s, r := p.Specs[name], p.Row(name)
			if s == nil || r == nil {
				continue
			}
			for _, n := range s.Networks {
				dn, shared := p.networkName(p.File, n)
				if !shared {
					continue
				}
				if st == nil {
					st = e.states(ctx, p)
				}
				members[dn] = append(members[dn], NetworkMember{r.ID, name, p.ID, p.Name, e.addresses(ctx, r, s), st[r.ID].State})
			}
		}
	}
	out := []SharedNetwork{}
	add := func(name string, at *time.Time) {
		m := members[name]
		if m == nil {
			m = []NetworkMember{}
		}
		out = append(out, SharedNetwork{Name: name, Managed: at != nil, CreatedAt: at, Services: m})
	}
	for n, t := range rows {
		add(n, &t)
	}
	for n := range members { // network in use but created outside Deploy
		if _, ok := rows[n]; !ok {
			add(n, nil)
		}
	}
	slices.SortFunc(out, func(a, b SharedNetwork) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

var netRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

func (e *Engine) CreateNetwork(ctx context.Context, name string) error {
	if !netRe.MatchString(name) || builtin(name) || strings.HasPrefix(name, "deploy-") {
		return apierr.BadField("name", `invalid network name: lowercase letters, digits and hyphens, not starting with "deploy-"`)
	}
	list, err := e.Docker.Networks(ctx)
	if err != nil {
		return dockerError(err)
	}
	if rows, err := e.networkRows(ctx); err != nil {
		return err
	} else if _, ok := rows[name]; ok {
		return apierr.Conflict("name_taken", "the network %s already exists", name)
	}
	for _, n := range list {
		if n.Name == name && !e.Docker.Mine(n.Labels) {
			return apierr.Conflict("name_taken", "a Docker network is already named %s: it can be used as is", name)
		}
	}
	if err := e.Docker.EnsureNetwork(ctx, name, false, e.Docker.Labels("network")); err != nil {
		return dockerError(err)
	}
	if err := e.St.Exec(ctx, `INSERT INTO networks (name, created_at) VALUES (?,?)`, name, store.TS(store.Now())); err != nil {
		return err
	}
	e.Emit(ctx, Event{Type: "network.created", Message: "Shared network " + name + " created"})
	return nil
}

func (e *Engine) DeleteNetwork(ctx context.Context, name string) error {
	list, err := e.SharedNetworks(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(n SharedNetwork) bool { return n.Name == name })
	if i < 0 {
		return apierr.NotFound("shared network")
	}
	if len(list[i].Services) > 0 {
		return inUse("network", list[i].Services, func(m NetworkMember) string { return m.ServiceName })
	}
	if !list[i].Managed {
		return apierr.Conflict("not_managed", "this network was not created with Deploy")
	}
	// A project may still declare it, or an old container be attached to it.
	for _, c := range e.containers(ctx) {
		if c.Labels[dockerx.LabelRole] != "proxy" && c.In(name) {
			return apierr.Conflict("in_use", "the container %s is still connected to this network", c.Name)
		}
	}
	if err := e.dropNetwork(ctx, name); err != nil {
		return dockerError(err)
	}
	if err := e.St.Exec(ctx, `DELETE FROM networks WHERE name = ?`, name); err != nil {
		return err
	}
	e.markDirty()
	e.Emit(ctx, Event{Type: "network.deleted", Message: "Shared network " + name + " deleted"})
	return nil
}

// --- Networks and volumes of a project ---

type ServiceRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ProjectNetwork struct {
	Name     string       `json:"name"`
	Docker   string       `json:"dockerName"`
	Default  bool         `json:"default"`
	Shared   bool         `json:"shared"`
	Internal bool         `json:"internal"` // without internet access
	Exists   bool         `json:"exists"`
	Services []ServiceRef `json:"services"`
}

func (e *Engine) ProjectNetworks(ctx context.Context, p *Project) ([]ProjectNetwork, error) {
	list, err := e.Docker.Networks(ctx)
	if err != nil {
		return nil, dockerError(err)
	}
	names := p.File.NetworkNames()
	if !slices.Contains(names, "default") {
		names = append([]string{"default"}, names...)
	}
	out := []ProjectNetwork{}
	for _, n := range names {
		dn, shared := p.networkName(p.File, n)
		v := ProjectNetwork{Name: n, Docker: dn, Default: n == "default", Shared: shared, Services: []ServiceRef{}}
		if t := p.File.Network(n); t != nil {
			v.Internal = t.Internal
		}
		v.Exists = slices.ContainsFunc(list, func(x dockerx.NetworkInfo) bool { return x.Name == dn })
		for _, s := range p.File.ServiceNames() {
			if sp := p.Specs[s]; sp != nil && slices.Contains(sp.Networks, n) {
				if r := p.Row(s); r != nil {
					v.Services = append(v.Services, ServiceRef{r.ID, s})
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func (e *Engine) AddProjectNetwork(ctx context.Context, id, name string, shared bool) (*Project, error) {
	if !compose.NameRe.MatchString(name) || name == "default" {
		return nil, apierr.BadField("name", "invalid network name")
	}
	return e.editCompose(ctx, id, "Network "+name+" added", func(p *Project, f *compose.File) error {
		if f.Network(name) != nil {
			return apierr.Conflict("name_taken", "the network %s is already in this project", name)
		}
		f.AddTop("networks", name, shared)
		return nil
	})
}

func (e *Engine) RemoveProjectNetwork(ctx context.Context, id, name string) (*Project, error) {
	p, err := e.editCompose(ctx, id, "Network "+name+" removed", func(p *Project, f *compose.File) error {
		if f.Network(name) == nil {
			return apierr.NotFound("network")
		}
		if u := p.users(func(s *compose.Service) bool { return slices.Contains(s.Networks, name) }); len(u) > 0 {
			return apierr.Conflict("in_use", "network used by %s", strings.Join(u, ", "))
		}
		f.RemoveTop("networks", name)
		return nil
	})
	if err == nil {
		_ = e.removeProjectNetworks(ctx, id, p)
	}
	return p, err
}

func (p *Project) users(uses func(*compose.Service) bool) []string {
	out := []string{}
	for _, n := range p.File.ServiceNames() {
		if s := p.Specs[n]; s != nil && uses(s) {
			out = append(out, n)
		}
	}
	return out
}

// editCompose changes the file of a project, then saves it.
func (e *Engine) editCompose(ctx context.Context, id, message string, edit func(p *Project, f *compose.File) error) (*Project, error) {
	e.projectMu.Lock()
	defer e.projectMu.Unlock()
	p, err := e.Project(ctx, id)
	if err != nil {
		return nil, err
	}
	f := p.File.Clone()
	if err := edit(p, f); err != nil {
		return nil, err
	}
	_, err = e.saveLocked(ctx, p, f.String(), saveOpts{message: message})
	return p, err
}

// removeProjectNetworks deletes the project networks no longer needed (keep: project still present).
func (e *Engine) removeProjectNetworks(ctx context.Context, id string, keep *Project) error {
	list, err := e.Docker.Networks(ctx)
	if err != nil {
		return err
	}
	wanted, used := map[string]bool{}, map[string]bool{}
	if keep != nil {
		wanted["default"] = true
		n, _ := keep.networkName(keep.File, "default")
		wanted[n] = true
		for _, x := range keep.File.NetworkNames() {
			n, _ := keep.networkName(keep.File, x)
			wanted[n] = true
		}
	}
	e.markDirty()
	for _, c := range e.containers(ctx) {
		if c.Labels[dockerx.LabelRole] != "proxy" {
			for _, n := range c.Networks {
				used[n.Network] = true
			}
		}
	}
	for _, n := range list {
		if !e.Docker.Mine(n.Labels) || n.Labels[dockerx.LabelProject] != id || wanted[n.Name] || used[n.Name] {
			continue
		}
		if err := e.dropNetwork(ctx, n.Name); err != nil && keep == nil {
			return err
		}
	}
	return nil
}

// dropNetwork deletes a network Caddy is the last one attached to.
func (e *Engine) dropNetwork(ctx context.Context, name string) error {
	if c, err := e.Caddy.Container(ctx); err == nil && c.In(name) {
		_ = e.Docker.Disconnect(ctx, name, c.ID)
	}
	return e.Docker.RemoveNetwork(ctx, name)
}

type VolumeView struct {
	Name      string       `json:"name"`
	Docker    string       `json:"dockerName"`
	Declared  bool         `json:"declared"` // false: data left after a service was deleted
	Exists    bool         `json:"exists"`
	External  bool         `json:"external"`
	SizeBytes *int64       `json:"sizeBytes"`
	CreatedAt *time.Time   `json:"createdAt"`
	Services  []VolumeUser `json:"services"`
	BackedUp  bool         `json:"backedUp"`
}

type VolumeUser struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly"`
}

func (e *Engine) ProjectVolumes(ctx context.Context, p *Project) ([]VolumeView, error) {
	du, err := e.Docker.DiskUsage(ctx, 30*time.Second)
	if err != nil {
		return nil, dockerError(err)
	}
	out, seen := []VolumeView{}, map[string]bool{}
	fill := func(v *VolumeView) {
		for _, x := range du.Volumes {
			if x.Name == v.Docker {
				v.Exists = true
				if x.UsageData != nil && x.UsageData.Size >= 0 {
					v.SizeBytes = &x.UsageData.Size
				}
				if t, err := time.Parse(time.RFC3339, x.CreatedAt); err == nil {
					t = t.UTC()
					v.CreatedAt = &t
				}
			}
		}
	}
	plans, err := e.plans(ctx, `WHERE project_id = ? AND enabled = 1`, p.ID)
	if err != nil {
		return nil, err
	}
	for _, n := range p.File.VolumeNames() {
		v := VolumeView{Name: n, Docker: p.volumeName(p.File, n), Declared: true, External: p.File.Volume(n).External, Services: []VolumeUser{}}
		for _, s := range p.File.ServiceNames() {
			sp, r := p.Specs[s], p.Row(s)
			if sp == nil || r == nil {
				continue
			}
			for _, m := range sp.Volumes {
				if m.Type == "volume" && m.Source == n {
					v.Services = append(v.Services, VolumeUser{r.ID, s, m.Target, m.ReadOnly})
				}
			}
			for _, pl := range plans {
				if pl.Kind == "database" && pl.ServiceID == r.ID && dataVolume(sp) == n {
					v.BackedUp = true
				}
			}
		}
		for _, pl := range plans {
			v.BackedUp = v.BackedUp || pl.Kind == "volume" && pl.Volume == n
		}
		seen[v.Docker] = true
		fill(&v)
		out = append(out, v)
	}
	for _, x := range du.Volumes {
		if e.Docker.Mine(x.Labels) && x.Labels[dockerx.LabelProject] == p.ID && !seen[x.Name] {
			v := VolumeView{Name: x.Labels[dockerx.LabelVolume], Docker: x.Name, Services: []VolumeUser{}}
			fill(&v)
			out = append(out, v)
		}
	}
	return out, nil
}

func (e *Engine) AddVolume(ctx context.Context, id, name string) (*Project, error) {
	if !compose.NameRe.MatchString(name) {
		return nil, apierr.BadField("name", "invalid volume name: lowercase letters, digits and hyphens")
	}
	return e.editCompose(ctx, id, "Volume "+name+" added", func(p *Project, f *compose.File) error {
		if f.Volume(name) != nil {
			return apierr.Conflict("name_taken", "the volume %s already exists", name)
		}
		f.AddTop("volumes", name, false)
		return nil
	})
}

// RemoveVolume deletes a volume from the compose file, and its data.
func (e *Engine) RemoveVolume(ctx context.Context, id, name string) error {
	p, err := e.Project(ctx, id)
	if err != nil {
		return err
	}
	list, err := e.ProjectVolumes(ctx, p)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(v VolumeView) bool { return v.Name == name })
	if i < 0 {
		return apierr.NotFound("volume")
	}
	v := list[i]
	if len(v.Services) > 0 {
		return inUse("volume", v.Services, func(s VolumeUser) string { return s.Name })
	}
	e.markDirty()
	for _, c := range e.containers(ctx) { // still mounted by the live version
		if slices.ContainsFunc(c.Mounts, func(m dockerx.MountPoint) bool { return m.Type == "volume" && m.Source == v.Docker }) {
			return apierr.Conflict("in_use", "volume still used by the container %s: deploy the changes first", c.Name)
		}
	}
	if v.Exists && !v.External {
		if err := e.Docker.RemoveVolume(ctx, v.Docker); err != nil {
			return dockerError(err)
		}
		_, _ = e.Docker.DiskUsage(ctx, 0)
	}
	if v.Declared {
		if _, err := e.editCompose(ctx, id, "Volume "+name+" removed", func(p *Project, f *compose.File) error {
			if u := p.users(func(s *compose.Service) bool {
				return slices.ContainsFunc(s.Volumes, func(m compose.Mount) bool { return m.Source == name })
			}); len(u) > 0 {
				return apierr.Conflict("in_use", "volume used by %s", strings.Join(u, ", "))
			}
			f.RemoveTop("volumes", name)
			return nil
		}); err != nil {
			return err
		}
	}
	_ = e.St.Exec(ctx, `DELETE FROM backup_plans WHERE kind = 'volume' AND project_id = ? AND volume = ?`, id, name)
	e.Emit(ctx, Event{Type: "volume.deleted", Severity: "warning", ProjectID: id, Message: fmt.Sprintf("Volume %s deleted with its data", name)}, map[string]any{"volume": name})
	return nil
}

func (e *Engine) ownedVolumes(ctx context.Context, projectID string) ([]string, error) {
	du, err := e.Docker.DiskUsage(ctx, 0)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, v := range du.Volumes {
		if e.Docker.Mine(v.Labels) && v.Labels[dockerx.LabelProject] == projectID {
			out = append(out, v.Name)
		}
	}
	return out, nil
}
