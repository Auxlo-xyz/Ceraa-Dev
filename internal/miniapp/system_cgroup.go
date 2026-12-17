package miniapp

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Cgroup awareness for the system metrics: inside a container or sandbox
// the host totals from /proc describe the whole machine, not the slice
// this daemon may actually use. When a finite cgroup limit applies, the
// cards report against that limit instead. Unlimited (memory.max "max",
// cpu.max "max", the v1 sentinel) falls back to the host numbers.
//
// The limit that binds is the tightest one on the path from this
// process's cgroup up to the mount root, and usage is read at that same
// level, because an ancestor limit covers the whole subtree under it.

type cgroupMetrics struct {
	memory       *memInfo
	cpuUsageUsec uint64
	cpuQuota     float64 // cores
	cpuOK        bool
	// ioLimited reports a finite IO rate cap (io.max or blkio
	// throttle). It throttles speed, never capacity; the storage card
	// shows it as context beside the statfs numbers.
	ioLimited bool
}

// cgroupIOLimitedV2 reports whether any io.max on the path caps a rate.
func cgroupIOLimitedV2(dirs []string) bool {
	for _, dir := range dirs {
		body, err := os.ReadFile(filepath.Join(dir, "io.max"))
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(body)) {
			_, value, ok := strings.Cut(field, "=")
			if ok && value != "max" && value != "" {
				return true
			}
		}
	}
	return false
}

// cgroupIOLimitedV1 is the blkio throttle equivalent: a nonzero rate
// on any device line.
func cgroupIOLimitedV1(dirs []string) bool {
	for _, dir := range dirs {
		for _, name := range []string{
			"blkio.throttle.read_bps_device", "blkio.throttle.write_bps_device",
			"blkio.throttle.read_iops_device", "blkio.throttle.write_iops_device",
		} {
			body, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(body), "\n") {
				fields := strings.Fields(line)
				if len(fields) == 2 && fields[1] != "0" {
					return true
				}
			}
		}
	}
	return false
}

type cgroupMount struct {
	root        string // path within the cgroup filesystem that is mounted
	mountpoint  string
	fstype      string
	controllers map[string]bool
}

// unescapeMountPath reverses the octal escapes mountinfo uses for
// spaces and friends in paths.
func unescapeMountPath(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseMountInfo extracts cgroup mounts from /proc/self/mountinfo.
func parseMountInfo(body string) []cgroupMount {
	var out []cgroupMount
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
		fstype := fields[sep+1]
		if fstype != "cgroup2" && fstype != "cgroup" {
			continue
		}
		m := cgroupMount{
			root:        unescapeMountPath(fields[3]),
			mountpoint:  unescapeMountPath(fields[4]),
			fstype:      fstype,
			controllers: map[string]bool{},
		}
		if len(fields) > sep+3 {
			for _, opt := range strings.Split(fields[sep+3], ",") {
				m.controllers[opt] = true
			}
		}
		out = append(out, m)
	}
	return out
}

// parseSelfCgroup reads /proc/self/cgroup: the unified v2 path and the
// per-controller v1 paths.
func parseSelfCgroup(body string) (v2 string, v1 map[string]string) {
	v1 = map[string]string{}
	for _, line := range strings.Split(body, "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		hierarchy, controllers, path := parts[0], parts[1], parts[2]
		if hierarchy == "0" && controllers == "" {
			v2 = path
			continue
		}
		for _, c := range strings.Split(controllers, ",") {
			if c != "" {
				v1[c] = path
			}
		}
	}
	return v2, v1
}

// cgroupDirs maps this process's cgroup path through a mount and lists
// the directories to inspect, deepest first, up to the mountpoint.
func (s *systemSampler) cgroupDirs(m cgroupMount, ownPath string) []string {
	base := filepath.Join(s.root, m.mountpoint)
	rel, err := filepath.Rel(m.root, ownPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		rel = "."
	}
	dir := filepath.Join(base, rel)
	var dirs []string
	for {
		dirs = append(dirs, dir)
		if dir == base {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir || !strings.HasPrefix(parent, base) {
			break
		}
		dir = parent
	}
	return dirs
}

func readUintFile(path string) (uint64, bool) {
	body, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(body)), 10, 64)
	return n, err == nil
}

// cgroupMemoryV2 finds the tightest finite memory.max on the path.
func cgroupMemoryV2(dirs []string) *memInfo {
	var best *memInfo
	for _, dir := range dirs {
		body, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err != nil {
			continue
		}
		raw := strings.TrimSpace(string(body))
		if raw == "max" {
			continue
		}
		limit, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || limit == 0 {
			continue
		}
		if best != nil && limit >= best.totalBytes {
			continue
		}
		used, ok := readUintFile(filepath.Join(dir, "memory.current"))
		if !ok {
			continue
		}
		free := uint64(0)
		if used < limit {
			free = limit - used
		}
		best = &memInfo{totalBytes: limit, usedBytes: used, freeBytes: free}
	}
	return best
}

// cgroupMemoryV1 is the same walk over memory.limit_in_bytes. The
// kernel reports a near-2^63 sentinel for no limit.
func cgroupMemoryV1(dirs []string) *memInfo {
	var best *memInfo
	for _, dir := range dirs {
		limit, ok := readUintFile(filepath.Join(dir, "memory.limit_in_bytes"))
		if !ok || limit == 0 || limit >= 1<<60 {
			continue
		}
		if best != nil && limit >= best.totalBytes {
			continue
		}
		used, ok := readUintFile(filepath.Join(dir, "memory.usage_in_bytes"))
		if !ok {
			continue
		}
		free := uint64(0)
		if used < limit {
			free = limit - used
		}
		best = &memInfo{totalBytes: limit, usedBytes: used, freeBytes: free}
	}
	return best
}

func parseCPUStatUsageUsec(body string) (uint64, bool) {
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "usage_usec" {
			n, err := strconv.ParseUint(fields[1], 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// cgroupCPUV2 finds the tightest finite cpu.max quota on the path and
// the usage counter at that same level.
func cgroupCPUV2(dirs []string) (usageUsec uint64, quota float64, ok bool) {
	for _, dir := range dirs {
		body, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
		if err != nil {
			continue
		}
		fields := strings.Fields(string(body))
		if len(fields) != 2 || fields[0] == "max" {
			continue
		}
		quotaUs, err1 := strconv.ParseFloat(fields[0], 64)
		periodUs, err2 := strconv.ParseFloat(fields[1], 64)
		if err1 != nil || err2 != nil || quotaUs <= 0 || periodUs <= 0 {
			continue
		}
		cores := quotaUs / periodUs
		if ok && cores >= quota {
			continue
		}
		statBody, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
		if err != nil {
			continue
		}
		usage, parsed := parseCPUStatUsageUsec(string(statBody))
		if !parsed {
			continue
		}
		usageUsec, quota, ok = usage, cores, true
	}
	return usageUsec, quota, ok
}

// cgroupCPUV1 pairs the cpu controller quota with cpuacct usage at the
// matching depth. A quota of -1 means unlimited.
func cgroupCPUV1(cpuDirs, acctDirs []string) (usageUsec uint64, quota float64, ok bool) {
	for i, dir := range cpuDirs {
		quotaBody, err := os.ReadFile(filepath.Join(dir, "cpu.cfs_quota_us"))
		if err != nil {
			continue
		}
		quotaUs, err := strconv.ParseFloat(strings.TrimSpace(string(quotaBody)), 64)
		if err != nil || quotaUs <= 0 {
			continue
		}
		periodUs := 100000.0
		if body, err := os.ReadFile(filepath.Join(dir, "cpu.cfs_period_us")); err == nil {
			if p, err := strconv.ParseFloat(strings.TrimSpace(string(body)), 64); err == nil && p > 0 {
				periodUs = p
			}
		}
		cores := quotaUs / periodUs
		if ok && cores >= quota {
			continue
		}
		if i >= len(acctDirs) {
			continue
		}
		usageNs, parsed := readUintFile(filepath.Join(acctDirs[i], "cpuacct.usage"))
		if !parsed {
			continue
		}
		usageUsec, quota, ok = usageNs/1000, cores, true
	}
	return usageUsec, quota, ok
}

// readCgroup gathers finite cgroup limits for this process, v2 first
// with v1 controllers consulted where v2 has no finite limit (hybrid
// mounts split controllers between the two).
func (s *systemSampler) readCgroup() cgroupMetrics {
	var out cgroupMetrics
	selfBody, ok := s.read("proc/self/cgroup")
	if !ok {
		return out
	}
	v2Path, v1Paths := parseSelfCgroup(selfBody)
	var mounts []cgroupMount
	if body, ok := s.read("proc/self/mountinfo"); ok {
		mounts = parseMountInfo(body)
	}
	findMount := func(fstype, controller string) (cgroupMount, bool) {
		for _, m := range mounts {
			if m.fstype != fstype {
				continue
			}
			if controller == "" || m.controllers[controller] {
				return m, true
			}
		}
		return cgroupMount{}, false
	}

	if v2Path != "" {
		mount, found := findMount("cgroup2", "")
		if !found {
			mount = cgroupMount{root: "/", mountpoint: "/sys/fs/cgroup", fstype: "cgroup2"}
		}
		dirs := s.cgroupDirs(mount, v2Path)
		out.memory = cgroupMemoryV2(dirs)
		out.cpuUsageUsec, out.cpuQuota, out.cpuOK = cgroupCPUV2(dirs)
		out.ioLimited = cgroupIOLimitedV2(dirs)
	}
	if !out.ioLimited {
		if path, has := v1Paths["blkio"]; has {
			mount, found := findMount("cgroup", "blkio")
			if !found {
				mount = cgroupMount{root: "/", mountpoint: "/sys/fs/cgroup/blkio", fstype: "cgroup"}
			}
			out.ioLimited = cgroupIOLimitedV1(s.cgroupDirs(mount, path))
		}
	}

	if out.memory == nil {
		if path, has := v1Paths["memory"]; has {
			mount, found := findMount("cgroup", "memory")
			if !found {
				mount = cgroupMount{root: "/", mountpoint: "/sys/fs/cgroup/memory", fstype: "cgroup"}
			}
			out.memory = cgroupMemoryV1(s.cgroupDirs(mount, path))
		}
	}
	if !out.cpuOK {
		cpuPath, hasCPU := v1Paths["cpu"]
		acctPath, hasAcct := v1Paths["cpuacct"]
		if hasCPU && hasAcct {
			cpuMount, found := findMount("cgroup", "cpu")
			if !found {
				cpuMount = cgroupMount{root: "/", mountpoint: "/sys/fs/cgroup/cpu", fstype: "cgroup"}
			}
			acctMount, found := findMount("cgroup", "cpuacct")
			if !found {
				acctMount = cgroupMount{root: "/", mountpoint: "/sys/fs/cgroup/cpuacct", fstype: "cgroup"}
			}
			out.cpuUsageUsec, out.cpuQuota, out.cpuOK = cgroupCPUV1(
				s.cgroupDirs(cpuMount, cpuPath),
				s.cgroupDirs(acctMount, acctPath),
			)
		}
	}
	return out
}
