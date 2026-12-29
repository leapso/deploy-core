package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/ids"
	"deploy-core/internal/store"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

// Deployment = one version of a service going live.
type Deployment struct {
	ID            string     `json:"id"`
	JobID         string     `json:"jobId"`
	ProjectID     string     `json:"projectId"`
	ServiceID     string     `json:"serviceId"`
	ServiceName   string     `json:"serviceName"`
	Status        string     `json:"status"`
	Trigger       string     `json:"trigger"`
	Actor         string     `json:"actor,omitempty"`
	Image         string     `json:"image"`
	ImageDigest   string     `json:"imageDigest,omitempty"`
	Repository    string     `json:"repository,omitempty"`
	Branch        string     `json:"branch,omitempty"`
	CommitSHA     string     `json:"commitSha,omitempty"`
	CommitMessage string     `json:"commitMessage,omitempty"`
	CommitAuthor  string     `json:"commitAuthor,omitempty"`
	RollbackOf    string     `json:"rollbackOf,omitempty"`
	Error         string     `json:"error,omitempty"`
	InService     bool       `json:"inService"`
	CanRollback   bool       `json:"canRollback"`
	DurationMs    *int64     `json:"durationMs"`
	CreatedAt     time.Time  `json:"createdAt"`
	StartedAt     *time.Time `json:"startedAt"`
	FinishedAt    *time.Time `json:"finishedAt"`
	imageID       string
	running       bool // its containers are the ones online
}

// The live deployment is the last one that succeeded. When only domains changed, the containers
// stay those of an earlier one, kept in services.deployment_id.
const deploymentCols = `d.id, d.job_id, d.project_id, d.service_id, d.service_name, d.status, d.trigger, d.actor, d.image, d.image_id, d.image_digest, d.repository, d.branch, d.commit_sha, d.commit_message, d.commit_author, d.rollback_of, d.error, d.created_at, d.started_at, d.finished_at,
	s.deployment_id != '' AND d.id = COALESCE((SELECT x.id FROM deployments x WHERE x.service_id = s.id AND x.status = 'succeeded' ORDER BY x.id DESC LIMIT 1), ''), d.id = s.deployment_id`

const deploymentFrom = ` FROM deployments d JOIN services s ON s.id = d.service_id`

func scanDeployment(sc store.Scanner) (*Deployment, error) {
	var d Deployment
	var c string
	var st, fin sql.NullString
	if err := sc.Scan(&d.ID, &d.JobID, &d.ProjectID, &d.ServiceID, &d.ServiceName, &d.Status, &d.Trigger, &d.Actor, &d.Image, &d.imageID, &d.ImageDigest, &d.Repository, &d.Branch,
		&d.CommitSHA, &d.CommitMessage, &d.CommitAuthor, &d.RollbackOf, &d.Error, &c, &st, &fin, &d.InService, &d.running); err != nil {
		return nil, err
	}
	d.CreatedAt, d.StartedAt, d.FinishedAt = store.Time(c), store.TimePtr(st), store.TimePtr(fin)
	if d.StartedAt != nil && d.FinishedAt != nil {
		ms := d.FinishedAt.Sub(*d.StartedAt).Milliseconds()
		d.DurationMs = &ms
	}
	return &d, nil
}

// sameCode takes the image and commit of another version.
func (d *Deployment) sameCode(o *Deployment) {
	d.Image, d.imageID, d.ImageDigest, d.Repository, d.Branch = o.Image, o.imageID, o.ImageDigest, o.Repository, o.Branch
	d.CommitSHA, d.CommitMessage, d.CommitAuthor = o.CommitSHA, o.CommitMessage, o.CommitAuthor
}

func (e *Engine) markRollback(ctx context.Context, list []*Deployment) {
	seen := map[string]bool{}
	for _, d := range list {
		if d.Status != StSucceeded || d.InService || d.running || d.imageID == "" {
			continue
		}
		ok, known := seen[d.imageID]
		if !known {
			ok = e.Docker.Image(ctx, d.imageID) != nil
			seen[d.imageID] = ok
		}
		// A public image deleted locally can be downloaded again by its digest.
		d.CanRollback = ok || d.ImageDigest != "" && d.Repository == ""
	}
}

func (e *Engine) Deployment(ctx context.Context, id string) (*Deployment, error) {
	d, err := store.Get(ctx, e.St.DB, scanDeployment, `SELECT `+deploymentCols+deploymentFrom+` WHERE d.id = ?`, id)
	if err != nil {
		return nil, nf(err, "deployment")
	}
	e.markRollback(ctx, []*Deployment{d})
	return d, nil
}

type DeploymentFilter struct {
	ProjectID, ServiceID, Before string
	Statuses                     []string
	Limit                        int
}

func (e *Engine) Deployments(ctx context.Context, f DeploymentFilter) ([]*Deployment, string, error) {
	var q where
	q.eq("d.project_id", f.ProjectID)
	q.eq("d.service_id", f.ServiceID)
	q.in("d.status", f.Statuses)
	if f.Before != "" {
		q.add("d.id < ?", f.Before)
	}
	list, err := store.Query(ctx, e.St.DB, scanDeployment, `SELECT `+deploymentCols+deploymentFrom+q.sql()+` ORDER BY d.id DESC LIMIT ?`, append(q.args, f.Limit+1)...)
	if err != nil {
		return nil, "", err
	}
	list, next := cutPage(list, f.Limit, func(d *Deployment) string { return d.ID })
	e.markRollback(ctx, list)
	return list, next, nil
}

// lastDeployments: last deployment of each service.
func (e *Engine) lastDeployments(ctx context.Context) (map[string]*Deployment, error) {
	list, err := store.Query(ctx, e.St.DB, scanDeployment, `SELECT `+deploymentCols+deploymentFrom+` WHERE d.id IN (SELECT MAX(id) FROM deployments GROUP BY service_id)`)
	m := map[string]*Deployment{}
	for _, d := range list {
		m[d.ServiceID] = d
	}
	return m, err
}

// --- Deployment request ---

type DeployRequest struct {
	ProjectID  string
	ServiceIDs []string // empty: the changed services
	Trigger    string   // manual | config | create | import | push | webhook | rollback | upgrade | restore
	// KeepCode: applies the saved settings with the code (or image) already live.
	KeepCode bool
	// InServiceConfig: keeps the live settings and only fetches the code (push, webhook).
	InServiceConfig bool
	Queue           bool // wait for the current deployment to end instead of refusing
	Commit          string
	Rollback        *Deployment
}

// unit = one service in a deployment job.
type unit struct {
	row     *ServiceRow
	file    *compose.File
	spec    *compose.Service
	env     []Var
	dep     *Deployment
	req     DeployRequest
	done    chan struct{}
	err     error
	newConf bool // saved settings (not the live ones)
}

// Deploy starts the deployment of one or more services of a project.
func (e *Engine) Deploy(ctx context.Context, q DeployRequest) (*Job, error) {
	p, err := e.Project(ctx, q.ProjectID)
	if err != nil {
		return nil, err
	}
	all := len(q.ServiceIDs) == 0
	want := map[string]bool{}
	for i, id := range q.ServiceIDs {
		if p.RowByID(id) == nil {
			return nil, apierr.BadField(fmt.Sprintf("serviceIds[%d]", i), "unknown service in this project")
		}
		want[id] = true
	}
	if all {
		for _, r := range p.Rows {
			want[r.ID] = p.changed(r)
		}
	}
	if !q.InServiceConfig {
		p.addMissingDeps(want)
	}
	rows, removed := []*ServiceRow{}, []*ServiceRow{}
	for _, r := range p.startOrder() {
		if !want[r.ID] {
			continue
		}
		if r.Removed {
			removed = append(removed, r)
		} else {
			rows = append(rows, r)
		}
	}
	if len(rows)+len(removed) == 0 {
		return nil, apierr.Conflict("nothing_to_do", "no changes to deploy")
	}
	title, typ := "Deploy "+p.Name, "deploy"
	if len(rows) == 1 && len(removed) == 0 {
		title = "Deploy " + rows[0].Name
	}
	if q.Rollback != nil {
		title, typ = "Go back to a previous version of "+rows[0].Name, "rollback"
	}
	steps, idList := []Step{}, []string{}
	for _, r := range append(slices.Clone(rows), removed...) {
		steps = append(steps, Step{ID: r.ID, Label: r.Name, ServiceID: r.ID})
		idList = append(idList, r.ID)
	}
	return e.StartJob(ctx, JobSpec{Type: typ, Title: title, ProjectID: p.ID, ServiceIDs: idList, Steps: steps, Locks: p.lockKeys(idList...), Queue: q.Queue, Trigger: q.Trigger},
		func(ctx context.Context, j *JobRun) error { return e.runDeploy(ctx, j, q, rows, removed) })
}

// addMissingDeps adds the dependencies that are stopped or were never deployed.
func (p *Project) addMissingDeps(want map[string]bool) {
	var add func(name string)
	add = func(name string) {
		s := p.Specs[name]
		if s == nil {
			return
		}
		for _, d := range s.DependsOn {
			if r := p.Row(d.Service); r != nil && !want[r.ID] && (r.DeploymentID == "" || r.Stopped) {
				want[r.ID] = true
				add(d.Service)
			}
		}
	}
	for _, r := range p.Rows {
		if want[r.ID] && !r.Removed {
			add(r.Name)
		}
	}
}

func (e *Engine) runDeploy(ctx context.Context, j *JobRun, q DeployRequest, rows, removed []*ServiceRow) error {
	// Read again now: the configuration may have changed while waiting in the queue.
	p, err := e.Project(ctx, q.ProjectID)
	if err != nil {
		return err
	}
	units := map[string]*unit{} // by service name
	list := []*unit{}
	for _, old := range rows {
		r := p.RowByID(old.ID)
		if r == nil || r.Removed {
			j.Step(old.ID, StSkipped)
			continue
		}
		u := &unit{row: r, req: q, done: make(chan struct{}), file: p.File, spec: p.Specs[r.Name], env: p.Env, newConf: true}
		if (q.InServiceConfig || q.Rollback != nil) && r.Deployed() {
			u.file, u.spec = p.deployedFile(r)
			u.env, u.newConf = r.env, false
		}
		if u.spec == nil {
			return fmt.Errorf("configuration of %s unreadable", r.Name)
		}
		u.dep = &Deployment{ID: ids.New(ids.Deployment), JobID: j.ID(), ProjectID: p.ID, ServiceID: r.ID, ServiceName: r.Name, Status: StQueued, Trigger: j.job.Trigger, Actor: j.job.Actor, CreatedAt: store.Now()}
		if q.Rollback != nil {
			u.dep.RollbackOf = q.Rollback.ID
		}
		if err := e.St.Exec(ctx, `INSERT INTO deployments (id, job_id, project_id, service_id, service_name, status, trigger, actor, rollback_of, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			u.dep.ID, u.dep.JobID, p.ID, r.ID, r.Name, StQueued, u.dep.Trigger, u.dep.Actor, u.dep.RollbackOf, store.TS(u.dep.CreatedAt)); err != nil {
			return err
		}
		units[u.spec.Name] = u
		list = append(list, u)
	}
	for _, r := range removed {
		if err := j.Do(ctx, r.ID, func() error { return e.dropService(ctx, j, p.ID, r.ID, r.Name) }); err != nil {
			return err
		}
	}
	if err := e.ensureNetworks(ctx, p, list); err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, u := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(u.done)
			u.err = e.safely(func() error { return e.deployUnit(ctx, j, p, u, units) })
			e.finishUnit(ctx, j, u)
		}()
	}
	wg.Wait()
	bad := []string{}
	for _, u := range list {
		if u.err != nil {
			bad = append(bad, u.row.Name+": "+u.err.Error())
		}
	}
	e.afterDeploy(p.ID)
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, " ; "))
	}
	return ctx.Err()
}

func (e *Engine) finishUnit(ctx context.Context, j *JobRun, u *unit) {
	d := u.dep
	t := store.Now()
	d.FinishedAt = &t
	if d.StartedAt == nil {
		d.StartedAt = &t
	}
	switch {
	case u.err == nil:
		d.Status = StSucceeded
	case ctx.Err() != nil:
		d.Status, d.Error = StCancelled, "cancelled"
		u.err = errCancelled
	default:
		d.Status, d.Error = StFailed, u.err.Error()
		j.Error(u.row.Name, "%s", u.err)
	}
	e.saveDeployment(d)
	j.Step(u.row.ID, d.Status, func(s *Step) { s.Error = d.Error })
	e.markDirty()
	sev, msg := "success", u.row.Name+" deployed"
	if d.Status == StFailed {
		sev, msg = "error", "Deployment of "+u.row.Name+" failed"
	} else if d.Status == StCancelled {
		sev, msg = "warning", "Deployment of "+u.row.Name+" cancelled"
	}
	e.Emit(ctx, Event{Type: "deployment." + d.Status, Severity: sev, ProjectID: d.ProjectID, ServiceID: d.ServiceID, JobID: d.JobID, Message: msg},
		map[string]any{"deploymentId": d.ID, "trigger": d.Trigger, "error": d.Error, "commitSha": d.CommitSHA, "commitMessage": d.CommitMessage, "image": d.Image})
}

func (e *Engine) saveDeployment(d *Deployment) {
	if err := e.St.Exec(context.Background(), `UPDATE deployments SET status = ?, image = ?, image_id = ?, image_digest = ?, repository = ?, branch = ?, commit_sha = ?, commit_message = ?, commit_author = ?, error = ?, started_at = ?, finished_at = ? WHERE id = ?`,
		d.Status, d.Image, d.imageID, d.ImageDigest, d.Repository, d.Branch, d.CommitSHA, d.CommitMessage, d.CommitAuthor, d.Error, store.TSPtr(d.StartedAt), store.TSPtr(d.FinishedAt), d.ID); err != nil {
		e.Log.Error("deployment update", "err", err)
	}
}

// deployUnit brings a service live: image, dependencies, containers, check, switch.
func (e *Engine) deployUnit(ctx context.Context, j *JobRun, p *Project, u *unit, units map[string]*unit) error {
	r, name := u.row, u.row.Name
	all, err := e.Docker.ServiceContainers(ctx, r.ID)
	if err != nil {
		return err
	}
	old := []dockerx.ContainerInfo{}
	if r.DeploymentID != "" {
		old = serviceContainers(all, r.ID, r.DeploymentID)
	}
	vars := varMap(u.env)
	hash := u.file.ServiceHash(u.spec.Name, vars, true)
	start := func() {
		t := store.Now()
		u.dep.Status, u.dep.StartedAt = StRunning, &t
		e.saveDeployment(u.dep)
		j.Step(r.ID, StRunning)
	}

	// Only proxy settings changed: nothing to recreate.
	if u.req.KeepCode && u.newConf && len(old) == u.spec.Replicas && !r.Stopped && r.DeployedName == name &&
		!slices.ContainsFunc(old, func(c dockerx.ContainerInfo) bool {
			return c.State != "running" || c.Labels[dockerx.LabelHash] != hash
		}) {
		start()
		j.Info(name, "The container doesn't need to be recreated")
		if cur, err := e.Deployment(ctx, r.DeploymentID); err == nil {
			u.dep.sameCode(cur)
		}
		return e.commitUnit(ctx, j, p, u, r.DeploymentID)
	}

	// 1. Image. The number of simultaneous builds and downloads is limited.
	if err := e.deploySem.acquire(ctx); err != nil {
		return err
	}
	start()
	image, err := func() (string, error) {
		defer e.deploySem.release()
		return e.resolveImage(ctx, j, p, u)
	}()
	if err != nil {
		return err
	}
	e.saveDeployment(u.dep)

	// 2. Dependencies.
	if err := e.waitDeps(ctx, j, r.ID, p, u.spec, units); err != nil {
		return err
	}
	j.Step(r.ID, StRunning)

	// 3. Volumes, then new containers.
	if err := e.ensureVolumes(ctx, p, u); err != nil {
		return err
	}
	stop := stopFirst(u.spec)
	created := []string{}
	undo := func() {
		bg, cancel := detached(2 * time.Minute)
		defer cancel()
		for _, id := range created {
			_ = e.Docker.Remove(bg, id)
		}
		if stop && !r.Stopped {
			for _, c := range old {
				if c.State == "running" {
					if err := e.Docker.Start(bg, c.ID); err == nil {
						j.Info(name, "The old version was restarted")
					}
				}
			}
		}
	}
	// Left over from an interrupted attempt.
	for _, c := range all {
		if c.Labels[dockerx.LabelDeployment] != r.DeploymentID {
			_ = e.Docker.Remove(ctx, c.ID)
		}
	}
	if stop {
		for _, c := range old {
			if c.State == "running" || c.State == "restarting" {
				j.Info(name, "Stopping the old version (port or volume used by one version at a time)")
				if err := e.Docker.Stop(ctx, c.ID, grace(u.spec)); err != nil {
					undo()
					return err
				}
			}
		}
	}
	for i := 1; i <= u.spec.Replicas; i++ {
		id, err := e.createContainer(ctx, j, p, u, image, hash, i)
		if id != "" {
			created = append(created, id)
		}
		if err == nil {
			err = e.Docker.Start(ctx, id)
		}
		if err != nil {
			undo()
			return fmt.Errorf("can't start: %w", err)
		}
	}
	e.markDirty()

	// 4. Check, then switch.
	if err := e.waitAll(ctx, j, name, created, u.spec); err != nil {
		undo()
		return err
	}
	if err := ctx.Err(); err != nil {
		undo()
		return err
	}
	if err := e.commitUnit(ctx, j, p, u, u.dep.ID); err != nil {
		undo()
		return err
	}
	e.forgetLoop(r.ID)

	// 5. The old version finishes its requests, then goes away.
	bg, cancel := detached(5 * time.Minute)
	defer cancel()
	if len(old) > 0 && !stop && len(u.spec.Deploy.Domains) > 0 {
		time.Sleep(2 * time.Second)
	}
	for _, c := range old {
		_ = e.Docker.Stop(bg, c.ID, grace(u.spec))
		if err := e.Docker.Remove(bg, c.ID); err != nil {
			j.Warn(name, "Old container %s not deleted: %s", c.Name, err)
		}
	}
	e.markDirty()
	j.Info(name, "Online")
	return nil
}

// commitUnit records the live version and updates Caddy.
func (e *Engine) commitUnit(ctx context.Context, j *JobRun, p *Project, u *unit, deploymentID string) error {
	r := u.row
	bg := context.WithoutCancel(ctx)
	hash, block, envText := r.DeployedHash, r.block, store.JSON(u.env)
	if u.newConf {
		hash, block = u.file.ServiceHash(u.spec.Name, varMap(u.env), false), u.file.Block(u.spec.Name)
	}
	err := e.St.Tx(bg, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(bg, `UPDATE services SET stopped = 0, deployed_name = ?, deployed_enc = ?, deployed_env_enc = ?, deployed_hash = ?, deployment_id = ?, update_json = '', updated_at = ? WHERE id = ?`,
			u.spec.Name, e.seal(block), e.seal(envText), hash, deploymentID, store.TS(store.Now()), r.ID); err != nil {
			return err
		}
		if u.newConf {
			_, err := tx.ExecContext(bg, `UPDATE projects SET deployed_top_enc = ? WHERE id = ?`, e.seal(u.file.TopLevel()), p.ID)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.DeploymentID, r.block, r.DeployedName, r.DeployedHash, r.env, r.Stopped = deploymentID, block, u.spec.Name, hash, u.env, false
	if err := e.syncProxy(bg); err != nil && len(u.spec.Deploy.Domains) > 0 {
		j.Warn(r.Name, "Caddy didn't accept the new settings: %s", err)
	}
	for _, n := range e.closedPorts(bg, p, r) {
		j.Info(r.Name, "Port %d is closed to the Internet by the server's firewall", n)
	}
	return nil
}

// afterDeploy: variables "of the last full deployment", unused networks and images.
func (e *Engine) afterDeploy(projectID string) {
	ctx, cancel := detached(2 * time.Minute)
	defer cancel()
	e.projectMu.Lock()
	p, err := e.Project(ctx, projectID)
	if err == nil && (!p.hasDep || !slices.ContainsFunc(p.Rows, p.changed)) {
		_ = e.St.Exec(ctx, `UPDATE projects SET deployed_env_enc = ? WHERE id = ?`, e.seal(store.JSON(p.Env)), projectID)
	}
	e.projectMu.Unlock()
	if err == nil {
		_ = e.removeProjectNetworks(ctx, projectID, p)
		for _, r := range p.Rows {
			e.trimVersions(ctx, r.ID)
		}
	}
}

// trimVersions deletes the built images beyond the number of kept versions.
func (e *Engine) trimVersions(ctx context.Context, serviceID string) {
	keep, _ := e.keptImages(ctx)
	list, err := store.Query(ctx, e.St.DB, scanDeployment, `SELECT `+deploymentCols+deploymentFrom+` WHERE d.service_id = ? AND d.repository != '' AND d.image_id != '' ORDER BY d.id DESC LIMIT 200`, serviceID)
	if err != nil {
		return
	}
	for _, d := range list {
		if !keep[d.imageID] && e.Docker.Image(ctx, d.imageID) != nil {
			_ = e.Docker.RemoveImage(ctx, d.imageID, true)
		}
	}
}

// keptImages: images of the kept versions of each service (rollback possible).
func (e *Engine) keptImages(ctx context.Context) (map[string]bool, error) {
	n := e.Settings(ctx).VersionsKept
	list, err := store.Query(ctx, e.St.DB, scanDeployment, `SELECT `+deploymentCols+deploymentFrom+` WHERE d.status = 'succeeded' ORDER BY d.id DESC`)
	keep, per := map[string]bool{}, map[string]map[string]bool{}
	for _, d := range list {
		if per[d.ServiceID] == nil {
			per[d.ServiceID] = map[string]bool{}
		}
		if s := per[d.ServiceID]; s[d.imageID] || len(s) < n || d.InService || d.running {
			s[d.imageID], keep[d.imageID] = true, true
		}
	}
	return keep, err
}

func grace(s *compose.Service) time.Duration {
	if s.StopGrace > 0 {
		return s.StopGrace
	}
	return 10 * time.Second
}

// stopFirst: two versions cannot share a server port, nor write together to the
// same volume.
func stopFirst(s *compose.Service) bool {
	if slices.ContainsFunc(s.Ports, func(p compose.Port) bool { return p.Host != 0 }) {
		return true
	}
	if s.Deploy.Strategy != "" {
		return s.Deploy.Strategy == "stop-first"
	}
	return slices.ContainsFunc(s.Volumes, func(m compose.Mount) bool { return m.Type != "tmpfs" && m.Source != "" && !m.ReadOnly })
}

// --- Waiting ---

const depTimeout = 10 * time.Minute

// waitDeps waits for every dependency to be online. units: services of the same job.
func (e *Engine) waitDeps(ctx context.Context, j *JobRun, stepID string, p *Project, s *compose.Service, units map[string]*unit) error {
	if len(s.DependsOn) == 0 {
		return nil
	}
	deadline := time.Now().Add(depTimeout)
	said := ""
	for {
		waiting := []string{}
		for _, d := range s.DependsOn {
			if u := units[d.Service]; u != nil {
				select {
				case <-u.done:
					if u.err != nil {
						return fmt.Errorf("%s didn't start", d.Service)
					}
				default:
					waiting = append(waiting, d.Service)
					continue
				}
			}
			ok, err := e.depReady(ctx, p, d)
			if err != nil {
				return err
			}
			if !ok {
				waiting = append(waiting, d.Service)
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		if msg := strings.Join(waiting, ", "); msg != said {
			said = msg
			j.Info(s.Name, "Waiting for %s", msg)
			j.Step(stepID, StWaiting, func(x *Step) { x.WaitingFor = waiting })
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s still not online after %d min", said, int(depTimeout.Minutes()))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (e *Engine) depReady(ctx context.Context, p *Project, d compose.Dependency) (bool, error) {
	var id, dep string
	var stopped bool
	if err := e.St.DB.QueryRowContext(ctx, `SELECT id, deployment_id, stopped FROM services WHERE project_id = ? AND name = ? AND removed = 0`, p.ID, d.Service).Scan(&id, &dep, &stopped); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("%s no longer exists in this project", d.Service)
		}
		return false, err
	}
	if stopped {
		return false, fmt.Errorf("%s is stopped", d.Service)
	}
	if dep == "" {
		return false, nil
	}
	for _, c := range serviceContainers(e.containers(ctx), id, dep) {
		if d.Condition == "service_completed_successfully" {
			if c.State == "exited" && c.ExitCode != nil {
				if *c.ExitCode != 0 {
					return false, fmt.Errorf("%s exited with code %d", d.Service, *c.ExitCode)
				}
				return true, nil
			}
			continue
		}
		if c.State == "running" && (c.Health == "none" || c.Health == "healthy") {
			return true, nil
		}
	}
	return false, nil
}

// waitAll checks all replicas at the same time.
func (e *Engine) waitAll(ctx context.Context, j *JobRun, name string, ids []string, s *compose.Service) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, len(ids))
	for _, id := range ids {
		go func() { done <- e.waitReady(ctx, j, name, id, s) }()
	}
	var first error
	for range ids {
		if err := <-done; err != nil && first == nil {
			first = err
			cancel()
		}
	}
	return first
}

// waitReady waits for a container to be ready: health check passed, or 5 s without crashing.
func (e *Engine) waitReady(ctx context.Context, j *JobRun, name, id string, s *compose.Service) error {
	limit := 5 * time.Minute
	if h := s.Healthcheck; h != nil {
		if d := h.StartPeriod + time.Duration(h.Retries+1)*(h.Interval+h.Timeout) + 30*time.Second; d > limit {
			limit = min(d, 30*time.Minute)
		}
	}
	begin, said := time.Now(), false
	fail := func(why string) error {
		for _, l := range e.tail(id, 15) {
			j.log("error", name, "| "+l)
		}
		return errors.New(why)
	}
	for {
		c, err := e.Docker.Inspect(ctx, id)
		if err != nil {
			return err
		}
		switch {
		case c.State == "exited" || c.State == "dead" || c.State == "restarting" || c.RestartCount > 0:
			code := 0
			if c.ExitCode != nil {
				code = *c.ExitCode
			}
			if code == 0 && c.State == "exited" && (s.Restart == "no" || s.Restart == "on-failure") {
				j.Info(name, "Done (code 0)")
				return nil
			}
			if c.OOMKilled {
				return fail("the container stopped because it ran out of memory")
			}
			return fail(fmt.Sprintf("the container stops on startup (code %d)", code))
		case c.Health == "healthy":
			return nil
		case c.Health == "unhealthy":
			why := "the health check fails"
			if c.HealthOutput != "" {
				why += ": " + short(c.HealthOutput, 300)
			}
			return fail(why)
		case c.Health == "none" && c.State == "running" && time.Since(begin) > 5*time.Second:
			return nil
		case c.Health == "starting" && !said:
			said = true
			j.Info(name, "Health check in progress")
		}
		if time.Since(begin) > limit {
			return fail("the service is not ready after " + limit.Round(time.Second).String())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (e *Engine) tail(id string, n int) []string {
	ctx, cancel := detached(10 * time.Second)
	defer cancel()
	c, err := e.Docker.Inspect(ctx, id)
	if err != nil {
		return nil
	}
	out := []string{}
	_ = e.Docker.Logs(ctx, id, dockerx.LogOptions{Tail: n, TTY: c.TTY}, func(l dockerx.LogLine) { out = append(out, cleanLine(l.Message)) })
	return out
}

// --- Containers ---

func (e *Engine) ensureNetworks(ctx context.Context, p *Project, list []*unit) error {
	for _, u := range list {
		for _, n := range u.spec.Networks {
			dn, shared := p.networkName(u.file, n)
			internal := false
			if t := u.file.Network(n); t != nil {
				internal = t.Internal
			}
			labels := e.Docker.Labels("network", dockerx.LabelProject, p.ID)
			if shared {
				delete(labels, dockerx.LabelProject)
			}
			if err := e.Docker.EnsureNetwork(ctx, dn, internal, labels); err != nil {
				return fmt.Errorf("network %s: %w", n, err)
			}
		}
	}
	return nil
}

func (e *Engine) ensureVolumes(ctx context.Context, p *Project, u *unit) error {
	for _, m := range u.spec.Volumes {
		if m.Type != "volume" || m.Source == "" {
			continue
		}
		dn := p.volumeName(u.file, m.Source)
		t := u.file.Volume(m.Source)
		if t != nil && t.External {
			if !e.Docker.VolumeExists(ctx, dn) {
				return fmt.Errorf("the external volume %s doesn't exist on this server", dn)
			}
			continue
		}
		driver, opts := "", map[string]string(nil)
		if t != nil {
			driver, opts = t.Driver, t.Opts
		}
		if err := e.Docker.EnsureVolume(ctx, dn, driver, opts, e.Docker.Labels("volume", dockerx.LabelProject, p.ID, dockerx.LabelVolume, m.Source)); err != nil {
			return fmt.Errorf("volume %s: %w", m.Source, err)
		}
	}
	return nil
}

func containerName(p *Project, service, deploymentID string, replica int) string {
	n := Slug(p.Name) + "-" + strings.Trim(service, "-_.") + "-" + ids.Short(deploymentID)
	if replica > 1 {
		n += fmt.Sprintf("-%d", replica)
	}
	return n
}

// containerEnv: variables of the service, then shared variables if it receives them all.
func containerEnv(s *compose.Service, shared []Var) []string {
	vars, env, seen := varMap(shared), []string{}, map[string]bool{}
	for _, v := range s.Env {
		seen[v.Key] = true
		if v.Value != nil {
			env = append(env, v.Key+"="+*v.Value)
		} else if x, ok := vars[v.Key]; ok {
			env = append(env, v.Key+"="+x)
		}
	}
	if s.UsesShared {
		for _, v := range shared {
			if !seen[v.Key] {
				env = append(env, v.Key+"="+v.Value)
			}
		}
	}
	return env
}

func (e *Engine) createContainer(ctx context.Context, j *JobRun, p *Project, u *unit, image, hash string, replica int) (string, error) {
	s := u.spec
	labels := e.Docker.Labels("service", dockerx.LabelProject, p.ID, dockerx.LabelService, u.row.ID, dockerx.LabelDeployment, u.dep.ID,
		dockerx.LabelReplica, fmt.Sprint(replica), dockerx.LabelHash, hash)
	maps.Copy(labels, s.Labels) // "deploy.*" is rejected there
	cfg := &container.Config{Image: image, Env: containerEnv(s, u.env), Cmd: s.Command, Entrypoint: s.Entrypoint, Labels: labels, User: s.User, WorkingDir: s.WorkingDir, Hostname: s.Hostname,
		StopSignal: s.StopSignal, Tty: s.TTY, OpenStdin: s.StdinOpen, ExposedPorts: nat.PortSet{}}
	if s.HealthcheckNone {
		cfg.Healthcheck = &container.HealthConfig{Test: []string{"NONE"}}
	} else if h := s.Healthcheck; h != nil {
		cfg.Healthcheck = &container.HealthConfig{Test: h.Test, Interval: h.Interval, Timeout: h.Timeout, StartPeriod: h.StartPeriod, Retries: h.Retries}
	}
	host := &container.HostConfig{
		PortBindings: nat.PortMap{}, RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyMode(s.Restart)},
		LogConfig: container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
		CapAdd:    s.CapAdd, CapDrop: s.CapDrop, ExtraHosts: s.ExtraHosts, DNS: s.DNS, SecurityOpt: s.SecurityOpt, GroupAdd: s.GroupAdd, Privileged: s.Privileged,
		ReadonlyRootfs: s.ReadOnly, Sysctls: s.Sysctls, ShmSize: s.ShmBytes,
	}
	if s.Init {
		host.Init = &s.Init
	}
	host.Memory, host.NanoCPUs = s.MemoryBytes, int64(s.CPUs*1e9)
	if s.PidsLimit != 0 {
		host.PidsLimit = &s.PidsLimit
	}
	for _, d := range s.Devices {
		a := strings.SplitN(d, ":", 3)
		dm := container.DeviceMapping{PathOnHost: a[0], PathInContainer: a[0], CgroupPermissions: "rwm"}
		if len(a) > 1 {
			dm.PathInContainer = a[1]
		}
		if len(a) > 2 {
			dm.CgroupPermissions = a[2]
		}
		host.Devices = append(host.Devices, dm)
	}
	for _, x := range s.Expose {
		cfg.ExposedPorts[nat.Port(fmt.Sprintf("%d/tcp", x))] = struct{}{}
	}
	for _, x := range s.Ports {
		k := nat.Port(fmt.Sprintf("%d/%s", x.Container, x.Protocol))
		b := nat.PortBinding{HostIP: x.IP}
		if x.Host != 0 {
			b.HostPort = fmt.Sprint(x.Host)
		}
		cfg.ExposedPorts[k] = struct{}{}
		host.PortBindings[k] = append(host.PortBindings[k], b)
	}
	for _, m := range s.Volumes {
		x := mount.Mount{Type: mount.Type(m.Type), Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly}
		switch m.Type {
		case "volume":
			if m.Source != "" {
				x.Source = p.volumeName(u.file, m.Source)
			}
		case "bind": // as docker compose does, a missing folder is created
			x.BindOptions = &mount.BindOptions{CreateMountpoint: true}
		case "tmpfs":
			if m.SizeBytes > 0 {
				x.TmpfsOptions = &mount.TmpfsOptions{SizeBytes: m.SizeBytes}
			}
		}
		host.Mounts = append(host.Mounts, x)
	}
	eps := map[string]*network.EndpointSettings{}
	first := ""
	for _, n := range s.Networks {
		dn, _ := p.networkName(u.file, n)
		if first == "" {
			first = dn
		}
		eps[dn] = &network.EndpointSettings{Aliases: append([]string{s.Name}, s.NetworkAliases[n]...)}
	}
	host.NetworkMode = container.NetworkMode(first)
	name := containerName(p, s.Name, u.dep.ID, replica)
	j.Info(u.row.Name, "Creating %s", name)
	return e.Docker.Create(ctx, name, cfg, host, &network.NetworkingConfig{EndpointsConfig: eps})
}

// recreate puts back the missing containers of the live version.
func (e *Engine) recreate(ctx context.Context, j *JobRun, p *Project, r *ServiceRow) error {
	d, err := e.Deployment(ctx, r.DeploymentID)
	if err != nil {
		return err
	}
	f, spec := p.deployedFile(r)
	u := &unit{row: r, file: f, spec: spec, env: r.env, dep: d}
	if e.Docker.Image(ctx, d.imageID) == nil {
		return fmt.Errorf("this version's image is no longer on the server: redeploy the service")
	}
	if err := e.ensureNetworks(ctx, p, []*unit{u}); err != nil {
		return err
	}
	if err := e.ensureVolumes(ctx, p, u); err != nil {
		return err
	}
	list, err := e.Docker.ServiceContainers(ctx, r.ID)
	if err != nil {
		return err
	}
	for _, c := range list {
		if err := e.Docker.Remove(ctx, c.ID); err != nil {
			return err
		}
	}
	created := []string{}
	for i := 1; i <= spec.Replicas; i++ {
		id, err := e.createContainer(ctx, j, p, u, d.imageID, f.ServiceHash(spec.Name, varMap(r.env), true), i)
		if err != nil {
			return err
		}
		if err := e.Docker.Start(ctx, id); err != nil {
			return err
		}
		created = append(created, id)
	}
	e.markDirty()
	if err := e.waitAll(ctx, j, r.Name, created, spec); err != nil {
		return err
	}
	return e.syncProxy(ctx)
}

// Rollback brings an old version live again.
func (e *Engine) Rollback(ctx context.Context, id string) (*Job, error) {
	d, err := e.Deployment(ctx, id)
	if err != nil {
		return nil, err
	}
	if d.InService || d.running {
		return nil, apierr.Conflict("already_in_service", "this version is already live")
	}
	if !d.CanRollback {
		return nil, apierr.Conflict("image_missing", "this version's image is no longer on the server")
	}
	if _, _, err := e.savedService(ctx, d.ServiceID); err != nil {
		return nil, err
	}
	return e.Deploy(ctx, DeployRequest{ProjectID: d.ProjectID, ServiceIDs: []string{d.ServiceID}, Trigger: "rollback", Rollback: d})
}
