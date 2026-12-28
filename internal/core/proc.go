package core

import (
	"os"
	"runtime"

	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/process"
)

var self, _ = process.NewProcess(int32(os.Getpid()))

var cpuCount = max(runtime.NumCPU(), 1)

// procUsage: processor (in % of the server) and memory of Deploy itself.
func procUsage() (float64, int64) {
	if self == nil {
		return 0, 0
	}
	cpu, _ := self.Percent(0)
	m, err := self.MemoryInfo()
	if err != nil {
		return 0, 0
	}
	return cpu / float64(cpuCount), int64(m.RSS)
}

func diskUsed(path string) int64 {
	u, err := disk.Usage(path)
	if err != nil {
		return 0
	}
	return int64(u.Used)
}

func diskFree(path string) int64 {
	u, err := disk.Usage(path)
	if err != nil {
		return 0
	}
	return int64(u.Free)
}
