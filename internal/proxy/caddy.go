package proxy

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"deploy-core/internal/dockerx"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/go-connections/nat"
)

type Config struct {
	Name      string // name of the container; those of its volumes derive from it
	Image     string // e.g. caddy:2-alpine
	HTTPPort  int    // host port published to :80
	HTTPSPort int    // host port published to :443
	ACMEEmail string
}

// Caddy manages the proxy container and its configuration.
type Caddy struct {
	docker *dockerx.Client
	cfg    Config
	log    *slog.Logger

	mu        sync.Mutex // serializes configuration reloads
	loaded    string     // last loaded configuration
	versionMu sync.Mutex
	version   string

	certMu    sync.Mutex
	certCache map[string]certEntry
}

func New(d *dockerx.Client, cfg Config, log *slog.Logger) *Caddy {
	return &Caddy{docker: d, cfg: cfg, log: log, certCache: map[string]certEntry{}}
}

// Ensure creates/starts the Caddy container if needed and waits for the admin API to respond.
func (c *Caddy) Ensure(ctx context.Context) error {
	info, err := c.docker.Inspect(ctx, c.cfg.Name)
	if err != nil && !dockerx.IsNotFound(err) {
		return err
	}
	if err != nil { // does not exist: create it
		if err := c.create(ctx); err != nil {
			return err
		}
	} else if info.Labels[dockerx.LabelInstance] != c.docker.Instance {
		// Container of a previous version: recreated, its volumes (certificates) are kept.
		c.log.Info("recreating proxy container", "name", c.cfg.Name)
		if err := c.docker.Remove(ctx, c.cfg.Name); err != nil {
			return err
		}
		if err := c.create(ctx); err != nil {
			return err
		}
	} else if info.State != "running" {
		c.log.Info("starting proxy container", "name", c.cfg.Name)
		if err := c.docker.Start(ctx, c.cfg.Name); err != nil {
			return fmt.Errorf("starting %s: %w", c.cfg.Name, err)
		}
	}
	// The admin API takes a moment to start.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := c.admin(ctx, "GET", "/config/", nil); err == nil {
			return nil
		} else if time.Now().After(deadline) {
			return fmt.Errorf("Caddy is not responding: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (c *Caddy) create(ctx context.Context) error {
	if c.docker.Image(ctx, c.cfg.Image) == nil {
		c.log.Info("pulling proxy image", "image", c.cfg.Image)
		if err := c.docker.Pull(ctx, c.cfg.Image, "", nil); err != nil {
			return fmt.Errorf("can't download %s: %w", c.cfg.Image, err)
		}
	}
	c.log.Info("creating proxy container", "name", c.cfg.Name, "http", c.cfg.HTTPPort, "https", c.cfg.HTTPSPort)
	ports := nat.PortMap{
		"80/tcp":  {{HostIP: "0.0.0.0", HostPort: fmt.Sprint(c.cfg.HTTPPort)}},
		"443/tcp": {{HostIP: "0.0.0.0", HostPort: fmt.Sprint(c.cfg.HTTPSPort)}},
		"443/udp": {{HostIP: "0.0.0.0", HostPort: fmt.Sprint(c.cfg.HTTPSPort)}}, // HTTP/3
	}
	cfg := &container.Config{
		Image: c.cfg.Image,
		// --resume: when the container restarts, Caddy reloads the last loaded
		// configuration (autosave) without waiting for Deploy. Without an autosave, it
		// starts empty with the admin API on 127.0.0.1:2019 (CADDY_ADMIN).
		Cmd:          []string{"caddy", "run", "--resume"},
		Env:          []string{"CADDY_ADMIN=" + AdminListen},
		ExposedPorts: nat.PortSet{"80/tcp": {}, "443/tcp": {}, "443/udp": {}},
		Labels:       c.docker.Labels("proxy"),
	}
	host := &container.HostConfig{
		PortBindings:  ports,
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: c.cfg.Name + "-data", Target: "/data"},
			{Type: mount.TypeVolume, Source: c.cfg.Name + "-config", Target: "/config"},
		},
		LogConfig: container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
	}
	if _, err := c.docker.Create(ctx, c.cfg.Name, cfg, host, nil); err != nil {
		return fmt.Errorf("creating %s: %w", c.cfg.Name, err)
	}
	if err := c.docker.Start(ctx, c.cfg.Name); err != nil {
		// Typically: port 80/443 already in use on the host. The container is
		// deleted so the next start can try again cleanly.
		_ = c.docker.Remove(context.WithoutCancel(ctx), c.cfg.Name)
		return fmt.Errorf("can't start %s (are ports %d and %d free?): %w", c.cfg.Name, c.cfg.HTTPPort, c.cfg.HTTPSPort, err)
	}
	return nil
}

// admin calls Caddy's admin API from inside the container (busybox wget), which
// avoids exposing the admin API on a network.
func (c *Caddy) admin(ctx context.Context, method, path string, body []byte) (string, error) {
	url := "http://" + AdminListen + path
	var cmd []string
	switch method {
	case "GET":
		cmd = []string{"wget", "-q", "-O", "-", url}
	case "POST":
		// The body arrives through stdin, is written to a file, then posted.
		cmd = []string{"sh", "-c", `cat > /tmp/deploy-load.json && wget -q -O - --header "Content-Type: application/json" --post-file /tmp/deploy-load.json "$0"`, url}
	default:
		return "", fmt.Errorf("unsupported method %s", method)
	}
	out, stderr, code, err := c.docker.Exec(ctx, c.cfg.Name, cmd, body)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("Caddy refused %s %s (code %d): %s", method, path, code, strings.TrimSpace(stderr))
	}
	return out, nil
}

// Load loads a full configuration.
func (c *Caddy) Load(ctx context.Context, routes []Route, challenge string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, err := json.Marshal(BuildConfig(routes, Options{ACMEEmail: c.cfg.ACMEEmail, Check: challenge}))
	if err != nil {
		return err
	}
	if s := string(body); s == c.loaded { // nothing changed
		if _, err := c.admin(ctx, "GET", "/config/admin", nil); err == nil {
			return nil
		}
	}
	c.loaded = ""
	if _, err := c.admin(ctx, "POST", "/load", body); err != nil {
		return err
	}
	c.loaded = string(body)
	return nil
}

// Container returns the Caddy container.
func (c *Caddy) Container(ctx context.Context) (*dockerx.ContainerInfo, error) {
	return c.docker.Inspect(ctx, c.cfg.Name)
}

// Status returns the state of the proxy for /v1/server.
func (c *Caddy) Status(ctx context.Context) (status, version, message string) {
	info, err := c.docker.Inspect(ctx, c.cfg.Name)
	if err != nil {
		if dockerx.IsNotFound(err) {
			return "down", "", "the Caddy container is missing"
		}
		return "down", "", err.Error()
	}
	if info.State != "running" {
		return "down", "", "the Caddy container is stopped (" + info.State + ")"
	}
	if _, err := c.admin(ctx, "GET", "/config/", nil); err != nil {
		return "degraded", "", err.Error()
	}
	return "ok", c.caddyVersion(ctx), ""
}

func (c *Caddy) caddyVersion(ctx context.Context) string {
	c.versionMu.Lock()
	defer c.versionMu.Unlock()
	if c.version == "" {
		out, _, code, err := c.docker.Exec(ctx, c.cfg.Name, []string{"caddy", "version"}, nil)
		if err == nil && code == 0 {
			// "v2.10.0 h1:…" → "2.10.0"
			c.version = strings.TrimPrefix(strings.Fields(out + " ")[0], "v")
		}
	}
	return c.version
}

// --- Certificates ---

type CertInfo struct {
	Found     bool
	Issuer    string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

type certEntry struct {
	info CertInfo
	at   time.Time
}

// Certificate reads the certificate stored by Caddy for host (30 s cache).
func (c *Caddy) Certificate(ctx context.Context, host string) (CertInfo, error) {
	c.certMu.Lock()
	if e, ok := c.certCache[host]; ok && time.Since(e.at) < 30*time.Second {
		c.certMu.Unlock()
		return e.info, nil
	}
	c.certMu.Unlock()

	// Caddy stores certificates under /data/caddy/certificates/<issuer>/<host>/<host>.crt
	// ("*" is written "wildcard_"). The name is an argument of the script, never its content.
	name := strings.Replace(host, "*", "wildcard_", 1)
	out, _, _, err := c.docker.Exec(ctx, c.cfg.Name, []string{"sh", "-c", `cat /data/caddy/certificates/*/"$0"/"$0".crt 2>/dev/null; true`, name}, nil)
	if err != nil {
		return CertInfo{}, err
	}
	var info CertInfo
	if block, _ := pem.Decode([]byte(out)); block != nil {
		if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
			info = CertInfo{Found: true, IssuedAt: cert.NotBefore.UTC(), ExpiresAt: cert.NotAfter.UTC(), Issuer: issuerName(cert)}
		}
	}
	c.certMu.Lock()
	c.certCache[host] = certEntry{info: info, at: time.Now()}
	c.certMu.Unlock()
	return info, nil
}

// Forget drops the cached certificate.
func (c *Caddy) Forget(host string) {
	c.certMu.Lock()
	delete(c.certCache, host)
	c.certMu.Unlock()
}

// Ports returns the HTTP and HTTPS ports open on the server.
func (c *Caddy) Ports() (int, int) { return c.cfg.HTTPPort, c.cfg.HTTPSPort }

func (c *Caddy) Image() string { return c.cfg.Image }

func issuerName(cert *x509.Certificate) string {
	if len(cert.Issuer.Organization) > 0 {
		return cert.Issuer.Organization[0]
	}
	return cert.Issuer.CommonName
}
