// deploy-core drives Docker and Caddy on one server and exposes everything through an API.
//
//	deploy-core [serve] [options]   starts the API (default)
//	deploy-core rotate-key          creates a new API key, the old one stops working at once
//	deploy-core version
//	DEPLOY_BACKUP_PASSPHRASE=… deploy-core decrypt-backup < backup > archive
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // time zones, even on a minimal system

	spec "deploy-core/api"
	"deploy-core/internal/api"
	"deploy-core/internal/core"
	"deploy-core/internal/dockerx"
	"deploy-core/internal/ids"
	"deploy-core/internal/proxy"
	"deploy-core/internal/s3"
	"deploy-core/internal/secrets"
	"deploy-core/internal/store"
)

// Set at build time: -ldflags "-X main.version=… -X main.updateKey=…".
var (
	version   = "0.0.0-dev"
	updateKey = "" // ed25519 public key (hex) that signs updates
)

type config struct {
	listen, dataDir, caddyImage, acmeEmail, corsOrigins, publicIPs, publicURL, proxyName, logLevel, updateURL, interfaceName string
	httpPort, httpsPort, logsMaxMB                                                                                           int
	docs                                                                                                                     bool
}

func parseFlags(args []string) (*config, error) {
	fs := flag.NewFlagSet("deploy-core", flag.ContinueOnError)
	c := &config{}
	str := func(p *string, name, env, def, help string) {
		if v := os.Getenv(env); v != "" {
			def = v
		}
		fs.StringVar(p, name, def, help+" (env "+env+")")
	}
	num := func(p *int, name, env string, def int, help string) {
		if v, err := strconv.Atoi(os.Getenv(env)); err == nil {
			def = v
		}
		fs.IntVar(p, name, def, help+" (env "+env+")")
	}
	data := "./data"
	if runtime.GOOS == "linux" {
		data = "/var/lib/deploy-core"
	}
	str(&c.listen, "listen", "DEPLOY_LISTEN", ":7070", "listen address of the API")
	str(&c.dataDir, "data-dir", "DEPLOY_DATA_DIR", data, "data directory")
	str(&c.publicURL, "public-url", "DEPLOY_PUBLIC_URL", "", "public address of the API, for webhooks: https://api.example.com")
	str(&c.publicIPs, "public-ip", "DEPLOY_PUBLIC_IP", "", "public IPs of a server behind a NAT, comma separated")
	str(&c.corsOrigins, "cors-origins", "DEPLOY_CORS_ORIGINS", "", "sites allowed to call the API from a browser, comma separated")
	str(&c.caddyImage, "caddy-image", "DEPLOY_CADDY_IMAGE", "caddy:2-alpine", "Caddy image")
	str(&c.proxyName, "proxy-name", "DEPLOY_PROXY_NAME", "deploy-caddy", "name of the Caddy container")
	num(&c.httpPort, "http-port", "DEPLOY_HTTP_PORT", 80, "HTTP port of Caddy")
	num(&c.httpsPort, "https-port", "DEPLOY_HTTPS_PORT", 443, "HTTPS port of Caddy")
	str(&c.acmeEmail, "acme-email", "DEPLOY_ACME_EMAIL", "", "e-mail of the Let's Encrypt account")
	str(&c.interfaceName, "interface-container", "DEPLOY_INTERFACE_CONTAINER", "deploy-ui", "container of the interface installed on this server")
	str(&c.updateURL, "update-url", "DEPLOY_UPDATE_URL", "", "address of the JSON file describing the latest version")
	num(&c.logsMaxMB, "logs-max-mb", "DEPLOY_LOGS_MAX_MB", 2048, "maximum size of the kept logs, in MB")
	fs.BoolVar(&c.docs, "docs", os.Getenv("DEPLOY_DOCS") != "0" && os.Getenv("DEPLOY_DOCS") != "false", "interactive documentation on /docs (env DEPLOY_DOCS)")
	str(&c.logLevel, "log-level", "DEPLOY_LOG_LEVEL", "info", "debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument: %s", fs.Arg(0))
	}
	return c, nil
}

// ports taken by Deploy itself: no service can publish them.
func (c *config) ports() []int {
	l := []int{c.httpPort, c.httpsPort}
	if _, p, err := net.SplitHostPort(c.listen); err == nil {
		if n, err := strconv.Atoi(p); err == nil {
			l = append(l, n)
		}
	}
	return l
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func main() {
	args, cmd := os.Args[1:], "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "rotate-key":
		err = rotateKey(args)
	case "version":
		fmt.Println(version)
	case "decrypt-backup":
		err = decryptBackup(args)
	default:
		err = fmt.Errorf("unknown command: %s (serve, rotate-key, version or decrypt-backup)", cmd)
	}
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func openStore(dir string) (*store.Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	return store.Open(filepath.Join(dir, "deploy.db"))
}

func newKey(ctx context.Context, st *store.Store, dir string) (string, error) {
	k := store.GenerateAPIKey()
	if err := st.SetAPIKey(ctx, ids.New(ids.APIKey), k, 0); err != nil {
		return "", err
	}
	return k, core.WriteKeyFile(dir, k)
}

func rotateKey(args []string) error {
	c, err := parseFlags(args)
	if err != nil {
		return err
	}
	st, err := openStore(c.dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	k, err := newKey(context.Background(), st, c.dataDir)
	if err != nil {
		return err
	}
	fmt.Printf("New API key (the old one no longer works):\n%s\n", k)
	return nil
}

// firstKey creates and prints the API key on first start.
func firstKey(ctx context.Context, st *store.Store, dir string) error {
	if has, err := st.HasAPIKey(ctx); err != nil || has {
		return err
	}
	k, err := newKey(ctx, st, dir)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n  API key: %s\n  (also in %s)\n\n", k, filepath.Join(dir, "api-key"))
	return nil
}

// listenLocal opens the keyless local access, protected by the file permissions
// (administrator only).
func listenLocal(dir string) (net.Listener, error) {
	sock := filepath.Join(dir, "deploy.sock")
	_ = os.Remove(sock)
	defer syscall.Umask(syscall.Umask(0o177))
	return net.Listen("unix", sock)
}

// exit tells what to do once the server has stopped.
type exit int

const (
	quit exit = iota
	relaunchSame
	relaunchPrevious // the update did not start properly
)

func serve(args []string) error {
	c, err := parseFlags(args)
	if err != nil {
		return err
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(c.logLevel)); err != nil {
		return fmt.Errorf("unknown log level: %s", c.logLevel)
	}
	exe, err := os.Executable() // before an update replaces the file
	if err != nil {
		return err
	}
	// Files of a cloned repository keep their permissions in the built image: a strict umask
	// (systemd) would make them unreadable. The data directory itself stays closed (0700).
	syscall.Umask(0o022)
	relaunch := func() error { return syscall.Exec(exe, append([]string{exe}, os.Args[1:]...), os.Environ()) }

	if reverted, err := core.GuardUpdate(c.dataDir, version); err != nil {
		return fmt.Errorf("going back to the previous version: %w", err)
	} else if reverted {
		return relaunch()
	}
	st, err := openStore(c.dataDir)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer st.Close()
	box, err := secrets.LoadOrCreate(filepath.Join(c.dataDir, "secret.key"))
	if err != nil {
		return err
	}
	obs, err := core.OpenObserver(filepath.Join(c.dataDir, "logs.db"), c.logsMaxMB)
	if err != nil {
		return fmt.Errorf("logs database: %w", err)
	}
	defer obs.Close()
	log := slog.New(obs.SlogHandler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	log.Info("starting", "version", version, "data", c.dataDir)

	sig, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(sig)
	defer cancel()

	if err := firstKey(ctx, st, c.dataDir); err != nil {
		return err
	}

	docker, err := dockerx.New()
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer docker.Close()
	caddy := proxy.New(docker, proxy.Config{Name: c.proxyName, Image: c.caddyImage, HTTPPort: c.httpPort, HTTPSPort: c.httpsPort, ACMEEmail: c.acmeEmail}, log)

	restart := make(chan exit, 1)
	ask := func(x exit) {
		select {
		case restart <- x:
		default:
		}
	}
	engine, err := core.New(ctx, st, docker, caddy, box, log, obs, core.Options{
		Version: version, DataDir: c.dataDir, PublicIPs: splitList(c.publicIPs), PublicURL: c.publicURL, ReservedPorts: c.ports(),
		InterfaceName: c.interfaceName, Contract: spec.Contract, UpdateURL: c.updateURL, UpdateKey: updateKey, LogsMaxMB: c.logsMaxMB, Restart: func() { ask(relaunchSame) },
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           api.New(engine, api.Options{CORSOrigins: splitList(c.corsOrigins), Docs: c.docs}, log).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx }, // streams close on shutdown
		ConnContext:       api.LocalConn,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	failed := make(chan error, 2)
	go func() { failed <- srv.Serve(ln) }()
	if local, err := listenLocal(c.dataDir); err != nil {
		log.Warn("local access unavailable", "err", err)
	} else {
		go func() { failed <- srv.Serve(local) }()
	}
	engine.Run()
	log.Info("API ready", "addr", ln.Addr().String())

	go func() {
		if engine.FinishUpdate(func() error {
			t, stop := context.WithTimeout(ctx, 10*time.Second)
			defer stop()
			return docker.Ping(t)
		}) {
			ask(relaunchPrevious)
		}
	}()

	again := quit
	select {
	case err := <-failed:
		return err
	case again = <-restart:
	case <-ctx.Done():
	}
	log.Info("stopping")
	cancel()
	t, end := context.WithTimeout(context.Background(), 5*time.Second)
	defer end()
	if srv.Shutdown(t) != nil {
		_ = srv.Close()
	}
	engine.Shutdown(15 * time.Second)
	if again == quit {
		return nil
	}
	_ = obs.Close()
	_ = st.Close()
	if again == relaunchPrevious {
		if err := core.RevertUpdate(c.dataDir); err != nil {
			return err
		}
	}
	return relaunch()
}

// decryptBackup decrypts a backup without the API: useful when the server is lost.
func decryptBackup(args []string) error {
	fs := flag.NewFlagSet("decrypt-backup", flag.ContinueOnError)
	pass := fs.String("passphrase", os.Getenv("DEPLOY_BACKUP_PASSPHRASE"), "backup passphrase (env DEPLOY_BACKUP_PASSPHRASE)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pass == "" {
		return errors.New("missing passphrase")
	}
	r, err := s3.Decrypt(os.Stdin, *pass)
	if err != nil {
		return err
	}
	defer r.Close()
	_, err = io.Copy(os.Stdout, r)
	return err
}
