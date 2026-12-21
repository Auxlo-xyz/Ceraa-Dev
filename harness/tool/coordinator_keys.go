package tool

// Coordinator bookkeeping keys: the one list both sides share. The
// coordinator injects these into every spec.Args after Translate
// (native tools read them; a model-supplied value can never widen
// scope because the stamp lands after Translate), and the MCP
// boundary filters exactly this list before forwarding to a child
// server, on both the direct name.tool face and the deferred
// mcp_use face, which converge on the same forwardedArgs. Injection
// and filter once kept separate hand-written lists; three keys
// (sessionstore_dir, recent_scope, memory_scope) were injected but
// never filtered, leaking the privacy scope and a filesystem path
// to third-party MCP children.
const (
	KeyGoalDir         = "goal_dir"
	KeyWorkdir         = "workdir"
	KeySessionID       = "session_id"
	KeyRequestID       = "request_id"
	KeyOperatorHosts   = "operator_hosts"
	KeyMemoryDir       = "memory_dir"
	KeySessionstoreDir = "sessionstore_dir"
	KeyRecentScope     = "recent_scope"
	KeyMemoryScope     = "memory_scope"
	KeyMemoryTier      = "memory_tier"
)

// CoordinatorKeys is every bookkeeping key the coordinator may stamp
// into spec.Args. operator_hosts is the one conditional forward: it
// rides to a child only when the entry opted in.
var CoordinatorKeys = []string{
	KeyGoalDir,
	KeyWorkdir,
	KeySessionID,
	KeyRequestID,
	KeyOperatorHosts,
	KeyMemoryDir,
	KeySessionstoreDir,
	KeyRecentScope,
	KeyMemoryScope,
	KeyMemoryTier,
}

var coordinatorKeySet = func() map[string]bool {
	set := make(map[string]bool, len(CoordinatorKeys))
	for _, k := range CoordinatorKeys {
		set[k] = true
	}
	return set
}()

// IsCoordinatorKey reports whether key is coordinator bookkeeping
// that must never reach an MCP child unfiltered.
func IsCoordinatorKey(key string) bool { return coordinatorKeySet[key] }
