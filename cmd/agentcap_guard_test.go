package cmd

import (
	"encoding/binary"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/agentcap"
	"ceraa/internal/paths"

	"github.com/spf13/cobra"
)

// fakeCapSocket serves cap-check the way the daemon does, against the
// in-process registry, so the guard's socket path is exercised whole.
func fakeCapSocket(t *testing.T) {
	t.Helper()
	sock := paths.SocketPath()
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(sock)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var lenBuf [4]byte
				if _, err := conn.Read(lenBuf[:]); err != nil {
					return
				}
				n := binary.BigEndian.Uint32(lenBuf[:])
				body := make([]byte, n)
				read := 0
				for read < int(n) {
					m, err := conn.Read(body[read:])
					read += m
					if err != nil {
						return
					}
				}
				var req struct {
					Op   string `json:"op"`
					ID   string `json:"id"`
					Name string `json:"name"`
					Path string `json:"path"`
				}
				_ = json.Unmarshal(body, &req)
				resp, _ := json.Marshal(map[string]any{
					"ok":    true,
					"found": req.Op == "cap-check" && agentcap.Check(req.Name, req.Path, req.ID),
				})
				frame := make([]byte, 4+len(resp))
				binary.BigEndian.PutUint32(frame, uint32(len(resp)))
				copy(frame[4:], resp)
				_, _ = conn.Write(frame)
			}(conn)
		}
	}()
}

func guardCmd(path ...string) *cobra.Command {
	root := &cobra.Command{Use: "ceraa"}
	parent := root
	for _, name := range path {
		child := &cobra.Command{Use: name}
		parent.AddCommand(child)
		parent = child
	}
	return parent
}

func TestAgentShellCapabilityScopesCLI(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	fakeCapSocket(t)

	export := guardCmd("sessions", "export")
	export.Flags().Bool("current", false, "")
	imp := guardCmd("sessions", "import")
	secretList := guardCmd("secret", "list")
	deleteCmd := guardCmd("sessions", "delete")

	// Operator: no agent variables, everything runs.
	t.Setenv(agentcap.EnvName, "")
	t.Setenv("CERAA_SESSION_ID", "")
	if err := guardAgentCLI(secretList, nil); err != nil {
		t.Fatalf("operator secret list refused: %v", err)
	}

	// Group member shell: own session exports, the owner's does not,
	// secret CLI is refused, real import is refused, dry-run is not.
	member := agentcap.Mint("group-session", "telegram-group:123")
	t.Setenv(agentcap.EnvName, member)
	t.Setenv("CERAA_SESSION_ID", "group-session")
	if err := guardAgentCLI(export, []string{"group-session"}); err != nil {
		t.Fatalf("member own export refused: %v", err)
	}
	if err := guardAgentCLI(export, []string{"owner-session"}); err == nil {
		t.Fatal("member exported the owner's session")
	}
	// --current resolves to the shell's own session and is granted the
	// same as naming it explicitly.
	if err := export.Flags().Set("current", "true"); err != nil {
		t.Fatal(err)
	}
	if err := guardAgentCLI(export, nil); err != nil {
		t.Fatalf("member --current export refused: %v", err)
	}
	if err := export.Flags().Set("current", "false"); err != nil {
		t.Fatal(err)
	}
	if err := guardAgentCLI(secretList, nil); err == nil {
		t.Fatal("member reached secret list")
	}
	if err := guardAgentCLI(deleteCmd, []string{"group-session"}); err == nil {
		t.Fatal("member reached sessions delete")
	}
	sessionsImportMutation.dryRun = false
	if err := guardAgentCLI(imp, []string{"bundle.tar.gz"}); err == nil {
		t.Fatal("member ran a real import")
	}
	sessionsImportMutation.dryRun = true
	if err := guardAgentCLI(imp, []string{"bundle.tar.gz"}); err != nil {
		t.Fatalf("member import dry-run refused: %v", err)
	}
	sessionsImportMutation.dryRun = false

	// Owner shell: export own and real import both granted, secret still
	// refused (operator command or owner-approved tool, not the shell).
	owner := agentcap.Mint("owner-session", "owner")
	t.Setenv(agentcap.EnvName, owner)
	t.Setenv("CERAA_SESSION_ID", "owner-session")
	if err := guardAgentCLI(export, []string{"owner-session"}); err != nil {
		t.Fatalf("owner own export refused: %v", err)
	}
	if err := guardAgentCLI(imp, []string{"bundle.tar.gz"}); err != nil {
		t.Fatalf("owner import refused: %v", err)
	}
	if err := guardAgentCLI(secretList, nil); err == nil {
		t.Fatal("owner shell reached secret list")
	}
	if err := guardAgentCLI(deleteCmd, []string{"owner-session"}); err == nil {
		t.Fatal("owner shell reached sessions delete")
	}

	// Capability stripped, session stamp left: still an agent shell.
	// Naming its own session then reports the failed capability check,
	// not the only-own-session refusal.
	t.Setenv(agentcap.EnvName, "")
	err := guardAgentCLI(export, []string{"owner-session"})
	if err == nil {
		t.Fatal("capability-free agent shell exported")
	}
	if got := err.Error(); !strings.Contains(got, "could not check that export is allowed") {
		t.Fatalf("own-session refusal misreported: %q", got)
	}
	if err := guardAgentCLI(export, []string{"group-session"}); err == nil ||
		!strings.Contains(err.Error(), "only their own session") {
		t.Fatalf("other-session refusal misreported: %v", err)
	}
}
