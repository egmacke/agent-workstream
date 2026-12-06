package claude

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// HostLoad is a host's capacity for more agents: CPUs, load and free
// memory, plus the dashboard-run sessions on it.
type HostLoad struct {
	CPUs     int     `json:"cpus"`
	Load1    float64 `json:"load1"`                  // 1-minute load average (-1 if unknown)
	MemAvail int64   `json:"mem_avail_mb,omitempty"` // available memory, MiB
	MemTotal int64   `json:"mem_total_mb,omitempty"`
	Hosted   int     `json:"hosted"` // SDK sessions the node runs
}

// ReadHostLoad reads /proc where it exists; elsewhere only the CPU count.
func ReadHostLoad(hosted int) *HostLoad {
	l := &HostLoad{CPUs: runtime.NumCPU(), Load1: -1, Hosted: hosted}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			if v, err := strconv.ParseFloat(f[0], 64); err == nil {
				l.Load1 = v
			}
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			kb, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			switch k {
			case "MemAvailable":
				l.MemAvail = kb / 1024
			case "MemTotal":
				l.MemTotal = kb / 1024
			}
		}
	}
	return l
}

// Busy is the share of CPUs in use (load / CPUs), or -1 if unknown.
func (l *HostLoad) Busy() float64 {
	if l == nil || l.Load1 < 0 || l.CPUs <= 0 {
		return -1
	}
	return l.Load1 / float64(l.CPUs)
}
