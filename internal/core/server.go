package core

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"deploy-core/internal/apierr"
	"deploy-core/internal/ids"
	"deploy-core/internal/store"
	"deploy-core/internal/sysinfo"

	"github.com/shirou/gopsutil/v4/host"
)

type DiskInfo struct {
	sysinfo.Disk
	FullAt *time.Time `json:"fullAt"` // estimated saturation; null: stable or not enough history
}

type Component struct {
	Status  string `json:"status"` // ok | error
	Version string `json:"version"`
	Message string `json:"message,omitempty"`
}

type ServerInfo struct {
	ID          string         `json:"id"`
	Hostname    string         `json:"hostname"`
	OS          string         `json:"os"`
	Kernel      string         `json:"kernel"`
	Arch        string         `json:"arch"`
	CPUCount    int            `json:"cpuCount"`
	MemoryBytes int64          `json:"memoryTotalBytes"`
	PublicIPs   []string       `json:"publicIps"`
	BootedAt    *time.Time     `json:"bootedAt"`
	StartedAt   time.Time      `json:"startedAt"` // start of Deploy
	Version     string         `json:"version"`
	Contract    string         `json:"contract"` // version of the API contract
	Docker      Component      `json:"docker"`
	Proxy       Component      `json:"proxy"`
	HTTPPort    int            `json:"httpPort"`
	HTTPSPort   int            `json:"httpsPort"`
	Disks       []DiskInfo     `json:"disks"`
	Usage       LiveServer     `json:"usage"`
	Counts      map[string]int `json:"counts"`
	Settings    Settings       `json:"settings"`
	EventSeq    int64          `json:"eventSeq"` // cursor of the last event
}

func (e *Engine) Server(ctx context.Context) (*ServerInfo, error) {
	i, st := sysinfo.GetInfo(), e.Sys.Latest()
	s := &ServerInfo{ID: e.Instance, Hostname: i.Hostname, OS: i.OS, Kernel: i.Kernel, Arch: i.Arch, CPUCount: i.CPUCount, MemoryBytes: i.MemoryTotalBytes, PublicIPs: e.PublicIPs(),
		StartedAt: e.StartedAt, Version: e.Opts.Version, Contract: e.Opts.Contract, Disks: []DiskInfo{}, Settings: e.Settings(ctx), EventSeq: e.LastEventSeq(ctx)}
	if b, err := host.BootTime(); err == nil && b > 0 {
		t := time.Unix(int64(b), 0).UTC()
		s.BootedAt = &t
	}
	s.Docker = Component{Status: "ok"}
	v, err := e.Docker.Version(ctx)
	if s.Docker.Version = v; err != nil {
		s.Docker.Status, s.Docker.Message = "error", "Docker is not responding"
	}
	ps, pv, pm := e.Caddy.Status(ctx)
	s.Proxy = Component{ps, pv, pm}
	s.HTTPPort, s.HTTPSPort = e.Caddy.Ports()
	data := diskUsed(e.Opts.DataDir)
	for _, d := range st.Disks {
		x := DiskInfo{Disk: d}
		if d.UsedBytes == data || len(st.Disks) == 1 { // the history only follows the disk holding the data
			x.FullAt = e.DiskFullAt(ctx, d.TotalBytes)
		}
		s.Disks = append(s.Disks, x)
	}
	s.Usage = LiveServer{CPUPercent: st.CPUPercent, MemoryBytes: st.Memory.UsedBytes, MemoryTotalBytes: st.Memory.TotalBytes, DiskUsedBytes: data, Load: st.Load}
	if st.Network != nil {
		s.Usage.Rx, s.Usage.Tx = st.Network.RxBytesPerSec, st.Network.TxBytesPerSec
	}
	projects, err := e.Projects(ctx)
	if err != nil {
		return nil, err
	}
	n, online := 0, 0
	for _, p := range projects {
		for _, x := range e.states(ctx, p) {
			n++
			if x.Online {
				online++
			}
		}
	}
	running := 0
	for _, c := range e.containers(ctx) {
		if c.State == "running" {
			running++
		}
	}
	s.Counts = map[string]int{"projects": len(projects), "services": n, "servicesOnline": online, "containers": len(e.containers(ctx)), "containersRunning": running}
	return s, nil
}

func (e *Engine) Restart(ctx context.Context) error {
	if e.Opts.Restart == nil {
		return apierr.Unavailable("restart_unavailable", "Deploy can't restart itself here")
	}
	if j := e.activeJobs(); len(j) > 0 {
		return &apierr.Error{Status: 409, Code: "busy", Message: "an operation is in progress: " + j[0].Title, Details: []apierr.Field{{Field: "jobId", Message: j[0].ID}}}
	}
	e.Emit(ctx, Event{Type: "server.restarting", Message: "Restarting Deploy"})
	time.AfterFunc(300*time.Millisecond, e.Opts.Restart) // lets the response go out
	return nil
}

const keyGrace = 10 * time.Minute

type RotatedKey struct {
	APIKey        string    `json:"apiKey"`
	PreviousUntil time.Time `json:"previousValidUntil"`
}

func (e *Engine) RotateKey(ctx context.Context) (*RotatedKey, error) {
	k := store.GenerateAPIKey()
	if err := e.St.SetAPIKey(ctx, ids.New(ids.APIKey), k, keyGrace); err != nil {
		return nil, err
	}
	if err := WriteKeyFile(e.Opts.DataDir, k); err != nil {
		e.Log.Warn("api key file", "err", err)
	}
	e.Emit(ctx, Event{Type: "server.key_rotated", Severity: "warning", Message: "API key renewed"})
	return &RotatedKey{k, store.Now().Add(keyGrace)}, nil
}

// WriteKeyFile keeps the key in clear text for the administrator of the machine (root only).
func WriteKeyFile(dir, key string) error {
	f := filepath.Join(dir, "api-key")
	if err := os.WriteFile(f, []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	return os.Chmod(f, 0o600)
}
