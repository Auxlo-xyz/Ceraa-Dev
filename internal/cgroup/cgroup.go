// Package cgroup reads the finite resource limits that actually bind
// this process. Inside a container or sandbox the host totals from
// /proc describe the whole machine, not the slice the daemon may use,
// so every surface that reports capacity (Mini App metrics, the
// environment block in the prompt prefix) reads limits from here
// instead of re-deriving them.
//
// The limit that binds is the tightest one on the path from this
// process's cgroup up to the mount root, and usage is read at that
// same level, because an ancestor limit covers the whole subtree.
// Unlimited (memory.max "max", cpu.max "max", the v1 sentinel) is
// reported as no limit, and callers fall back to host numbers.
package cgroup

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Limits is the effective cgroup ceiling for this process. A false
// Limited flag means no finite cap was found on that axis.
type Limits struct {
	MemoryLimitBytes uint64
	MemoryUsedBytes  uint64
	MemoryLimited    bool
	CPUQuotaCores    float64
	CPUUsageUsec     uint64
	CPULimited       bool
	// IOLimited reports a finite IO rate cap. It throttles speed,
	// never capacity.
	IOLimited bool
	// Path is the process's unified (v2) cgroup path, "" when the
	// kernel exposes none. Container runtimes name it (docker,
	// kubepods, containerd, lxc), which callers use as one
	// container signal among several.
	Path string
}

type mount struct {
	root        string // path within the cgroup filesystem that is mounted
	mountpoint  string
	fstype      string
	controllers map[string]bool
}

// UnescapeMountPath reverses the octal escapes mountinfo uses for
// spaces and friends in paths.
func UnescapeMountPath(s string) string {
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
func parseMountInfo(body string) []mount {
	var out []mount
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
		m := mount{
			root:        UnescapeMountPath(fields[3]),
			mountpoint:  UnescapeMountPath(fields[4]),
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

// parseSelfCgroup reads /proc/self/cgroup: the unified v2 path and
// the per-controller v1 paths.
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

// dirsFor maps the process's cgroup path through a mount and lists
// the directories to inspect, deepest first, up to the mountpoint.
// root is the filesystem root ("/" in production, a fixture in
// tests).
func dirsFor(root string, m mount, ownPath string) []string {
	base := filepath.Join(root, m.mountpoint)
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

func ioLimitedV2(dirs []string) bool {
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

func ioLimitedV1(dirs []string) bool {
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

// memoryV2 finds the tightest finite memory.max on the path.
func memoryV2(dirs []string) (limit, used uint64, ok bool) {
	for _, dir := range dirs {
		body, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err != nil {
			continue
		}
		raw := strings.TrimSpace(string(body))
		if raw == "max" {
			continue
		}
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || n == 0 || (ok && n >= limit) {
			continue
		}
		u, read := readUintFile(filepath.Join(dir, "memory.current"))
		if !read {
			continue
		}
		limit, used, ok = n, u, true
	}
	return limit, used, ok
}

// memoryV1 is the same walk over memory.limit_in_bytes. The kernel
// reports a near-2^63 sentinel for no limit.
func memoryV1(dirs []string) (limit, used uint64, ok bool) {
	for _, dir := range dirs {
		n, read := readUintFile(filepath.Join(dir, "memory.limit_in_bytes"))
		if !read || n == 0 || n >= 1<<60 || (ok && n >= limit) {
			continue
		}
		u, read := readUintFile(filepath.Join(dir, "memory.usage_in_bytes"))
		if !read {
			continue
		}
		limit, used, ok = n, u, true
	}
	return limit, used, ok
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

// cpuV2 finds the tightest finite cpu.max quota on the path and the
// usage counter at that same level.
func cpuV2(dirs []string) (usageUsec uint64, quota float64, ok bool) {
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

// cpuV1 pairs the cpu controller quota with cpuacct usage at the
// matching depth. A quota of -1 means unlimited.
func cpuV1(cpuDirs, acctDirs []string) (usageUsec uint64, quota float64, ok bool) {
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

// Read gathers the finite cgroup limits binding this process, v2
// first with v1 controllers consulted where v2 has no finite limit
// (hybrid mounts split controllers between the two). root is the
// filesystem root: "/" in production, a fixture tree in tests.
func Read(root string) Limits {
	var out Limits
	selfBody, err := os.ReadFile(filepath.Join(root, "proc/self/cgroup"))
	if err != nil {
		return out
	}
	v2Path, v1Paths := parseSelfCgroup(string(selfBody))
	out.Path = v2Path
	var mounts []mount
	if body, err := os.ReadFile(filepath.Join(root, "proc/self/mountinfo")); err == nil {
		mounts = parseMountInfo(string(body))
	}
	findMount := func(fstype, controller string) (mount, bool) {
		for _, m := range mounts {
			if m.fstype != fstype {
				continue
			}
			if controller == "" || m.controllers[controller] {
				return m, true
			}
		}
		return mount{}, false
	}

	if v2Path != "" {
		m, found := findMount("cgroup2", "")
		if !found {
			m = mount{root: "/", mountpoint: "/sys/fs/cgroup", fstype: "cgroup2"}
		}
		dirs := dirsFor(root, m, v2Path)
		out.MemoryLimitBytes, out.MemoryUsedBytes, out.MemoryLimited = memoryV2(dirs)
		out.CPUUsageUsec, out.CPUQuotaCores, out.CPULimited = cpuV2(dirs)
		out.IOLimited = ioLimitedV2(dirs)
	}
	if !out.IOLimited {
		if path, has := v1Paths["blkio"]; has {
			m, found := findMount("cgroup", "blkio")
			if !found {
				m = mount{root: "/", mountpoint: "/sys/fs/cgroup/blkio", fstype: "cgroup"}
			}
			out.IOLimited = ioLimitedV1(dirsFor(root, m, path))
		}
	}
	if !out.MemoryLimited {
		if path, has := v1Paths["memory"]; has {
			m, found := findMount("cgroup", "memory")
			if !found {
				m = mount{root: "/", mountpoint: "/sys/fs/cgroup/memory", fstype: "cgroup"}
			}
			out.MemoryLimitBytes, out.MemoryUsedBytes, out.MemoryLimited = memoryV1(dirsFor(root, m, path))
		}
	}
	if !out.CPULimited {
		cpuPath, hasCPU := v1Paths["cpu"]
		acctPath, hasAcct := v1Paths["cpuacct"]
		if hasCPU && hasAcct {
			cpuMount, found := findMount("cgroup", "cpu")
			if !found {
				cpuMount = mount{root: "/", mountpoint: "/sys/fs/cgroup/cpu", fstype: "cgroup"}
			}
			acctMount, found := findMount("cgroup", "cpuacct")
			if !found {
				acctMount = mount{root: "/", mountpoint: "/sys/fs/cgroup/cpuacct", fstype: "cgroup"}
			}
			out.CPUUsageUsec, out.CPUQuotaCores, out.CPULimited = cpuV1(
				dirsFor(root, cpuMount, cpuPath),
				dirsFor(root, acctMount, acctPath),
			)
		}
	}
	return out
}
