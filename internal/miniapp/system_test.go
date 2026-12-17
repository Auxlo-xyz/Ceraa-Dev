package miniapp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestParseCPUStat(t *testing.T) {
	body := "cpu  100 0 50 800 50 0 0 0 0 0\ncpu0 50 0 25 400 25 0 0 0 0 0\n"
	got, ok := parseCPUStat(body)
	if !ok || got.total != 1000 || got.idle != 850 {
		t.Fatalf("parseCPUStat = %+v, %v", got, ok)
	}
	if _, ok := parseCPUStat("intr 1 2 3\n"); ok {
		t.Fatal("missing cpu line must not parse")
	}
}

func TestParseMemInfo(t *testing.T) {
	body := "MemTotal:        8000000 kB\nMemFree:          400000 kB\nMemAvailable:    1100000 kB\nBuffers:          100000 kB\nCached:           600000 kB\n"
	got, ok := parseMemInfo(body)
	if !ok {
		t.Fatal("meminfo did not parse")
	}
	if got.totalBytes != 8000000*1024 || got.freeBytes != 1100000*1024 || got.usedBytes != 6900000*1024 {
		t.Fatalf("parseMemInfo = %+v", got)
	}
}

func TestParseNetDevSkipsLoopback(t *testing.T) {
	body := "Inter-|   Receive                                                |  Transmit\n" +
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n" +
		"    lo: 999999 10 0 0 0 0 0 0 999999 10 0 0 0 0 0 0\n" +
		"  eth0: 1000000 10 0 0 0 0 0 0 200000 10 0 0 0 0 0 0\n" +
		"  wlan0: 500000 10 0 0 0 0 0 0 100000 10 0 0 0 0 0 0\n"
	got, ok := parseNetDev(body)
	if !ok || got.rx != 1500000 || got.tx != 300000 {
		t.Fatalf("parseNetDev = %+v, %v", got, ok)
	}
}

func TestSystemSampleDeltasAndBattery(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "proc/stat", "cpu  100 0 50 800 50 0 0 0 0 0\n")
	writeFixture(t, root, "proc/meminfo", "MemTotal: 8000000 kB\nMemAvailable: 1100000 kB\n")
	writeFixture(t, root, "proc/net/dev", "  eth0: 1000000 0 0 0 0 0 0 0 200000 0 0 0 0 0 0 0\n")
	writeFixture(t, root, "proc/uptime", "30120.50 200000.00\n")
	writeFixture(t, root, "sys/class/power_supply/BAT0/type", "Battery\n")
	writeFixture(t, root, "sys/class/power_supply/BAT0/capacity", "86\n")
	writeFixture(t, root, "sys/class/power_supply/BAT0/status", "Charging\n")
	writeFixture(t, root, "sys/class/power_supply/AC/type", "Mains\n")
	writeFixture(t, root, "sys/class/power_supply/AC/online", "1\n")

	now := time.Unix(1000, 0)
	s := &systemSampler{root: root, now: func() time.Time { return now }}
	first := s.sample()
	if first["available"] != true {
		t.Fatalf("first sample unavailable: %v", first)
	}
	if first["cpu_percent"] != nil {
		t.Fatalf("first sample cpu must be null, got %v", first["cpu_percent"])
	}
	batt, _ := first["battery"].(map[string]any)
	if batt == nil || batt["percent"] != 86 || batt["plugged"] != true {
		t.Fatalf("battery = %v", first["battery"])
	}

	// Two seconds later: half the new CPU time busy, 565 KB down, 11.9 KB up
	// per second in the reference screenshot's shape.
	writeFixture(t, root, "proc/stat", "cpu  300 0 150 1300 50 0 0 0 0 0\n")
	writeFixture(t, root, "proc/net/dev", "  eth0: 2130000 0 0 0 0 0 0 0 223800 0 0 0 0 0 0 0\n")
	now = now.Add(2 * time.Second)
	second := s.sample()
	if pct, _ := second["cpu_percent"].(float64); pct < 37 || pct > 38 {
		t.Fatalf("cpu percent = %v, want about 37.5", second["cpu_percent"])
	}
	net, _ := second["network"].(map[string]any)
	if net["down_bps"] != float64(565000) || net["up_bps"] != float64(11900) {
		t.Fatalf("network rates = %v", net)
	}
	if net["uptime_seconds"] != 30120.50 {
		t.Fatalf("uptime = %v", net["uptime_seconds"])
	}
}

func TestSystemSampleUnavailableWithoutProc(t *testing.T) {
	s := &systemSampler{root: t.TempDir(), now: time.Now}
	out := s.sample()
	if out["available"] != false || out["battery"] != nil {
		t.Fatalf("empty host must report unavailable with no battery: %v", out)
	}
}

func TestHandleSystemEndpoint(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "proc/meminfo", "MemTotal: 8000000 kB\nMemAvailable: 4000000 kB\n")
	srv := &Server{system: &systemSampler{root: root, now: time.Now}}
	rec := httptest.NewRecorder()
	srv.handleSystem(rec, httptest.NewRequest(http.MethodGet, "/api/system", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body struct {
		System struct {
			Available bool `json:"available"`
			Memory    struct {
				Percent float64 `json:"percent"`
			} `json:"memory"`
			Battery *struct{} `json:"battery"`
		} `json:"system"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.System.Available || body.System.Memory.Percent != 50 || body.System.Battery != nil {
		t.Fatalf("endpoint body = %s", rec.Body.String())
	}
}

// Cgroup fixtures: a sandbox slice with finite limits must report
// against the slice, not the 323 GiB host behind it.
func writeHostFixtures(t *testing.T, root string) {
	t.Helper()
	writeFixture(t, root, "proc/stat", "cpu  100 0 50 800 50 0 0 0 0 0\n")
	writeFixture(t, root, "proc/meminfo", "MemTotal: 338899712 kB\nMemAvailable: 115343360 kB\n")
	writeFixture(t, root, "proc/net/dev", "  eth0: 1000000 0 0 0 0 0 0 0 200000 0 0 0 0 0 0 0\n")
	writeFixture(t, root, "proc/uptime", "9068400.00 200000.00\n")
}

func TestSystemSampleCgroupV2Limits(t *testing.T) {
	root := t.TempDir()
	writeHostFixtures(t, root)
	writeFixture(t, root, "proc/self/cgroup", "0::/sandbox/ceraa\n")
	writeFixture(t, root, "proc/self/mountinfo",
		"36 25 0:32 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:9 - cgroup2 cgroup rw,nsdelegate\n")
	const gib = 1073741824
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/memory.max", "6442450944\n") // 6 GiB
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/memory.current", "3435973837\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/cpu.max", "150000 100000\n") // 1.5 cores
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/cpu.stat", "usage_usec 1000000\nuser_usec 600000\n")

	now := time.Unix(2000, 0)
	s := &systemSampler{root: root, now: func() time.Time { return now }}
	first := s.sample()
	if first["scope"] != "cgroup" || first["cpu_source"] != "cgroup" {
		t.Fatalf("scope = %v cpu_source = %v", first["scope"], first["cpu_source"])
	}
	if first["cpu_percent"] != nil {
		t.Fatalf("first cgroup cpu must be null, got %v", first["cpu_percent"])
	}
	mem, _ := first["memory"].(map[string]any)
	if mem["source"] != "cgroup" || mem["total_bytes"] != uint64(6*gib) {
		t.Fatalf("memory = %v, want 6 GiB cgroup limit", mem)
	}
	if pct, _ := mem["percent"].(float64); pct < 53 || pct > 54 {
		t.Fatalf("memory percent = %v, want about 53.3", mem["percent"])
	}

	// Two seconds later the slice burned 1.5 CPU-seconds: half its
	// 1.5-core quota over the window.
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/cpu.stat", "usage_usec 2500000\n")
	now = now.Add(2 * time.Second)
	second := s.sample()
	if pct, _ := second["cpu_percent"].(float64); pct < 49.9 || pct > 50.1 {
		t.Fatalf("cgroup cpu percent = %v, want 50 of quota", second["cpu_percent"])
	}
	if second["cpu_quota_cores"] != 1.5 {
		t.Fatalf("quota = %v, want 1.5", second["cpu_quota_cores"])
	}
}

func TestSystemSampleCgroupUnlimitedFallsBackToHost(t *testing.T) {
	root := t.TempDir()
	writeHostFixtures(t, root)
	writeFixture(t, root, "proc/self/cgroup", "0::/sandbox/ceraa\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/memory.max", "max\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/memory.current", "3435973837\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/cpu.max", "max 100000\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/cpu.stat", "usage_usec 1000000\n")

	s := &systemSampler{root: root, now: time.Now}
	out := s.sample()
	if out["scope"] != "host" || out["cpu_source"] != "host" {
		t.Fatalf("unlimited cgroup must fall back to host: %v", out)
	}
	mem, _ := out["memory"].(map[string]any)
	if mem["source"] != "host" || mem["total_bytes"] != uint64(338899712*1024) {
		t.Fatalf("memory = %v, want host total", mem)
	}
}

func TestSystemSampleCgroupNestedAncestorTighter(t *testing.T) {
	root := t.TempDir()
	writeHostFixtures(t, root)
	writeFixture(t, root, "proc/self/cgroup", "0::/sandbox/ceraa/worker\n")
	// Own limit is generous, the parent slice binds: usage must be the
	// parent aggregate, not this leaf's own current.
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/worker/memory.max", "17179869184\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/worker/memory.current", "1073741824\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/memory.max", "4294967296\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/memory.current", "3221225472\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/worker/cpu.max", "400000 100000\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/worker/cpu.stat", "usage_usec 500000\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/cpu.max", "100000 100000\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/cpu.stat", "usage_usec 9000000\n")

	s := &systemSampler{root: root, now: time.Now}
	out := s.sample()
	mem, _ := out["memory"].(map[string]any)
	if mem["total_bytes"] != uint64(4294967296) || mem["used_bytes"] != uint64(3221225472) {
		t.Fatalf("memory = %v, want parent 4 GiB limit with parent usage", mem)
	}
	if out["cpu_quota_cores"] != 1.0 {
		t.Fatalf("quota = %v, want parent 1 core", out["cpu_quota_cores"])
	}
}

func TestSystemSampleCgroupV1Limits(t *testing.T) {
	root := t.TempDir()
	writeHostFixtures(t, root)
	writeFixture(t, root, "proc/self/cgroup",
		"5:memory:/docker/abc\n4:cpu,cpuacct:/docker/abc\n0::/init.scope\n")
	writeFixture(t, root, "proc/self/mountinfo",
		"40 25 0:35 / /sys/fs/cgroup/memory rw shared:9 - cgroup cgroup rw,memory\n"+
			"41 25 0:36 / /sys/fs/cgroup/cpu rw shared:10 - cgroup cgroup rw,cpu,cpuacct\n")
	writeFixture(t, root, "sys/fs/cgroup/memory/docker/abc/memory.limit_in_bytes", "2147483648\n")
	writeFixture(t, root, "sys/fs/cgroup/memory/docker/abc/memory.usage_in_bytes", "1073741824\n")
	writeFixture(t, root, "sys/fs/cgroup/cpu/docker/abc/cpu.cfs_quota_us", "50000\n")
	writeFixture(t, root, "sys/fs/cgroup/cpu/docker/abc/cpu.cfs_period_us", "100000\n")
	writeFixture(t, root, "sys/fs/cgroup/cpu/docker/abc/cpuacct.usage", "1000000000\n")

	now := time.Unix(3000, 0)
	s := &systemSampler{root: root, now: func() time.Time { return now }}
	first := s.sample()
	mem, _ := first["memory"].(map[string]any)
	if first["scope"] != "cgroup" || mem["total_bytes"] != uint64(2147483648) || mem["percent"] != 50.0 {
		t.Fatalf("v1 memory = %v scope = %v", mem, first["scope"])
	}
	// One second later, 0.25 CPU-seconds burned against a 0.5-core quota.
	writeFixture(t, root, "sys/fs/cgroup/cpu/docker/abc/cpuacct.usage", "1250000000\n")
	now = now.Add(time.Second)
	second := s.sample()
	if pct, _ := second["cpu_percent"].(float64); pct < 49.9 || pct > 50.1 {
		t.Fatalf("v1 cpu percent = %v, want 50 of quota", second["cpu_percent"])
	}
}

func TestSystemSampleStorageQuotaAndIOCapped(t *testing.T) {
	root := t.TempDir()
	writeHostFixtures(t, root)
	writeFixture(t, root, "proc/self/cgroup", "0::/sandbox/ceraa\n")
	writeFixture(t, root, "proc/self/mountinfo",
		"36 25 0:32 / /sys/fs/cgroup rw shared:9 - cgroup2 cgroup rw\n"+
			"50 25 0:40 / /data rw,relatime shared:20 - xfs /dev/sda1 rw,prjquota\n")
	writeFixture(t, root, "sys/fs/cgroup/sandbox/ceraa/io.max", "8:0 rbps=max wbps=10485760 riops=max wiops=max\n")
	const gib = 1073741824
	s := &systemSampler{root: root, now: time.Now, storagePath: "/data/ceraa",
		statfs: func(string) (storageInfo, bool) {
			return storageInfo{totalBytes: 20 * gib, usedBytes: 9 * gib, freeBytes: 11 * gib}, true
		}}
	out := s.sample()
	store, _ := out["storage"].(map[string]any)
	if store == nil || store["percent"] != 45.0 || store["source"] != "quota" || store["io_limited"] != true {
		t.Fatalf("storage = %v, want 45%% quota io capped", store)
	}
	if store["total_bytes"] != uint64(20*gib) || store["free_bytes"] != uint64(11*gib) {
		t.Fatalf("storage bytes = %v", store)
	}
}

func TestSystemSampleStorageOverlayAndAbsent(t *testing.T) {
	root := t.TempDir()
	writeHostFixtures(t, root)
	writeFixture(t, root, "proc/self/mountinfo",
		"50 25 0:40 / / rw,relatime shared:20 - overlay overlay rw,lowerdir=/lower,upperdir=/upper\n")
	s := &systemSampler{root: root, now: time.Now, storagePath: "/home/user/.config/ceraa",
		statfs: func(string) (storageInfo, bool) {
			return storageInfo{totalBytes: 100, usedBytes: 7, freeBytes: 93}, true
		}}
	store, _ := s.sample()["storage"].(map[string]any)
	if store["source"] != "overlay" || store["io_limited"] != false {
		t.Fatalf("storage = %v, want overlay source, no io cap", store)
	}
	// No storage path configured: the card is absent, never invented.
	bare := &systemSampler{root: root, now: time.Now}
	if _, present := bare.sample()["storage"]; present {
		t.Fatal("storage must be absent without a data path")
	}
}

func TestStatfsStorageRealVolume(t *testing.T) {
	got, ok := statfsStorage(t.TempDir())
	if !ok || got.totalBytes == 0 || got.usedBytes+got.freeBytes != got.totalBytes {
		t.Fatalf("statfsStorage = %+v, %v", got, ok)
	}
	// A not-yet-created data directory resolves through its parent.
	if _, ok := statfsStorage(filepath.Join(t.TempDir(), "nope", "ceraa")); !ok {
		t.Fatal("statfsStorage must walk up to an existing ancestor")
	}
}
