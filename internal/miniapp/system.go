package miniapp

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ceraa/internal/cgroup"
	"ceraa/internal/paths"
)

// System metrics for the Activity board: CPU, memory, storage, network,
// uptime and battery, read from the host the daemon runs on, or from the
// cgroup slice it is limited to when a finite limit applies
// (system_cgroup.go). Storage capacity is the exception: cgroups throttle
// IO rate (io.max) but do not cap filesystem capacity. That cap, when one
// exists, comes from a filesystem project quota, a tmpfs size, or the
// container overlay, and statfs on the data volume already reflects all
// three, so the card reports statfs and names the source it detected.
// Linux first, through /proc and /sys; anywhere those files do not exist
// the section reports
// unavailable and the page hides it. Nothing is estimated or seeded: a
// value the host does not expose is absent, never invented.

type cpuTimes struct {
	total uint64
	idle  uint64
}

type netTotals struct {
	rx uint64
	tx uint64
}

// systemSampler holds the previous counters so CPU percent and network
// rates are deltas between polls, computed server-side. The page polls
// only while the Activity board is open, so an idle daemon does no work.
type systemSampler struct {
	mu      sync.Mutex
	root    string // filesystem root, "/" in production, a fixture in tests
	prevCPU *cpuTimes
	prevNet *netTotals
	prevAt  time.Time
	// Cgroup CPU usage is a cumulative counter like the host one, with
	// its own previous sample so a scope change never mixes counters.
	prevCgroupCPU   *uint64
	prevCgroupCPUAt time.Time
	now             func() time.Time
	// storagePath is the data volume to statfs; statfs is injectable so
	// tests never depend on the machine running them.
	storagePath string
	statfs      func(path string) (storageInfo, bool)
}

func newSystemSampler() *systemSampler {
	return &systemSampler{root: "/", now: time.Now, storagePath: paths.DataDir(), statfs: statfsStorage}
}

type storageInfo struct {
	totalBytes uint64
	usedBytes  uint64
	freeBytes  uint64 // available to an unprivileged writer (Bavail)
}

// statfsStorage reads capacity for the volume holding path, walking up
// to the nearest existing ancestor when the data directory has not been
// created yet. Used is total minus available, so reserved blocks count
// as used: that is the space a write can actually still claim.
func statfsStorage(path string) (storageInfo, bool) {
	for {
		var st syscall.Statfs_t
		if err := syscall.Statfs(path, &st); err == nil {
			total := uint64(st.Blocks) * uint64(st.Bsize)
			free := uint64(st.Bavail) * uint64(st.Bsize)
			if total == 0 {
				return storageInfo{}, false
			}
			if free > total {
				free = total
			}
			return storageInfo{totalBytes: total, usedBytes: total - free, freeBytes: free}, true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return storageInfo{}, false
		}
		path = parent
	}
}

// storageSource names what caps the data volume, from its mount entry:
// a project quota or tmpfs size is a real capacity cap statfs already
// reflects, an overlay is the container layer, anything else is the
// plain filesystem. It never claims a cgroup capacity limit, because
// cgroups do not have one.
func (s *systemSampler) storageSource() string {
	body, ok := s.read("proc/self/mountinfo")
	if !ok || s.storagePath == "" {
		return "filesystem"
	}
	bestLen := -1
	source := "filesystem"
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		sep := -1
		for i, f := range fields {
			if f == "-" {
				sep = i
				break
			}
		}
		if sep < 5 || len(fields) < sep+4 {
			continue
		}
		mountpoint := cgroup.UnescapeMountPath(fields[4])
		prefix := mountpoint
		if prefix != "/" {
			prefix += "/"
		}
		if s.storagePath != mountpoint && !strings.HasPrefix(s.storagePath, prefix) {
			continue
		}
		if len(mountpoint) < bestLen {
			continue
		}
		bestLen = len(mountpoint)
		fstype := fields[sep+1]
		opts := fields[5]
		superOpts := ""
		if len(fields) > sep+3 {
			superOpts = fields[sep+3]
		}
		switch {
		case strings.Contains(opts, "prjquota") || strings.Contains(superOpts, "prjquota") ||
			(fstype == "tmpfs" && strings.Contains(superOpts, "size=")):
			source = "quota"
		case fstype == "overlay":
			source = "overlay"
		default:
			source = "filesystem"
		}
	}
	return source
}

func (s *systemSampler) read(rel string) (string, bool) {
	body, err := os.ReadFile(filepath.Join(s.root, rel))
	if err != nil {
		return "", false
	}
	return string(body), true
}

// parseCPUStat reads the aggregate "cpu" line of /proc/stat.
func parseCPUStat(body string) (cpuTimes, bool) {
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "cpu" {
			continue
		}
		var out cpuTimes
		for i, f := range fields[1:] {
			n, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				return cpuTimes{}, false
			}
			out.total += n
			// idle and iowait are fields 4 and 5 (indexes 3 and 4 here).
			if i == 3 || i == 4 {
				out.idle += n
			}
		}
		return out, out.total > 0
	}
	return cpuTimes{}, false
}

type memInfo struct {
	totalBytes uint64
	usedBytes  uint64
	freeBytes  uint64 // MemAvailable: what a new workload can actually take
}

// parseMemInfo reads /proc/meminfo. Used is total minus available, the
// same accounting free(1) shows; free is MemAvailable, not MemFree, which
// would call page cache unusable.
func parseMemInfo(body string) (memInfo, bool) {
	vals := map[string]uint64{}
	for _, line := range strings.Split(body, "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		n, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		vals[key] = n * 1024 // meminfo reports kibibytes
	}
	total, ok := vals["MemTotal"]
	if !ok || total == 0 {
		return memInfo{}, false
	}
	available, ok := vals["MemAvailable"]
	if !ok {
		available = vals["MemFree"] + vals["Buffers"] + vals["Cached"]
	}
	if available > total {
		available = total
	}
	return memInfo{totalBytes: total, usedBytes: total - available, freeBytes: available}, true
}

// parseNetDev sums receive and transmit bytes over every interface except
// loopback, from /proc/net/dev.
func parseNetDev(body string) (netTotals, bool) {
	var out netTotals
	seen := false
	for _, line := range strings.Split(body, "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "" || name == "lo" {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out.rx += rx
		out.tx += tx
		seen = true
	}
	return out, seen
}

func parseUptime(body string) (float64, bool) {
	fields := strings.Fields(body)
	if len(fields) == 0 {
		return 0, false
	}
	n, err := strconv.ParseFloat(fields[0], 64)
	return n, err == nil && n >= 0
}

type batteryInfo struct {
	percent int
	status  string
	plugged bool
}

// readBattery finds the first battery under /sys/class/power_supply.
// Absent hardware returns ok=false and the card hides; a desktop or a
// sandbox never shows a fake battery.
func (s *systemSampler) readBattery() (batteryInfo, bool) {
	dir := filepath.Join(s.root, "sys/class/power_supply")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return batteryInfo{}, false
	}
	plugged := false
	var found *batteryInfo
	for _, e := range entries {
		base := filepath.Join(dir, e.Name())
		kind, _ := os.ReadFile(filepath.Join(base, "type"))
		switch strings.TrimSpace(string(kind)) {
		case "Mains", "USB", "USB_C":
			online, _ := os.ReadFile(filepath.Join(base, "online"))
			if strings.TrimSpace(string(online)) == "1" {
				plugged = true
			}
		case "Battery":
			if found != nil {
				continue
			}
			capBody, err := os.ReadFile(filepath.Join(base, "capacity"))
			if err != nil {
				continue
			}
			pct, err := strconv.Atoi(strings.TrimSpace(string(capBody)))
			if err != nil || pct < 0 || pct > 100 {
				continue
			}
			statusBody, _ := os.ReadFile(filepath.Join(base, "status"))
			status := strings.TrimSpace(string(statusBody))
			found = &batteryInfo{percent: pct, status: status}
		}
	}
	if found == nil {
		return batteryInfo{}, false
	}
	found.plugged = plugged || found.status == "Charging" || found.status == "Full"
	return *found, true
}

// sample reads one snapshot. CPU percent and network rates need a previous
// sample, so the first call after startup carries nulls there and the
// page fills them on its next poll a couple of seconds later.
func (s *systemSampler) sample() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := map[string]any{"available": false, "scope": "host"}
	cg := s.readCgroup()
	if cg.memory != nil || cg.cpuOK {
		out["scope"] = "cgroup"
	}

	if cg.cpuOK {
		out["available"] = true
		out["cpu_source"] = "cgroup"
		out["cpu_quota_cores"] = cg.cpuQuota
		if s.prevCgroupCPU != nil && !s.prevCgroupCPUAt.IsZero() && cg.cpuUsageUsec >= *s.prevCgroupCPU {
			elapsedUsec := float64(now.Sub(s.prevCgroupCPUAt).Microseconds())
			if elapsedUsec > 0 {
				pct := float64(cg.cpuUsageUsec-*s.prevCgroupCPU) / elapsedUsec / cg.cpuQuota * 100
				if pct > 100 {
					pct = 100
				}
				out["cpu_percent"] = pct
			} else {
				out["cpu_percent"] = nil
			}
		} else {
			out["cpu_percent"] = nil
		}
		usage := cg.cpuUsageUsec
		s.prevCgroupCPU = &usage
		s.prevCgroupCPUAt = now
	} else if body, ok := s.read("proc/stat"); ok {
		if cur, ok := parseCPUStat(body); ok {
			out["available"] = true
			out["cpu_source"] = "host"
			if s.prevCPU != nil && cur.total > s.prevCPU.total {
				totalDelta := float64(cur.total - s.prevCPU.total)
				idleDelta := float64(cur.idle - s.prevCPU.idle)
				pct := (1 - idleDelta/totalDelta) * 100
				if pct < 0 {
					pct = 0
				}
				if pct > 100 {
					pct = 100
				}
				out["cpu_percent"] = pct
			} else {
				out["cpu_percent"] = nil
			}
			c := cur
			s.prevCPU = &c
		}
	}
	mem, memSource := cg.memory, "cgroup"
	if mem == nil {
		memSource = "host"
		if body, ok := s.read("proc/meminfo"); ok {
			if parsed, ok := parseMemInfo(body); ok {
				mem = &parsed
			}
		}
	}
	if mem != nil && mem.totalBytes > 0 {
		out["available"] = true
		pct := float64(mem.usedBytes) / float64(mem.totalBytes) * 100
		if pct > 100 {
			pct = 100
		}
		out["memory"] = map[string]any{
			"total_bytes": mem.totalBytes,
			"used_bytes":  mem.usedBytes,
			"free_bytes":  mem.freeBytes,
			"percent":     pct,
			"source":      memSource,
		}
	}
	if s.storagePath != "" && s.statfs != nil {
		if store, ok := s.statfs(s.storagePath); ok && store.totalBytes > 0 {
			out["available"] = true
			pct := float64(store.usedBytes) / float64(store.totalBytes) * 100
			if pct > 100 {
				pct = 100
			}
			out["storage"] = map[string]any{
				"total_bytes": store.totalBytes,
				"used_bytes":  store.usedBytes,
				"free_bytes":  store.freeBytes,
				"percent":     pct,
				"source":      s.storageSource(),
				"io_limited":  cg.ioLimited,
			}
		}
	}
	net := map[string]any{}
	if body, ok := s.read("proc/net/dev"); ok {
		if cur, ok := parseNetDev(body); ok {
			out["available"] = true
			if s.prevNet != nil && !s.prevAt.IsZero() {
				secs := now.Sub(s.prevAt).Seconds()
				if secs > 0 && cur.rx >= s.prevNet.rx && cur.tx >= s.prevNet.tx {
					net["down_bps"] = float64(cur.rx-s.prevNet.rx) / secs
					net["up_bps"] = float64(cur.tx-s.prevNet.tx) / secs
				}
			}
			c := cur
			s.prevNet = &c
		}
	}
	if body, ok := s.read("proc/uptime"); ok {
		if up, ok := parseUptime(body); ok {
			out["available"] = true
			net["uptime_seconds"] = up
		}
	}
	if len(net) > 0 {
		out["network"] = net
	}
	if batt, ok := s.readBattery(); ok {
		out["available"] = true
		out["battery"] = map[string]any{
			"percent": batt.percent,
			"status":  batt.status,
			"plugged": batt.plugged,
		}
	} else {
		out["battery"] = nil
	}
	s.prevAt = now
	return out
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"system": s.system.sample()})
}
