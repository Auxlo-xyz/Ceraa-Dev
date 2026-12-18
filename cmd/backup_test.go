package cmd

import (
	"strings"
	"testing"

	"ceraa/internal/agentcap"
)

// Backup carries the secret store, so an agent shell must never reach
// it, and the help must say plainly what is in and what is left out.
func TestBackupRefusedFromAgentShell(t *testing.T) {
	t.Setenv(agentcap.EnvName, "scoped")
	registerSubcommands()
	for _, sub := range backupCmd.Commands() {
		if err := guardAgentCLI(sub, nil); err == nil {
			t.Fatalf("agent shell may run backup %s", sub.Name())
		}
	}
	if err := guardAgentCLI(backupCmd, nil); err == nil {
		t.Fatal("agent shell may run backup")
	}
}

func TestBackupHelpIsPlainLanguage(t *testing.T) {
	for _, want := range []string{"conversations", "saved secrets", "tunnel identity", "passphrase"} {
		if !strings.Contains(backupLong, want) {
			t.Fatalf("backup help missing %q", want)
		}
	}
	if !strings.Contains(backupRestoreCmd.Long, "backed up automatically") {
		t.Fatal("restore help does not promise the automatic snapshot")
	}
}
