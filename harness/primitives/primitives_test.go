package primitives

import (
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
