package dockerx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/pkg/stdcopy"
)

// --- Disk usage ---

// DiskUsage returns `docker system df`, kept for maxAge (expensive computation).
func (c *Client) DiskUsage(ctx context.Context, maxAge time.Duration) (*types.DiskUsage, error) {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	if c.disk != nil && time.Since(c.diskAt) < maxAge {
		return c.disk, nil
	}
	du, err := c.cli.DiskUsage(ctx, types.DiskUsageOptions{})
	if err != nil {
		return nil, err
	}
	c.disk, c.diskAt = &du, time.Now()
	return c.disk, nil
}

// PruneBuildCache clears the build cache unused since `until` (0: everything).
func (c *Client) PruneBuildCache(ctx context.Context, until time.Duration) (int64, error) {
	f := filters.NewArgs()
	if until > 0 {
		f.Add("until", until.String())
	}
	rep, err := c.cli.BuildCachePrune(ctx, build.CachePruneOptions{All: true, Filters: f})
	if err != nil {
		return 0, err
	}
	return int64(rep.SpaceReclaimed), nil
}

// RemoveImage deletes an image. force: even if it has several names.
func (c *Client) RemoveImage(ctx context.Context, id string, force bool) error {
	_, err := c.cli.ImageRemove(ctx, id, image.RemoveOptions{PruneChildren: true, Force: force})
	return err
}

// ImageInfo = what Deploy reads from a local image.
type ImageInfo struct {
	ID          string
	Digest      string
	Ports       []int
	Healthcheck bool
	OS, Arch    string
}

// Image returns nil if the image is not present.
func (c *Client) Image(ctx context.Context, ref string) *ImageInfo {
	img, err := c.cli.ImageInspect(ctx, ref)
	if err != nil {
		return nil
	}
	i := &ImageInfo{ID: img.ID, Ports: []int{}, OS: img.Os, Arch: img.Architecture}
	if len(img.RepoDigests) > 0 {
		_, i.Digest, _ = strings.Cut(img.RepoDigests[0], "@")
	}
	if img.Config != nil {
		i.Healthcheck = img.Config.Healthcheck != nil && len(img.Config.Healthcheck.Test) > 0 && img.Config.Healthcheck.Test[0] != "NONE"
		for p := range img.Config.ExposedPorts {
			if n, err := strconv.Atoi(strings.SplitN(p, "/", 2)[0]); err == nil {
				i.Ports = append(i.Ports, n)
			}
		}
		sort.Ints(i.Ports)
	}
	return i
}

// --- Build ---

// BuildOptions: build through the classic API, when docker-buildx is missing.
type BuildOptions struct {
	Dockerfile, Tag, Target string
	Args, Labels            map[string]string
	Auths                   map[string]registry.AuthConfig
}

// Build builds an image from a tar context; logf receives the output lines.
func (c *Client) Build(ctx context.Context, buildCtx io.Reader, o BuildOptions, logf func(string)) error {
	args := map[string]*string{}
	for k, v := range o.Args {
		args[k] = &v
	}
	resp, err := c.cli.ImageBuild(ctx, buildCtx, build.ImageBuildOptions{
		Tags: []string{o.Tag}, Dockerfile: o.Dockerfile, Target: o.Target, BuildArgs: args, Remove: true, ForceRemove: true, PullParent: true,
		Labels: o.Labels, AuthConfigs: o.Auths, Version: build.BuilderV1,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	lines := NewLineWriter(func(l string) {
		if strings.TrimSpace(l) != "" {
			logf(l)
		}
	})
	defer lines.Flush()
	for {
		var msg struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if msg.Error != "" {
			return errors.New(strings.TrimSpace(msg.Error))
		}
		_, _ = io.WriteString(lines, msg.Stream)
	}
}

// --- Commands ---

// Exec runs a command in a container, with optional stdin, and returns stdout, stderr
// and the exit code.
func (c *Client) Exec(ctx context.Context, id string, cmd []string, stdin []byte) (string, string, int, error) {
	var in io.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	code, err := c.exec(ctx, id, cmd, in, &stdout, &stderr)
	return stdout.String(), stderr.String(), code, err
}

// ExecStream streams stdin (optional) and stdout. A non-zero exit code is an error,
// with the end of stderr.
func (c *Client) ExecStream(ctx context.Context, id string, cmd []string, in io.Reader, out io.Writer) error {
	var stderr bytes.Buffer
	code, err := c.exec(ctx, id, cmd, in, out, &stderr)
	if err != nil {
		return err
	}
	return exitError(cmd[0], int64(code), stderr.String())
}

func (c *Client) exec(ctx context.Context, id string, cmd []string, in io.Reader, stdout, stderr io.Writer) (int, error) {
	x, err := c.cli.ContainerExecCreate(ctx, id, container.ExecOptions{Cmd: cmd, AttachStdin: in != nil, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return -1, err
	}
	hj, err := c.cli.ContainerExecAttach(ctx, x.ID, container.ExecAttachOptions{})
	if err != nil {
		return -1, err
	}
	if err := pipe(ctx, hj, in, stdout, stderr); err != nil {
		return -1, err
	}
	ins, err := c.cli.ContainerExecInspect(ctx, x.ID)
	if err != nil {
		return -1, err
	}
	return ins.ExitCode, nil
}

// HelperImage: image used to copy volumes and folders.
const HelperImage = "alpine:3.21"

// RunHelper starts a throwaway container, with the same rules as ExecStream.
func (c *Client) RunHelper(ctx context.Context, img string, cmd []string, mounts []mount.Mount, in io.Reader, out io.Writer) error {
	if c.Image(ctx, img) == nil {
		if err := c.Pull(ctx, img, "", nil); err != nil {
			return fmt.Errorf("can't download %s: %w", img, err)
		}
	}
	ct, err := c.cli.ContainerCreate(ctx, &container.Config{
		Image: img, Cmd: cmd, AttachStdout: true, AttachStderr: true, AttachStdin: in != nil, OpenStdin: in != nil, StdinOnce: in != nil, Labels: c.Labels("helper"),
	}, &container.HostConfig{Mounts: mounts}, nil, nil, "")
	if err != nil {
		return err
	}
	defer c.Remove(context.WithoutCancel(ctx), ct.ID)
	hj, err := c.cli.ContainerAttach(ctx, ct.ID, container.AttachOptions{Stream: true, Stdin: in != nil, Stdout: true, Stderr: true})
	if err != nil {
		return err
	}
	exit, failed := c.cli.ContainerWait(ctx, ct.ID, container.WaitConditionNextExit)
	if err := c.cli.ContainerStart(ctx, ct.ID, container.StartOptions{}); err != nil {
		hj.Close()
		return err
	}
	var stderr bytes.Buffer
	if err := pipe(ctx, hj, in, out, &stderr); err != nil {
		return err
	}
	select {
	case w := <-exit:
		return exitError(cmd[0], w.StatusCode, stderr.String())
	case err := <-failed:
		return err
	}
}

// pipe connects a command to its streams until it ends, or is cancelled, then closes the connection.
func pipe(ctx context.Context, hj types.HijackedResponse, in io.Reader, stdout, stderr io.Writer) error {
	defer hj.Close()
	defer context.AfterFunc(ctx, hj.Close)()
	if in != nil {
		go func() {
			_, _ = io.Copy(hj.Conn, in)
			_ = hj.CloseWrite() // end of stdin for the command
		}()
	}
	if stdout == nil {
		stdout = io.Discard
	}
	_, err := stdcopy.StdCopy(stdout, stderr, hj.Reader)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func exitError(name string, code int64, stderr string) error {
	if code == 0 {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	return fmt.Errorf("%s failed (code %d): %s", name, code, strings.Join(lines[max(len(lines)-5, 0):], " | "))
}

// Events follows container events (stop, health, start…).
func (c *Client) Events(ctx context.Context) (<-chan events.Message, <-chan error) {
	return c.cli.Events(ctx, events.ListOptions{Filters: filters.NewArgs(filters.Arg("type", "container"))})
}

// Shell opens an interactive terminal in a container.
func (c *Client) Shell(ctx context.Context, id string, cmd []string, cols, rows uint) (types.HijackedResponse, string, error) {
	size := [2]uint{rows, cols}
	resp, err := c.cli.ContainerExecCreate(ctx, id, container.ExecOptions{Cmd: cmd, Env: []string{"TERM=xterm-256color"}, Tty: true, AttachStdin: true, AttachStdout: true, AttachStderr: true, ConsoleSize: &size})
	if err != nil {
		return types.HijackedResponse{}, "", err
	}
	hj, err := c.cli.ContainerExecAttach(ctx, resp.ID, container.ExecAttachOptions{Tty: true, ConsoleSize: &size})
	return hj, resp.ID, err
}

func (c *Client) ResizeShell(ctx context.Context, execID string, cols, rows uint) error {
	return c.cli.ContainerExecResize(ctx, execID, container.ResizeOptions{Width: cols, Height: rows})
}

// Ping checks that Docker responds.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.cli.Ping(ctx)
	return err
}
