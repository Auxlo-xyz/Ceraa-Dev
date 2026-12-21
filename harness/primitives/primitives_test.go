package primitives

import (
	"ceraa/harness/redact"
	"ceraa/internal/agentcap"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunShellOmitsOutputPathWhenUntruncated(t *testing.T) {
	res, err := RunShellContextWithEnv(context.Background(), "printf 'hello\\n'", "", 5*time.Second, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OutputPath != "" {
		t.Fatalf("expected empty OutputPath for short output, got %q", res.OutputPath)
	}
	if res.Content != "hello\n" {
		t.Fatalf("unexpected content: %q", res.Content)
	}
}

func TestRunShellStatefulOmitsOutputPathWhenUntruncated(t *testing.T) {
	res, err := RunShellState(context.Background(), "printf 'stateful-ok\\n'", t.TempDir(), 5*time.Second, nil, "test-stateful-untruncated")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OutputPath != "" {
		t.Fatalf("expected empty OutputPath for short stateful output, got %q", res.OutputPath)
	}
	if res.Content != "stateful-ok\n" {
		t.Fatalf("unexpected content: %q", res.Content)
	}
}

func TestRunShellStateCarriesSessionAndBinaryPath(t *testing.T) {
	res, err := RunShellState(context.Background(), `printf '%s|%s' "$CERAA_SESSION_ID" "$CERAA_BIN"`, t.TempDir(), 5*time.Second, nil, "sess-42")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	self, _ := os.Executable()
	if want := "sess-42|" + self; res.Content != want {
		t.Fatalf("shell env = %q, want %q", res.Content, want)
	}
}

func TestRunShellKeepsOutputPathWhenTruncated(t *testing.T) {
	// Past the 4,096 head plus 4,096 tail budget, so the output really
	// truncates and the full log is kept.
	cmd := `i=0; while [ $i -lt 300 ]; do echo "line-$i-0123456789abcdef0123456789"; i=$((i+1)); done`
	res, err := RunShellContextWithEnv(context.Background(), cmd, "", 5*time.Second, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OutputPath == "" {
		t.Fatal("expected OutputPath when output exceeded bounded buffer")
	}
	t.Cleanup(func() { _ = os.Remove(res.OutputPath) })
	if !strings.Contains(res.Content, "...[output truncated]...") {
		t.Fatalf("expected truncation marker in content: %q", res.Content)
	}
	full, readErr := os.ReadFile(res.OutputPath)
	if readErr != nil {
		t.Fatalf("read log file: %v", readErr)
	}
	if !strings.Contains(string(full), "line-299-0123456789abcdef0123456789") {
		t.Fatalf("log file missing tail output")
	}
}

// A directory the shell sits in that is not the call's workDir is exactly the
// state a model loses track of: D7 cd'd into a project, D13 cd'd into it
// again and failed on the missing directory, D15 spent a turn on pwd to find
// out why. The one-line tag makes the persistent shell's position visible on
// every result that ends somewhere other than the declared workDir.
func TestShellTagsTheCwdWhenItLeavesTheWorkDir(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	r, err := RunShellState(ctx, "cd sub && echo hi", base, 10*time.Second, nil, "cwdtag-leave")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Content, "[cwd: "+filepath.Join(base, "sub")+"]") {
		t.Errorf("a shell left outside its workDir carries no cwd tag:\n%s", r.Content)
	}

	r, err = RunShellState(ctx, "echo x", base, 10*time.Second, nil, "cwdtag-stay")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.Content, "[cwd:") {
		t.Errorf("a shell at its workDir was tagged anyway:\n%s", r.Content)
	}

	// cwd persists between calls under one key, so the next call still sits in
	// sub even though this command never cd'd. The tag is what keeps the model
	// from running cd sub again and failing on the missing directory.
	r, err = RunShellState(ctx, "echo next", base, 10*time.Second, nil, "cwdtag-leave")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Content, "[cwd: "+filepath.Join(base, "sub")+"]") {
		t.Errorf("a persisted cwd from an earlier call lost its tag:\n%s", r.Content)
	}

	r, err = RunShellState(ctx, "cd ..", base, 10*time.Second, nil, "cwdtag-leave")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.Content, "[cwd:") {
		t.Errorf("returning to the workDir left the tag up:\n%s", r.Content)
	}

	// With no declared workDir the baseline is the process cwd, so a shell
	// anywhere else is still tagged.
	r, err = RunShellState(ctx, "cd /tmp", "", 10*time.Second, nil, "cwdtag-noroot")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Content, "[cwd: /tmp]") {
		t.Errorf("a moved shell with no declared workDir carries no tag:\n%s", r.Content)
	}
}

func TestRunShellStateCarriesScopedCapability(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "cap")
	res, err := RunShellStateScoped(context.Background(), `printf %s "$CERAA_AGENT_CAP" > `+tokenFile, dir, 5*time.Second, nil, "group-sess", "telegram-group:123")
	if err != nil {
		t.Fatalf("unexpected error: %v (%s)", err, res.Content)
	}
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	token := string(raw)
	if !agentcap.Check(token, agentcap.OpExportOwn, "group-sess") {
		t.Fatal("capability does not grant export of its own session")
	}
	if agentcap.Check(token, agentcap.OpExportOwn, "owner-sess") {
		t.Fatal("capability grants export of another session")
	}
	if agentcap.Check(token, agentcap.OpImport, "") {
		t.Fatal("group capability grants a real import")
	}
}

func TestRunShellStateCarriesDataLocations(t *testing.T) {
	home := t.TempDir()
	sessions := filepath.Join(t.TempDir(), "sessions")
	t.Setenv("CERAA_HOME", home)
	t.Setenv("CERAA_SESSION_FILE", sessions)
	res, err := RunShellStateScoped(context.Background(), `printf '%s|%s' "$CERAA_HOME" "$CERAA_SESSION_FILE"`, t.TempDir(), 5*time.Second, nil, "sess-locations", "owner")
	if err != nil {
		t.Fatalf("unexpected error: %v (%s)", err, res.Content)
	}
	if want := home + "|" + sessions; res.Content != want {
		t.Fatalf("shell data locations = %q, want %q", res.Content, want)
	}
}

func TestShellStateDoesNotPersistSecretValues(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_SHELLSTATE_DIR", dir)
	redact.ResetLiterals()
	t.Cleanup(redact.ResetLiterals)
	redact.RegisterLiteral("stored-secret-value-123")
	ctx := context.Background()
	key := "sess-secret-scrub"
	if _, err := RunShellState(ctx, "export FOO=stored-secret-value-123; export PLAIN=hello; export SHAPE=sk-abcdefghijklmnopqrstuvwx", dir, 10*time.Second, nil, key); err != nil {
		t.Fatal(err)
	}
	res, err := RunShellState(ctx, `printf 'foo=[%s] plain=[%s] shape=[%s]' "$FOO" "$PLAIN" "$SHAPE"`, dir, 10*time.Second, nil, key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Content, "foo=[]") || !strings.Contains(res.Content, "plain=[hello]") || !strings.Contains(res.Content, "shape=[]") {
		t.Fatalf("secret values carried in shell state: %q", res.Content)
	}
	// The persisted copy holds no secret either.
	path, ok := shellStatePath(key)
	if !ok {
		t.Fatal("persistence off")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "stored-secret-value-123") || strings.Contains(string(data), "sk-abcdefghijklmnopqrstuvwx") {
		t.Fatalf("persisted shell state carries a secret: %s", data)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("shellstate dir perm = %v, %v; want 700", info.Mode().Perm(), err)
	}
}

func TestShellScriptNotInArgvAndSpoolRedactedPrivate(t *testing.T) {
	redact.ResetLiterals()
	t.Cleanup(redact.ResetLiterals)
	redact.RegisterLiteral("spool-secret-value-456")
	res, err := RunShellContextWithEnv(context.Background(),
		`tr '\0' ' ' < /proc/$$/cmdline; echo; i=0; while [ $i -lt 300 ]; do echo "spool-secret-value-456 line-$i-0123456789abcdef"; i=$((i+1)); done`,
		"", 10*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Content, "spool-secret-value-456 line") && strings.Contains(res.Content, "cmdline") {
		t.Fatalf("unexpected content %q", res.Content)
	}
	// First line is the shell's own cmdline: script text must not be in it.
	first := strings.SplitN(res.Content, "\n", 2)[0]
	if strings.Contains(first, "spool-secret") || strings.Contains(first, "while") {
		t.Fatalf("script visible in argv: %q", first)
	}
	if res.OutputPath == "" {
		t.Fatal("expected spool path for truncated output")
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(res.OutputPath)) })
	data, err := os.ReadFile(res.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "spool-secret-value-456") {
		t.Fatal("spool file holds the secret unredacted")
	}
	if info, err := os.Stat(res.OutputPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("spool perm = %v, %v; want 600", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(filepath.Dir(res.OutputPath)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("spool dir perm = %v, %v; want 700", info.Mode().Perm(), err)
	}
}
