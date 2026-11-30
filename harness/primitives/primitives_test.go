package primitives

import (
	"context"
	"os"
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

func TestRunShellKeepsOutputPathWhenTruncated(t *testing.T) {
	cmd := `i=0; while [ $i -lt 220 ]; do echo "line-$i-0123456789abcdef0123456789"; i=$((i+1)); done`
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
	if !strings.Contains(string(full), "line-219-0123456789abcdef0123456789") {
		t.Fatalf("log file missing tail output")
	}
}
