// Package sysinfo collects the information and resources of the host server.
//
// A collector samples every second in the background: CPU % and network rates are
// computed over an interval, so the last sample is kept ready to be
// served.
package sysinfo

import (
	"context"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	psnet "github.com/shirou/gopsutil/v4/net"
)

type Disk struct {
	Mountpoint string `json:"mountpoint"`
	TotalBytes int64  `json:"totalBytes"`
	UsedBytes  int64  `json:"usedBytes"`
}

type Memory struct {
	TotalBytes     int64 `json:"totalBytes"`
	UsedBytes      int64 `json:"usedBytes"`
	SwapTotalBytes int64 `json:"swapTotalBytes"`
	SwapUsedBytes  int64 `json:"swapUsedBytes"`
}

type Network struct {
	RxBytesPerSec float64 `json:"rxBytesPerSec"`
	TxBytesPerSec float64 `json:"txBytesPerSec"`
}

// Stats = `ServerStats` schema.
type Stats struct {
	Timestamp  time.Time `json:"timestamp"`
	CPUPercent float64   `json:"cpuPercent"`
	Memory     Memory    `json:"memory"`
	Disks      []Disk    `json:"disks"`
	Load       []float64 `json:"load"`
	Network    *Network  `json:"network,omitempty"`
}

// recentSize: the last 30 seconds, both ends included.
const recentSize = 31

type Collector struct {
	mu     sync.RWMutex
	last   Stats
	recent []Stats // oldest first, in memory only
	prevRx uint64
	prevTx uint64
	prevAt time.Time
}

func NewCollector() *Collector {
	c := &Collector{}
	c.sample()
	return c
}

// Run samples until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.sample()
			c.mu.Lock()
			c.recent = append(c.recent[max(0, len(c.recent)-recentSize+1):], c.last)
			c.mu.Unlock()
		}
	}
}

// Recent returns the readings of the last 30 seconds, oldest first.
func (c *Collector) Recent() []Stats {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]Stats(nil), c.recent...)
}

func (c *Collector) Latest() Stats {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s := c.last
	s.Disks = append([]Disk(nil), c.last.Disks...)
	s.Load = append([]float64(nil), c.last.Load...)
	return s
}

func (c *Collector) sample() {
	s := Stats{Timestamp: time.Now().UTC(), Disks: []Disk{}, Load: []float64{0, 0, 0}}
	// Percent(0): % since the previous call (the first one returns ~0).
	if p, err := cpu.Percent(0, false); err == nil && len(p) > 0 {
		s.CPUPercent = p[0]
	}
	if vm, err := mem.VirtualMemory(); err == nil {
		s.Memory.TotalBytes, s.Memory.UsedBytes = int64(vm.Total), int64(vm.Used)
	}
	if sw, err := mem.SwapMemory(); err == nil {
		s.Memory.SwapTotalBytes, s.Memory.SwapUsedBytes = int64(sw.Total), int64(sw.Used)
	}
	if l, err := load.Avg(); err == nil {
		s.Load = []float64{l.Load1, l.Load5, l.Load15}
	}
	s.Disks = disks()
	if io, err := psnet.IOCounters(false); err == nil && len(io) > 0 {
		now := time.Now()
		c.mu.RLock()
		prevRx, prevTx, prevAt := c.prevRx, c.prevTx, c.prevAt
		c.mu.RUnlock()
		if !prevAt.IsZero() {
			dt := now.Sub(prevAt).Seconds()
			if dt > 0 && io[0].BytesRecv >= prevRx && io[0].BytesSent >= prevTx {
				s.Network = &Network{
					RxBytesPerSec: float64(io[0].BytesRecv-prevRx) / dt,
					TxBytesPerSec: float64(io[0].BytesSent-prevTx) / dt,
				}
			}
		}
		c.mu.Lock()
		c.prevRx, c.prevTx, c.prevAt = io[0].BytesRecv, io[0].BytesSent, now
		c.mu.Unlock()
	}
	c.mu.Lock()
	c.last = s
	c.mu.Unlock()
}

// disks lists the physical partitions (one entry per device).
func disks() []Disk {
	out := []Disk{}
	if runtime.GOOS == "darwin" { // development machine: only "/" is relevant
		if u, err := disk.Usage("/"); err == nil {
			out = append(out, Disk{Mountpoint: "/", TotalBytes: int64(u.Total), UsedBytes: int64(u.Total - u.Free)})
		}
		return out
	}
	parts, err := disk.Partitions(false)
	if err != nil {
		return out
	}
	seen := map[string]bool{}
	for _, p := range parts {
		if seen[p.Device] || strings.HasPrefix(p.Mountpoint, "/boot") || strings.HasPrefix(p.Mountpoint, "/snap") {
			continue
		}
		seen[p.Device] = true
		u, err := disk.Usage(p.Mountpoint)
		if err != nil || u.Total == 0 {
			continue
		}
		out = append(out, Disk{Mountpoint: p.Mountpoint, TotalBytes: int64(u.Total), UsedBytes: int64(u.Used)})
	}
	if len(out) == 0 { // no visible disk (container): at least the root
		if u, err := disk.Usage("/"); err == nil {
			out = append(out, Disk{Mountpoint: "/", TotalBytes: int64(u.Total), UsedBytes: int64(u.Used)})
		}
	}
	return out
}

// Info = static part of `ServerInfo`.
type Info struct {
	Hostname         string
	OS               string
	Kernel           string
	Arch             string
	CPUCount         int
	MemoryTotalBytes int64
	PublicIPs        []string
}

func GetInfo() Info {
	info := Info{Arch: runtime.GOARCH, CPUCount: runtime.NumCPU(), PublicIPs: PublicIPs()}
	info.Hostname, _ = os.Hostname()
	if h, err := host.Info(); err == nil {
		info.OS = strings.TrimSpace(h.Platform + " " + h.PlatformVersion)
		info.Kernel = h.KernelVersion
	}
	if pretty := osRelease(); pretty != "" {
		info.OS = pretty
	}
	if vm, err := mem.VirtualMemory(); err == nil {
		info.MemoryTotalBytes = int64(vm.Total)
	}
	return info
}

// osRelease reads PRETTY_NAME in /etc/os-release (Linux).
func osRelease() string {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

// PublicIPs returns the public IPs carried by the interfaces of the machine.
// (No call to an external service: behind a NAT the list may be empty; use the
// --public-ip option then.)
func PublicIPs() []string {
	out := []string{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipn.IP
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || !ip.IsGlobalUnicast() {
			continue
		}
		out = append(out, ip.String())
	}
	return out
}
