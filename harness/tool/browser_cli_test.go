package tool

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestBrowserCLIFlagsArePositionIndependent(t *testing.T) {
	for _, args := range [][]string{
		{"https://example.com", "--wait", "500"},
		{"--wait", "500", "https://example.com"},
		{"--wait=500", "https://example.com"},
	} {
		rest, flags, err := splitBrowserCLIFlags(args, nil, []string{"wait"})
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if len(rest) != 1 || rest[0] != "https://example.com" {
			t.Errorf("%v: positional = %v", args, rest)
		}
		wait, err := flags.intValue("wait")
		if err != nil || wait != 500 {
			t.Errorf("%v: wait = %d, err = %v", args, wait, err)
		}
	}
}

func TestBrowserCLIBoolFlagsAndRejections(t *testing.T) {
	rest, flags, err := splitBrowserCLIFlags([]string{"@1", "hello", "world", "--submit"}, []string{"submit"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !flags.has("submit") {
		t.Error("--submit was dropped")
	}
	if strings.Join(rest, " ") != "@1 hello world" {
		t.Errorf("positional = %v", rest)
	}
	if _, _, err := splitBrowserCLIFlags([]string{"--nope"}, nil, nil); err == nil {
		t.Error("an unknown flag was accepted")
	}
	if _, _, err := splitBrowserCLIFlags([]string{"--wait"}, nil, []string{"wait"}); err == nil {
		t.Error("a value flag with no value was accepted")
	}
}

func TestSnapshotRefsBecomeSelectors(t *testing.T) {
	if got := browserCLITarget("@7"); got != `[data-ceraa-ref="7"]` {
		t.Errorf("browserCLITarget(@7) = %q", got)
	}
	if got := browserCLITarget("#submit"); got != "#submit" {
		t.Errorf("a CSS selector was rewritten to %q", got)
	}
	if value, ok := parseBrowserRef("@12"); !ok || value != 12 {
		t.Errorf("parseBrowserRef(@12) = %d, %v", value, ok)
	}
	if _, ok := parseBrowserRef("@x"); ok {
		t.Error("parseBrowserRef accepted a non-numeric ref")
	}
}

func TestBrowserCLIUsageNamesEveryAction(t *testing.T) {
	usage := browserCLIUsage()
	for _, action := range []string{
		"open", "snapshot", "text", "html", "click", "type", "eval", "shot", "status", "close",
	} {
		if !strings.Contains(usage, action) {
			t.Errorf("usage does not name the %q action", action)
		}
	}
}

func TestBrowserCLIRejectsAnUnknownActionWithoutLaunching(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	var out bytes.Buffer
	err := RunBrowserCLI(context.Background(), &out, []string{"teleport"})
	if err == nil || !strings.Contains(err.Error(), "unknown browser action") {
		t.Fatalf("err = %v", err)
	}
}

func TestBrowserCLIStatusNeverLaunchesABrowser(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	var out bytes.Buffer
	if err := RunBrowserCLI(context.Background(), &out, []string{"status"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "no browser is open" {
		t.Errorf("status = %q", out.String())
	}
	if _, ok := loadBrowserCLISession(); ok {
		t.Error("status recorded a session, so it launched a browser to say none was running")
	}
}

func TestBrowserCLIOpenRefusesWhatTheToolRefuses(t *testing.T) {
	for _, args := range [][]string{
		{"open", "file:///etc/passwd"},
		{"open", "javascript:alert(1)"},
		{"open"},
		{"open", "--file", "/tmp/x", "https://example.com"},
	} {
		if _, err := browserCLIOpenTarget(args[1:], openFileFlag(args)); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if target, err := browserCLIOpenTarget([]string{"https://example.com"}, ""); err != nil || target != "https://example.com" {
		t.Errorf("a public URL was refused: %q, %v", target, err)
	}
}

func openFileFlag(args []string) string {
	for index, arg := range args {
		if arg == "--file" && index+1 < len(args) {
			return args[index+1]
		}
	}
	return ""
}
