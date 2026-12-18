package tool

import (
	"strings"

	"ceraa/internal/pathguard"
)

// NeedsPermission is the single permission gate every surface shares: it
// decides which tool calls must be approved by the user before they run.
//
// It lives here, next to the tool definitions, because the gate is a claim
// about tool names and argument shapes. When each surface kept its own copy
// of the list the copies drifted from the registry: both named delete, move
// and copy, none of which exist, while the real delete_file ran ungated, and
// Telegram never gated run_command_with_secret at all. One table means a new
// mutating tool is gated everywhere or nowhere, never in one surface only.
//
// The rule is mutating calls ask, reads do not:
//
//   - File writes and send_media always ask. send_media puts a file in front
//     of the user, which is an outward act even though the destination is
//     fixed to the current chat.
//   - bash and run_command_with_secret ask only for commands that look
//     destructive or reach the network. The test is a substring scan of the
//     rendered command, crude and deliberate: prompting on every command
//     makes ordinary work unusable, and the scan catches the shapes that
//     matter. A secret-bearing command gets the same scan, so curl or wget
//     with a secret in the environment asks first.
//   - one asks for op=run with any method but GET, POST included. The tool's
//     own confirm flag covers PUT, PATCH and DELETE, but that flag is set by
//     the model, so it is not a user gate. accounts, search and GET runs are
//     reads and stay ungated.
//   - mcp_use asks for install and remove, which change what code runs on
//     this host. search is a read. call is deliberately ungated: it is the
//     normal path to every deferred mcp tool, read-only ones included, and
//     gating it would also let an "always allow" answer for routine calls
//     blanket-approve installs, since remembered decisions key on the tool
//     name. What a called mcp tool may do is bounded by that mcp's own
//     configuration, not by this gate.
//   - schedule asks for create and cancel. A created job runs later without
//     the user present, so creating one is the moment to ask. list is a read.
//
// An action or op the gate does not recognise asks. Translate would reject
// such a call anyway, but failing closed costs one prompt on a malformed
// call, while failing open on a shape added later would silently ungate it.
func NeedsPermission(name string, args map[string]any) bool {
	switch name {
	case "write", "edit_line", "batch_edit_file", "delete_file", "send_media":
		return true
	case "read", "inspect":
		// Reads are ungated inside the roots; credential material always
		// asks, and the operation layer refuses it outright regardless.
		return pathguard.Sensitive(argString(args, "path"))
	case "bash", "run_command_with_secret":
		lower := strings.ToLower(commandArg(args))
		for _, risky := range riskyCommands {
			if strings.Contains(lower, risky) {
				return true
			}
		}
		return false
	case "one":
		switch argString(args, "op") {
		case "accounts", "search":
			return false
		case "run":
			return !strings.EqualFold(argString(args, "method"), "GET")
		default:
			return true
		}
	case "mcp_use":
		switch argString(args, "action") {
		case "search", "call":
			return false
		default:
			// install, remove, and anything unrecognised.
			return true
		}
	case "schedule":
		return argString(args, "action") != "list"
	}
	return false
}

// riskyCommands are the command shapes that ask before running: destructive
// file operations, privilege and process control, network fetches, and
// publishing. The trailing spaces are load-bearing: "rm " matches the rm
// command without matching every word that contains those letters.
var riskyCommands = []string{
	"rm ", "rm\t", "unlink ", "shred ", "mv ", "cp ", "truncate ", "tee ",
	"git clean", "git reset --hard", "git checkout --", "git restore",
	"mkfs", "dd if=", "chmod ", "chown ", "kill ", "pkill ", "shutdown",
	"reboot", "systemctl ", "docker ", "kubectl ", "sudo ", "curl ", "wget ",
	"git push", " -delete", ":(){:|:&};:",
	// Network and exfil shapes the substring scan used to miss, plus
	// credential-store access. Interpreter one-liners are how a model
	// reaches the network without curl ever appearing.
	"python3 -c", "python -c", "perl -e", "ruby -e", "node -e", "nc ", "ncat ",
	"socat ", "/dev/tcp/", "base64", "printenv", "env |", "/proc/",
	".ssh/", ".aws/", ".gnupg/", ".config/ceraa", "id_rsa", "id_ed25519",
	".env", "secret.key", "secrets.json", "ceraa_home", "telegram_bot_token",
	// Admin CLI shapes: stripping the capability variables and naming the
	// binary directly must still ask. Export --current and import
	// dry-run stay ungated, they are the capability's own ops.
	"secret put", "secret delete", "secret list", "secret migrate",
	"mcp install", "mcp remove", "mcp approve", "ceraa undo",
	"ceraa_agent_cap", "ceraa_session_id",
	"api_key", "apikey",
}

// commandArg returns the command a shell tool was asked to run. When the
// command argument is missing or not a string, it flattens the remaining
// string arguments so the substring scan still sees whatever the model sent
// instead of scanning an empty string and waving the call through.
func commandArg(args map[string]any) string {
	if cmd, ok := args["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		return cmd
	}
	var b strings.Builder
	for k, v := range args {
		if s, ok := v.(string); ok {
			b.WriteString(k)
			b.WriteString(" ")
			if len(s) > 200 {
				s = s[:200]
			}
			b.WriteString(s)
			b.WriteString(" ")
		}
	}
	return b.String()
}

// argString reads one string argument, trimmed, or empty when absent or of
// another type.
func argString(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return strings.TrimSpace(s)
}
