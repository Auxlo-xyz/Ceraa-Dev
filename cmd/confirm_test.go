package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// A non-interactive stdin is refused unless --yes was passed: a destructive
// command must never assume "yes" because a pipe was empty.
func TestConfirmRefusesNonInteractiveWithoutYes(t *testing.T) {
	var m mutationFlags
	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetOut(&bytes.Buffer{})

	err := m.confirm(cmd, "delete it")
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("non-interactive confirm = %v, want a --yes refusal", err)
	}
	m.yes = true
	if err := m.confirm(cmd, "delete it"); err != nil {
		t.Fatalf("--yes should pass: %v", err)
	}
}
