package miniapp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const fakeOrigin = "https://miniapp.testid123.opentunnel.xyz"

// fakeClient writes a stand-in for the tunnel client. It is a shell script so
// that the tests below drive the real seam: a process started with the
// isolated environment, its output read from both streams, and an origin
// parsed out of a line the way the real client prints one.
func fakeClient(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	path := filepath.Join(t.TempDir(), "opentunnel")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write stand-in: %v", err)
	}
	return path
}

// fakeOpentunnel is a stand-in that behaves like the real client where it
// matters here: route add prints the stable origin and brings the service
// up, status reports the service state, and down disconnects while the state
// (and so the origin) persists. Its state lives under XDG_STATE_HOME, which
// is also how the tests prove the environment really is isolated.
func fakeOpentunnel(t *testing.T) string {
	t.Helper()
	return fakeClient(t, `
mkdir -p "$XDG_STATE_HOME"
printf '%s\n' "$*" >> "$XDG_STATE_HOME/fake-calls"
printf 'HOME=%s\nXDG_CONFIG_HOME=%s\nXDG_DATA_HOME=%s\nXDG_STATE_HOME=%s\n' \
  "$HOME" "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "$XDG_STATE_HOME" >> "$XDG_STATE_HOME/fake-env"
state="$XDG_STATE_HOME/fake-service"
case "$*" in
  *"--version"*)
    echo "opentunnel 0.7.0"
    ;;
  *"route add"*)
    printf 'connected\n' > "$state"
    echo "`+fakeOrigin+`"
    ;;
  *"status"*)
    if [ -f "$state" ]; then
      echo "Service: $(cat "$state")"
    else
      echo "Service: stopped"
    fi
    ;;
  *"down"*)
    printf 'stopped\n' > "$state"
    echo "disconnected"
    ;;
  *)
    echo "unknown command: $*" >&2
    exit 2
    ;;
esac
`)
}

// isolateTunnel points the data directory at a fresh folder, so the tunnel
// state a test creates is its own.
func isolateTunnel(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	return home
}

func fakeCalls(t *testing.T, home string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, "opentunnel", "state", "fake-calls"))
	if err != nil {
		t.Fatalf("read fake calls: %v", err)
	}
	return string(raw)
}

// quietTunnel turns the log line a failure would write into a recording, so a
// test can assert what was said instead of only that something was.
func quietTunnel(t *testing.T) *[]string {
	t.Helper()
	var said []string
	previousWarn := warn
	warn = func(message string) { said = append(said, message) }
	t.Cleanup(func() { warn = previousWarn })
	return &said
}

func TestTunnelReadsTheOriginTheClientAnnounces(t *testing.T) {
	home := isolateTunnel(t)
	client := fakeOpentunnel(t)
	tunnel, err := startTunnel(context.Background(), client, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("startTunnel: %v", err)
	}
	defer tunnel.Close()

	if got := tunnel.Origin(); got != fakeOrigin {
		t.Fatalf("origin = %q, want %q", got, fakeOrigin)
	}
	// The route asked for is the miniapp route on the ceraa profile, aimed at
	// the loopback target with no scheme on it.
	calls := fakeCalls(t, home)
	if !strings.Contains(calls, "--profile ceraa route add --name miniapp 127.0.0.1:8787") {
		t.Errorf("calls = %q, want the profile route add for the loopback target", calls)
	}
	// The origin is persisted beside the identity, for doctor and later boots.
	if got := recordedTunnelOrigin(); got != fakeOrigin {
		t.Errorf("recorded origin = %q, want %q", got, fakeOrigin)
	}
	raw, err := os.ReadFile(filepath.Join(home, "opentunnel", "origin"))
	if err != nil {
		t.Fatalf("read origin file: %v", err)
	}
	if strings.TrimSpace(string(raw)) != fakeOrigin {
		t.Errorf("origin file = %q, want %q", raw, fakeOrigin)
	}
}

// The client's state must land inside Ceraa's data directory, in directories
// only the owner can read, never in the operator's real home where it would
// adopt or disturb a profile Ceraa did not create.
func TestTunnelStateIsIsolatedAndPrivate(t *testing.T) {
	home := isolateTunnel(t)
	client := fakeOpentunnel(t)
	tunnel, err := startTunnel(context.Background(), client, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("startTunnel: %v", err)
	}
	defer tunnel.Close()

	root := filepath.Join(home, "opentunnel")
	for _, dir := range []string{root, filepath.Join(root, "home"), filepath.Join(root, "config"),
		filepath.Join(root, "data"), filepath.Join(root, "state"), filepath.Join(root, "cache")} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %v, want 0700 around identity material", dir, info.Mode().Perm())
		}
	}
	envRaw, err := os.ReadFile(filepath.Join(root, "state", "fake-env"))
	if err != nil {
		t.Fatalf("read fake env: %v", err)
	}
	env := string(envRaw)
	for _, want := range []string{
		"HOME=" + filepath.Join(root, "home"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
		"XDG_DATA_HOME=" + filepath.Join(root, "data"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"),
	} {
		if !strings.Contains(env, want) {
			t.Errorf("client env missing %q:\n%s", want, env)
		}
	}
}

// A client that fails rather than announces must say so, and the reason has
// to reach the log. The answer a caller is handed is one sentence, so the
// lines behind it are the part that would otherwise be lost.
func TestTunnelReportsAClientThatExitsWithoutAnnouncing(t *testing.T) {
	isolateTunnel(t)
	said := quietTunnel(t)
	client := fakeClient(t, `echo 'certificate request refused' >&2
exit 3
`)
	if _, err := startTunnel(context.Background(), client, "http://127.0.0.1:8787"); err == nil {
		t.Fatal("startTunnel succeeded for a client that never announced an address")
	}
	joined := strings.Join(*said, "\n")
	if !strings.Contains(joined, "certificate request refused") {
		t.Fatalf("logged %q, want the client's own reason for failing", joined)
	}
}

// The override has to win, or a test pointing the seam at a script would
// download the real client instead, and an operator who named a binary would
// have their decision overruled by a fetch they did not ask for.
func TestTheTunnelOverrideBeatsProvisioning(t *testing.T) {
	t.Setenv("CERAA_OPENTUNNEL", "/definitely/not/a/client")
	command, provisioning := tunnelCommand()
	if command != "/definitely/not/a/client" {
		t.Errorf("command = %q, want the override", command)
	}
	if provisioning != "" {
		t.Errorf("provisioning = %q, want nothing reported when an override was given", provisioning)
	}
}

// A client that could not be provisioned is the common case on a machine
// that has never shared a tunnel and has no network, and the reply costs a
// round trip if it does not say what to do about it.
func TestStartTunnelReportsWhyThereIsNoClient(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	if err := server.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer server.Close()

	previous := resolveTunnelClient
	resolveTunnelClient = func() (string, string) {
		return "", "could not provision opentunnel (404); install it yourself or set CERAA_OPENTUNNEL"
	}
	t.Cleanup(func() { resolveTunnelClient = previous })

	_, err := server.StartTunnel()
	if err == nil {
		t.Fatal("StartTunnel succeeded with no client to run")
	}
	if !strings.Contains(err.Error(), "CERAA_OPENTUNNEL") {
		t.Errorf("err = %q, want it to name the setting that fills the gap", err)
	}
}

// Close runs down, exactly once, and the next start comes back to the same
// stable origin because the identity and route persist.
func TestTunnelCloseRunsDownAndRestartKeepsTheOrigin(t *testing.T) {
	home := isolateTunnel(t)
	client := fakeOpentunnel(t)
	tunnel, err := startTunnel(context.Background(), client, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("startTunnel: %v", err)
	}
	if tunnel.Gone() {
		t.Fatal("a connected tunnel reports itself gone")
	}

	tunnel.Close()
	tunnel.Close()
	if !tunnel.Gone() {
		t.Error("a closed tunnel does not report itself gone")
	}
	calls := fakeCalls(t, home)
	if got := strings.Count(calls, "--profile ceraa down"); got != 1 {
		t.Errorf("down ran %d times, want exactly once:\n%s", got, calls)
	}

	again, err := startTunnel(context.Background(), client, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("restart startTunnel: %v", err)
	}
	defer again.Close()
	if again.Origin() != fakeOrigin {
		t.Errorf("origin after restart = %q, want the stable %q", again.Origin(), fakeOrigin)
	}
	if again.Gone() {
		t.Error("the restarted tunnel reports itself gone")
	}
}

// Gone reads the service state: connected and connecting are alive, stopped
// is gone. The origin keeps resolving either way, so this read is the only
// thing standing between the watchdog and a button that answers nothing.
func TestAGoneTunnelReportsItselfGone(t *testing.T) {
	home := isolateTunnel(t)
	client := fakeOpentunnel(t)
	tunnel, err := startTunnel(context.Background(), client, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("startTunnel: %v", err)
	}
	defer tunnel.Close()

	statePath := filepath.Join(home, "opentunnel", "state", "fake-service")
	for state, wantGone := range map[string]bool{
		"connected":  false,
		"connecting": false,
		"stopped":    true,
	} {
		if err := os.WriteFile(statePath, []byte(state+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := tunnel.Gone(); got != wantGone {
			t.Errorf("Gone() with service %q = %v, want %v", state, got, wantGone)
		}
	}
}

// A surface that has been shut down must refuse rather than advertise a port
// it stopped accepting on. Its fields all still read back after close, so
// nothing else catches this.
func TestStartTunnelRefusesAfterTheSurfaceIsClosed(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	if err := server.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := server.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := server.StartTunnel(); err == nil {
		t.Fatal("StartTunnel succeeded on a surface that has been closed")
	}
}

// StartTunnel is the only thing that creates a tunnel, so the endpoint and
// the chat command both read the same value off it. This asserts they agree,
// and that a surface nobody has shared reports the absence rather than a
// guess.
func TestTheTunnelEndpointReportsWhatStartTunnelAdvertised(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)

	read := func() string {
		t.Helper()
		rec := do(t, server.Handler(), http.MethodGet, "/api/tunnel", initData)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/tunnel = %d, want 200", rec.Code)
		}
		var body struct {
			URL string `json:"url"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body.URL
	}

	if got := read(); got != "" {
		t.Fatalf("url = %q, want empty before anything has been shared", got)
	}
	if got := server.TunnelAddress(); got != "" {
		t.Fatalf("TunnelAddress() = %q, want empty before anything has been shared", got)
	}

	server.tunnel = &Tunnel{origin: fakeOrigin}
	if got := read(); got != fakeOrigin {
		t.Fatalf("url = %q, want %q", got, fakeOrigin)
	}
	if got := server.TunnelAddress(); got != fakeOrigin {
		t.Fatalf("TunnelAddress() = %q, want %q", got, fakeOrigin)
	}
}

// The endpoint carries the same admission gate as everything else on the
// surface. An address that tells a stranger where the page is, is a leak of
// exactly the kind the Handler exists to prevent.
func TestTheTunnelEndpointIsNotOpenToTheMachine(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/tunnel", nil)
	req.Host = "127.0.0.1:8787"
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/tunnel without a payload = %d, want 401", rec.Code)
	}
}

func TestTunnelOriginFrom(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{fakeOrigin, fakeOrigin},
		{"route miniapp is live at " + fakeOrigin + " now", fakeOrigin},
		// A path on the end reduces to the origin.
		{"ERR request failed dest=" + fakeOrigin + "/events", fakeOrigin},
		// Another address the client prints is not the surface's address.
		{"see https://opentunnel.xyz/docs for help", ""},
		{"https://other.testid123.opentunnel.xyz", ""},
		{"https://miniapp.opentunnel.xyz", ""},
		{"https://miniapp.testid123.example.xyz", ""},
		{"https://miniapp..opentunnel.xyz", ""},
		{"https://miniapp.-bad-.opentunnel.xyz", ""},
		{"https://miniapp.test_id.opentunnel.xyz", ""},
		{"only http://miniapp.testid123.opentunnel.xyz", ""},
		{"", ""},
		{"   ", ""},
	} {
		if got := tunnelOriginFrom(tc.line); got != tc.want {
			t.Errorf("tunnelOriginFrom(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestTunnelEnabledIsOnUnlessExplicitlyOff(t *testing.T) {
	for value, want := range map[string]bool{
		"":         true,
		"on":       true,
		"YES":      true,
		"True":     true,
		"1":        true,
		"no":       false,
		"off":      false,
		"0":        false,
		"disabled": false,
		// Unrecognised is a yes now, for the reason given in Enabled.
		"oui": true,
	} {
		t.Setenv("CERAA_MINIAPP_TUNNEL", value)
		if got := TunnelEnabled(); got != want {
			t.Errorf("TunnelEnabled() with %q = %v, want %v", value, got, want)
		}
	}
}

// EnsureTunnel replaces a tunnel whose service stopped, and the replacement
// answers at the same stable origin. StartTunnel alone hands back the
// recorded origin without checking, which is the trap EnsureTunnel exists
// for.
func TestEnsureTunnelReplacesAStoppedClient(t *testing.T) {
	home := isolateTunnel(t)
	client := fakeOpentunnel(t)
	srv, _, _ := newFixture(t, testUser)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	stopped, err := startTunnel(context.Background(), client, srv.Address())
	if err != nil {
		t.Fatalf("startTunnel: %v", err)
	}
	stopped.Close()
	srv.tunnelMu.Lock()
	srv.tunnel = stopped
	srv.tunnelMu.Unlock()

	if !srv.TunnelGone() {
		t.Fatal("the surface does not report a tunnel that has stopped")
	}
	if got, err := srv.StartTunnel(); err != nil || got != fakeOrigin {
		t.Fatalf("StartTunnel = (%q, %v), want the recorded origin", got, err)
	}

	previous := resolveTunnelClient
	resolveTunnelClient = func() (string, string) { return client, "" }
	t.Cleanup(func() { resolveTunnelClient = previous })

	got, err := srv.EnsureTunnel()
	if err != nil {
		t.Fatalf("EnsureTunnel: %v", err)
	}
	if got != fakeOrigin {
		t.Errorf("EnsureTunnel origin = %q, want the stable %q", got, fakeOrigin)
	}
	if srv.TunnelGone() {
		t.Error("the replacement tunnel reports itself gone")
	}
	// The replacement really ran route add again rather than trusting the
	// stopped record.
	if calls := fakeCalls(t, home); strings.Count(calls, "route add") < 2 {
		t.Errorf("route add did not run again:\n%s", calls)
	}
}

// Doctor's read downloads nothing, creates no state, and still names the
// recorded origin and the service state when both exist.
func TestTunnelDoctorStatusReadsWithoutStarting(t *testing.T) {
	home := isolateTunnel(t)
	client := fakeOpentunnel(t)
	t.Setenv("CERAA_OPENTUNNEL", client)

	status := TunnelDoctorStatus()
	if !status.Enabled {
		t.Errorf("status not enabled: %+v", status)
	}
	if status.Binary != client {
		t.Errorf("binary = %q, want the override %q", status.Binary, client)
	}
	if status.StatePresent || status.Origin != "" || status.Service != "not started" {
		t.Errorf("fresh status = %+v, want no state, no origin, not started", status)
	}
	if _, err := os.Stat(filepath.Join(home, "opentunnel")); !os.IsNotExist(err) {
		t.Errorf("doctor read created state: %v", err)
	}

	tunnel, err := startTunnel(context.Background(), client, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatalf("startTunnel: %v", err)
	}
	defer tunnel.Close()

	status = TunnelDoctorStatus()
	if !status.StatePresent || status.Origin != fakeOrigin || status.Service != "connected" {
		t.Errorf("live status = %+v, want state, origin %q, connected", status, fakeOrigin)
	}

	t.Setenv("CERAA_MINIAPP_TUNNEL", "0")
	if status := TunnelDoctorStatus(); status.Enabled || status.DisabledReason == "" {
		t.Errorf("disabled status = %+v, want disabled with a reason", status)
	}
}

// lastError is what a failure message carries: the client's final line, not
// the whole wall of output.
func TestLineSinkKeepsTheLastError(t *testing.T) {
	sink := &lineSink{}
	if _, err := sink.Write([]byte("starting\ncertificate request refused\n")); err != nil {
		t.Fatal(err)
	}
	if got := sink.lastError(); got != "certificate request refused" {
		t.Fatalf("lastError = %q", got)
	}
}

func TestTunnelFailureCarriesTheLastLine(t *testing.T) {
	sink := &lineSink{}
	_, _ = sink.Write([]byte("one\nthe service refused the request\n"))
	err := tunnelFailure("the tunnel client could not open the tunnel", sink)
	if !strings.Contains(err.Error(), "the service refused the request") {
		t.Fatalf("err = %v", err)
	}
}

// The retry exists because a refusal at the far end is usually transient:
// the second and third attempts must actually be made.
func TestRetryTunnelKeepsTrying(t *testing.T) {
	calls := 0
	want := &Tunnel{}
	got, err := retryTunnelWithin(context.Background(), func() (*Tunnel, error) {
		calls++
		if calls < 3 {
			return nil, errors.New("refused")
		}
		return want, nil
	}, 5, time.Second, time.Millisecond)
	if err != nil {
		t.Fatalf("retryTunnelWithin: %v", err)
	}
	if got != want || calls != 3 {
		t.Fatalf("got %p after %d calls", got, calls)
	}
}

func TestRetryTunnelGivesUpWithinTheBudget(t *testing.T) {
	calls := 0
	_, err := retryTunnelWithin(context.Background(), func() (*Tunnel, error) {
		calls++
		return nil, errors.New("still refused")
	}, 3, 50*time.Millisecond, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "still refused") {
		t.Fatalf("err = %v", err)
	}
	if calls < 2 || calls > 3 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestRetryTunnelStopsWhenTheSurfaceCloses(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := retryTunnelWithin(ctx, func() (*Tunnel, error) {
		calls++
		cancel()
		return nil, errors.New("refused")
	}, 5, time.Minute, time.Millisecond)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
}

// The stderr capture is the half a person reads after the fact: the message
// carries one line, the file keeps everything the client said.
func TestTunnelClientStderrLandsInTheLog(t *testing.T) {
	isolateTunnel(t)
	client := fakeClient(t, `echo "no route to the service" >&2; exit 1`)
	if _, err := startTunnel(context.Background(), client, "http://127.0.0.1:8787"); err == nil {
		t.Fatal("startTunnel succeeded for a client that never announced an address")
	}
	data, err := os.ReadFile(tunnelLogPath())
	if err != nil {
		t.Fatalf("read tunnel log: %v", err)
	}
	if !strings.Contains(string(data), "no route to the service") {
		t.Fatalf("tunnel log missing the client's stderr:\n%s", data)
	}
}
