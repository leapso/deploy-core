package core

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"
)

// watcher keeps the list of the machine's containers, read again as soon as Docker reports a
// change. Reading the state therefore costs nothing while nothing moves.
type watcher struct {
	mu     sync.Mutex
	list   []dockerx.ContainerInfo
	at     time.Time
	dirty  bool
	err    error
	deaths map[string][]time.Time // service → recent unexpected stops
	loops  map[string]time.Time   // service → loop reported
}

const (
	loopCount  = 4 // stops…
	loopWindow = 10 * time.Minute
)

func (e *Engine) markDirty() {
	e.watch.mu.Lock()
	e.watch.dirty = true
	e.watch.mu.Unlock()
	e.kickFirewall()
}

// containers returns all containers, most recent first.
func (e *Engine) containers(ctx context.Context) []dockerx.ContainerInfo {
	w := &e.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.dirty && time.Since(w.at) < 30*time.Second && w.err == nil {
		return w.list
	}
	w.dirty = false
	list, err := e.Docker.List(context.WithoutCancel(ctx))
	if w.err = err; err != nil {
		e.Log.Warn("docker list", "err", err)
		return w.list
	}
	w.list, w.at = list, time.Now()
	return list
}

func (e *Engine) DockerError() error {
	e.watch.mu.Lock()
	defer e.watch.mu.Unlock()
	return e.watch.err
}

func serviceContainers(all []dockerx.ContainerInfo, serviceID, deploymentID string) []dockerx.ContainerInfo {
	out := []dockerx.ContainerInfo{}
	for _, c := range all {
		if c.Labels[dockerx.LabelService] == serviceID && (deploymentID == "" || c.Labels[dockerx.LabelDeployment] == deploymentID) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b dockerx.ContainerInfo) int { return replicaOf(a) - replicaOf(b) })
	return out
}

func replicaOf(c dockerx.ContainerInfo) int {
	n, _ := strconv.Atoi(c.Labels[dockerx.LabelReplica])
	return n
}

// ServiceState = state of a service, computed on every read.
type ServiceState struct {
	State string `json:"state"`
	// Online: at least one container answers (true during a zero-downtime redeployment).
	Online       bool       `json:"online"`
	Message      string     `json:"message"`
	WaitingFor   []string   `json:"waitingFor"`
	JobID        string     `json:"jobId,omitempty"`
	Running      int        `json:"runningReplicas"`
	Desired      int        `json:"replicas"`
	StartedAt    *time.Time `json:"startedAt"`
	RestartCount int        `json:"restartCount"`
	ExitCode     *int       `json:"exitCode"`
}

// states computes the state of every service of a project (by id).
func (e *Engine) states(ctx context.Context, p *Project) map[string]ServiceState {
	all, jobs := e.containers(ctx), e.activeJobs()
	out := map[string]ServiceState{}
	for _, r := range p.Rows {
		spec := p.Specs[r.Name]
		if r.Deployed() {
			_, spec = p.deployedFile(r)
		}
		out[r.ID] = e.state(ctx, r, spec, all, jobs)
	}
	return out
}

func (e *Engine) state(ctx context.Context, r *ServiceRow, spec *compose.Service, all []dockerx.ContainerInfo, jobs []Job) ServiceState {
	s := ServiceState{WaitingFor: []string{}, Desired: 1}
	if spec != nil {
		s.Desired = spec.Replicas
	}
	cs := []dockerx.ContainerInfo{}
	if r.DeploymentID != "" {
		cs = serviceContainers(all, r.ID, r.DeploymentID)
	}
	var unhealthy, starting, restarting, exited, ok int
	for _, c := range cs {
		s.RestartCount += c.RestartCount
		switch c.State {
		case "running":
			switch c.Health {
			case "unhealthy":
				unhealthy++
				s.Message = c.HealthOutput
			case "starting":
				starting++
			default:
				ok++
			}
			s.Running++
			if s.StartedAt == nil || c.StartedAt != nil && c.StartedAt.Before(*s.StartedAt) {
				s.StartedAt = c.StartedAt
			}
		case "restarting":
			restarting++
			s.ExitCode = c.ExitCode
		default:
			exited++
			s.ExitCode = c.ExitCode
			if c.OOMKilled {
				s.Message = "stopped, out of memory"
			} else if c.Error != "" {
				s.Message = c.Error
			}
		}
	}
	s.Online = ok > 0
	switch {
	case r.DeploymentID == "":
		s.State = "not_deployed"
		if msg, failed := e.lastFailure(ctx, r.ID); failed {
			s.State, s.Message = "failed", msg
		}
	case r.Stopped:
		s.State = "stopped"
	case len(cs) == 0:
		s.State, s.Message = "crashed", "the container no longer exists"
	case restarting > 0 || e.looping(r.ID):
		s.State = "crashed"
		if s.Message == "" {
			s.Message = "restarting in a loop"
			if s.ExitCode != nil {
				s.Message += fmt.Sprintf(" (code %d)", *s.ExitCode)
			}
		}
	case unhealthy > 0 && ok == 0:
		s.State = "unhealthy"
	case starting > 0 && ok == 0:
		s.State = "starting"
	case ok >= s.Desired:
		s.State, s.Message = "running", ""
	case ok > 0:
		s.State = "degraded"
	case s.ExitCode != nil && *s.ExitCode == 0 && spec != nil && (spec.Restart == "no" || spec.Restart == "on-failure"):
		s.State, s.Message = "completed", ""
	default:
		s.State = "crashed"
		if s.Message == "" && s.ExitCode != nil {
			s.Message = fmt.Sprintf("stopped (code %d)", *s.ExitCode)
		}
	}
	for _, j := range jobs {
		if !slices.Contains(j.ServiceIDs, r.ID) || !slices.Contains([]string{"deploy", "rollback", "start", "restart", "upgrade", "restore"}, j.Type) {
			continue
		}
		st := j.Status
		var waiting []string
		for _, x := range j.Steps {
			if x.ServiceID == r.ID {
				st, waiting = x.Status, x.WaitingFor
				if st == StRunning || st == StWaiting {
					break
				}
			}
		}
		if st == StSucceeded || st == StFailed || st == StCancelled || st == StSkipped {
			continue
		}
		s.JobID, s.State, s.Message = j.ID, "deploying", ""
		if j.Type == "start" || j.Type == "restart" {
			s.State = "starting"
		}
		if st == StWaiting {
			s.State = "waiting"
			s.WaitingFor = append(s.WaitingFor, waiting...)
		}
	}
	return s
}

// lastFailure: error of the last deployment if it failed.
func (e *Engine) lastFailure(ctx context.Context, serviceID string) (string, bool) {
	var st, msg string
	if err := e.St.DB.QueryRowContext(ctx, `SELECT status, error FROM deployments WHERE service_id = ? ORDER BY id DESC LIMIT 1`, serviceID).Scan(&st, &msg); err != nil {
		return "", false
	}
	return msg, st == StFailed
}

func (e *Engine) looping(serviceID string) bool {
	e.watch.mu.Lock()
	defer e.watch.mu.Unlock()
	t, ok := e.watch.loops[serviceID]
	return ok && time.Since(t) < loopWindow
}

// forgetLoop: a deployment or a manual start resets the count.
func (e *Engine) forgetLoop(serviceID string) {
	e.watch.mu.Lock()
	delete(e.watch.loops, serviceID)
	delete(e.watch.deaths, serviceID)
	e.watch.mu.Unlock()
}

// watchLoop follows Docker events and announces state changes.
func (e *Engine) watchLoop() {
	e.watch.mu.Lock()
	e.watch.deaths, e.watch.loops = map[string][]time.Time{}, map[string]time.Time{}
	e.watch.mu.Unlock()
	e.announceStates()
	for e.ctx.Err() == nil {
		msgs, errs := e.Docker.Events(e.ctx)
		e.markDirty()
		tick := time.NewTicker(15 * time.Second)
		var soon <-chan time.Time
	loop:
		for {
			select {
			case <-e.ctx.Done():
				tick.Stop()
				return
			case err := <-errs:
				e.Log.Warn("docker events", "err", err)
				break loop
			case m := <-msgs:
				act := string(m.Action)
				if strings.HasPrefix(act, "exec_") || act == "top" {
					continue
				}
				e.markDirty()
				if act == "die" {
					e.noteDeath(m.Actor.Attributes)
				}
				if soon == nil {
					soon = time.After(300 * time.Millisecond)
				}
			case <-soon:
				soon = nil
				e.announceStates()
			case <-tick.C:
				e.announceStates()
			}
		}
		tick.Stop()
		e.markDirty()
		select {
		case <-time.After(3 * time.Second):
		case <-e.ctx.Done():
		}
	}
}

func (e *Engine) noteDeath(a map[string]string) {
	id := a[dockerx.LabelService]
	if a[dockerx.LabelInstance] != e.Instance || id == "" || a["exitCode"] == "0" || e.locks.busy("service:"+id) {
		return
	}
	w := &e.watch
	w.mu.Lock()
	keep := []time.Time{}
	for _, t := range w.deaths[id] {
		if time.Since(t) < loopWindow {
			keep = append(keep, t)
		}
	}
	w.deaths[id] = append(keep, time.Now())
	fire := false
	if len(w.deaths[id]) >= loopCount {
		_, known := w.loops[id]
		w.loops[id], fire = time.Now(), !known
	}
	w.mu.Unlock()
	if !fire {
		return
	}
	ctx, cancel := detached(10 * time.Second)
	defer cancel()
	if p, r, err := e.Service(ctx, id); err == nil && !r.Stopped {
		e.Emit(ctx, Event{Type: "service.restart_loop", Severity: "error", ProjectID: p.ID, ServiceID: id, Message: r.Name + " is restarting in a loop"},
			map[string]any{"exitCode": a["exitCode"], "restarts": loopCount, "minutes": int(loopWindow.Minutes())})
	}
}

// announceStates compares the states with the last reading and emits the differences.
func (e *Engine) announceStates() {
	ctx, cancel := detached(30 * time.Second)
	defer cancel()
	projects, err := e.Projects(ctx)
	if err != nil {
		return
	}
	// A loop is over once no stop has happened for 10 minutes.
	e.watch.mu.Lock()
	for id := range e.watch.loops {
		if d := e.watch.deaths[id]; len(d) == 0 || time.Since(d[len(d)-1]) > loopWindow {
			delete(e.watch.loops, id)
		}
	}
	e.watch.mu.Unlock()
	seen := map[string]bool{}
	for _, p := range projects {
		for id, s := range e.states(ctx, p) {
			seen[id] = true
			old, known := e.lastState[id]
			if old == s.State {
				continue
			}
			e.lastState[id] = s.State
			if !known {
				continue
			}
			sev := "info"
			switch s.State {
			case "crashed", "failed":
				sev = "error"
			case "unhealthy", "degraded":
				sev = "warning"
			case "running":
				sev = "success"
			}
			r := p.RowByID(id)
			e.Emit(ctx, Event{Type: "service.state_changed", Severity: sev, ProjectID: p.ID, ServiceID: id, JobID: s.JobID, Message: r.Name + ": " + stateLabel[s.State]},
				map[string]any{"from": old, "to": s.State, "online": s.Online, "message": s.Message, "waitingFor": s.WaitingFor})
		}
	}
	for id := range e.lastState {
		if !seen[id] {
			delete(e.lastState, id)
		}
	}
}

var stateLabel = map[string]string{"running": "online", "completed": "done", "stopped": "stopped", "crashed": "crashed", "failed": "deployment failed", "unhealthy": "not responding",
	"degraded": "partially online", "deploying": "deployment in progress", "waiting": "waiting", "starting": "starting", "not_deployed": "not deployed yet"}

// --- Containers ---

type ContainerView struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Origin      string     `json:"origin"` // service | proxy | deploy | interface | external
	ProjectID   string     `json:"projectId,omitempty"`
	ProjectName string     `json:"projectName,omitempty"`
	ServiceID   string     `json:"serviceId,omitempty"`
	ServiceName string     `json:"serviceName,omitempty"`
	Replica     int        `json:"replica,omitempty"`
	InService   bool       `json:"inService"` // false: old version or version being started
	Image       string     `json:"image"`
	State       string     `json:"state"`
	Health      string     `json:"health"`
	CPUPercent  *float64   `json:"cpuPercent"`
	MemoryBytes *int64     `json:"memoryBytes"`
	MemoryLimit int64      `json:"memoryLimitBytes"`
	Restarts    int        `json:"restartCount"`
	CreatedAt   time.Time  `json:"createdAt"`
	StartedAt   *time.Time `json:"startedAt"`
	Actions     []string   `json:"actions"` // start | stop | restart | delete
}

type ContainerDetail struct {
	ContainerView
	ImageID       string                `json:"imageId"`
	Command       []string              `json:"command"`
	RestartPolicy string                `json:"restartPolicy"`
	ExitCode      *int                  `json:"exitCode"`
	FinishedAt    *time.Time            `json:"finishedAt"`
	Error         string                `json:"error,omitempty"`
	Ports         []dockerx.PortBinding `json:"ports"`
	Volumes       []dockerx.MountPoint  `json:"volumes"`
	Networks      []dockerx.Endpoint    `json:"networks"`
	Labels        map[string]string     `json:"labels"`
}

const selfID = "deploy"

func (e *Engine) containerView(c dockerx.ContainerInfo, names map[string][2]string, current map[string]string) ContainerView {
	v := ContainerView{ID: c.ID, Name: c.Name, Origin: "external", Image: c.Image, State: c.State, Health: c.Health, MemoryLimit: c.MemoryLimit, Restarts: c.RestartCount,
		CreatedAt: c.Created, StartedAt: c.StartedAt, Actions: []string{}}
	if st := e.usage.get(c.ID); st != nil && c.State == "running" {
		v.CPUPercent, v.MemoryBytes = &st.CPUPercent, &st.MemoryUsedBytes
	}
	if c.State != "running" {
		v.StartedAt = nil
	}
	if e.Docker.Mine(c.Labels) {
		v.Origin = c.Labels[dockerx.LabelRole]
		v.ProjectID, v.ServiceID, v.Replica = c.Labels[dockerx.LabelProject], c.Labels[dockerx.LabelService], replicaOf(c)
		n := names[v.ServiceID]
		v.ServiceName, v.ProjectName = n[0], n[1]
		v.InService = v.Origin != "service" || current[v.ServiceID] == c.Labels[dockerx.LabelDeployment]
	}
	if c.Name == e.Opts.InterfaceName {
		v.Origin, v.InService = "interface", true
	}
	switch v.Origin {
	case "proxy", "interface":
		v.Actions = []string{"restart"}
	case "external":
		if v.InService = true; c.State == "running" || c.State == "restarting" {
			v.Actions = []string{"stop", "restart", "delete"}
		} else {
			v.Actions = []string{"start", "delete"}
		}
	}
	return v
}

// serviceNames: service → [name, project], and live deployment.
func (e *Engine) serviceNames(ctx context.Context) (map[string][2]string, map[string]string) {
	names, cur := map[string][2]string{}, map[string]string{}
	rows, err := e.St.DB.QueryContext(ctx, `SELECT s.id, s.name, p.name, s.deployment_id FROM services s JOIN projects p ON p.id = s.project_id`)
	if err != nil {
		return names, cur
	}
	defer rows.Close()
	for rows.Next() {
		var id, n, p, d string
		if rows.Scan(&id, &n, &p, &d) == nil {
			names[id], cur[id] = [2]string{n, p}, d
		}
	}
	return names, cur
}

func (e *Engine) Containers(ctx context.Context) []ContainerView {
	names, cur := e.serviceNames(ctx)
	cpu, mem := e.selfUsage()
	out := []ContainerView{{ID: selfID, Name: "deploy", Origin: "deploy", InService: true, Image: "deploy " + e.Opts.Version, State: "running", Health: "none",
		CPUPercent: &cpu, MemoryBytes: &mem, CreatedAt: e.StartedAt, StartedAt: &e.StartedAt, Actions: []string{"restart"}}}
	for _, c := range e.containers(ctx) {
		if c.Labels[dockerx.LabelRole] == "helper" && e.Docker.Mine(c.Labels) {
			continue // volume copy in progress
		}
		out = append(out, e.containerView(c, names, cur))
	}
	return out
}

func (e *Engine) Container(ctx context.Context, id string) (*ContainerDetail, error) {
	if id == selfID {
		return &ContainerDetail{ContainerView: e.Containers(ctx)[0], Command: []string{"deploy-core", "serve"}, RestartPolicy: "always",
			Ports: []dockerx.PortBinding{}, Volumes: []dockerx.MountPoint{}, Networks: []dockerx.Endpoint{}, Labels: map[string]string{}}, nil
	}
	c, err := e.Docker.Inspect(ctx, id)
	if err != nil {
		if dockerx.IsNotFound(err) {
			return nil, apierr.NotFound("container")
		}
		return nil, err
	}
	names, cur := e.serviceNames(ctx)
	return &ContainerDetail{ContainerView: e.containerView(*c, names, cur), ImageID: c.ImageID, Command: c.Command, RestartPolicy: c.RestartMode, ExitCode: c.ExitCode,
		FinishedAt: c.FinishedAt, Error: c.Error, Ports: c.Ports, Volumes: c.Mounts, Networks: c.Networks, Labels: c.Labels}, nil
}

func conflictAction(c *ContainerDetail) error {
	switch c.Origin {
	case "service":
		return apierr.Conflict("managed_container", "this container belongs to the service %s: use the service's actions", c.ServiceName)
	case "deploy":
		return apierr.Conflict("managed_container", "Deploy is restarted with POST /server/restart")
	case "proxy", "interface":
		return apierr.Conflict("managed_container", "only a restart is possible for %s", c.Name)
	}
	return apierr.Conflict("invalid_state", "action not possible: the container is in state %s", c.State)
}

// ContainerAction acts on Caddy, the interface or a container outside Deploy.
func (e *Engine) ContainerAction(ctx context.Context, id, action string) (*ContainerDetail, error) {
	c, err := e.Container(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.Origin == "deploy" || !slices.Contains(c.Actions, action) {
		return nil, conflictAction(c)
	}
	switch action {
	case "start":
		err = e.Docker.Start(ctx, c.ID)
	case "stop":
		err = e.Docker.Stop(ctx, c.ID, 10*time.Second)
	case "restart":
		err = e.Docker.Restart(ctx, c.ID, 10*time.Second)
	case "delete":
		if err = e.Docker.Remove(ctx, c.ID); err == nil {
			e.markDirty()
			e.Emit(ctx, Event{Type: "container.deleted", Severity: "warning", Message: "Container " + c.Name + " deleted"}, map[string]any{"image": c.Image})
			return c, nil
		}
	}
	if err != nil {
		return nil, dockerError(err)
	}
	e.markDirty()
	past := map[string]string{"start": "started", "stop": "stopped", "restart": "restarted"}[action]
	e.Emit(ctx, Event{Type: "container." + action, Message: "Container " + c.Name + " " + past})
	return e.Container(ctx, c.ID)
}
