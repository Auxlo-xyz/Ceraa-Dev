package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"ceraa/internal/health"
)

func TestHealthCommandRegisteredWithStatusAlias(t *testing.T) {
	registerSubcommands()
	found, _, err := root.Find([]string{"health"})
	if err != nil || found != healthCmd {
		t.Fatalf("health lookup = %v, %v", found, err)
	}
	found, _, err = root.Find([]string{"status"})
	if err != nil || found != healthCmd {
		t.Fatalf("status alias lookup = %v, %v", found, err)
	}
	for _, flag := range []string{"json", "quiet", "verbose", "probe-provider", "check-update"} {
		if healthCmd.Flags().Lookup(flag) == nil {
			t.Errorf("health is missing --%s", flag)
		}
	}
}

func TestHealthExitCodes(t *testing.T) {
	for status, want := range map[health.Status]int{
		health.StatusHealthy: 0, health.StatusDegraded: 1,
		health.StatusUnhealthy: 2, health.StatusUnknown: 3,
	} {
		if got := status.ExitCode(); got != want {
			t.Errorf("%s exit = %d, want %d", status, got, want)
		}
		err := error(&exitError{code: want, silent: true, msg: "health"})
		if got := exitCodeFor(err); got != want {
			t.Errorf("exitCodeFor(%s) = %d, want %d", status, got, want)
		}
		var coded *exitError
		if !errors.As(err, &coded) || !coded.silent {
			t.Errorf("%s error is not the silent coded shape", status)
		}
	}
	// The pre-existing kinds keep their codes.
	if got := exitCodeFor(errors.New("unknown command \"halth\"")); got != 2 {
		t.Errorf("usage exit = %d, want 2", got)
	}
	if got := exitCodeFor(errors.New("boom")); got != 1 {
		t.Errorf("runtime exit = %d, want 1", got)
	}
}

func TestPrintHealthReportShowsProblems(t *testing.T) {
	report := health.Report{
		Status:  health.StatusDegraded,
		Version: "1.4.3",
		Counts:  health.Counts{Healthy: 1, Degraded: 1},
		Checks: []health.Check{
			{ID: "provider", Name: "Provider", Status: health.StatusHealthy, Summary: "configured", Detail: "quiet detail"},
			{ID: "backup", Name: "Backup", Status: health.StatusDegraded, Summary: "no backup yet", Detail: "run ceraa backup create"},
		},
	}
	var out bytes.Buffer
	printHealthReport(&out, report, false)
	text := out.String()
	for _, want := range []string{"Ceraa: some things need attention", "[OK  ] Provider", "[WARN] Backup", "run ceraa backup create"} {
		if !strings.Contains(text, want) {
			t.Errorf("report missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "quiet detail") {
		t.Errorf("healthy detail shown without --verbose:\n%s", text)
	}
	out.Reset()
	printHealthReport(&out, report, true)
	if !strings.Contains(out.String(), "quiet detail") {
		t.Errorf("verbose report hides healthy detail:\n%s", out.String())
	}
}
