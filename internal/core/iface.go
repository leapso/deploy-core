package core

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/compose"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/proxy"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
)

// The interface can run in a container on the same machine. As Caddy holds ports 80
// and 443, Deploy is the one that publishes and replaces it.

const interfaceNetwork = "deploy-interface"

func (e *Engine) interfaceContainer(ctx context.Context) *dockerx.ContainerInfo {
	for _, c := range e.containers(ctx) {
		if e.Opts.InterfaceName != "" && c.Name == e.Opts.InterfaceName {
			return &c
		}
	}
	return nil
}

func interfacePort(c *dockerx.ContainerInfo) int {
	if n, err := strconv.Atoi(c.Labels["deploy.interface.port"]); err == nil {
		return n
	}
	for _, p := range c.Ports {
		if p.Protocol == "tcp" && p.Container != 0 {
			return p.Container
		}
	}
	return 8787
}

// interfaceRoute: route of the interface and network Caddy reaches it through.
func (e *Engine) interfaceRoute(ctx context.Context) (*proxy.Route, string) {
	host := e.St.Setting(ctx, "interface.domain", "")
	c := e.interfaceContainer(ctx)
	if host == "" || c == nil {
		return nil, ""
	}
	if !c.In(interfaceNetwork) {
		err := e.Docker.EnsureNetwork(ctx, interfaceNetwork, false, e.Docker.Labels("network"))
		if err == nil {
			err = e.Docker.Connect(ctx, interfaceNetwork, c.ID, nil)
		}
		if err != nil && !strings.Contains(err.Error(), "already exists") {
			e.Log.Warn("interface network", "err", err)
			return nil, ""
		}
		e.markDirty()
	}
	return &proxy.Route{Host: host, HTTPS: e.interfaceHTTPS(ctx), Upstreams: []string{fmt.Sprintf("%s:%d", c.Name, interfacePort(c))}}, interfaceNetwork
}

func (e *Engine) interfaceHTTPS(ctx context.Context) bool {
	return e.St.Setting(ctx, "interface.https", "true") == "true"
}

type InterfaceInfo struct {
	Installed   bool         `json:"installed"` // container present on this machine
	ContainerID string       `json:"containerId,omitempty"`
	State       string       `json:"state,omitempty"`
	Image       string       `json:"image,omitempty"`
	Version     string       `json:"version"`
	Domain      string       `json:"domain"`
	HTTPS       bool         `json:"https"`
	URL         string       `json:"url"`
	Check       *DomainCheck `json:"check"` // DNS and certificate
	JobID       string       `json:"jobId,omitempty"`
}

func (e *Engine) Interface(ctx context.Context) (*InterfaceInfo, error) {
	i := &InterfaceInfo{Domain: e.St.Setting(ctx, "interface.domain", ""), HTTPS: e.interfaceHTTPS(ctx)}
	if c := e.interfaceContainer(ctx); c != nil {
		i.Installed, i.ContainerID, i.State, i.Image = true, c.ID, c.State, c.Image
		if i.Version = c.Labels["org.opencontainers.image.version"]; i.Version == "" {
			if k := strings.LastIndex(c.Image, ":"); k > strings.LastIndex(c.Image, "/") && c.Image[k+1:] != "latest" {
				i.Version = c.Image[k+1:]
			}
		}
	}
	if i.Domain != "" {
		i.URL = siteURL(i.Domain, i.HTTPS)
		if i.Installed {
			c, err := e.CheckDomain(ctx, i.Domain)
			if err != nil {
				return nil, err
			}
			i.Check = c
		}
	}
	i.JobID = e.activeJob("interface_update")
	return i, nil
}

type InterfaceIn struct {
	Domain *string `json:"domain"` // null or empty: no more domain
	HTTPS  *bool   `json:"https"`
}

func (e *Engine) SetInterface(ctx context.Context, in InterfaceIn) (*InterfaceInfo, error) {
	d := ""
	if in.Domain != nil {
		d = strings.ToLower(strings.TrimSpace(*in.Domain))
	}
	https := in.HTTPS == nil || *in.HTTPS
	if d != "" {
		if !compose.HostValid(d) {
			return nil, apierr.BadField("domain", "invalid domain")
		}
		if e.interfaceContainer(ctx) == nil {
			return nil, apierr.Conflict("not_installed", "the interface is not installed on this machine")
		}
		projects, err := e.Projects(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range projects {
			if c, ok := p.claims(p.File, p.Specs)["host:"+d]; ok {
				return nil, apierr.Conflict("conflict", "the domain %s is already used by %s (%s)", d, c.service, p.Name)
			}
		}
	}
	if err := e.St.SetSetting(ctx, "interface.domain", d); err != nil {
		return nil, err
	}
	if err := e.St.SetSetting(ctx, "interface.https", strconv.FormatBool(https)); err != nil {
		return nil, err
	}
	if err := e.syncProxy(ctx); err != nil {
		return nil, apierr.Unavailable("proxy_error", "%s", err)
	}
	e.Emit(ctx, Event{Type: "interface.domain", Message: "Interface address updated"}, map[string]any{"domain": d})
	return e.Interface(ctx)
}

// UpdateInterface replaces the container of the interface and keeps its configuration.
func (e *Engine) UpdateInterface(ctx context.Context, image string) (*Job, error) {
	c := e.interfaceContainer(ctx)
	if c == nil {
		return nil, apierr.Conflict("not_installed", "the interface is not installed on this machine")
	}
	if image == "" {
		image = c.Image
	}
	steps := []Step{{ID: "pull", Label: "Download"}, {ID: "replace", Label: "Replace the container"}, {ID: "check", Label: "Check"}}
	return e.StartJob(ctx, JobSpec{Type: "interface_update", Title: "Update the interface", Steps: steps, Locks: []string{"interface"}}, func(ctx context.Context, j *JobRun) error {
		if err := j.Do(ctx, "pull", func() error {
			err := e.pull(ctx, image, "interface", func(l string) { j.Info("", "%s", l) })
			if err != nil && e.Docker.Image(ctx, image) != nil {
				j.Warn("", "Can't download (%s): using the image already present", err)
				err = nil
			}
			if err != nil {
				return err
			}
			return e.checkInterfaceImage(ctx, image)
		}); err != nil {
			return err
		}
		raw, err := e.Docker.Raw().ContainerInspect(ctx, c.ID)
		if err != nil {
			return err
		}
		if i := e.Docker.Image(ctx, image); i != nil && i.ID == raw.Image {
			j.Info("", "The interface is already up to date")
			return nil
		}
		cfg := raw.Config
		// The defaults of the old image must not hide those of the new one.
		if old, err := e.Docker.Raw().ImageInspect(ctx, raw.Image); err == nil && old.Config != nil {
			cfg.Env = slices.DeleteFunc(cfg.Env, func(v string) bool { return slices.Contains(old.Config.Env, v) })
			if slices.Equal(cfg.Cmd, old.Config.Cmd) {
				cfg.Cmd = nil
			}
			if slices.Equal(cfg.Entrypoint, old.Config.Entrypoint) {
				cfg.Entrypoint = nil
			}
			if cfg.WorkingDir == old.Config.WorkingDir {
				cfg.WorkingDir = ""
			}
			for k, v := range old.Config.Labels {
				if cfg.Labels[k] == v {
					delete(cfg.Labels, k)
				}
			}
			cfg.Healthcheck = nil
		}
		if strings.HasPrefix(raw.ID, cfg.Hostname) {
			cfg.Hostname = ""
		}
		cfg.Image = image
		// A volume without a name would be replaced by an empty one.
		for _, m := range raw.Mounts {
			if m.Type == mount.TypeVolume && !slices.ContainsFunc(raw.HostConfig.Binds, func(b string) bool { return strings.Contains(b+":", ":"+m.Destination+":") }) &&
				!slices.ContainsFunc(raw.HostConfig.Mounts, func(x mount.Mount) bool { return x.Target == m.Destination }) {
				raw.HostConfig.Binds = append(raw.HostConfig.Binds, m.Name+":"+m.Destination)
			}
		}
		eps := map[string]*network.EndpointSettings{}
		for n, x := range raw.NetworkSettings.Networks {
			eps[n] = &network.EndpointSettings{Aliases: slices.DeleteFunc(slices.Clone(x.Aliases), func(a string) bool { return strings.HasPrefix(raw.ID, a) })}
		}
		bak, id := c.Name+"-previous", ""
		undo := func(err error) error {
			bg, cancel := detached(2 * time.Minute)
			defer cancel()
			if id != "" {
				_ = e.Docker.Remove(bg, id)
			}
			_ = e.Docker.Raw().ContainerRename(bg, raw.ID, c.Name)
			if e2 := e.Docker.Start(bg, raw.ID); e2 != nil {
				return fmt.Errorf("%w; old interface not restarted: %s", err, e2)
			}
			e.markDirty()
			_ = e.syncProxy(bg)
			j.Warn("", "The old interface was restarted")
			return err
		}
		if err := j.Do(ctx, "replace", func() error {
			_ = e.Docker.Remove(ctx, bak)
			if err := e.Docker.Raw().ContainerRename(ctx, raw.ID, bak); err != nil {
				return err
			}
			if err := e.Docker.Stop(ctx, raw.ID, 15*time.Second); err != nil {
				return undo(err)
			}
			var err error
			if id, err = e.Docker.Create(ctx, c.Name, cfg, raw.HostConfig, &network.NetworkingConfig{EndpointsConfig: eps}); err != nil {
				return undo(err)
			}
			if err := e.Docker.Start(ctx, id); err != nil {
				return undo(err)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := j.Do(ctx, "check", func() error {
			if err := e.waitInterface(ctx, id); err != nil {
				return undo(err)
			}
			e.markDirty()
			if err := e.syncProxy(ctx); err != nil {
				j.Warn("", "Caddy: %s", err)
			}
			return e.Docker.Remove(ctx, raw.ID)
		}); err != nil {
			return err
		}
		e.markDirty()
		e.Emit(ctx, Event{Type: "interface.updated", Severity: "success", JobID: j.ID(), Message: "Interface updated"}, map[string]any{"image": image})
		return nil
	})
}

func (e *Engine) waitInterface(ctx context.Context, id string) error {
	end, up := time.Now().Add(90*time.Second), 0
	hc := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(end) {
		c, err := e.Docker.Inspect(ctx, id)
		if err != nil {
			return err
		}
		if c.State != "running" || c.RestartCount > 0 {
			return fmt.Errorf("the new interface doesn't start: %s", strings.Join(e.tail(id, 3), " | "))
		}
		up++
		if c.Health == "healthy" {
			return nil
		}
		if c.Health == "none" {
			for _, n := range c.Networks { // Deploy runs on the host: it reaches containers by their IP
				if n.IP == "" {
					continue
				}
				if r, err := hc.Get(fmt.Sprintf("http://%s:%d/", n.IP, interfacePort(c))); err == nil {
					r.Body.Close()
					return nil
				}
			}
			if up >= 20 {
				return nil // keeps running, but cannot be reached from here
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("the new interface is not responding")
}
