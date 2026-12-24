package tool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"unicode"

	"ceraa/harness/operation"
	"ceraa/internal/pathguard"
)

// NeedsPermission is the single permission gate every surface shares: it
// decides which tool calls must be approved by the user before they run.
//
// It lives here, next to the tool definitions, because the gate is a claim
// about tool names and argument shapes. When each surface kept its own copy
// of the list the copies drifted from the registry: both named delete, move
// and copy, none of which exist, while a real mutating tool ran ungated, and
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
//     with secrets in the environment asks first. A malformed or over-cap
//     secret list also asks: Translate rejects it, but the gate fails closed.
//   - one asks for every op=run, GET included. A GET through the
//     passthrough still spends the whole connected-app grant: it can read
//     any mailbox, drive or CRM the key reaches, and the method alone does
//     not prove the provider treats it as a read. accounts and search stay
//     ungated; they name what exists without touching it. The tool's own
//     confirm flag is set by the model, so it is not a user gate.
//   - mcp_use asks for install and remove, which change what code runs on
//     this host, and for call when the called tool looks mutating,
//     destructive, executing or network-active (mcpCallRisky). A plainly
//     read-shaped call (get/list/search/read verbs, no dangerous argument
//     shapes) stays ungated so routine lookups do not prompt. Direct
//     name.tool calls get the same classification; before this they fell
//     through the table ungated whatever they did. Remembered decisions
//     key on PermissionKey, not the bare tool name, so an always-allow for
//     one routine call can never blanket-approve an install, a different
//     mcp tool, or a different One action+connection pair.
//   - schedule asks for create and cancel. A created job runs later without
//     the user present, so creating one is the moment to ask. list is a read.
//
// An action or op the gate does not recognise asks. Translate would reject
// such a call anyway, but failing closed costs one prompt on a malformed
// call, while failing open on a shape added later would silently ungate it.
func NeedsPermission(name string, args map[string]any) bool {
	switch name {
	case "read":
		// Reads are ungated inside the roots; credential material always
		// asks, and the operation layer refuses it outright regardless.
		return pathguard.Sensitive(argString(args, "path"))
	case "bash", "run_command_with_secret":
		if name == "run_command_with_secret" {
			if _, err := operation.SecretBindingsFromArgs(args); err != nil {
				return true
			}
		}
		lower := strings.ToLower(commandArg(args))
		for _, risky := range riskyCommands {
			if strings.Contains(lower, risky) {
				return true
			}
		}
		return companionShellRisky(lower)
	case "one":
		switch argString(args, "op") {
		case "accounts", "search":
			return false
		case "run":
			return true
		default:
			return true
		}
	case "mcp_use":
		switch argString(args, "action") {
		case "search":
			return false
		case "call":
			inner, _ := args["args"].(map[string]any)
			return mcpCallRisky(argString(args, "tool"), inner)
		default:
			// install, remove, and anything unrecognised.
			return true
		}
	case "schedule":
		return argString(args, "action") != "list"
	}
	// Direct config-mcp tools register as name.tool and used to fall
	// through here ungated. They get the same risk classification as a
	// deferred call through mcp_use.
	if i := strings.Index(name, "."); i > 0 && i < len(name)-1 {
		return mcpCallRisky(name[i+1:], args)
	}
	// Everything else derives from the classification table: ask tools
	// ask, never tools do not, and an unclassified tool asks. The old
	// default returned false, so a new mutating tool ran ungated on
	// every surface until someone remembered this table.
	c, ok := Classify(name)
	if !ok {
		return true
	}
	return c.Permission != PermissionNever
}

// PlanModeAllowed reports whether a tool call may run in plan mode.
// Plan mode was a prompt instruction only: the model was told not to
// modify files or execute commands, and nothing stopped it. This is
// the enforcement: read-shaped calls only, everything else refused
// before Translate, including bash (a "read-only" command is still
// execution), delegation (a child does not inherit the gate), memory
// and goal mutation, scheduling, media and reactions. An unrecognised
// tool or action is refused, never waved through.
func PlanModeAllowed(name string, args map[string]any) bool {
	switch name {
	case "goal":
		// Empty goal call reads current state; any objective, plan,
		// status, reason or legacy structured field mutates it.
		for _, field := range []string{"objective", "plan", "status", "reason", "todos", "invariants", "decisions"} {
			if v, ok := args[field]; ok {
				if text, isText := v.(string); !isText || text != "" {
					return false
				}
			}
		}
		return true
	case "schedule":
		return argString(args, "action") == "list"
	case "one":
		op := argString(args, "op")
		return op == "accounts" || op == "search"
	case "mcp_use":
		return argString(args, "action") == "search"
	}
	// Tools that are plan-safe in every shape declare it in the
	// classification table; unclassified tools are refused.
	c, ok := Classify(name)
	return ok && c.PlanSafe
}

// PermissionKey is the identity a remembered allow-always decision binds
// to. It is finer than the tool name wherever one name fronts many
// different authorities: mcp_use install, remove and each called tool are
// separate grants, and a One run grant names the exact action+connection
// pair (hashed, so the stored key carries no provider identifiers).
// A secret command grant names the exact secret/env pairs it approved
// (hashed, so the stored key carries no secret names): approving one
// credential set never blanket-approves another. Legacy grants recorded
// under the bare names mcp_use, one, and run_command_with_secret therefore
// stop matching and the next call prompts again: fail closed, never a
// silent widening of an old yes.
func PermissionKey(name string, args map[string]any) string {
	switch name {
	case "run_command_with_secret":
		bindings, err := operation.SecretBindingsFromArgs(args)
		if err != nil {
			// Malformed calls get a key no valid grant can match.
			raw, _ := json.Marshal(args)
			sum := sha256.Sum256(raw)
			return "run_command_with_secret:invalid:" + hex.EncodeToString(sum[:8])
		}
		parts := make([]string, 0, len(bindings))
		for _, binding := range bindings {
			parts = append(parts, binding.Secret+"\x00"+binding.EnvVar)
		}
		// Order in the call is presentation, not authority: the same set
		// in another order is the same grant.
		sort.Strings(parts)
		sum := sha256.Sum256([]byte(strings.Join(parts, "\x01")))
		return "run_command_with_secret:" + hex.EncodeToString(sum[:8])
	case "mcp_use":
		switch argString(args, "action") {
		case "call":
			return "mcp_use:call:" + argString(args, "mcp") + "." + argString(args, "tool")
		case "install":
			return "mcp_use:install"
		case "remove":
			return "mcp_use:remove:" + argString(args, "name")
		default:
			return "mcp_use:" + argString(args, "action")
		}
	case "one":
		if argString(args, "op") == "run" {
			sum := sha256.Sum256([]byte(argString(args, "action_id") + "\x00" + argString(args, "connection_key")))
			return "one:run:" + hex.EncodeToString(sum[:8])
		}
		return "one:" + argString(args, "op")
	}
	return name
}

// mcpMutatingVerbs are name tokens that make an mcp tool ask: anything
// that writes, sends, executes, uploads, or actively probes a network.
// A server's own readOnlyHint annotation is never consulted: the server
// is the party being gated, and its claim about itself proves nothing.
var mcpMutatingVerbs = map[string]bool{
	"create": true, "update": true, "delete": true, "remove": true,
	"write": true, "edit": true, "set": true, "put": true, "post": true,
	"patch": true, "send": true, "upload": true, "download": true,
	"exec": true, "execute": true, "run": true, "eval": true,
	"invoke": true, "call": true, "shell": true, "command": true,
	"scan": true, "probe": true, "exploit": true, "attack": true,
	"login": true, "auth": true, "pay": true, "charge": true,
	"transfer": true, "move": true, "copy": true, "rename": true,
	"publish": true, "deploy": true, "install": true, "uninstall": true,
	"start": true, "stop": true, "restart": true, "kill": true,
	"approve": true, "reject": true, "grant": true, "revoke": true,
	"invite": true, "share": true, "merge": true, "close": true,
	"open": true, "click": true, "type": true, "submit": true,
	"query": true, "sql": true, "mutate": true, "modify": true,
	"insert": true, "upsert": true, "truncate": true, "drop": true,
	"archive": true, "restore": true, "backup": true, "sync": true,
	"import": true, "export": true, "convert": true, "generate": true,
}

// mcpReadVerbs are the only name tokens that let a call through ungated,
// and only when no mutating token and no dangerous argument shape rides
// along. An unrecognised verb asks: a new tool shape fails closed.
var mcpReadVerbs = map[string]bool{
	"get": true, "list": true, "search": true, "read": true,
	"fetch": true, "view": true, "describe": true, "show": true,
	"inspect": true, "lookup": true, "find": true, "count": true,
	"status": true, "health": true, "echo": true, "resolve": true,
	"check": true, "whois": true, "dns": true, "snapshot": true,
	"text": true, "extract": true, "summarize": true, "analyse": true,
	"analyze": true, "diff": true, "history": true, "info": true,
}

// mcpDangerousArgKeys name arguments whose mere presence makes a call ask
// whatever its verb claims: code to run, a body to send, a file to take.
var mcpDangerousArgKeys = map[string]bool{
	"command": true, "script": true, "code": true, "eval": true,
	"sql": true, "body": true, "content": true, "file": true,
	"files": true, "upload": true, "password": true, "token": true,
	"secret": true, "credential": true, "credentials": true,
}

// mcpCallRisky classifies one mcp tool call by its name tokens and
// argument shapes. It is a heuristic over an untrusted catalogue, so it
// errs toward asking: unknown verbs ask, mutating tokens always win over
// read tokens (get_and_delete asks), and argument values pointing at
// this host's own network or credential material ask.
func mcpCallRisky(toolName string, args map[string]any) bool {
	tokens := nameTokens(toolName)
	if len(tokens) == 0 {
		return true
	}
	read := false
	for _, tok := range tokens {
		if mcpMutatingVerbs[tok] {
			return true
		}
		if mcpReadVerbs[tok] {
			read = true
		}
	}
	if !read {
		return true
	}
	for key, value := range args {
		if mcpDangerousArgKeys[strings.ToLower(key)] {
			return true
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return true
		}
		lower := strings.ToLower(string(raw))
		for _, marker := range []string{
			"169.254.169.254", "metadata.google", "localhost",
			"127.0.0.1", "[::1]", ".ssh/", ".aws/", ".gnupg/",
			"id_rsa", "id_ed25519", ".config/ceraa", "file://",
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
		if pathguard.Sensitive(strings.Trim(string(raw), `"`)) {
			return true
		}
	}
	return false
}

// nameTokens splits a tool name on separators and camelCase humps,
// lowercased: getUserById and get_user_by_id classify the same.
func nameTokens(name string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	var prev rune
	for _, r := range name {
		switch {
		case r == '_' || r == '-' || r == '.' || r == '/' || r == ' ':
			flush()
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			flush()
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
		prev = r
	}
	flush()
	return tokens
}

// companionShellRisky gates the dangerous faces of the companion CLIs
// when they are driven over bash, where no tool table sees them. The
// ocellus browser profile is shared and authenticated: eval runs script
// in that profile, upload sends a local file to a site, auth and login
// touch stored credentials, --allow-local and --file reach this host's
// own network and filesystem, and flow chains any of them. Pointing
// OCELLUS_HOME or its profile/credential overrides elsewhere is the same
// move by environment. Anomis over bash bypasses the mcp gate entirely,
// so anything past its read-only faces asks.
func companionShellRisky(lower string) bool {
	for _, marker := range []string{
		"ocellus_home", "ocellus_profile_dir", "ocellus_credentials",
		"ocellus_allow_private_net", "ocellus_ignore_cert_errors",
		"ocellus_allow_old_browser",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	if strings.Contains(lower, "ocellus") {
		for _, marker := range []string{
			"ocellus eval", "ocellus upload", "ocellus auth",
			"ocellus login", "ocellus flow", "ocellus download",
			"--allow-local", "--file",
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	if strings.Contains(lower, "anomis") {
		// Even a read-only face asks: a safe-prefix check would wave
		// "anomis tools; anomis scan ..." through on its first words.
		return true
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
