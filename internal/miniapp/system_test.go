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
