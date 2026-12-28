package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/core"

	"github.com/coder/websocket"
)

// ok adapts an engine function that only returns an error.
func ok(err error) (any, error) { return nil, err }

func items[T any](l []T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return page(l, ""), nil
}

// put: 201 on creation, 200 afterwards.
func put[T any](c *call, v T, created bool, err error) (any, error) {
	if created {
		c.status = 201
	}
	return v, err
}

// --- Server ---

func (s *Server) health(c *call) (any, error) {
	return Health{"ok", "deploy", s.e.Opts.Version}, nil
}
func (s *Server) server(c *call) (any, error)    { return s.e.Server(c.ctx()) }
func (s *Server) restart(c *call) (any, error)   { return ok(s.e.Restart(c.ctx())) }
func (s *Server) rotateKey(c *call) (any, error) { return s.e.RotateKey(c.ctx()) }

func (s *Server) settings(c *call, in core.SettingsPatch) (any, error) {
	return s.e.UpdateSettings(c.ctx(), in)
}

func (s *Server) metrics(c *call, service string) (any, error) {
	from, to, step := c.date("from"), c.date("to"), c.num("step", 0, 15, 86400*31)
	if c.err != nil {
		return nil, c.err
	}
	return s.e.Metrics(c.ctx(), service, from, to, step)
}

func (s *Server) serverMetrics(c *call) (any, error) { return s.metrics(c, "") }

func (s *Server) metricsStream(c *call) (any, error) {
	ch, stop := s.e.Bus.Subscribe("metrics")
	defer stop()
	out := newSSE(c.w)
	if !out.send("recent", "", s.e.Recent()) {
		return done{}, nil
	}
	relay(c.ctx(), out, ch, func(v any) bool { return out.send("metrics", "", v) })
	return done{}, nil
}

// cursor reads `after`, or the header sent by a browser that reconnects.
func (c *call) cursor() string {
	if v := c.r.Header.Get("Last-Event-ID"); v != "" {
		return v
	}
	return c.q("after")
}

func (s *Server) events(c *call) (any, error) {
	limit := c.num("limit", 100, 1, 1000)
	after := c.num("after", -1, 0, 1<<53)
	if c.err != nil {
		return nil, c.err
	}
	var l []core.Event
	var err error
	if after < 0 {
		l, err = s.e.LastEvents(c.ctx(), limit)
	} else {
		l, err = s.e.Events(c.ctx(), int64(after), limit)
	}
	if err != nil {
		return nil, err
	}
	p := EventPage{Items: l, Last: int64(max(after, 0))}
	if n := len(l); n > 0 {
		p.Last = l[n-1].Seq
	}
	p.More = after >= 0 && s.e.LastEventSeq(c.ctx()) > p.Last
	return p, nil
}

func (s *Server) eventsStream(c *call) (any, error) {
	after := int64(-1)
	if v := c.cursor(); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return nil, apierr.BadField("after", "invalid cursor")
		}
		after = n
	}
	ch, stop := s.e.Bus.Subscribe("events")
	defer stop()
	last := after
	if after < 0 {
		last = s.e.LastEventSeq(c.ctx())
	}
	out := newSSE(c.w)
	// Catches up from the database: an event skipped by the bus is never lost.
	catchUp := func() bool {
		for {
			l, err := s.e.Events(c.ctx(), last, 500)
			if err != nil {
				return false
			}
			for _, ev := range l {
				if !out.send("event", strconv.FormatInt(ev.Seq, 10), ev) {
					return false
				}
				last = ev.Seq
			}
			if len(l) < 500 {
				return true
			}
		}
	}
	if !catchUp() {
		return done{}, nil
	}
	relay(c.ctx(), out, ch, func(any) bool { return catchUp() })
	return done{}, nil
}

// --- Projects ---

func (s *Server) view(c *call, p *core.Project, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return s.e.ProjectView(c.ctx(), p), nil
}

func (s *Server) projects(c *call) (any, error) {
	l, err := s.e.Projects(c.ctx())
	if err != nil {
		return nil, err
	}
	out := []core.ProjectView{}
	for _, p := range l {
		out = append(out, s.e.ProjectView(c.ctx(), p))
	}
	return page(out, ""), nil
}

func (s *Server) createProject(c *call, in core.ProjectCreate) (any, error) {
	p, err := s.e.CreateProject(c.ctx(), in)
	return s.view(c, p, err)
}

func (s *Server) project(c *call) (any, error) {
	p, err := s.e.Project(c.ctx(), c.path("id"))
	return s.view(c, p, err)
}

func (s *Server) patchProject(c *call, raw map[string]json.RawMessage) (any, error) {
	var in core.ProjectPatch
	for k, v := range raw {
		var err error
		switch k {
		case "name":
			err = json.Unmarshal(v, &in.Name)
		case "description":
			err = json.Unmarshal(v, &in.Description)
		case "git":
			in.SetGit = true
			var g *GitFile
			if err = json.Unmarshal(v, &g); g != nil {
				in.Git = &core.GitLink{AccountID: g.AccountID, Repository: g.Repository, Branch: g.Branch, Path: g.Path}
			}
		default:
			return nil, apierr.BadField(k, "unknown field")
		}
		if err != nil {
			return nil, apierr.BadField(k, "invalid type")
		}
	}
	p, err := s.e.UpdateProject(c.ctx(), c.path("id"), in)
	return s.view(c, p, err)
}

func (s *Server) deleteProject(c *call) (any, error) {
	v := c.flag("volumes")
	if c.err != nil {
		return nil, c.err
	}
	return s.e.DeleteProject(c.ctx(), c.path("id"), v)
}

func (s *Server) putGroups(c *call, in GroupsIn) (any, error) {
	p, err := s.e.SetGroups(c.ctx(), c.path("id"), in.Groups)
	return s.view(c, p, err)
}

func projectPower(action string) H {
	return func(s *Server, c *call) (any, error) { return s.e.Power(c.ctx(), c.path("id"), nil, action) }
}

func servicePower(action string) H {
	return func(s *Server, c *call) (any, error) {
		_, r, err := s.e.Service(c.ctx(), c.path("id"))
		if err != nil {
			return nil, err
		}
		return s.e.Power(c.ctx(), r.ProjectID, []string{r.ID}, action)
	}
}

func (s *Server) deployProject(c *call, in ProjectDeploy) (any, error) {
	return s.e.Deploy(c.ctx(), core.DeployRequest{ProjectID: c.path("id"), ServiceIDs: in.ServiceIDs, Trigger: "config", KeepCode: !in.Refresh})
}

func (s *Server) changes(c *call) (any, error) {
	p, err := s.e.Project(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	return s.e.Changes(p), nil
}

func (s *Server) revision(c *call) int { return c.num("revision", 0, 1, 1<<31) }

func (s *Server) revert(c *call) (any, error) {
	rev := s.revision(c)
	if c.err != nil {
		return nil, c.err
	}
	p, err := s.e.Revert(c.ctx(), c.path("id"), rev)
	return s.view(c, p, err)
}

func sharedVars(l []core.Var, reveal bool) []EnvVar {
	out := []EnvVar{}
	for _, v := range l {
		x := EnvVar{Key: v.Key}
		if reveal {
			x.Value = &v.Value
		}
		out = append(out, x)
	}
	return out
}

func (s *Server) projectEnv(c *call) (any, error) {
	reveal := c.flag("reveal")
	p, err := s.e.Project(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	return ProjectEnv{p.Revision, sharedVars(p.Env, reveal)}, nil
}

func (s *Server) putProjectEnv(c *call, in ProjectEnvIn) (any, error) {
	rev := s.revision(c)
	if c.err != nil {
		return nil, c.err
	}
	p, err := s.e.SetProjectEnv(c.ctx(), c.path("id"), in.Variables, rev)
	if err != nil {
		return nil, err
	}
	return ProjectEnv{p.Revision, sharedVars(p.Env, false)}, nil
}

// --- Compose ---

func (s *Server) projectCompose(c *call) (any, error) {
	p, err := s.e.Project(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	return ComposeText{p.Revision, p.Compose}, nil
}

func (s *Server) putCompose(c *call, in ComposeIn) (any, error) {
	rev, dry := s.revision(c), c.flag("dryRun")
	if c.err != nil {
		return nil, c.err
	}
	p, _, err := s.e.PutCompose(c.ctx(), c.path("id"), in.Compose, rev, dry)
	return s.view(c, p, err)
}

func (s *Server) validate(c *call, in ValidateIn) (any, error) {
	return s.e.CheckCompose(c.ctx(), in.ProjectID, in.Compose, in.Env)
}

func (s *Server) importPreview(c *call, in core.ImportIn) (any, error) {
	return s.e.ImportPreview(c.ctx(), c.path("id"), in)
}

func (s *Server) created(c *call, project string, ids []string, job *core.Job) (any, error) {
	l, err := s.e.Services(c.ctx(), project, nil)
	if err != nil {
		return nil, err
	}
	out := Created{Services: []core.ServiceView{}, Job: job}
	for _, id := range ids {
		for _, v := range l {
			if v.ID == id {
				out.Services = append(out.Services, v)
			}
		}
	}
	return out, nil
}

func (s *Server) importCompose(c *call, in core.ImportIn) (any, error) {
	p, ids, job, err := s.e.Import(c.ctx(), c.path("id"), in)
	if err != nil {
		return nil, err
	}
	return s.created(c, p.ID, ids, job)
}

func (s *Server) gitChanges(c *call) (any, error) { return s.e.GitChanges(c.ctx(), c.path("id")) }

func (s *Server) resolveGit(c *call, in core.GitResolve) (any, error) {
	p, n, err := s.e.ResolveGit(c.ctx(), c.path("id"), in)
	if err != nil {
		return nil, err
	}
	return GitResolved{n, p.GitChanges, s.e.ProjectView(c.ctx(), p)}, nil
}

// --- Services ---

func (s *Server) services(c *call) (any, error) {
	return items(s.e.Services(c.ctx(), c.q("project"), c.list("state")))
}

// createServicesIn keeps the raw fields: a missing field and a null field differ.
type createServicesIn struct {
	Services []map[string]json.RawMessage `json:"services"`
	Deploy   bool                         `json:"deploy"`
}

func (s *Server) createServices(c *call, in createServicesIn) (any, error) {
	dry := c.flag("dryRun")
	if c.err != nil {
		return nil, c.err
	}
	p, ids, job, err := s.e.CreateServices(c.ctx(), c.path("id"), in.Services, in.Deploy, dry)
	if err != nil {
		return nil, err
	}
	if dry {
		c.status = 200
	}
	return s.created(c, p.ID, ids, job)
}

func (s *Server) service(c *call) (any, error) { return s.e.ServiceDetail(c.ctx(), c.path("id")) }

func (s *Server) saved(c *call, dry bool, r *core.PatchResult, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	out := ServiceSaved{Keys: r.Keys, Restart: r.Restart, Job: r.Job}
	if out.Keys == nil {
		out.Keys = []string{}
	}
	if !dry {
		out.Service, err = s.e.ServiceDetail(c.ctx(), c.path("id"))
	}
	return out, err
}

func (s *Server) patchService(c *call, in map[string]json.RawMessage) (any, error) {
	rev, deploy, dry := s.revision(c), c.flag("deploy"), c.flag("dryRun")
	if c.err != nil {
		return nil, c.err
	}
	r, err := s.e.PatchService(c.ctx(), c.path("id"), in, rev, deploy, dry)
	return s.saved(c, dry, r, err)
}

func (s *Server) deleteService(c *call) (any, error) { return s.e.DeleteService(c.ctx(), c.path("id")) }

func (s *Server) serviceCompose(c *call) (any, error) {
	p, r, err := s.e.Service(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	if r.Removed {
		return nil, apierr.Conflict("removed", "this service was removed from the compose file")
	}
	return ComposeText{p.Revision, p.File.Block(r.Name)}, nil
}

func (s *Server) putServiceCompose(c *call, in ComposeIn) (any, error) {
	rev, deploy, dry := s.revision(c), c.flag("deploy"), c.flag("dryRun")
	if c.err != nil {
		return nil, c.err
	}
	r, err := s.e.PutServiceCompose(c.ctx(), c.path("id"), in.Compose, rev, deploy, dry)
	return s.saved(c, dry, r, err)
}

func (s *Server) serviceEnv(c *call) (any, error) {
	reveal := c.flag("reveal")
	p, r, err := s.e.Service(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	out := ServiceEnv{Revision: p.Revision, Variables: []EnvVar{}, Shared: []EnvVar{}}
	spec := p.Specs[r.Name]
	if spec == nil {
		return out, nil
	}
	for _, v := range p.File.EnvVars(r.Name) {
		x := EnvVar{Key: v.Key}
		if reveal {
			x.Value = v.Value
		}
		out.Variables = append(out.Variables, x)
	}
	out.SharedEnv = spec.UsesShared
	refs := p.File.SharedRefs(r.Name)
	for _, v := range sharedVars(p.Env, reveal) {
		if out.SharedEnv || refs[v.Key] {
			out.Shared = append(out.Shared, v)
		}
	}
	return out, nil
}

func (s *Server) putServiceEnv(c *call, in ServiceEnvIn) (any, error) {
	rev, deploy := s.revision(c), c.flag("deploy")
	if c.err != nil {
		return nil, c.err
	}
	r, err := s.e.SetServiceEnv(c.ctx(), c.path("id"), in.Variables, in.SharedEnv, rev, deploy)
	return s.saved(c, false, r, err)
}

func (s *Server) deployService(c *call) (any, error) {
	_, r, err := s.e.Service(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	return s.e.Deploy(c.ctx(), core.DeployRequest{ProjectID: r.ProjectID, ServiceIDs: []string{r.ID}, Trigger: "manual"})
}

func (s *Server) serviceMetrics(c *call) (any, error) {
	_, r, err := s.e.Service(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	return s.metrics(c, r.ID)
}

func (s *Server) hookView(token string) Webhook {
	w := Webhook{Token: token, Path: "/v1/hooks/" + token}
	if u := strings.TrimRight(s.e.Opts.PublicURL, "/"); u != "" {
		u += w.Path
		w.URL = &u
	}
	return w
}

func (s *Server) webhook(c *call) (any, error) {
	_, r, err := s.e.Service(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	return s.hookView(r.HookToken), nil
}

func (s *Server) rotateWebhook(c *call) (any, error) {
	t, err := s.e.RotateHook(c.ctx(), c.path("id"))
	return s.hookView(t), err
}

var shells = map[string][]string{
	"":     {"sh", "-c", "command -v bash >/dev/null && exec bash || exec sh"},
	"sh":   {"sh"},
	"bash": {"bash"},
	"ash":  {"ash"},
	"zsh":  {"zsh"},
}

// terminal: binary messages = keyboard and screen; JSON text {"type":"resize","cols":…,"rows":…}.
func (s *Server) terminal(c *call) (any, error) {
	cols, rows, replica := c.num("cols", 80, 1, 1000), c.num("rows", 24, 1, 1000), c.num("replica", 0, 1, 100)
	cmd, known := shells[c.q("shell")]
	if !known {
		c.fail("shell", "sh, bash, ash or zsh")
	}
	if c.err != nil {
		return nil, c.err
	}
	row, ct, err := s.e.TerminalContainer(c.ctx(), c.path("id"), replica)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(c.r.Header.Get("Upgrade"), "websocket") {
		return nil, apierr.New(426, "upgrade_required", "WebSocket connection expected")
	}
	// The API key is in a header: another site cannot open a terminal.
	ws, err := websocket.Accept(c.w, c.r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return done{}, nil
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(c.ctx())
	defer cancel()
	sh, exec, err := s.e.Docker.Shell(ctx, ct.ID, cmd, uint(cols), uint(rows))
	if err != nil {
		_ = ws.Close(websocket.StatusInternalError, "terminal unavailable")
		return done{}, nil
	}
	defer sh.Close()
	s.e.Emit(c.ctx(), core.Event{Type: "service.terminal", ProjectID: row.ProjectID, ServiceID: row.ID, Message: "Terminal opened in " + row.Name}, map[string]any{"containerId": ct.ID})
	go func() {
		defer cancel()
		buf := make([]byte, 32<<10)
		for {
			n, err := sh.Reader.Read(buf)
			if n > 0 && ws.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
				return
			}
			if err != nil {
				_ = ws.Close(websocket.StatusNormalClosure, "done")
				return
			}
		}
	}()
	go func() { // keeps the connection open through proxies
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(25 * time.Second):
				p, stop := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Ping(p)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	for {
		t, b, err := ws.Read(ctx)
		if err != nil {
			break
		}
		if t == websocket.MessageText {
			var m struct {
				Type       string `json:"type"`
				Cols, Rows uint
			}
			if json.Unmarshal(b, &m) == nil && m.Type == "resize" && m.Cols > 0 && m.Rows > 0 && m.Cols <= 1000 && m.Rows <= 1000 {
				_ = s.e.Docker.ResizeShell(ctx, exec, m.Cols, m.Rows)
			}
			continue
		}
		if _, err := sh.Conn.Write(b); err != nil {
			break
		}
	}
	_, _ = sh.Conn.Write([]byte{3, 4}) // Ctrl-C then Ctrl-D: leaves no shell behind
	return done{}, nil
}

// --- Deployments and jobs ---

func (c *call) limit() int { return c.num("limit", 50, 1, 200) }

func (s *Server) deployments(c *call) (any, error) {
	f := core.DeploymentFilter{ProjectID: c.q("project"), ServiceID: c.q("service"), Statuses: c.list("status"), Before: c.q("after"), Limit: c.limit()}
	if c.err != nil {
		return nil, c.err
	}
	l, next, err := s.e.Deployments(c.ctx(), f)
	return page(l, next), err
}

func (s *Server) deployment(c *call) (any, error) { return s.e.Deployment(c.ctx(), c.path("id")) }
func (s *Server) rollback(c *call) (any, error)   { return s.e.Rollback(c.ctx(), c.path("id")) }

func (s *Server) jobs(c *call) (any, error) {
	f := core.JobFilter{Types: c.list("type"), Statuses: c.list("status"), ProjectID: c.q("project"), ServiceID: c.q("service"), After: c.q("after"), Limit: c.limit()}
	if c.err != nil {
		return nil, c.err
	}
	l, next, err := s.e.Jobs(c.ctx(), f)
	return page(l, next), err
}

func (s *Server) job(c *call) (any, error)       { return s.e.Job(c.ctx(), c.path("id")) }
func (s *Server) cancelJob(c *call) (any, error) { return s.e.CancelJob(c.ctx(), c.path("id")) }

func (s *Server) jobLogs(c *call) (any, error) {
	after := c.num("after", 0, 0, 1<<31)
	if _, err := s.e.Job(c.ctx(), c.path("id")); err != nil {
		return nil, err
	}
	return items(s.e.JobLogs(c.ctx(), c.path("id"), after))
}

// jobStream sends the state (job), the lines (log), then end once the job is finished.
func (s *Server) jobStream(c *call) (any, error) {
	id := c.path("id")
	ch, stop := s.e.Bus.Subscribe("job:" + id)
	defer stop()
	j, err := s.e.Job(c.ctx(), id)
	if err != nil {
		return nil, err
	}
	last, _ := strconv.Atoi(c.r.Header.Get("Last-Event-ID"))
	out := newSSE(c.w)
	logs := func() bool {
		l, err := s.e.JobLogs(c.ctx(), id, last)
		if err != nil {
			return false
		}
		for _, x := range l {
			if !out.send("log", strconv.Itoa(x.Seq), x) {
				return false
			}
			last = x.Seq
		}
		return true
	}
	state := func(j core.Job) bool {
		if !out.send("job", "", j) || !logs() {
			return false
		}
		if !j.Active() {
			out.send("end", "", struct{}{})
			return false
		}
		return true
	}
	if !state(*j) {
		return done{}, nil
	}
	relay(c.ctx(), out, ch, func(v any) bool {
		if x, ok := v.(core.Job); ok {
			return state(x)
		}
		l := v.(core.JobLog)
		if l.Seq <= last {
			return true
		}
		if l.Seq > last+1 {
			return logs()
		}
		last = l.Seq
		return out.send("log", strconv.Itoa(l.Seq), l)
	})
	return done{}, nil
}

// --- Git, images, registries ---

func (s *Server) gitAccounts(c *call) (any, error) { return items(s.e.GitAccounts(c.ctx())) }

func (s *Server) putGitAccount(c *call, in core.GitAccountIn) (any, error) {
	v, created, err := s.e.PutGitAccount(c.ctx(), c.path("id"), in)
	return put(c, v, created, err)
}

func (s *Server) deleteGitAccount(c *call) (any, error) {
	return ok(s.e.DeleteGitAccount(c.ctx(), c.path("id")))
}

func (s *Server) repositories(c *call) (any, error) {
	limit := c.limit()
	if c.err != nil {
		return nil, c.err
	}
	return items(s.e.Repositories(c.ctx(), c.path("id"), c.q("search"), limit))
}

func (s *Server) inspectRepo(c *call, in InspectRepoIn) (any, error) {
	return s.e.InspectRepo(c.ctx(), in.AccountID, in.Repository, in.Branch)
}

func (s *Server) gitPush(c *call, in core.Push) (any, error) {
	return s.e.GitPush(c.ctx(), in)
}

func (s *Server) hook(c *call) (any, error) {
	// Open route: the token is checked before anything is read.
	p, r, err := s.e.HookService(c.ctx(), c.path("token"))
	if err != nil {
		hurry(c.w, c.r)
		return nil, err
	}
	body, end := c.reader(maxHook)
	b, err := io.ReadAll(body)
	end()
	if err != nil {
		return nil, apierr.New(413, "too_large", "request too large")
	}
	return s.e.Hook(c.ctx(), p, r, b)
}

func (s *Server) inspectImage(c *call, in InspectImageIn) (any, error) {
	return s.e.InspectImage(c.ctx(), in.Image)
}

func (s *Server) pulls(c *call) (any, error) {
	limit := c.limit()
	if c.err != nil {
		return nil, c.err
	}
	return items(s.e.ImagePulls(c.ctx(), limit))
}

func (s *Server) registries(c *call) (any, error) { return items(s.e.Registries(c.ctx())) }

func (s *Server) putRegistry(c *call, in core.RegistryIn) (any, error) {
	v, created, err := s.e.PutRegistry(c.ctx(), c.path("id"), in)
	return put(c, v, created, err)
}

func (s *Server) deleteRegistry(c *call) (any, error) {
	return ok(s.e.DeleteRegistry(c.ctx(), c.path("id")))
}

func (s *Server) testRegistry(c *call, in core.RegistryIn) (any, error) {
	return s.e.TestRegistry(c.ctx(), in)
}

// --- Databases ---

func (s *Server) engines(c *call) (any, error) { return page(core.DBEngines, ""), nil }

func (s *Server) database(c *call) (any, error) {
	reveal := c.flag("reveal")
	if c.err != nil {
		return nil, c.err
	}
	return s.e.DatabaseInfo(c.ctx(), c.path("id"), reveal)
}

func (s *Server) upgradePlan(c *call) (any, error) { return s.e.UpgradePlan(c.ctx(), c.path("id")) }

func (s *Server) upgrade(c *call, in UpgradeIn) (any, error) {
	return s.e.Upgrade(c.ctx(), c.path("id"), in.Version)
}

// --- Domains, volumes, networks ---

func (s *Server) domains(c *call) (any, error)     { return items(s.e.Domains(c.ctx())) }
func (s *Server) checkDomain(c *call) (any, error) { return s.e.CheckDomain(c.ctx(), c.path("domain")) }

func (s *Server) volumeList(c *call, p *core.Project, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return items(s.e.ProjectVolumes(c.ctx(), p))
}

func (s *Server) volumes(c *call) (any, error) {
	p, err := s.e.Project(c.ctx(), c.path("id"))
	return s.volumeList(c, p, err)
}

func (s *Server) addVolume(c *call, in NameIn) (any, error) {
	p, err := s.e.AddVolume(c.ctx(), c.path("id"), in.Name)
	return s.volumeList(c, p, err)
}

func (s *Server) removeVolume(c *call) (any, error) {
	return ok(s.e.RemoveVolume(c.ctx(), c.path("id"), c.path("name")))
}

func (s *Server) networkList(c *call, p *core.Project, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return items(s.e.ProjectNetworks(c.ctx(), p))
}

func (s *Server) projectNetworks(c *call) (any, error) {
	p, err := s.e.Project(c.ctx(), c.path("id"))
	return s.networkList(c, p, err)
}

func (s *Server) addProjectNetwork(c *call, in ProjectNetworkIn) (any, error) {
	p, err := s.e.AddProjectNetwork(c.ctx(), c.path("id"), in.Name, in.Shared)
	return s.networkList(c, p, err)
}

func (s *Server) removeProjectNetwork(c *call) (any, error) {
	_, err := s.e.RemoveProjectNetwork(c.ctx(), c.path("id"), c.path("name"))
	return ok(err)
}

func (s *Server) networks(c *call) (any, error) { return items(s.e.SharedNetworks(c.ctx())) }

func (s *Server) createNetwork(c *call, in NameIn) (any, error) {
	if err := s.e.CreateNetwork(c.ctx(), in.Name); err != nil {
		return nil, err
	}
	return s.networks(c)
}

func (s *Server) deleteNetwork(c *call) (any, error) {
	return ok(s.e.DeleteNetwork(c.ctx(), c.path("name")))
}

// --- Containers ---

func (s *Server) containers(c *call) (any, error) {
	l := s.e.Containers(c.ctx())
	if err := s.e.DockerError(); err != nil {
		return nil, apierr.Unavailable("docker_unavailable", "Docker is not responding")
	}
	return page(l, ""), nil
}

func (s *Server) container(c *call) (any, error) { return s.e.Container(c.ctx(), c.path("id")) }

func (s *Server) deleteContainer(c *call) (any, error) {
	_, err := s.e.ContainerAction(c.ctx(), c.path("id"), "delete")
	return ok(err)
}

func containerAction(action string) H {
	return func(s *Server, c *call) (any, error) { return s.e.ContainerAction(c.ctx(), c.path("id"), action) }
}

// --- Logs ---

func (c *call) logFilter(before, after string) core.LogFilter {
	f := core.LogFilter{ProjectIDs: c.list("project"), ServiceIDs: c.list("service"), Containers: c.list("container"), Origins: c.list("origin"), Levels: c.list("level"),
		From: c.date("from"), To: c.date("to"), Search: c.q("search"), Before: before, After: after}
	if err := f.Check(); err != nil && c.err == nil {
		c.err = err
	}
	return f
}

func (s *Server) logs(c *call) (any, error) {
	f := c.logFilter(c.q("before"), c.q("after"))
	f.Limit = c.num("limit", 200, 1, 1000)
	if f.Before != "" && f.After != "" {
		c.fail("after", "before and after can't be used together")
	}
	if c.err != nil {
		return nil, c.err
	}
	l, more, err := s.e.Logs(c.ctx(), f)
	return LogPage{l, more}, err
}

func (s *Server) histogram(c *call) (any, error) {
	f, n := c.logFilter("", ""), c.num("buckets", 60, 1, 500)
	if c.err != nil {
		return nil, c.err
	}
	return s.e.LogHistogram(c.ctx(), f, n)
}

func (s *Server) logStream(c *call) (any, error) {
	f := c.logFilter("", c.cursor())
	if c.err != nil {
		return nil, c.err
	}
	ch, stop := s.e.Bus.Subscribe("logs")
	defer stop()
	out := newSSE(c.w)
	seen := map[string]bool{}
	send := func(l []core.LogLine) bool {
		return len(l) == 0 || out.send("lines", l[len(l)-1].Cursor, l)
	}
	for f.After != "" { // what happened during a disconnection
		f.Limit = 1000
		l, more, err := s.e.Logs(c.ctx(), f)
		if err != nil || !send(l) {
			return done{}, nil
		}
		for _, x := range l {
			seen[x.Cursor] = true
		}
		if !more {
			break
		}
		f.After = l[len(l)-1].Cursor
	}
	relay(c.ctx(), out, ch, func(v any) bool {
		l := []core.LogLine{}
		for _, x := range v.([]core.LogLine) {
			if f.Match(x) && !seen[x.Cursor] {
				l = append(l, x)
			}
		}
		return send(l)
	})
	return done{}, nil
}

func (s *Server) logDownload(c *call) (any, error) {
	f := c.logFilter("", "")
	f.Limit = 1_000_000
	if c.err != nil {
		return nil, c.err
	}
	h := c.w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="logs-%s.txt"`, time.Now().UTC().Format("20060102-150405")))
	b := bufio.NewWriterSize(c.w, 64<<10)
	if err := s.e.EachLog(c.ctx(), f, func(l core.LogLine) error {
		name := l.ServiceName
		if name == "" {
			name = l.ContainerName
		}
		_, err := fmt.Fprintf(b, "%s %-5s %s %s\n", l.Timestamp.Format("2006-01-02T15:04:05.000Z"), strings.ToUpper(l.Level), name, l.Message)
		return err
	}); err != nil {
		panic(http.ErrAbortHandler) // incomplete file: the client must know
	}
	_ = b.Flush()
	return done{}, nil
}

// --- Backups ---

func (s *Server) backupSummary(c *call) (any, error) { return s.e.BackupSummary(c.ctx()) }
func (s *Server) backupSources(c *call) (any, error) { return items(s.e.BackupSources(c.ctx())) }

func (s *Server) ignoreSources(c *call, in IgnoreIn) (any, error) {
	return items(s.e.IgnoreSources(c.ctx(), in.Keys, in.Ignored == nil || *in.Ignored))
}

func (s *Server) plans(c *call) (any, error) {
	return items(s.e.Plans(c.ctx(), core.PlanFilter{ProjectID: c.q("project"), ServiceID: c.q("service"), Kind: c.q("kind")}))
}

func (s *Server) createPlans(c *call, in PlansIn) (any, error) {
	return items(s.e.CreatePlans(c.ctx(), in.Plans))
}

func (s *Server) patchPlan(c *call, in core.PlanIn) (any, error) {
	return s.e.UpdatePlan(c.ctx(), c.path("id"), in)
}

func (s *Server) deletePlan(c *call) (any, error) {
	runs := c.flag("runs")
	if c.err != nil {
		return nil, c.err
	}
	j, err := s.e.DeletePlan(c.ctx(), c.path("id"), runs)
	if j == nil {
		return nil, err
	}
	c.status = 202
	return j, err
}

func (s *Server) runs(c *call) (any, error) {
	f := core.RunFilter{ProjectID: c.q("project"), ServiceID: c.q("service"), PlanID: c.q("plan"), Kind: c.q("kind"), Statuses: c.list("status"), After: c.q("after"), Limit: c.limit()}
	if c.err != nil {
		return nil, c.err
	}
	l, next, err := s.e.Runs(c.ctx(), f)
	return page(l, next), err
}

func (s *Server) startBackups(c *call, in core.RunIn) (any, error) {
	return s.e.StartBackups(c.ctx(), in)
}

func (s *Server) restore(c *call, in core.RestoreIn) (any, error) {
	return s.e.Restore(c.ctx(), c.path("id"), in)
}

func (s *Server) downloadRun(c *call) (any, error) {
	r, body, err := s.e.OpenRun(c.ctx(), c.path("id"))
	if err != nil {
		return nil, err
	}
	defer body.Close()
	s.e.Emit(c.ctx(), core.Event{Type: "backup.downloaded", ProjectID: r.ProjectID, ServiceID: r.ServiceID, Message: "Backup of " + r.Label + " downloaded"}, map[string]any{"runId": r.ID})
	h := c.w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, r.FileName()))
	if _, err := io.Copy(c.w, body); err != nil && !errors.Is(err, context.Canceled) {
		panic(http.ErrAbortHandler)
	}
	return done{}, nil
}

func (s *Server) destinations(c *call) (any, error) { return items(s.e.Destinations(c.ctx())) }

func (s *Server) putDestination(c *call, in core.DestinationIn) (any, error) {
	v, created, err := s.e.PutDestination(c.ctx(), c.path("id"), in)
	return put(c, v, created, err)
}

func (s *Server) deleteDestination(c *call) (any, error) {
	return ok(s.e.DeleteDestination(c.ctx(), c.path("id")))
}

func (s *Server) testDestination(c *call, in core.DestinationIn) (any, error) {
	return s.e.TestDestination(c.ctx(), in)
}

func (s *Server) backupKey(c *call) (any, error) {
	p, err := s.e.Passphrase(c.ctx())
	if err == nil {
		s.e.Emit(c.ctx(), core.Event{Type: "backup.key_shown", Message: "Backup passphrase shown"})
	}
	return BackupKey{p}, err
}

// --- Cleanup, updates, interface ---

func (s *Server) cleanup(c *call) (any, error) { return s.e.Cleanup(c.ctx()), nil }
func (s *Server) scan(c *call) (any, error)    { return s.e.StartScan(c.ctx()) }

func (s *Server) startCleanup(c *call, in core.CleanupIn) (any, error) {
	return s.e.StartCleanup(c.ctx(), in, "manual")
}

func (s *Server) cleanupSchedule(c *call, in CleanupScheduleIn) (any, error) {
	return s.e.SetCleanupSchedule(c.ctx(), core.CleanupSchedule{Enabled: in.Enabled, Frequency: in.Frequency, Time: in.Time, Weekday: in.Weekday, MonthDay: in.MonthDay, Items: in.Items, OlderThanDays: in.OlderThanDays})
}

func (s *Server) updates(c *call) (any, error) { return s.e.CheckUpdates(c.ctx(), c.flag("refresh")) }

func (s *Server) install(c *call, in VersionIn) (any, error) {
	return s.e.InstallUpdate(c.ctx(), in.Version)
}

func (s *Server) iface(c *call) (any, error) { return s.e.Interface(c.ctx()) }

func (s *Server) putInterface(c *call, in core.InterfaceIn) (any, error) {
	return s.e.SetInterface(c.ctx(), in)
}

func (s *Server) updateInterface(c *call, in ImageIn) (any, error) {
	return s.e.UpdateInterface(c.ctx(), in.Image)
}

// --- Ports and firewall ---

func (s *Server) firewall(c *call) (any, error)        { return s.e.Firewall(c.ctx()) }
func (s *Server) confirmFirewall(c *call) (any, error) { return s.e.ConfirmFirewall(c.ctx()) }

func (s *Server) putFirewall(c *call, in core.FirewallIn) (any, error) {
	return s.e.SetFirewall(c.ctx(), in)
}

func (s *Server) putPort(c *call, in core.PortRule) (any, error) {
	return s.e.SetPort(c.ctx(), in)
}

func (s *Server) testPorts(c *call, in core.PortTestIn) (any, error) {
	return s.e.TestPorts(c.ctx(), in)
}
