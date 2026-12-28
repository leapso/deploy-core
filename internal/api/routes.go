package api

import (
	"deploy-core/internal/compose"
	"deploy-core/internal/core"
)

// Page = any list returned by the API. NextCursor (passed as `after`) gives what follows.
type Page[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

func page[T any](items []T, next string) Page[T] {
	if items == nil {
		items = []T{}
	}
	p := Page[T]{Items: items}
	if next != "" {
		p.NextCursor = &next
	}
	return p
}

// Contents that are not JSON.
type (
	eventStream struct{} // text/event-stream
	textFile    struct{} // text/plain
	binary      struct{} // application/octet-stream
	websock     struct{} // WebSocket (101)
)

type H = func(*Server, *call) (any, error)

// withBody and withOptional read the JSON body before calling the route.
func withBody[T any](h func(*Server, *call, T) (any, error)) H {
	return func(s *Server, c *call) (any, error) {
		var in T
		if err := c.body(&in); err != nil {
			return nil, err
		}
		return h(s, c, in)
	}
}

func withOptional[T any](h func(*Server, *call, T) (any, error)) H {
	return func(s *Server, c *call) (any, error) {
		var in T
		if err := c.body(&in); err != nil && err != errNoBody {
			return nil, err
		}
		return h(s, c, in)
	}
}

func r(method, path, query string, in, out any, status int, h H) Route {
	return Route{Method: method, Path: path, Query: query, In: in, Out: out, Status: status, handler: h}
}

// open makes a route reachable without a key.
func open(rt Route) Route {
	rt.Open = true
	return rt
}

// stable marks what is needed to see and update a server whose version does not match the
// interface. These routes never change in an incompatible way, even in a new major contract.
func stable(rt Route) Route {
	rt.Stable = true
	return rt
}

const logQuery = "project service container origin level from to search"

// Routes = everything the API can do (prefix /v1).
var Routes = []Route{
	// Server
	stable(open(r("GET", "/health", "", nil, Health{}, 0, (*Server).health))),
	stable(r("GET", "/server", "", nil, core.ServerInfo{}, 0, (*Server).server)),
	r("PATCH", "/server/settings", "", core.SettingsPatch{}, core.Settings{}, 0, withBody((*Server).settings)),
	r("POST", "/server/restart", "", nil, nil, 0, (*Server).restart),
	r("POST", "/server/api-key/rotate", "", nil, core.RotatedKey{}, 0, (*Server).rotateKey),
	r("GET", "/server/metrics", "from to step", nil, core.MetricSeries{}, 0, (*Server).serverMetrics),
	r("GET", "/metrics/stream", "", nil, eventStream{}, 0, (*Server).metricsStream),
	r("GET", "/events", "after limit", nil, EventPage{}, 0, (*Server).events),
	r("GET", "/events/stream", "after", nil, eventStream{}, 0, (*Server).eventsStream),

	// Projects
	r("GET", "/projects", "", nil, Page[core.ProjectView]{}, 0, (*Server).projects),
	r("POST", "/projects", "", core.ProjectCreate{}, core.ProjectView{}, 201, withBody((*Server).createProject)),
	r("GET", "/projects/{id}", "", nil, core.ProjectView{}, 0, (*Server).project),
	r("PATCH", "/projects/{id}", "", ProjectPatch{}, core.ProjectView{}, 0, withBody((*Server).patchProject)),
	r("DELETE", "/projects/{id}", "volumes", nil, core.Job{}, 202, (*Server).deleteProject),
	r("PUT", "/projects/{id}/groups", "", GroupsIn{}, core.ProjectView{}, 0, withBody((*Server).putGroups)),
	r("POST", "/projects/{id}/start", "", nil, core.Job{}, 202, projectPower("start")),
	r("POST", "/projects/{id}/stop", "", nil, core.Job{}, 202, projectPower("stop")),
	r("POST", "/projects/{id}/restart", "", nil, core.Job{}, 202, projectPower("restart")),
	r("POST", "/projects/{id}/deploy", "", ProjectDeploy{}, core.Job{}, 202, withOptional((*Server).deployProject)),
	r("GET", "/projects/{id}/changes", "", nil, core.Changes{}, 0, (*Server).changes),
	r("POST", "/projects/{id}/changes/revert", "revision", nil, core.ProjectView{}, 0, (*Server).revert),
	r("GET", "/projects/{id}/env", "reveal", nil, ProjectEnv{}, 0, (*Server).projectEnv),
	r("PUT", "/projects/{id}/env", "revision", ProjectEnvIn{}, ProjectEnv{}, 0, withBody((*Server).putProjectEnv)),

	// Compose
	r("GET", "/projects/{id}/compose", "", nil, ComposeText{}, 0, (*Server).projectCompose),
	r("PUT", "/projects/{id}/compose", "revision dryRun", ComposeIn{}, core.ProjectView{}, 0, withBody((*Server).putCompose)),
	r("POST", "/compose/validate", "", ValidateIn{}, core.ComposeCheck{}, 0, withBody((*Server).validate)),
	r("POST", "/projects/{id}/import/preview", "", core.ImportIn{}, core.ImportPreview{}, 0, withBody((*Server).importPreview)),
	r("POST", "/projects/{id}/import", "", core.ImportIn{}, Created{}, 201, withBody((*Server).importCompose)),
	r("GET", "/projects/{id}/git-changes", "", nil, core.GitChanges{}, 0, (*Server).gitChanges),
	r("POST", "/projects/{id}/git-changes/resolve", "", core.GitResolve{}, GitResolved{}, 0, withBody((*Server).resolveGit)),

	// Services
	r("GET", "/services", "project state", nil, Page[core.ServiceView]{}, 0, (*Server).services),
	r("POST", "/projects/{id}/services", "dryRun", CreateServices{}, Created{}, 201, withBody((*Server).createServices)),
	r("GET", "/services/{id}", "", nil, core.ServiceDetail{}, 0, (*Server).service),
	r("PATCH", "/services/{id}", "revision deploy dryRun", ServicePatch{}, ServiceSaved{}, 0, withBody((*Server).patchService)),
	r("DELETE", "/services/{id}", "", nil, core.Job{}, 202, (*Server).deleteService),
	r("GET", "/services/{id}/compose", "", nil, ComposeText{}, 0, (*Server).serviceCompose),
	r("PUT", "/services/{id}/compose", "revision deploy dryRun", ComposeIn{}, ServiceSaved{}, 0, withBody((*Server).putServiceCompose)),
	r("GET", "/services/{id}/env", "reveal", nil, ServiceEnv{}, 0, (*Server).serviceEnv),
	r("PUT", "/services/{id}/env", "revision deploy", ServiceEnvIn{}, ServiceSaved{}, 0, withBody((*Server).putServiceEnv)),
	r("POST", "/services/{id}/deploy", "", nil, core.Job{}, 202, (*Server).deployService),
	r("POST", "/services/{id}/start", "", nil, core.Job{}, 202, servicePower("start")),
	r("POST", "/services/{id}/stop", "", nil, core.Job{}, 202, servicePower("stop")),
	r("POST", "/services/{id}/restart", "", nil, core.Job{}, 202, servicePower("restart")),
	r("GET", "/services/{id}/metrics", "from to step", nil, core.MetricSeries{}, 0, (*Server).serviceMetrics),
	r("GET", "/services/{id}/terminal", "shell replica cols rows", nil, websock{}, 101, (*Server).terminal),
	r("GET", "/services/{id}/webhook", "", nil, Webhook{}, 0, (*Server).webhook),
	r("POST", "/services/{id}/webhook/rotate", "", nil, Webhook{}, 0, (*Server).rotateWebhook),

	// Deployments and jobs
	r("GET", "/deployments", "project service status after limit", nil, Page[core.Deployment]{}, 0, (*Server).deployments),
	r("GET", "/deployments/{id}", "", nil, core.Deployment{}, 0, (*Server).deployment),
	r("POST", "/deployments/{id}/rollback", "", nil, core.Job{}, 202, (*Server).rollback),
	r("GET", "/jobs", "type status project service after limit", nil, Page[core.Job]{}, 0, (*Server).jobs),
	stable(r("GET", "/jobs/{id}", "", nil, core.Job{}, 0, (*Server).job)),
	r("POST", "/jobs/{id}/cancel", "", nil, core.Job{}, 0, (*Server).cancelJob),
	stable(r("GET", "/jobs/{id}/logs", "after", nil, Page[core.JobLog]{}, 0, (*Server).jobLogs)),
	stable(r("GET", "/jobs/{id}/stream", "", nil, eventStream{}, 0, (*Server).jobStream)),

	// Sources: Git and images
	r("GET", "/git/accounts", "", nil, Page[core.GitAccount]{}, 0, (*Server).gitAccounts),
	r("PUT", "/git/accounts/{id}", "", core.GitAccountIn{}, core.GitAccount{}, 0, withBody((*Server).putGitAccount)),
	r("DELETE", "/git/accounts/{id}", "", nil, nil, 0, (*Server).deleteGitAccount),
	r("GET", "/git/accounts/{id}/repositories", "search limit", nil, Page[core.Repository]{}, 0, (*Server).repositories),
	r("POST", "/git/inspect", "", InspectRepoIn{}, core.RepoInspect{}, 0, withBody((*Server).inspectRepo)),
	stable(r("POST", "/git/push", "", core.Push{}, core.PushResult{}, 0, withBody((*Server).gitPush))),
	open(r("POST", "/hooks/{token}", "", nil, core.HookResult{}, 0, (*Server).hook)),
	r("POST", "/images/inspect", "", InspectImageIn{}, core.ImageInspect{}, 0, withBody((*Server).inspectImage)),
	r("GET", "/images/pulls", "limit", nil, Page[core.ImagePull]{}, 0, (*Server).pulls),
	r("GET", "/registries", "", nil, Page[core.Registry]{}, 0, (*Server).registries),
	r("PUT", "/registries/{id}", "", core.RegistryIn{}, core.Registry{}, 0, withBody((*Server).putRegistry)),
	r("DELETE", "/registries/{id}", "", nil, nil, 0, (*Server).deleteRegistry),
	r("POST", "/registries/test", "", core.RegistryIn{}, core.TestResult{}, 0, withBody((*Server).testRegistry)),

	// Databases
	r("GET", "/databases/engines", "", nil, Page[core.DBEngine]{}, 0, (*Server).engines),
	r("GET", "/services/{id}/database", "reveal", nil, core.DatabaseInfo{}, 0, (*Server).database),
	r("GET", "/services/{id}/database/upgrade", "", nil, core.UpgradePlan{}, 0, (*Server).upgradePlan),
	r("POST", "/services/{id}/database/upgrade", "", UpgradeIn{}, core.Job{}, 202, withOptional((*Server).upgrade)),

	// Domains, volumes, networks
	r("GET", "/domains", "", nil, Page[core.DomainInfo]{}, 0, (*Server).domains),
	r("POST", "/domains/{domain}/check", "", nil, core.DomainCheck{}, 0, (*Server).checkDomain),
	r("GET", "/projects/{id}/volumes", "", nil, Page[core.VolumeView]{}, 0, (*Server).volumes),
	r("POST", "/projects/{id}/volumes", "", NameIn{}, Page[core.VolumeView]{}, 201, withBody((*Server).addVolume)),
	r("DELETE", "/projects/{id}/volumes/{name}", "", nil, nil, 0, (*Server).removeVolume),
	r("GET", "/projects/{id}/networks", "", nil, Page[core.ProjectNetwork]{}, 0, (*Server).projectNetworks),
	r("POST", "/projects/{id}/networks", "", ProjectNetworkIn{}, Page[core.ProjectNetwork]{}, 201, withBody((*Server).addProjectNetwork)),
	r("DELETE", "/projects/{id}/networks/{name}", "", nil, nil, 0, (*Server).removeProjectNetwork),
	r("GET", "/networks", "", nil, Page[core.SharedNetwork]{}, 0, (*Server).networks),
	r("POST", "/networks", "", NameIn{}, Page[core.SharedNetwork]{}, 201, withBody((*Server).createNetwork)),
	r("DELETE", "/networks/{name}", "", nil, nil, 0, (*Server).deleteNetwork),

	// Containers
	r("GET", "/containers", "", nil, Page[core.ContainerView]{}, 0, (*Server).containers),
	r("GET", "/containers/{id}", "", nil, core.ContainerDetail{}, 0, (*Server).container),
	r("DELETE", "/containers/{id}", "", nil, nil, 0, (*Server).deleteContainer),
	r("POST", "/containers/{id}/start", "", nil, core.ContainerDetail{}, 0, containerAction("start")),
	r("POST", "/containers/{id}/stop", "", nil, core.ContainerDetail{}, 0, containerAction("stop")),
	r("POST", "/containers/{id}/restart", "", nil, core.ContainerDetail{}, 0, containerAction("restart")),

	// Logs
	r("GET", "/logs", logQuery+" before after limit", nil, LogPage{}, 0, (*Server).logs),
	r("GET", "/logs/histogram", logQuery+" buckets", nil, core.Histogram{}, 0, (*Server).histogram),
	r("GET", "/logs/stream", logQuery+" after", nil, eventStream{}, 0, (*Server).logStream),
	r("GET", "/logs/download", logQuery, nil, textFile{}, 0, (*Server).logDownload),

	// Backups
	r("GET", "/backups/summary", "", nil, core.BackupSummary{}, 0, (*Server).backupSummary),
	r("GET", "/backups/sources", "", nil, Page[core.BackupSource]{}, 0, (*Server).backupSources),
	r("POST", "/backups/sources/ignore", "", IgnoreIn{}, Page[core.BackupSource]{}, 0, withBody((*Server).ignoreSources)),
	r("GET", "/backups/plans", "project service kind", nil, Page[core.Plan]{}, 0, (*Server).plans),
	r("POST", "/backups/plans", "", PlansIn{}, Page[core.Plan]{}, 201, withBody((*Server).createPlans)),
	r("PATCH", "/backups/plans/{id}", "", core.PlanIn{}, core.Plan{}, 0, withBody((*Server).patchPlan)),
	r("DELETE", "/backups/plans/{id}", "runs", nil, nil, 0, (*Server).deletePlan),
	r("GET", "/backups/runs", "project service plan kind status after limit", nil, Page[core.Run]{}, 0, (*Server).runs),
	r("POST", "/backups/runs", "", core.RunIn{}, core.Job{}, 202, withBody((*Server).startBackups)),
	r("POST", "/backups/runs/{id}/restore", "", core.RestoreIn{}, core.Job{}, 202, withOptional((*Server).restore)),
	r("GET", "/backups/runs/{id}/download", "", nil, binary{}, 0, (*Server).downloadRun),
	r("GET", "/backups/destinations", "", nil, Page[core.Destination]{}, 0, (*Server).destinations),
	r("PUT", "/backups/destinations/{id}", "", core.DestinationIn{}, core.Destination{}, 0, withBody((*Server).putDestination)),
	r("DELETE", "/backups/destinations/{id}", "", nil, nil, 0, (*Server).deleteDestination),
	r("POST", "/backups/destinations/test", "", core.DestinationIn{}, core.TestResult{}, 0, withBody((*Server).testDestination)),
	r("GET", "/backups/key", "", nil, BackupKey{}, 0, (*Server).backupKey),

	// Cleanup and updates
	r("GET", "/cleanup", "", nil, core.CleanupView{}, 0, (*Server).cleanup),
	r("POST", "/cleanup", "", core.CleanupIn{}, core.Job{}, 202, withBody((*Server).startCleanup)),
	r("POST", "/cleanup/scan", "", nil, core.Job{}, 202, (*Server).scan),
	r("PUT", "/cleanup/schedule", "", CleanupScheduleIn{}, core.CleanupSchedule{}, 0, withBody((*Server).cleanupSchedule)),
	stable(r("GET", "/updates", "refresh", nil, core.UpdateInfo{}, 0, (*Server).updates)),
	stable(r("POST", "/updates", "", VersionIn{}, core.Job{}, 202, withOptional((*Server).install))),

	// Ports and firewall
	r("GET", "/firewall", "", nil, core.Firewall{}, 0, (*Server).firewall),
	r("PUT", "/firewall", "", core.FirewallIn{}, core.Firewall{}, 0, withBody((*Server).putFirewall)),
	r("PUT", "/firewall/ports", "", core.PortRule{}, core.Firewall{}, 0, withBody((*Server).putPort)),
	r("POST", "/firewall/confirm", "", nil, core.Firewall{}, 0, (*Server).confirmFirewall),
	r("POST", "/ports/test", "", core.PortTestIn{}, core.PortTests{}, 0, withBody((*Server).testPorts)),

	// Interface installed on the same machine
	stable(r("GET", "/interface", "", nil, core.InterfaceInfo{}, 0, (*Server).iface)),
	r("PUT", "/interface", "", core.InterfaceIn{}, core.InterfaceInfo{}, 0, withBody((*Server).putInterface)),
	stable(r("POST", "/interface/update", "", ImageIn{}, core.Job{}, 202, withOptional((*Server).updateInterface))),
}

// --- Contents specific to the API ---

type Health struct {
	Status  string `json:"status"` // ok
	Name    string `json:"name"`   // deploy
	Version string `json:"version"`
}

type EventPage struct {
	Items []core.Event `json:"items"`
	Last  int64        `json:"lastSeq"` // cursor to pass back in `after`
	More  bool         `json:"more"`
}

type ProjectPatch struct {
	Name        *string  `json:"name,omitempty"`
	Description *string  `json:"description,omitempty"`
	Git         *GitFile `json:"git,omitempty"` // null removes the link
}

type GitFile = core.GitFile

type GroupsIn struct {
	Groups []core.Group `json:"groups"`
}

type ProjectDeploy struct {
	ServiceIDs []string `json:"serviceIds"` // empty: the changed services
	Refresh    bool     `json:"refresh"`    // also fetch the latest code and images
}

type EnvVar struct {
	Key   string  `json:"key"`
	Value *string `json:"value"` // null: masked value
}

type ProjectEnv struct {
	Revision  int      `json:"revision"`
	Variables []EnvVar `json:"variables"`
}

type ProjectEnvIn struct {
	Variables []compose.EnvIn `json:"variables"` // value null: keep the stored value
}

type ServiceEnv struct {
	Revision  int      `json:"revision"`
	Variables []EnvVar `json:"variables"`
	SharedEnv bool     `json:"sharedEnv"` // the service receives all shared variables
	Shared    []EnvVar `json:"shared"`    // shared variables received or referenced by the service
}

type ServiceEnvIn struct {
	Variables []compose.EnvIn `json:"variables"`
	SharedEnv *bool           `json:"sharedEnv,omitempty"`
}

type ComposeText struct {
	Revision int    `json:"revision"`
	Compose  string `json:"compose"`
}

type ComposeIn struct {
	Compose string `json:"compose"`
}

type ValidateIn struct {
	Compose   string     `json:"compose"`
	ProjectID string     `json:"projectId,omitempty"` // also checks ports, domains and variables of the project
	Env       []core.Var `json:"env,omitempty"`
}

type GitResolved struct {
	Applied   int              `json:"applied"`
	Remaining int              `json:"remaining"`
	Project   core.ProjectView `json:"project"`
}

type CreateServices struct {
	Services []ServiceCreate `json:"services"`
	Deploy   bool            `json:"deploy,omitempty"`
}

type Created struct {
	Services []core.ServiceView `json:"services"`
	Job      *core.Job          `json:"job"` // null without deploy
}

// ServicePatch = the settings of a service. A missing field changes nothing, null removes it.
type ServicePatch struct {
	Name        *string            `json:"name,omitempty"`
	GroupID     *string            `json:"groupId,omitempty"`
	Source      *compose.Source    `json:"source,omitempty"`
	Auto        *bool              `json:"auto,omitempty"` // redeploy on every push
	Command     *string            `json:"command,omitempty"`
	Environment []compose.EnvIn    `json:"environment,omitempty"`
	SharedEnv   *bool              `json:"sharedEnv,omitempty"`
	Restart     *string            `json:"restart,omitempty"` // no, always, on-failure, unless-stopped
	Replicas    *int               `json:"replicas,omitempty"`
	DependsOn   []string           `json:"dependsOn,omitempty"`
	Expose      []int              `json:"expose,omitempty"`
	Ports       []compose.Port     `json:"ports,omitempty"`
	Domains     []compose.DomainIn `json:"domains,omitempty"`
	Redirects   []string           `json:"redirects,omitempty"`
	Volumes     []compose.Mount    `json:"volumes,omitempty"`
	Networks    []string           `json:"networks,omitempty"`
	Healthcheck *compose.HealthIn  `json:"healthcheck,omitempty"`
	CPUs        *float64           `json:"cpus,omitempty"`
	Memory      *string            `json:"memory,omitempty"` // 512m, 2g
	Strategy    *string            `json:"strategy,omitempty"`
}

type ServiceCreate struct {
	ServicePatch
	Backup *core.BackupIn `json:"backup,omitempty"` // backup routine (database or volumes)
}

type ServiceSaved struct {
	Service *core.ServiceDetail `json:"service"` // null with dryRun
	Keys    []string            `json:"keys"`    // changed compose keys
	Restart bool                `json:"restart"` // the container will have to be recreated
	Job     *core.Job           `json:"job"`     // null without deploy
}

type Webhook struct {
	Token string  `json:"token"`
	Path  string  `json:"path"`
	URL   *string `json:"url"` // null when the public address of Deploy is not set
}

type InspectRepoIn struct {
	AccountID  string `json:"accountId,omitempty"`
	Repository string `json:"repository"`
	Branch     string `json:"branch,omitempty"`
}

type InspectImageIn struct {
	Image string `json:"image"`
}

type UpgradeIn struct {
	Version string `json:"version,omitempty"` // empty: the next version
}

type NameIn struct {
	Name string `json:"name"`
}

type ProjectNetworkIn struct {
	Name   string `json:"name"`
	Shared bool   `json:"shared,omitempty"` // network shared between projects
}

type LogPage struct {
	Items []core.LogLine `json:"items"`
	More  bool           `json:"more"` // more lines exist in this direction
}

type IgnoreIn struct {
	Keys    []string `json:"keys"`
	Ignored *bool    `json:"ignored,omitempty"` // false: report again
}

type PlansIn struct {
	Plans []core.PlanIn `json:"plans"`
}

type BackupKey struct {
	Passphrase string `json:"passphrase"`
}

type CleanupScheduleIn struct {
	Enabled       bool     `json:"enabled"`
	Frequency     string   `json:"frequency"` // daily | weekly | monthly
	Time          string   `json:"time"`
	Weekday       int      `json:"weekday,omitempty"`
	MonthDay      int      `json:"monthDay,omitempty"`
	Items         []string `json:"items"`
	OlderThanDays int      `json:"olderThanDays,omitempty"`
}

type VersionIn struct {
	Version string `json:"version,omitempty"`
}

type ImageIn struct {
	Image string `json:"image,omitempty"`
}
