package envspec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/provision"
)

func writeFixture(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A container slice: cpu.max caps at 1.5 cores, memory.max at 6 GiB,
// host has 8 cores and about 7.8 GiB. The block must lead with the
// effective limits, because those are what a build actually gets.
func TestRenderEffectiveCgroupLimits(t *testing.T) {
	t.Setenv("container", "")
	root := t.TempDir()
	writeFixture(t, root, "etc/os-release", "PRETTY_NAME=\"Ubuntu 24.04 LTS\"\n")
	writeFixture(t, root, "proc/sys/kernel/osrelease", "6.8.0-31-generic\n")
	writeFixture(t, root, "proc/meminfo", "MemTotal:        8178892 kB\nMemAvailable:    1000000 kB\n")
	writeFixture(t, root, "proc/self/cgroup", "0::/docker/abc123\n")
	writeFixture(t, root, "proc/self/mountinfo",
		"36 25 0:32 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	writeFixture(t, root, "sys/fs/cgroup/docker/abc123/cpu.max", "150000 100000\n")
	writeFixture(t, root, "sys/fs/cgroup/docker/abc123/cpu.stat", "usage_usec 12345\n")
	writeFixture(t, root, "sys/fs/cgroup/docker/abc123/memory.max", "6442450944\n")
	writeFixture(t, root, "sys/fs/cgroup/docker/abc123/memory.current", "1073741824\n")
	writeFixture(t, root, ".dockerenv", "")

	block := Render(Options{
		Root:     root,
		DataDir:  "/home/user/.config/ceraa",
		Shell:    "bash",
		HostCPUs: 8,
		GOOS:     "linux",
		GOARCH:   "amd64",
		Disk: func(string) (uint64, uint64, bool) {
			return 200 << 30, 141 << 30, true
		},
		Runtimes: [][2]string{{"git", "2.43.0"}, {"python3", "3.12.3"}},
		Companions: []provision.CompanionStatus{
			{Name: "ocellus", OK: true},
			{Name: "anomis", OK: true},
			{Name: "memrie", OK: false},
			{Name: "faze-cdylib", OK: true, Library: true},
		},
	})

	for _, want := range []string{
		"You are running on linux/amd64, Ubuntu 24.04 LTS, kernel 6.8.0-31-generic.",
		"You are in a docker container. You have 1.5 cores and 6 GiB of memory available to you; the host machine itself has 8 cores and 8 GiB.",
		"The filesystem holding your data is 200 GiB in total.",
		"Your shell is bash. The tools installed include git 2.43.0, python3 3.12.3.",
		"Your data lives in /home/user/.config/ceraa.",
		"Helper tools available: ocellus, anomis, faze-cdylib. Not installed: memrie.",
		"This was checked for this session,",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
	if len(block) > MaxChars {
		t.Errorf("block %d chars over cap %d:\n%s", len(block), MaxChars, block)
	}
	// Deterministic: same inputs, same bytes.
	again := Render(Options{
		Root: root, DataDir: "/home/user/.config/ceraa", Shell: "bash",
		HostCPUs: 8, GOOS: "linux", GOARCH: "amd64",
		// Free space differs wildly: it is volatile, must not appear,
		// and must not change a single byte of the cached prefix.
		Disk:       func(string) (uint64, uint64, bool) { return 200 << 30, 3 << 30, true },
		Runtimes:   [][2]string{{"git", "2.43.0"}, {"python3", "3.12.3"}},
		Companions: []provision.CompanionStatus{{Name: "ocellus", OK: true}, {Name: "anomis", OK: true}, {Name: "memrie"}, {Name: "faze-cdylib", OK: true, Library: true}},
	})
	if again != block {
		t.Errorf("render not deterministic:\n%s\n---\n%s", block, again)
	}
	if strings.Contains(block, "free") {
		t.Errorf("volatile free space leaked into stable prefix:\n%s", block)
	}
}

// Bare metal: no container markers, cgroup limits unlimited. Host
// figures stand, labelled as uncapped so the model does not assume
// a slice it does not have.
func TestRenderHostNoLimits(t *testing.T) {
	t.Setenv("container", "")
	root := t.TempDir()
	writeFixture(t, root, "proc/meminfo", "MemTotal:       16384000 kB\n")
	writeFixture(t, root, "proc/self/cgroup", "0::/user.slice/user-1000.slice\n")
	writeFixture(t, root, "proc/self/mountinfo",
		"36 25 0:32 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	writeFixture(t, root, "sys/fs/cgroup/user.slice/user-1000.slice/cpu.max", "max 100000\n")
	writeFixture(t, root, "sys/fs/cgroup/user.slice/user-1000.slice/memory.max", "max\n")

	block := Render(Options{
		Root: root, DataDir: "/data", Shell: "zsh", HostCPUs: 4,
		GOOS: "linux", GOARCH: "arm64",
		Disk:       func(string) (uint64, uint64, bool) { return 0, 0, false },
		Runtimes:   [][2]string{},
		Companions: []provision.CompanionStatus{},
	})
	for _, want := range []string{
		"You are running directly on the host machine, not in a container. You have 4 cores and 16 GiB of memory available to you.",
		"No helper tools are available.",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "effective") || strings.Contains(block, "cgroup") {
		t.Errorf("unlimited host must not claim effective limits:\n%s", block)
	}
}

// An ancestor limit tighter than the leaf binds: the walk must not
// stop at the process's own cgroup.
func TestRenderAncestorLimitBinds(t *testing.T) {
	t.Setenv("container", "")
	root := t.TempDir()
	writeFixture(t, root, "proc/self/cgroup", "0::/kubepods/burstable/pod123/container456\n")
	writeFixture(t, root, "proc/self/mountinfo",
		"36 25 0:32 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	leaf := "sys/fs/cgroup/kubepods/burstable/pod123/container456"
	writeFixture(t, root, leaf+"/cpu.max", "400000 100000\n")
	writeFixture(t, root, leaf+"/cpu.stat", "usage_usec 1\n")
	writeFixture(t, root, leaf+"/memory.max", "max\n")
	writeFixture(t, root, "sys/fs/cgroup/kubepods/cpu.max", "50000 100000\n")
	writeFixture(t, root, "sys/fs/cgroup/kubepods/cpu.stat", "usage_usec 1\n")
	writeFixture(t, root, "sys/fs/cgroup/kubepods/memory.max", "2147483648\n")
	writeFixture(t, root, "sys/fs/cgroup/kubepods/memory.current", "1048576\n")

	block := Render(Options{
		Root: root, DataDir: "/data", Shell: "sh", HostCPUs: 16,
		GOOS: "linux", GOARCH: "amd64",
		Disk:       func(string) (uint64, uint64, bool) { return 0, 0, false },
		Runtimes:   [][2]string{},
		Companions: []provision.CompanionStatus{},
	})
	for _, want := range []string{
		"You are in a kubernetes container. You have 0.5 cores and 2 GiB of memory available to you; the host machine itself has 16 cores.",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
}

func TestRenderCapEnforced(t *testing.T) {
	t.Setenv("container", "")
	root := t.TempDir()
	var runtimes [][2]string
	for i := 0; i < 40; i++ {
		runtimes = append(runtimes, [2]string{"tool-with-a-long-name", "1.2.3"})
	}
	block := Render(Options{
		Root:     root,
		DataDir:  "/" + strings.Repeat("very-long-path-segment/", 20),
		Shell:    "bash",
		HostCPUs: 8,
		Runtimes: runtimes,
	})
	if len(block) > MaxChars {
		t.Errorf("block %d chars over cap %d:\n%s", len(block), MaxChars, block)
	}
	if !strings.HasSuffix(block, "</environment>") {
		t.Errorf("capped block lost its closing tag:\n%s", block)
	}
	if strings.Contains(block, "tool-with-a-long-name") {
		t.Errorf("capped block kept the installed-tools sentence it should drop first:\n%s", block)
	}
	if body := strings.TrimSuffix(block, "\n</environment>"); strings.HasSuffix(body, "very-long-path-segmen") || strings.Contains(body, "very-long-path-segment/very-long-path-segmen\n") {
		t.Errorf("capped block was cut mid-word:\n%s", block)
	}
}
