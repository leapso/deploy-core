// Package dockerx wraps the official Docker SDK with the operations Deploy needs.
// Plain containers only (never Swarm).
//
// Every resource created carries the labels `deploy.managed=true` and
// `deploy.instance=<server id>`: this is how they are found, rather than by name, and
// how two Deploy instances on the same machine stay out of each other's way.
package dockerx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// Labels set on managed resources.
const (
	LabelManaged    = "deploy.managed"
	LabelInstance   = "deploy.instance"
	LabelRole       = "deploy.role" // service | proxy | helper
	LabelVolume     = "deploy.volume"
	LabelHash       = "deploy.hash" // fingerprint of the container settings
	LabelProject    = "deploy.project"
	LabelService    = "deploy.service"
	LabelDeployment = "deploy.deployment"
	LabelReplica    = "deploy.replica"
)

type Client struct {
	cli *client.Client
	// Instance: id of this server, set on everything Deploy creates.
	Instance string

	diskMu sync.Mutex
	disk   *types.DiskUsage // last DiskUsage measurement
	diskAt time.Time
}

// Labels returns the common labels, completed with kv (key, value, key, value…).
func (c *Client) Labels(role string, kv ...string) map[string]string {
	m := map[string]string{LabelManaged: "true", LabelInstance: c.Instance, LabelRole: role}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// Mine tells whether a resource was created by this Deploy.
func (c *Client) Mine(labels map[string]string) bool {
	return labels[LabelManaged] == "true" && labels[LabelInstance] == c.Instance
}

// New connects to the Docker daemon (DOCKER_HOST or default socket) and negotiates
// the API version.
func New() (*Client, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	return &Client{cli: cli}, nil
}

func (c *Client) Close() error { return c.cli.Close() }

func IsNotFound(err error) bool { return cerrdefs.IsNotFound(err) }

// ignoreMissing: deleting what no longer exists is not an error.
func ignoreMissing(err error) error {
	if IsNotFound(err) {
		return nil
	}
	return err
}

// Version returns the version of the daemon (and an error if it is unreachable).
func (c *Client) Version(ctx context.Context) (string, error) {
	v, err := c.cli.ServerVersion(ctx)
	if err != nil {
		return "", err
	}
	return v.Version, nil
}

// ContainerInfo = simplified view of a container.
type ContainerInfo struct {
	ID           string
	Name         string
	Image        string // requested reference (e.g. nginx:alpine)
	ImageID      string // sha256:… of the local image
	State        string // created | running | paused | restarting | removing | exited | dead
	Health       string // none | starting | healthy | unhealthy
	HealthOutput string // output of the last check
	Error        string
	RestartCount int
	StartedAt    *time.Time
	FinishedAt   *time.Time
	ExitCode     *int
	OOMKilled    bool
	Created      time.Time
	Labels       map[string]string
	Command      []string
	TTY          bool
	LogPath      string
	MemoryLimit  int64
	RestartMode  string
	Networks     []Endpoint
	Ports        []PortBinding
	Mounts       []MountPoint
}

// In tells whether the container is attached to a network.
func (c *ContainerInfo) In(network string) bool {
	return slices.ContainsFunc(c.Networks, func(n Endpoint) bool { return n.Network == network })
}

type Endpoint struct {
	Network string   `json:"network"`
	IP      string   `json:"ip"`
	Aliases []string `json:"-"`
}

type PortBinding struct {
	Host      int    `json:"host"` // 0: port not open on the server
	Container int    `json:"container"`
	Protocol  string `json:"protocol"`
	IP        string `json:"ip,omitempty"`
}

type MountPoint struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly"`
}

// List inspects all containers of the machine, most recent first.
func (c *Client) List(ctx context.Context) ([]ContainerInfo, error) {
	return c.list(ctx, filters.NewArgs())
}

// ServiceContainers lists the containers (even stopped) of a service, most recent first.
func (c *Client) ServiceContainers(ctx context.Context, serviceID string) ([]ContainerInfo, error) {
	return c.list(ctx, filters.NewArgs(filters.Arg("label", LabelService+"="+serviceID)))
}

func (c *Client) list(ctx context.Context, f filters.Args) ([]ContainerInfo, error) {
	list, err := c.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
	if err != nil {
		return nil, err
	}
	out := make([]ContainerInfo, 0, len(list))
	for _, s := range list {
		info, err := c.Inspect(ctx, s.ID)
		if err != nil {
			if IsNotFound(err) { // deleted in the meantime
				continue
			}
			return nil, err
		}
		out = append(out, *info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

func (c *Client) Inspect(ctx context.Context, id string) (*ContainerInfo, error) {
	ins, err := c.cli.ContainerInspect(ctx, id)
	if err != nil {
		return nil, err
	}
	info := &ContainerInfo{ID: ins.ID, Name: strings.TrimPrefix(ins.Name, "/"), ImageID: ins.Image, RestartCount: ins.RestartCount,
		Health: "none", Labels: map[string]string{}, LogPath: ins.LogPath, Networks: []Endpoint{}, Ports: []PortBinding{}, Mounts: []MountPoint{}, Command: []string{}}
	info.Created, _ = time.Parse(time.RFC3339Nano, ins.Created)
	if ins.Path != "" {
		info.Command = append([]string{ins.Path}, ins.Args...)
	}
	if ins.Config != nil {
		info.Image, info.TTY = ins.Config.Image, ins.Config.Tty
		if ins.Config.Labels != nil {
			info.Labels = ins.Config.Labels
		}
	}
	if ins.HostConfig != nil {
		info.MemoryLimit, info.RestartMode = ins.HostConfig.Memory, string(ins.HostConfig.RestartPolicy.Name)
	}
	date := func(s string) *time.Time {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil && t.Year() > 1 {
			t = t.UTC()
			return &t
		}
		return nil
	}
	if st := ins.State; st != nil {
		info.State, info.Error, info.OOMKilled = string(st.Status), st.Error, st.OOMKilled
		if st.Health != nil && st.Health.Status != "" {
			info.Health = string(st.Health.Status)
			if n := len(st.Health.Log); n > 0 && st.Health.Log[n-1] != nil {
				info.HealthOutput = strings.TrimSpace(st.Health.Log[n-1].Output)
			}
		}
		info.StartedAt, info.FinishedAt = date(st.StartedAt), date(st.FinishedAt)
		if st.Status == container.StateExited || st.Status == container.StateDead || st.Status == container.StateRestarting {
			code := st.ExitCode
			info.ExitCode = &code
		}
	}
	if ns := ins.NetworkSettings; ns != nil {
		for n, ep := range ns.Networks {
			e := Endpoint{Network: n}
			if ep != nil {
				e.IP, e.Aliases = ep.IPAddress, ep.Aliases
			}
			info.Networks = append(info.Networks, e)
		}
		sort.Slice(info.Networks, func(i, j int) bool { return info.Networks[i].Network < info.Networks[j].Network })
		seen := map[PortBinding]bool{}
		for p, bs := range ns.Ports {
			if len(bs) == 0 {
				info.Ports = append(info.Ports, PortBinding{Container: p.Int(), Protocol: p.Proto()})
			}
			for _, b := range bs {
				h, _ := strconv.Atoi(b.HostPort)
				pb := PortBinding{Host: h, Container: p.Int(), Protocol: p.Proto()}
				if ip := b.HostIP; ip != "0.0.0.0" && ip != "::" { // listens everywhere, IPv4 and IPv6: a single line
					pb.IP = ip
				}
				if !seen[pb] {
					info.Ports = append(info.Ports, pb)
				}
				seen[pb] = true
			}
		}
		sort.Slice(info.Ports, func(i, j int) bool {
			a, b := info.Ports[i], info.Ports[j]
			return a.Container < b.Container || (a.Container == b.Container && a.Host < b.Host)
		})
	}
	for _, m := range ins.Mounts {
		src := m.Name
		if src == "" {
			src = m.Source
		}
		info.Mounts = append(info.Mounts, MountPoint{string(m.Type), src, m.Destination, !m.RW})
	}
	return info, nil
}

// --- Images ---

// Pull downloads an image. auth = encoded credentials (EncodeAuth) or "".
// logf receives the meaningful progress messages (without the bars).
func (c *Client) Pull(ctx context.Context, ref, auth string, logf func(string)) error {
	rc, err := c.cli.ImagePull(ctx, ref, image.PullOptions{RegistryAuth: auth})
	if err != nil {
		return err
	}
	defer rc.Close()
	dec := json.NewDecoder(rc)
	for {
		var msg struct {
			Status   string `json:"status"`
			ID       string `json:"id"`
			Progress string `json:"progress"`
			Error    string `json:"error"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
		// Progress messages are ignored (very verbose).
		switch msg.Status {
		case "Downloading", "Extracting", "Waiting", "Verifying Checksum", "Pulling fs layer", "Download complete":
			continue
		}
		if logf != nil && msg.Status != "" {
			if msg.ID != "" {
				logf(msg.ID + ": " + msg.Status)
			} else {
				logf(msg.Status)
			}
		}
	}
}

// EncodeAuth encodes registry credentials for the Docker API.
func EncodeAuth(serverAddress, username, password string) (string, error) {
	return registry.EncodeAuthConfig(registry.AuthConfig{Username: username, Password: password, ServerAddress: serverAddress})
}

// --- Containers ---

// Create creates a container; the main network is configured at creation
// (with its DNS aliases).
func (c *Client) Create(ctx context.Context, name string, cfg *container.Config, host *container.HostConfig, net *network.NetworkingConfig) (string, error) {
	resp, err := c.cli.ContainerCreate(ctx, cfg, host, net, nil, name)
	if err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (c *Client) Start(ctx context.Context, id string) error {
	return c.cli.ContainerStart(ctx, id, container.StartOptions{})
}

func (c *Client) Stop(ctx context.Context, id string, timeout time.Duration) error {
	t := int(timeout.Seconds())
	return c.cli.ContainerStop(ctx, id, container.StopOptions{Timeout: &t})
}

func (c *Client) Restart(ctx context.Context, id string, timeout time.Duration) error {
	t := int(timeout.Seconds())
	return c.cli.ContainerRestart(ctx, id, container.StopOptions{Timeout: &t})
}

// Remove deletes a container (forced). Returns no error if it no longer exists.
func (c *Client) Remove(ctx context.Context, id string) error {
	return ignoreMissing(c.cli.ContainerRemove(ctx, id, container.RemoveOptions{Force: true}))
}

// --- Networks ---

// EnsureNetwork creates the bridge network if it does not exist.
func (c *Client) EnsureNetwork(ctx context.Context, name string, internal bool, labels map[string]string) error {
	if _, err := c.cli.NetworkInspect(ctx, name, network.InspectOptions{}); err == nil {
		return nil
	} else if !IsNotFound(err) {
		return err
	}
	_, err := c.cli.NetworkCreate(ctx, name, network.CreateOptions{Driver: "bridge", Internal: internal, Labels: labels})
	if err != nil && strings.Contains(err.Error(), "already exists") {
		return nil
	}
	return err
}

func (c *Client) RemoveNetwork(ctx context.Context, name string) error {
	return ignoreMissing(c.cli.NetworkRemove(ctx, name))
}

func (c *Client) Connect(ctx context.Context, networkName, containerID string, aliases []string) error {
	return c.cli.NetworkConnect(ctx, networkName, containerID, &network.EndpointSettings{Aliases: aliases})
}

func (c *Client) Disconnect(ctx context.Context, networkName, containerID string) error {
	return ignoreMissing(c.cli.NetworkDisconnect(ctx, networkName, containerID, true))
}

type NetworkInfo struct {
	Name, Driver, Subnet string
	Labels               map[string]string
	Internal             bool
}

// BridgeNames: interfaces of the Docker networks whose name was chosen (the others: br-<id>).
func (c *Client) BridgeNames(ctx context.Context) ([]string, error) {
	list, err := c.cli.NetworkList(ctx, network.ListOptions{})
	out := []string{}
	for _, n := range list {
		if b := n.Options["com.docker.network.bridge.name"]; b != "" && b != "docker0" {
			out = append(out, b)
		}
	}
	slices.Sort(out)
	return out, err
}

func (c *Client) Networks(ctx context.Context) ([]NetworkInfo, error) {
	list, err := c.cli.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]NetworkInfo, 0, len(list))
	for _, n := range list {
		i := NetworkInfo{Name: n.Name, Driver: n.Driver, Labels: n.Labels, Internal: n.Internal}
		if len(n.IPAM.Config) > 0 {
			i.Subnet = n.IPAM.Config[0].Subnet
		}
		out = append(out, i)
	}
	return out, nil
}

// --- Volumes ---

func (c *Client) EnsureVolume(ctx context.Context, name, driver string, opts, labels map[string]string) error {
	if _, err := c.cli.VolumeInspect(ctx, name); err == nil {
		return nil
	} else if !IsNotFound(err) {
		return err
	}
	_, err := c.cli.VolumeCreate(ctx, volume.CreateOptions{Name: name, Driver: driver, DriverOpts: opts, Labels: labels})
	return err
}

func (c *Client) VolumeExists(ctx context.Context, name string) bool {
	_, err := c.cli.VolumeInspect(ctx, name)
	return err == nil
}

// RemoveVolume deletes a volume and its data (no error if it no longer exists).
func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	return ignoreMissing(c.cli.VolumeRemove(ctx, name, false))
}

// --- Logs ---

// LogLine = one line of a container log.
type LogLine struct {
	Timestamp   time.Time
	ContainerID string
	Stream      string // stdout | stderr
	Message     string
}

type LogOptions struct {
	Tail   int    // -1 = everything
	Since  string // RFC 3339 or ""
	Until  string
	Follow bool
	TTY    bool // container with a terminal: unframed stream
}

// Logs reads the logs of a container and calls emit for each line.
// In Follow mode, blocks until the container stops or ctx is cancelled.
func (c *Client) Logs(ctx context.Context, id string, opts LogOptions, emit func(LogLine)) error {
	tail := "all"
	if opts.Tail >= 0 {
		tail = fmt.Sprint(opts.Tail)
	}
	rc, err := c.cli.ContainerLogs(ctx, id, container.LogsOptions{
		ShowStdout: true, ShowStderr: true, Timestamps: true,
		Follow: opts.Follow, Tail: tail, Since: opts.Since, Until: opts.Until,
	})
	if err != nil {
		return err
	}
	defer rc.Close()
	// The stream mixes stdout and stderr in frames, except with a TTY.
	lines := func(stream string) *LineWriter {
		return NewLineWriter(func(s string) {
			l := ParseLogLine(s)
			l.ContainerID, l.Stream = id, stream
			emit(l)
		})
	}
	outW, errW := lines("stdout"), lines("stderr")
	if opts.TTY {
		_, err = io.Copy(outW, rc)
	} else {
		_, err = stdcopy.StdCopy(outW, errW, rc)
	}
	outW.Flush()
	errW.Flush()
	if err != nil && ctx.Err() != nil {
		return nil // normal cancellation (SSE client gone)
	}
	return err
}

// ParseLogLine splits "2024-01-01T00:00:00.123456789Z message".
func ParseLogLine(s string) LogLine {
	if ts, msg, ok := strings.Cut(s, " "); ok {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return LogLine{Timestamp: t.UTC(), Message: msg}
		}
	}
	return LogLine{Timestamp: time.Now().UTC(), Message: s}
}

// --- Metrics ---

// Usage = raw counters of a container; percentages are computed between two readings.
type Usage struct {
	At               time.Time
	CPUTotal, System uint64
	Memory           int64
	Rx, Tx           int64
	Read, Write      int64
}

func (c *Client) Usage(ctx context.Context, id string) (*Usage, error) {
	resp, err := c.cli.ContainerStatsOneShot(ctx, id)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var s container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return nil, err
	}
	u := &Usage{At: time.Now(), CPUTotal: s.CPUStats.CPUUsage.TotalUsage, System: s.CPUStats.SystemUsage, Memory: int64(s.MemoryStats.Usage)}
	// Like `docker stats`: the inactive file cache is not counted.
	for _, k := range []string{"inactive_file", "total_inactive_file"} {
		if v, ok := s.MemoryStats.Stats[k]; ok && int64(v) < u.Memory {
			u.Memory -= int64(v)
			break
		}
	}
	for _, n := range s.Networks {
		u.Rx += int64(n.RxBytes)
		u.Tx += int64(n.TxBytes)
	}
	for _, e := range s.BlkioStats.IoServiceBytesRecursive {
		switch strings.ToLower(e.Op) {
		case "read":
			u.Read += int64(e.Value)
		case "write":
			u.Write += int64(e.Value)
		}
	}
	return u, nil
}

// Raw exposes the SDK client for special cases (e.g. creating the proxy).
func (c *Client) Raw() *client.Client { return c.cli }
