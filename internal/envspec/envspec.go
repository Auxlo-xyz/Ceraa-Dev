// Package envspec renders the <environment> block that rides the
// stable prompt prefix: OS, arch, CPU, RAM, disk, shell, runtimes,
// data dir, and companions, detected deterministically so the model
// does not spend turns checking its own machine.
//
// CPU and RAM report effective limits, not host totals: when a
// cgroup quota or memory cap binds this process (internal/cgroup),
// the block names the effective figure first and the host figure
// second, because the effective one is what a build or test run
// actually gets.
//
// The block is pinned per session prefix epoch by the coordinator,
// like the bond snapshot, so detection refreshes only at a fold, a
// new session, or a real change in the machine, never mid-epoch
// where it would invalidate the cached prefix. Values are rounded
// coarsely (whole GiB, tenth-core quotas) so ordinary jitter does
// not churn the bytes between epochs either.
package envspec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"ceraa/internal/cgroup"
	"ceraa/internal/paths"
	"ceraa/internal/provision"
)

// MaxChars caps the rendered block. At roughly four chars per token
// this is about 225 tokens of prefix, paid once per cache write.
const MaxChars = 900

// Options injects detection inputs for tests. The zero value reads
// the real machine.
type Options struct {
	// Root is the filesystem root for /proc and /etc reads.
	Root string
	// DataDir is reported and statfs'd for disk capacity.
	DataDir string
	// Shell overrides $SHELL detection.
	Shell string
	// Companions overrides provision.CompanionPresence.
	Companions []provision.CompanionStatus
	// Runtimes overrides runtime version probes, as name/version
	// pairs in display order.
	Runtimes [][2]string
	// Disk overrides the statfs read: total and free bytes.
	Disk func(path string) (total, free uint64, ok bool)
	// HostCPUs overrides runtime.NumCPU.
	HostCPUs int
	// GOOS and GOARCH override the build target, for tests.
	GOOS, GOARCH string
}

// Block renders the environment block for the real machine.
func Block() string { return Render(Options{}) }

// Render detects and renders one environment block. Field order is
// fixed, so identical machines render identical bytes.
func Render(opts Options) string {
	root := opts.Root
	if root == "" {
		root = "/"
	}
	goos, goarch := opts.GOOS, opts.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = paths.DataDir()
	}

	lines := []string{"<environment>"}

	osLine := goos + "/" + goarch
	if distro := distroName(root); distro != "" {
		osLine += ", " + distro
	}
	if kernel := readTrimmed(filepath.Join(root, "proc/sys/kernel/osrelease")); kernel != "" {
		osLine += ", kernel " + kernel
	}
	lines = append(lines, "You are running on "+osLine+".")

	limits := cgroup.Read(root)
	container, containerKind := detectContainer(root, limits)
	hostCPUs := opts.HostCPUs
	if hostCPUs == 0 {
		hostCPUs = runtime.NumCPU()
	}
	hostRAM := hostMemoryBytes(root)

	// Available figures first, in plain words: what this process can
	// actually use, with the host machine named separately when a
	// limit makes the two differ.
	var machine strings.Builder
	if container {
		if containerKind != "" {
			machine.WriteString("You are in a " + containerKind + " container. ")
		} else {
			machine.WriteString("You are in a container. ")
		}
	} else {
		machine.WriteString("You are running directly on the host machine, not in a container. ")
	}
	cores := fmt.Sprintf("%d cores", hostCPUs)
	if limits.CPULimited {
		cores = trimFloat(limits.CPUQuotaCores) + " cores"
	}
	machine.WriteString("You have " + cores)
	if limits.MemoryLimited {
		machine.WriteString(" and " + gib(limits.MemoryLimitBytes) + " of memory")
	} else if hostRAM > 0 {
		machine.WriteString(" and " + gib(hostRAM) + " of memory")
	}
	machine.WriteString(" available to you")
	switch {
	case limits.CPULimited && limits.MemoryLimited && hostRAM > 0:
		machine.WriteString(fmt.Sprintf("; the host machine itself has %d cores and %s", hostCPUs, gib(hostRAM)))
	case limits.CPULimited:
		machine.WriteString(fmt.Sprintf("; the host machine itself has %d cores", hostCPUs))
	case limits.MemoryLimited && hostRAM > 0:
		machine.WriteString("; the host machine itself has " + gib(hostRAM))
	case container && !limits.CPULimited && !limits.MemoryLimited:
		machine.WriteString(", with no container limit on either")
	}
	machine.WriteString(".")
	if limits.IOLimited {
		machine.WriteString(" Disk input and output are rate-limited for this process.")
	}
	lines = append(lines, machine.String())

	disk := opts.Disk
	if disk == nil {
		disk = diskCapacity
	}
	// Total only: free space churns as work runs, and a volatile value
	// in the stable prefix would invalidate the prompt cache at every
	// epoch refresh. Total capacity is effectively constant.
	if total, _, ok := disk(dataDir); ok && total > 0 {
		lines = append(lines, fmt.Sprintf("The filesystem holding your data is %s in total.", gib(total)))
	}

	shell := opts.Shell
	if shell == "" {
		shell = shellName()
	}
	runtimes := opts.Runtimes
	if runtimes == nil {
		runtimes = runtimeVersions()
	}
	var tools []string
	if shell != "" {
		tools = append(tools, "Your shell is "+shell+".")
	}
	if len(runtimes) > 0 {
		parts := make([]string, 0, len(runtimes))
		for _, rt := range runtimes {
			if rt[1] != "" {
				parts = append(parts, rt[0]+" "+rt[1])
			} else {
				parts = append(parts, rt[0])
			}
		}
		tools = append(tools, "The tools installed include "+strings.Join(parts, ", ")+".")
	}
	if len(tools) > 0 {
		lines = append(lines, strings.Join(tools, " "))
	}

	lines = append(lines, "Your data lives in "+dataDir+".")

	companions := opts.Companions
	if companions == nil {
		companions = provision.CompanionPresence()
	}
	var present, missing []string
	for _, c := range companions {
		if c.OK {
			present = append(present, c.Name)
		} else {
			missing = append(missing, c.Name)
		}
	}
	companionLine := "No helper tools are available."
	if len(present) > 0 {
		companionLine = "Helper tools available: " + strings.Join(present, ", ") + "."
	}
	if len(missing) > 0 {
		companionLine += " Not installed: " + strings.Join(missing, ", ") + "."
	}
	lines = append(lines, companionLine)

	lines = append(lines, "This was checked for this session, so there is no need to check it again unless a command tells you something different.")
	lines = append(lines, "</environment>")

	block := strings.Join(lines, "\n")
	if len(block) > MaxChars {
		// Drop the installed-tools sentence first. The cap is a
		// prefix budget, not a suggestion.
		for i, line := range lines {
			if at := strings.Index(line, " The tools installed include "); at >= 0 {
				lines[i] = line[:at+1]
				break
			}
			if strings.HasPrefix(line, "The tools installed include ") {
				lines = append(lines[:i], lines[i+1:]...)
				break
			}
		}
		block = strings.Join(lines, "\n")
	}
	if len(block) > MaxChars {
		// Cut at a word boundary, never mid-word: a half word in
		// the prefix reads as a fact the model should trust.
		cut := MaxChars - len("\n</environment>")
		if at := strings.LastIndexAny(block[:cut], " \n"); at > 0 {
			cut = at
		}
		block = strings.TrimRight(block[:cut], " \n") + "\n</environment>"
	}
	return block
}

// gib renders bytes as whole GiB, the coarsest unit that still
// plans a build. Sub-GiB limits keep one decimal so a 512 MiB cap
// does not round to zero.
func gib(n uint64) string {
	const unit = 1 << 30
	if n < unit {
		return trimFloat(float64(n)/unit) + " GiB"
	}
	return strconv.FormatUint((n+unit/2)/unit, 10) + " GiB"
}

func trimFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

func readTrimmed(path string) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

// distroName reads PRETTY_NAME from os-release, bounded so a
// verbose distro string cannot eat the block budget.
func distroName(root string) string {
	body, err := os.ReadFile(filepath.Join(root, "etc/os-release"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(body), "\n") {
		if value, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			name := strings.Trim(strings.TrimSpace(value), `"`)
			if len(name) > 40 {
				name = name[:40]
			}
			return name
		}
	}
	return ""
}

// hostMemoryBytes reads MemTotal from /proc/meminfo.
func hostMemoryBytes(root string) uint64 {
	body, err := os.ReadFile(filepath.Join(root, "proc/meminfo"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(body), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			fields := strings.Fields(rest)
			if len(fields) >= 1 {
				kb, err := strconv.ParseUint(fields[0], 10, 64)
				if err == nil {
					return kb * 1024
				}
			}
		}
	}
	return 0
}

// detectContainer reports whether this process runs in a container
// and, when a signal names the runtime, which one. Signals, in
// order: runtime marker files, the container env var, and the
// cgroup path. A finite cgroup limit alone is not proof of a
// container (systemd slices cap bare-metal services too), so it
// never decides this by itself.
func detectContainer(root string, limits cgroup.Limits) (bool, string) {
	if _, err := os.Stat(filepath.Join(root, ".dockerenv")); err == nil {
		return true, "docker"
	}
	if _, err := os.Stat(filepath.Join(root, "run/.containerenv")); err == nil {
		return true, "podman"
	}
	if kind := strings.TrimSpace(os.Getenv("container")); kind != "" {
		return true, kind
	}
	path := strings.ToLower(limits.Path)
	for _, marker := range []struct{ needle, kind string }{
		{"kubepods", "kubernetes"},
		{"docker", "docker"},
		{"containerd", "containerd"},
		{"lxc", "lxc"},
		{"podman", "podman"},
	} {
		if strings.Contains(path, marker.needle) {
			return true, marker.kind
		}
	}
	return false, ""
}

func shellName() string {
	if shell := strings.TrimSpace(os.Getenv("SHELL")); shell != "" {
		return filepath.Base(shell)
	}
	for _, candidate := range []string{"/bin/bash", "/bin/sh"} {
		if _, err := os.Stat(candidate); err == nil {
			return filepath.Base(candidate)
		}
	}
	return ""
}

// diskCapacity statfs's the volume holding path, walking up to the
// first existing ancestor (the data dir may not exist yet on a
// fresh install).
func diskCapacity(path string) (total, free uint64, ok bool) {
	for {
		var st unix.Statfs_t
		if err := unix.Statfs(path, &st); err == nil {
			total = uint64(st.Blocks) * uint64(st.Bsize)
			free = uint64(st.Bavail) * uint64(st.Bsize)
			if total == 0 {
				return 0, 0, false
			}
			if free > total {
				free = total
			}
			return total, free, true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0, 0, false
		}
		path = parent
	}
}

// runtimeVersions probes the toolchains a coding agent reaches
// for, once per process: installs do not change under a running
// daemon often enough to pay probe execs per epoch, and the epoch
// pin already bounds freshness. Order is fixed for stable bytes.
var (
	runtimesOnce  sync.Once
	runtimesCache [][2]string
)

func runtimeVersions() [][2]string {
	runtimesOnce.Do(func() {
		probes := []struct {
			name string
			args []string
		}{
			{"git", []string{"--version"}},
			{"rg", []string{"--version"}},
			{"python3", []string{"--version"}},
			{"node", []string{"--version"}},
			{"go", []string{"version"}},
			{"gcc", []string{"--version"}},
		}
		for _, probe := range probes {
			path, err := exec.LookPath(probe.name)
			if err != nil {
				continue
			}
			version := probeVersion(path, probe.args)
			runtimesCache = append(runtimesCache, [2]string{probe.name, version})
		}
		// The binary's own Go version is free and always true,
		// even where no go toolchain is installed.
		if !hasRuntime(runtimesCache, "go") {
			runtimesCache = append(runtimesCache, [2]string{"go", strings.TrimPrefix(runtime.Version(), "go") + " (binary)"})
		}
	})
	return runtimesCache
}

func hasRuntime(runtimes [][2]string, name string) bool {
	for _, rt := range runtimes {
		if rt[0] == name {
			return true
		}
	}
	return false
}

// probeVersion runs one bounded version probe and extracts the
// first dotted version from its output.
func probeVersion(path string, args []string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return ""
	}
	for _, field := range strings.FieldsFunc(string(out), func(r rune) bool {
		return !(r >= '0' && r <= '9' || r == '.')
	}) {
		if strings.Count(field, ".") >= 1 && field[0] >= '0' && field[0] <= '9' {
			return strings.Trim(field, ".")
		}
	}
	return ""
}
