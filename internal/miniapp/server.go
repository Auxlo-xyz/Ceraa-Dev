package miniapp

import (
	"ceraa/harness/permission"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ceraa/harness/event"
	"ceraa/harness/followthrough"
	"ceraa/harness/llm"
	"ceraa/harness/sessionbundle"
	"ceraa/harness/sessioncontrol"
	"ceraa/harness/sessionstore"
	"ceraa/internal/contextpack"
	"ceraa/internal/envs"
	"ceraa/internal/health"
	"ceraa/internal/httppool"
	"ceraa/internal/logger"
	"ceraa/internal/metrics"
	"ceraa/internal/namedagents"
	"ceraa/internal/onboarding"
	"ceraa/internal/paths"
	"ceraa/internal/secret"
)

// initDataBootstrap bounds how long a payload may mint a session.
//
// initData is a bearer credential Telegram signs once per launch, and it cannot
// be revoked. The day it used to be accepted for meant a captured payload was a
// day of access with no way to take it back. It is now spent only to mint a
// server-side session, and only while it is fresh: the page calls the API
// immediately on load, so minutes are enough, and a captured payload is useless
// once they pass.
const initDataBootstrap = 5 * time.Minute

// sessionTTL bounds a minted session. A session is full dashboard access, so
// it ends inside a day rather than matching the day initData used to grant:
// a page left open overnight asks for a fresh launch instead of holding an
// admin bearer indefinitely. Sessions live in memory, carry the revocation
// epoch they were minted under, and RevokeSessions ends every one at once
// without a restart.
const sessionTTL = 12 * time.Hour

// initDataMintWindow is how long one initData payload may present itself
// after its first use. The page fires several calls before the first
// response hands it the session header, so the same payload inside this
// window is answered with the same session rather than a new one. After it,
// the payload is spent: a replay mints nothing, even inside the bootstrap
// freshness window, and revoking the session cannot be undone by replaying
// the payload that minted it.
const initDataMintWindow = time.Minute

// maxSessionsPerUser bounds live minted sessions for the one admitted user.
// Minting past it evicts the oldest, so a launch loop cannot accumulate
// unbounded admin bearers.
const maxSessionsPerUser = 8

// sessionHeader carries a minted session back to the page, which sends it as
// "Authorization: Ceraa <token>". A header rather than a cookie on purpose:
// the Mini App runs in a third-party iframe on Telegram Web, where browsers
// drop SameSite cookies, and a header cannot be attached by another origin
// without a CORS grant this server never gives.
const sessionHeader = "X-Ceraa-Session"

// authFailureLimit is how many refused requests are tolerated per window. The
// surface is reachable from the internet through the tunnel and every refusal
// is a log line, so without a cap anyone can spend the operator's disk. The
// window is generous for one person and hostile to a flood.
const (
	authFailureLimit  = 60
	authFailureWindow = time.Minute
)

// listenAddress is the default bind. Loopback only, so the port is reachable
// from this machine and from nothing else.
const listenAddress = "127.0.0.1:8787"

// assetPattern is the mux pattern for the shell. It is named because Handler
// compares the matched pattern against it to decide which requests may arrive
// without a credential, and a bare "/" in that comparison would be a coincidence
// rather than a decision.
const assetPattern = "/"

// apiPrefix is the namespace holding everything that carries data. It is refused
// without a credential even on paths that match no route.
const apiPrefix = "/api/"

// maxSessions bounds the list endpoint. The store has no index, so listing
// means opening every file, and a personal history grows longer than anyone
// scrolls.
const maxSessions = 50

// warn reports a refused request to the operator. It is a variable so a test
// can see what was said without installing a logger first.
var warn = func(message string) { logger.Warn(message) }

// note reports a step that succeeded and was worth knowing about. warn is for
// refusals; fetching a client the operator asked for is neither, and routing
// ordinary work through warn would train an operator to skip the warnings.
var note = func(message string) { logger.Info(message) }

// ErrMissingInitData is the refusal for a request that carries no payload to
// verify. It is separate from a bad signature so the log can tell a browser
// opened directly from a token that has been tampered with.
var ErrMissingInitData = errors.New("no init data")

// errSession is the refusal for a session token that is unknown or expired.
// It is separate from a bad initData signature so the page can tell that it
// should stop presenting the token.
var errSession = errors.New("session is not valid")

// Enabled reports whether the Mini App surface was asked for.
//
// On unless it is explicitly turned off, which is the opposite of how this read
// while the surface was new: it opened only for an operator who asked. A working
// surface that has to be configured before it exists is one nobody sets up, so
// the question changed from "who is exposed" to "who is left with a feature that
// silently does nothing" — and for a single-operator bot the second is the worse
// answer.
//
// So the explicit values are a list of ways to say no, and everything else is
// yes. That does mean a misspelled setting lands on open rather than closed,
// which is the trade and is stated here rather than discovered later.
func Enabled() bool {
	switch strings.ToLower(strings.TrimSpace(envs.Get("MINIAPP"))) {
	case "0", "false", "no", "off", "none", "disabled":
		return false
	default:
		return true
	}
}

// Config is everything the server is handed; it holds no other state.
type Config struct {
	// Token is the bot token initData is signed with.
	Token string
	// AllowID is the one user id allowed in, matched exactly as the bot matches
	// it, so the two surfaces cannot disagree about who is admitted.
	AllowID int64
	// Store is read for sessions. It is never written from here.
	Store *sessionstore.Store
	// WorkspaceRoot is the tree session bundles may read files from and
	// restore them into. Empty leaves bundles to the files directory only.
	WorkspaceRoot string
	// Bus carries live events. Nil disables the stream rather than panicking.
	Bus *event.Bus
	// Address overrides the loopback default, for a caller that needs a
	// different port rather than a different posture.
	Address string
	// SessionID is the conversation this surface writes to. It is never one of
	// the Telegram sessions: two frontends fighting over one transcript is the
	// race that motivated a separate surface in the first place.
	SessionID string
	// Control is the transport-neutral facade for this surface's own session.
	Control sessioncontrol.Service
	// this package never imports one and a reader that has been admitted still
	// cannot reach a tool through here.
	Prompt func(context.Context, string) error
	// AnswerPermission and AnswerQuestion are the two decisions a run can stop
	// and wait for. Injected for the same reason: the manager that owns a
	// pending request stays where it is, and this surface only relays a choice.
	AnswerPermission func(requestID, decision string) bool
	AnswerQuestion   func(requestID, answer string) bool
	// Settings reads a snapshot of what a run will use, and SetSettings
	// applies a partial update. Injected because that state belongs to the
	// process running the bot; a page-serving package has no business knowing
	// which of those keys exist.
	Settings    func() map[string]any
	SetSettings func(update map[string]any) error
	// ChatSession reports which session the telegram chat opens next: the
	// chat id and the session id bound to it. Nil answers 501 like the other
	// injected concerns, so a page without the wiring says so instead of
	// showing a switcher that silently does nothing.
	ChatSession func() (int64, string, error)
	// SetChatSession rebinds the chat to the named session, the same write the
	// hub's session menu performs. The bridge keeps the map in memory and
	// saves it through, so the chat's next message opens the new session with
	// no restart.
	SetChatSession func(sessionID string) error
	// SetTimezone records the browser's zone for the owner chat. Telegram
	// carries no timezone, so this surface is where it is learned; the bot
	// stamps it on the session with the next message.
	SetTimezone func(tz string) error
	// OnTunnelSleep runs after an idle tunnel closes, with its stable
	// origin. The bot uses it to move the menu button back to the wake
	// splash immediately; awake launches stay direct-origin.
	OnTunnelSleep func(origin string)
	// AppToken is the bearer token the Ceraa Android app presents. Empty
	// disables the app surface rather than admitting everyone. It is the
	// boot value only: the pairing card can rotate or revoke it live, and
	// the running value lives on the Server, not here.
	AppToken string
	// SetAppToken persists a pairing change (generate, rotate, revoke)
	// through the config Store, the single writer of config.json. Nil
	// answers 503 on the pairing writes: a token that only lived in
	// memory would pair the phone until the next restart and then
	// silently unpair it, which is worse than refusing.
	SetAppToken func(token string) error
	// FilesDir is where app uploads and the app transcript live.
	FilesDir string
	// Control surface. One function per dashboard concern, all injected for
	// the same reason as Settings: the stores live with the bot. Each has a
	// handler in control.go, and a nil function answers 503 so a build
	// without the wiring reports itself instead of an empty account.
	Meta               func() map[string]any
	Providers          func() (string, []ProviderEntry, error)
	ProviderModels     func(ctx context.Context, id string) ([]string, string, error)
	SetActiveProvider  func(id string) error
	SaveProvider       func(id string, profile map[string]any) error
	DeleteProvider     func(id string) error
	Subscriptions      func() ([]SubscriptionEntry, error)
	SubscriptionAction func(id, action, value string) (SubscriptionFlow, error)
	Catalog            func() (map[string]any, error)
	RefreshCatalog     func() (map[string]any, error)
	RunParams          func() map[string]any
	SetRunParams       func(update map[string]any) error
	Tools              func() ([]string, []ToolEntry, error)
	SetToolAllowed     func(name string, allowed bool) error
	// Mcps reports the mcp roster for the Tools board: what is
	// installed, which lane put it there (config or the model's own
	// auto-install lane), and what each entry serves. Nil answers 503 like
	// the other injected concerns.
	Mcps    func() []McpEntry
	Secrets func() ([]SecretEntry, error)

	// Skills lists the saved skills for the Context tab. Injected like the
	// others: the directory lives with the process, not the page server.
	Skills func() ([]SkillEntry, error)

	TriggerCompaction func(sessionID string) (map[string]any, error)
	Schedules         func() ([]ScheduleJob, error)
	AddSchedule       func(job map[string]any) (string, error)
	DeleteSchedule    func(id string) error
	Stats             func() (map[string]any, error)
	// Activity feeds the dashboard's activity board from the mounted
	// project's own git history: per-day commits and churn, plus the recent
	// commits the day filter lists. The wiring owns the git root, so the
	// page server never runs git itself. Nil answers 503 like the other
	// injected concerns.
	Activity func() (map[string]any, error)
	Files    func(rel string) ([]FileEntry, error)
	// ReadFile returns one file's text for the dashboard editor. The wiring
	// layer owns the roots and the size cap; a nil function answers 503 like
	// the other injected concerns, so a build without the wiring says so.
	ReadFile func(rel string) (string, error)
	// WriteFile stores one file's text under the same roots ReadFile reads.
	// It is the dashboard's only route into the workspace, and the wiring
	// applies the same confinement the file browser lists under.
	WriteFile func(rel string, content string) error
	// DeleteFile removes one file under the same roots ReadFile and WriteFile
	// use. The wiring owns the confinement: a path that resolves outside a
	// root is refused there, not here. Nil answers 503 like the rest.
	DeleteFile func(rel string) error
	// Suggest predicts the next few lines at the editor's caret. It receives
	// the file's path, the text before the caret and the text after it, and
	// returns the code to insert. The model call lives with the wiring, so
	// the page server never reaches a provider. Nil answers 503 like the
	// other injected concerns.
	Suggest   func(path, before, after string) (string, error)
	Status    func() (map[string]any, error)
	Snapshots func() ([]SnapshotEntry, error)
	// RevertSnapshot restores the newest capture for one file, the page's
	// equivalent of the chat's /revert. The wiring owns the snapshot store
	// and the project root a relative path resolves against.
	RevertSnapshot func(path string) (SnapshotEntry, error)
	// Worktrees lists the git worktrees of the mounted project, the page's
	// equivalent of the chat's worktree menu. The wiring runs git; a root
	// that is not a repository answers Git false rather than an error, so
	// the page shows an empty state instead of a failure.
	Worktrees     func() (WorktreeList, error)
	Todos         func(sessionID string) ([]TodoEntry, error)
	Goal          func(sessionID string) (*GoalEntry, error)
	SetTodo       func(sessionID, content, status string) error
	RenameSession func(id, title string) error
	DeleteSession func(id string) error
	Projects      func() (map[string]any, error)
	SetProject    func(root string) error
	// StopActiveRun cancels the run the status endpoint is currently reporting.
	// It takes the chat id rather than a session id because that is the key a
	// live run is held under, and returns whether one was found so the button
	// can say "nothing to stop" instead of claiming a success that did nothing.
	StopActiveRun func(chatID int64) (bool, string)
	// Groups lists the Telegram groups the bot knows, and SetGroup applies
	// one partial write (enable, answer-all, daily cap). Injected like the
	// rest: group state lives with the bridge. Nil answers 503.
	Groups   func() ([]GroupEntry, error)
	SetGroup func(update GroupUpdate) error
	// Health collects the install health report inside the daemon, so
	// poll freshness and tunnel desire are the live values. Nil answers
	// 503 like the other injected concerns.
	Health func(ctx context.Context) (health.Report, error)
	// Onboarding is the problem-first setup service. Nil answers 503
	// like the other injected concerns.
	Onboarding *onboarding.Service
	// Agents is the named-agents registry. Nil answers 503 like the
	// other injected concerns; routes are owner-only either way.
	Agents *namedagents.Service
	// ContextPacks is the business context pack service. Nil answers
	// 503 like the other injected concerns; routes are owner-only.
	ContextPacks *contextpack.Service
	// Metrics is the sourced-metrics and rhythm service. Nil answers
	// 503 like the other injected concerns; routes are owner-only.
	Metrics *metrics.Service
	// FollowThrough is the durable follow-through registry. Nil
	// answers 503 like the other injected concerns; routes are
	// owner-only and reads narrow to the owner scope in the store.
	FollowThrough *followthrough.Store
}

// Server is the loopbound HTTP surface. One per process, started once and shut
// down in the deferred chain of whatever started it.
type Server struct {
	cfg      Config
	mux      *http.ServeMux
	http     *http.Server
	listener net.Listener
	// running is the web surface's one-run-at-a-time gate. It guards this
	// session only; a Telegram run holds a different key and does not contend.
	running atomic.Bool
	// stop cancels the run in flight, if there is one. It is set before the
	// goroutine starts and cleared when it ends, so a nil here and a false in
	// running always mean the same thing rather than two answers about one run.
	stopMu sync.Mutex
	stop   context.CancelFunc
	// log is the replay buffer behind both event transports. It is built in
	// New rather than on first use, so a handler and a test see the same
	// object whether or not anything has subscribed yet.
	log *eventLog
	// logOnce starts the subscriber exactly once, logMu guards the handle it
	// leaves behind, and logStop ends it on shutdown.
	logOnce sync.Once
	logMu   sync.Mutex
	logStop context.CancelFunc
	// base is what a tunnel start hangs off. Closing the surface cancels it,
	// which is how a start still waiting on a first certificate gives up at
	// once instead of holding shutdown open for the whole of its allowance.
	base       context.Context
	baseCancel context.CancelFunc
	// tunnel is the public front, when one has been asked for. tunnelMu is
	// held across the whole start rather than only around the field: two chat
	// messages arriving together must produce one route start, not two racing
	// the same profile.
	tunnelMu sync.Mutex
	tunnel   *Tunnel
	// tunnelDesired is the on-demand state: true while the owner is around
	// (prewarmed or dashboard open), false while sleeping. The watchdog
	// repairs only a desired tunnel, so an idle shutdown is never undone
	// by the loop that exists to fix a dead one.
	tunnelDesired  bool
	tunnelActivity time.Time
	// wakeMu guards lastWake, the wake relay cooldown stamp.
	wakeMu   sync.Mutex
	lastWake time.Time
	// sessions holds the sessions minted from fresh initData, keyed by a
	// random token. In memory on purpose: a restart revokes all of them.
	// sessionEpoch is the revocation generation: bumping it ends every
	// session minted under an earlier one. spentInitData records the hash
	// of each payload that has minted, so one payload mints one session.
	sessionsMu    sync.Mutex
	sessions      map[string]miniSession
	sessionEpoch  uint64
	spentInitData map[[sha256.Size]byte]spentPayload
	// authFailures is the refusal budget, keyed by surface and client
	// address. Per-address rather than process-wide: one flooder must not
	// spend the owner's budget. Tunnel callers share the loopback address,
	// so the budget never refuses a credential that verifies; it only
	// throttles and de-logs the failures themselves.
	authMu       sync.Mutex
	authFailures map[string]*failureBucket
	// app is the transcript behind the Ceraa Android app surface.
	app *appTranscript
	// appToken is the live pairing token, seeded from Config.AppToken and
	// swapped by the pairing card without a restart. Guarded by its own
	// mutex because app requests read it on every call while a rotate
	// writes it once.
	appTokenMu sync.RWMutex
	appToken   string
	// system samples host CPU, memory, network and battery for the
	// Activity board, holding previous counters for delta rates.
	system *systemSampler
}

// miniSession is one minted session: who it belongs to, the revocation
// epoch it was minted under, and when it ends.
type miniSession struct {
	user    User
	epoch   uint64
	created time.Time
	expires time.Time
}

// spentPayload is the record of one initData payload that has minted: the
// session it minted, when it first presented, and when the record may go
// (the payload is stale by then and refused on freshness alone).
type spentPayload struct {
	token     string
	firstSeen time.Time
	expires   time.Time
}

// failureBucket is one address's refusal count inside its window.
type failureBucket struct {
	window time.Time
	count  int
}

// New builds the routes without binding anything, so a test can drive the
// handlers through httptest without a socket.
// WebSessionID is the conversation this surface writes to, and the reason it
// is a constant rather than a lookup: there is one web transcript per process,
// it belongs to the one admitted user, and nothing else in the bot has a claim
// on it.
const WebSessionID = "web"

func New(cfg Config) *Server {
	if strings.TrimSpace(cfg.SessionID) == "" {
		cfg.SessionID = WebSessionID
	}
	s := &Server{cfg: cfg, log: newEventLog(), system: newSystemSampler(), appToken: cfg.AppToken}
	transcriptPath := ""
	if cfg.FilesDir != "" {
		transcriptPath = cfg.FilesDir + "/app-messages.json"
	}
	s.app = newAppTranscript(transcriptPath)
	s.base, s.baseCancel = context.WithCancel(context.Background())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /events", s.handleEvents)
	mux.HandleFunc("GET /api/events", s.handlePoll)
	mux.HandleFunc("GET /api/tunnel", s.handleTunnel)
	mux.HandleFunc("GET /api/sessions", s.handleSessions)
	mux.HandleFunc("POST /api/session/revoke", s.handleRevokeSessions)
	mux.HandleFunc("POST /prompt", s.handlePrompt)
	mux.HandleFunc("POST /api/permission", s.handlePermission)
	mux.HandleFunc("POST /api/answer", s.handleAnswer)
	mux.HandleFunc("GET /api/settings", s.handleSettings)
	mux.HandleFunc("POST /api/settings", s.handleSettings)
	mux.HandleFunc("POST /api/timezone", s.handleTimezone)
	mux.HandleFunc("GET /api/secrets", s.handleSecrets)
	mux.HandleFunc("GET /api/skills", s.handleSkills)
	mux.HandleFunc("PUT /api/secrets/{name}", s.handleSecretPut)
	mux.HandleFunc("PATCH /api/secrets/{name}", s.handleSecretPatch)
	mux.HandleFunc("DELETE /api/secrets/{name}", s.handleSecretDelete)
	mux.HandleFunc("GET /api/meta", s.handleMeta)
	mux.HandleFunc("GET /api/subscriptions", s.handleSubscriptions)
	mux.HandleFunc("POST /api/subscriptions/{id}", s.handleSubscriptionAction)
	mux.HandleFunc("GET /api/catalog", s.handleCatalog)
	mux.HandleFunc("POST /api/catalog/refresh", s.handleRefreshCatalog)
	mux.HandleFunc("GET /api/providers", s.handleProviders)
	mux.HandleFunc("GET /api/providers/{id}/models", s.handleProviderModels)
	mux.HandleFunc("POST /api/providers", s.handleSetActiveProvider)
	mux.HandleFunc("POST /api/providers/{id}", s.handleSaveProvider)
	mux.HandleFunc("DELETE /api/providers/{id}", s.handleDeleteProvider)
	mux.HandleFunc("GET /api/runparams", s.handleRunParams)
	mux.HandleFunc("POST /api/runparams", s.handleSetRunParams)
	mux.HandleFunc("GET /api/tools", s.handleTools)
	mux.HandleFunc("GET /api/mcps", s.handleMcps)
	mux.HandleFunc("POST /api/tools", s.handleSetToolAllowed)

	mux.HandleFunc("POST /api/compaction", s.handleCompaction)
	mux.HandleFunc("GET /api/schedules", s.handleSchedules)
	mux.HandleFunc("POST /api/schedules", s.handleAddSchedule)
	mux.HandleFunc("DELETE /api/schedules/{id}", s.handleDeleteSchedule)
	// Pairing: the owner-only card that mints, rotates and revokes the
	// Android app token from the phone, no terminal involved. These sit
	// behind the same initData owner gate as every other /api route; the
	// app bearer is never accepted here.
	mux.HandleFunc("GET /api/pairing", s.handlePairingStatus)
	mux.HandleFunc("POST /api/pairing/generate", s.handlePairingGenerate)
	mux.HandleFunc("POST /api/pairing/revoke", s.handlePairingRevoke)
	// App surface: the Ceraa Android app's chat contract. Routes register
	// unconditionally and the Handler gate answers a plain 404 while no
	// token is configured, so pairing can turn the surface on live
	// without rebuilding the mux or restarting the process.
	mux.HandleFunc("POST /v1/account/otp/send", s.handleAppOTPSend)
	mux.HandleFunc("POST /v1/account/otp/verify", s.handleAppOTPVerify)
	mux.HandleFunc("POST /api/auth/email-otp/send-verification-otp", s.handleAppOTPSend)
	mux.HandleFunc("POST /api/auth/sign-in/email-otp", s.handleAppOTPVerify)
	mux.HandleFunc("POST /api/auth/token", s.handleAppToken)
	mux.HandleFunc("POST /v1/messages", s.handleAppMessages)
	mux.HandleFunc("GET /v1/messages", s.handleAppMessagesSync)
	mux.HandleFunc("GET /v2/messages", s.handleAppMessagesV2)
	mux.HandleFunc("POST /v2/messages/batch", s.handleAppMessagesBatchV2)
	mux.HandleFunc("GET /v1/feature-flags", s.handleAppFeatureFlags)
	mux.HandleFunc("GET /v1/config", s.handleAppConfig)
	mux.HandleFunc("GET /v1/users/me", s.handleAppUser)
	mux.HandleFunc("POST /v1/files", s.handleAppUpload)
	mux.HandleFunc("GET /v1/files/{name}", s.handleAppFileDownload)
	mux.HandleFunc("GET /ws", s.handleAppWS)
	mux.HandleFunc("GET /api/stats", s.handleStats)
	mux.HandleFunc("GET /api/activity", s.handleActivity)
	mux.HandleFunc("GET /api/files", s.handleFiles)
	mux.HandleFunc("GET /api/files/read", s.handleFileRead)
	mux.HandleFunc("POST /api/files/write", s.handleFileWrite)
	mux.HandleFunc("POST /api/files/delete", s.handleFileDelete)
	mux.HandleFunc("POST /api/files/diff", s.handleFileDiff)
	mux.HandleFunc("POST /api/files/suggest", s.handleFileSuggest)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/onboarding", s.handleOnboarding)
	mux.HandleFunc("POST /api/onboarding/progress", s.handleOnboardingProgress)
	mux.HandleFunc("POST /api/onboarding/preview", s.handleOnboardingPreview)
	mux.HandleFunc("POST /api/onboarding/apply", s.handleOnboardingApply)
	mux.HandleFunc("POST /api/onboarding/skip", s.handleOnboardingSkip)
	mux.HandleFunc("GET /api/contextpacks", s.handleContextPacks)
	mux.HandleFunc("POST /api/contextpacks", s.handleContextPackCreate)
	mux.HandleFunc("PUT /api/contextpacks/{id}", s.handleContextPackUpdate)
	mux.HandleFunc("POST /api/contextpacks/{id}/sections", s.handleContextPackSection)
	mux.HandleFunc("DELETE /api/contextpacks/{id}", s.handleContextPackDelete)
	mux.HandleFunc("POST /api/contextpacks/match", s.handleContextPackMatch)
	mux.HandleFunc("GET /api/agents", s.handleAgents)
	mux.HandleFunc("POST /api/agents", s.handleAgentCreate)
	mux.HandleFunc("PUT /api/agents/{id}", s.handleAgentUpdate)
	mux.HandleFunc("DELETE /api/agents/{id}", s.handleAgentDelete)
	mux.HandleFunc("POST /api/agents/handoffs", s.handleAgentHandoff)
	mux.HandleFunc("POST /api/agents/handoffs/{id}/approve", s.handleAgentHandoffApprove)
	mux.HandleFunc("POST /api/agents/{id}/morning-review", s.handleAgentMorningReview)
	mux.HandleFunc("GET /api/metrics", s.handleMetrics)
	mux.HandleFunc("POST /api/metrics", s.handleMetricCreate)
	mux.HandleFunc("DELETE /api/metrics/{id}", s.handleMetricDelete)
	mux.HandleFunc("POST /api/rhythm/preview", s.handleRhythmPreview)
	mux.HandleFunc("POST /api/rhythm/apply", s.handleRhythmApply)
	mux.HandleFunc("POST /api/rhythm/draft", s.handleRhythmDraft)
	mux.HandleFunc("GET /api/followthrough", s.handleFollowThrough)
	mux.HandleFunc("POST /api/followthrough/decisions/{id}", s.handleFollowThroughAnswer)
	mux.HandleFunc("GET /api/system", s.handleSystem)
	mux.HandleFunc("GET /api/snapshots", s.handleSnapshots)
	mux.HandleFunc("POST /api/snapshots/revert", s.handleRevertSnapshot)
	mux.HandleFunc("GET /api/worktrees", s.handleWorktrees)
	mux.HandleFunc("GET /api/todos", s.handleTodos)
	mux.HandleFunc("POST /api/todos", s.handleSetTodo)
	mux.HandleFunc("GET /api/projects", s.handleProjects)
	mux.HandleFunc("POST /api/projects", s.handleSetProject)
	mux.HandleFunc("POST /api/stop", s.handleStop)
	mux.HandleFunc("GET /api/groups", s.handleGroups)
	mux.HandleFunc("GET /api/audit", s.handleAudit)
	mux.HandleFunc("GET /api/audit/export", s.handleAuditExport)
	mux.HandleFunc("GET /api/approvals", s.handleApprovals)
	mux.HandleFunc("GET /api/approvals/export", s.handleApprovalsExport)
	mux.HandleFunc("GET /api/backup", s.handleBackupList)
	mux.HandleFunc("POST /api/backup", s.handleBackupCreate)
	mux.HandleFunc("GET /api/backup/{name}", s.handleBackupDownload)
	mux.HandleFunc("POST /api/backup/verify", s.handleBackupVerify)
	mux.HandleFunc("POST /api/backup/plan", s.handleBackupPlan)
	mux.HandleFunc("POST /api/backup/restore", s.handleBackupRestore)
	mux.HandleFunc("GET /api/approvals/{id}", s.handleApprovalShow)
	mux.HandleFunc("POST /api/groups", s.handleSetGroup)
	mux.HandleFunc("POST /api/sessions/{id}", s.handleRenameSession)
	mux.HandleFunc("DELETE /api/sessions/{id}", s.handleDeleteSession)
	mux.HandleFunc("GET /api/sessions/{id}", s.handleSession)
	mux.HandleFunc("GET /api/sessions/{id}/export", s.handleSessionExport)
	mux.HandleFunc("POST /api/sessions/import", s.handleSessionImport)
	mux.HandleFunc("POST /api/sessions/{id}/cancel", s.handleCancel)
	mux.HandleFunc("GET /api/chat/session", s.handleChatSession)
	mux.HandleFunc("POST /api/chat/session", s.handleSetChatSession)
	mux.HandleFunc(assetPattern, s.handleAsset)
	s.mux = mux
	return s
}

// Handler returns the whole surface with authentication in front of it.
//
// Authentication sits outside the mux rather than inside each route, because the
// failure mode of the other arrangement is a route somebody adds later
// serving data to whoever asked first. Here an unknown path still has to pass
// the same check before it can be a 404.
//
// One route is exempt, and it has to be: the catch-all that serves the shell.
// Telegram delivers initData in the URL fragment, and a browser never sends a
// fragment to the server, so the navigation that loads index.html cannot present
// a credential. The page has to arrive before it can read the one it was opened
// with, or every launch is a bare 401 with nothing on screen to explain it.
//
// The exemption is decided by asking the mux which pattern matched rather than
// by listing paths here. Every route carrying data registers its own pattern, so
// a route added later is behind this check without anyone editing this file, and
// only the shell is open. It serves static files that hold no data, and
// resolveAsset refuses any name that escapes the directory, so opening it costs
// nothing but the shell itself.
//
// The /api/ namespace is excluded even where it matches the catch-all. A path
// under it that matches no route falls through to the asset handler, and letting
// that answer with a 404 is how a probe learns which prefixes exist. It has to
// pass the check first and be refused as unauthorised, which is what it did
// before any of this.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w, r)
		if !s.allowedHost(r.Host) {
			http.Error(w, "That request went to the wrong place, so nothing changed. Refresh and try again.", http.StatusMisdirectedRequest)
			return
		}
		// The Ceraa app has no Telegram initData. Its handlers check the app
		// bearer token themselves, so its paths skip this gate rather than
		// failing it.
		if isAppPath(r.URL.Path) {
			if s.currentAppToken() == "" {
				// No token configured means the app surface does not
				// exist. A plain 404 says so without leaking which
				// app paths a configured surface would serve.
				http.NotFound(w, r)
				return
			}
			s.mux.ServeHTTP(w, r)
			return
		}
		if s.servesShell(r) {
			s.mux.ServeHTTP(w, r)
			return
		}
		// The credential is verified before the failure budget is
		// consulted, never after. A budget checked first is a lockout
		// anyone can trigger against the owner by flooding refusals;
		// checked on the failure path only, it throttles guessing and
		// log volume while a valid session or fresh initData always
		// gets in.
		user, payload, err := s.identify(r)
		if err != nil {
			if s.recordFailure(r) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "Too many tries just now. Wait a moment and try again.", http.StatusTooManyRequests)
				return
			}
			if !errors.Is(err, ErrMissingInitData) {
				warn("Mini App request refused: " + err.Error())
			}
			http.Error(w, "This dashboard is locked. Open it again from the Ceraa Telegram bot.", http.StatusUnauthorized)
			return
		}
		actor, err := actorForUser(user, s.cfg.AllowID)
		if err != nil || !s.admitted(user) {
			if s.recordFailure(r) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "Too many tries just now. Wait a moment and try again.", http.StatusTooManyRequests)
				return
			}
			http.Error(w, "That is not yours to see.", http.StatusForbidden)
			return
		}
		if payload != "" {
			token, ok := s.claimSession(user, payload)
			if !ok {
				if s.recordFailure(r) {
					w.Header().Set("Retry-After", "60")
					http.Error(w, "Too many tries just now. Wait a moment and try again.", http.StatusTooManyRequests)
					return
				}
				warn("Mini App initData replay refused")
				http.Error(w, "This dashboard is locked. Open it again from the Ceraa Telegram bot.", http.StatusUnauthorized)
				return
			}
			w.Header().Set(sessionHeader, token)
		}
		// An authenticated dashboard request is the keep-warm signal. The
		// shell alone does not count: the watchdog probes it, and a probe
		// resetting the timer would keep the tunnel up forever.
		s.NoteTunnelActivity()
		s.mux.ServeHTTP(w, r.WithContext(withActor(r.Context(), actor)))
	})
}

// contentSecurityPolicy is the dashboard's browser contract.
//
// The served page is self-contained: React, ReactDOM and the Telegram bridge
// are inlined from vendor/ at build time and the JSX is compiled there too,
// so no script origin beyond this one is ever needed and script-src says so.
// Inline script stays allowed because the page is inline by construction;
// what the policy removes is every other origin's ability to run, frame,
// fetch or exfiltrate from the credential-bearing page. The one third party
// left is Google Fonts, named for styles and font files only, where it can
// neither run code nor read the session. frame-ancestors keeps Telegram Web
// embedding working while refusing every other framer.
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
	"font-src 'self' data: https://fonts.gstatic.com; " +
	"img-src 'self' data: blob:; " +
	"media-src 'self' data: blob:; " +
	"connect-src 'self'; " +
	"worker-src 'none'; " +
	"object-src 'none'; base-uri 'none'; form-action 'self'; " +
	"frame-ancestors 'self' https://web.telegram.org"

// setSecurityHeaders applies the responses that cost nothing and close the
// browser's default allowances.
func setSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", contentSecurityPolicy)
	if strings.HasPrefix(r.URL.Path, apiPrefix) {
		h.Set("Cache-Control", "no-store")
	}
}

// servesShell reports whether a request may be answered without a credential.
//
// The comparison goes through the mux rather than a list of paths so that a route
// added later inherits the authentication automatically. Two details of the
// pattern matter: Go writes the root as "GET /{$}" rather than "/", and a path
// under /api/ that matches nothing falls through to the catch-all, where it must
// still be refused.
func (s *Server) servesShell(r *http.Request) bool {
	_, pattern := s.mux.Handler(r)
	// The pattern may carry a method and a {$} anchor, neither of which is part
	// of the path it was registered under.
	if _, after, found := strings.Cut(pattern, " "); found {
		pattern = after
	}
	if strings.TrimSuffix(pattern, "{$}") != assetPattern {
		return false
	}
	return !strings.HasPrefix(r.URL.Path, apiPrefix)
}

// identify verifies the payload on this request, from a header or from the
// query string.
//
// The query form exists because the first request is a page navigation, and a
// navigation cannot carry a header the page has not loaded yet. That is the
// only request it is justified for, so it is honoured only when the request is
// the shell navigation; every API route must present Authorization, which is
// the form the served page uses. Anything else would accept a bearer
// credential from a URL, where it leaks through history, logs and Referer.
func (s *Server) identify(r *http.Request) (*User, string, error) {
	initData := ""
	if header := r.Header.Get("Authorization"); header != "" {
		if parts := strings.SplitN(header, " ", 2); len(parts) == 2 {
			value := strings.TrimSpace(parts[1])
			switch strings.ToLower(parts[0]) {
			case "ceraa":
				// A minted session outlives the payload that minted it: after
				// the bootstrap window the initData is stale and only this is
				// still valid. An unknown or expired token is refused rather
				// than silently retried against initData, so the page learns
				// to drop it.
				if user, ok := s.sessionUser(value); ok {
					return &user, "", nil
				}
				return nil, "", errSession
			case "tma":
				initData = value
			}
		}
	}
	if initData == "" && s.servesShell(r) {
		initData = r.URL.Query().Get("initData")
	}
	if initData == "" {
		return nil, "", ErrMissingInitData
	}
	user, err := Verify(initData, s.cfg.Token, initDataBootstrap, time.Now())
	if err != nil {
		return nil, "", err
	}
	return user, initData, nil
}

// sessionUser resolves a session token, dropping it if it has expired.
func (s *Server) sessionUser(token string) (User, bool) {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	entry, ok := s.sessions[token]
	if !ok || entry.epoch != s.sessionEpoch {
		return User{}, false
	}
	if time.Now().After(entry.expires) {
		delete(s.sessions, token)
		return User{}, false
	}
	return entry.user, true
}

// claimSession turns one verified initData payload into a session, exactly
// once. The first presentation mints; the same payload inside
// initDataMintWindow is handed the same token, because the page's first
// calls race each other before any response can teach it the session
// header. After the window, or once the minted session has been revoked or
// has expired, the payload is spent and mints nothing: replaying a captured
// payload cannot accumulate sessions or undo a revocation.
func (s *Server) claimSession(user *User, payload string) (string, bool) {
	hash := sha256.Sum256([]byte(payload))
	now := time.Now()
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	if s.sessions == nil {
		s.sessions = map[string]miniSession{}
	}
	if s.spentInitData == nil {
		s.spentInitData = map[[sha256.Size]byte]spentPayload{}
	}
	for key, entry := range s.sessions {
		if now.After(entry.expires) || entry.epoch != s.sessionEpoch {
			delete(s.sessions, key)
		}
	}
	for key, spent := range s.spentInitData {
		if now.After(spent.expires) {
			delete(s.spentInitData, key)
		}
	}
	if spent, ok := s.spentInitData[hash]; ok {
		if now.Sub(spent.firstSeen) > initDataMintWindow {
			return "", false
		}
		if _, live := s.sessions[spent.token]; !live {
			return "", false
		}
		return spent.token, true
	}
	token, err := newSessionToken()
	if err != nil {
		warn("Mini App session could not be minted: " + err.Error())
		return "", false
	}
	// Bound the live bearers for this user, evicting the oldest first.
	for {
		count := 0
		oldestKey := ""
		var oldest time.Time
		for key, entry := range s.sessions {
			if entry.user.ID != user.ID {
				continue
			}
			count++
			if oldestKey == "" || entry.created.Before(oldest) {
				oldestKey, oldest = key, entry.created
			}
		}
		if count < maxSessionsPerUser {
			break
		}
		delete(s.sessions, oldestKey)
	}
	s.sessions[token] = miniSession{
		user: *user, epoch: s.sessionEpoch,
		created: now, expires: now.Add(sessionTTL),
	}
	s.spentInitData[hash] = spentPayload{
		token: token, firstSeen: now, expires: now.Add(initDataBootstrap),
	}
	return token, true
}

// RevokeSessions ends every minted session at once by advancing the
// revocation epoch and dropping the table. A payload that minted one of
// them stays spent, so revocation cannot be undone by replay; the owner
// relaunches from Telegram for a fresh session.
func (s *Server) RevokeSessions() {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	s.sessionEpoch++
	s.sessions = map[string]miniSession{}
}

// handleRevokeSessions is the dashboard's own revocation switch: the owner
// holding any live session can end all of them, including the one making
// this request, which is the point when a session may have leaked.
func (s *Server) handleRevokeSessions(w http.ResponseWriter, r *http.Request) {
	s.RevokeSessions()
	writeJSON(w, map[string]any{"ok": true})
}

func newSessionToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

const (
	appAuthFailureLimit  = 10
	appAuthFailureWindow = time.Minute
)

// clientKey names the address a failure budget is charged to. The tunnel
// makes its callers share the loopback address, which is exactly why the
// budget is only ever consulted on the failure path: a shared bucket can
// throttle refusals, never lock out a credential that verifies. Forwarded
// headers are not read; a direct caller could forge them to dodge or to
// frame another address.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	if host == "" {
		return "unknown"
	}
	return host
}

// recordBucket spends one unit of one address's refusal budget and reports
// whether the budget was already spent before this failure, which is the
// point where refusals become 429s and stop being logged one by one.
func (s *Server) recordBucket(key string, limit int, window time.Duration) bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authFailures == nil {
		s.authFailures = map[string]*failureBucket{}
	}
	now := time.Now()
	bucket, ok := s.authFailures[key]
	if !ok || now.Sub(bucket.window) >= window {
		if !ok && len(s.authFailures) >= 4096 {
			// Bound the table: expired buckets go first, and a flood of
			// fresh addresses shares one overflow bucket rather than
			// growing memory without limit.
			for name, entry := range s.authFailures {
				if now.Sub(entry.window) >= window {
					delete(s.authFailures, name)
				}
			}
			if len(s.authFailures) >= 4096 {
				key = "overflow"
				bucket, ok = s.authFailures[key]
				if ok && now.Sub(bucket.window) < window {
					spent := bucket.count >= limit
					bucket.count++
					return spent
				}
			}
		}
		bucket = &failureBucket{window: now}
		s.authFailures[key] = bucket
	}
	spent := bucket.count >= limit
	bucket.count++
	return spent
}

// recordFailure spends one unit of the Mini App refusal budget for this
// caller and reports whether it was already spent.
func (s *Server) recordFailure(r *http.Request) bool {
	return s.recordBucket("miniapp:"+clientKey(r), authFailureLimit, authFailureWindow)
}

// recordAppAuthFailure spends one unit of the tighter app refusal budget,
// where a guess is a pairing-code attempt rather than a page probe.
func (s *Server) recordAppAuthFailure(r *http.Request) bool {
	return s.recordBucket("app:"+clientKey(r), appAuthFailureLimit, appAuthFailureWindow)
}

// allowedHost reports whether a Host header names this surface.
//
// DNS rebinding is the attack: a name the attacker controls resolves to
// loopback, the browser then treats this surface as same-origin with the
// attacker's page, and only the credential stands in the way. IP literals
// cannot rebind, localhost is this machine by definition, and the tunnel
// host has one exact shape. Any other DNS name is refused unless the
// operator named it in CERAA_MINIAPP_ALLOWED_HOSTS, which is the reverse
// proxy case.
func (s *Server) allowedHost(host string) bool {
	name := strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(name); err == nil {
		name = h
	}
	name = strings.TrimSuffix(strings.Trim(name, "[]"), ".")
	if name == "" {
		return false
	}
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return true
	}
	if net.ParseIP(name) != nil {
		return true
	}
	if validTunnelHost(name) {
		return true
	}
	for _, allowed := range strings.Split(envs.Get("MINIAPP_ALLOWED_HOSTS"), ",") {
		if strings.EqualFold(strings.TrimSpace(allowed), name) {
			return true
		}
	}
	return false
}

// admitted mirrors the bot's own gate on the user id alone. A Mini App has a
// user and no chat, so the chat half of the bot's comparison has nothing to
// match against and is left out rather than guessed at.
func (s *Server) admitted(user *User) bool {
	return s.cfg.AllowID > 0 && user.ID == s.cfg.AllowID
}

// loopbackBind reports whether an address binds loopback only. An empty
// host binds every interface and a hostname is not loopback by assertion,
// so both count as widening.
func loopbackBind(address string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return false
	}
	host = strings.TrimSuffix(strings.Trim(strings.ToLower(host), "[]"), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Start binds the loopback socket and serves in the background.
func (s *Server) Start() error {
	address := s.cfg.Address
	if address == "" {
		address = strings.TrimSpace(envs.Get("MINIAPP_ADDR"))
	}
	if address == "" {
		address = listenAddress
	}
	if !loopbackBind(address) {
		// Widening the bind publishes an admin surface to the network
		// the machine sits on. That is a decision, not a side effect of
		// an address string, so it needs its own explicit yes.
		switch strings.ToLower(strings.TrimSpace(envs.Get("MINIAPP_ALLOW_REMOTE_BIND"))) {
		case "1", "true", "yes":
			warn("Mini App binding non-loopback address " + address + " (CERAA_MINIAPP_ALLOW_REMOTE_BIND is set)")
		default:
			return fmt.Errorf("refusing non-loopback Mini App bind %q: set CERAA_MINIAPP_ALLOW_REMOTE_BIND=1 to publish it to the local network", address)
		}
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", address, err)
	}
	s.listener = listener
	// The buffer is filled from the moment the surface is up rather than from
	// the moment a reader first asks, so a run started from elsewhere in the
	// process is not missing from a page that opens a second later.
	s.ensureLog()
	s.http = &http.Server{Handler: s.Handler()}
	go s.idleTunnelLoop()
	s.startWakeRelay()
	go func() {
		if err := s.http.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			warn("Mini App server stopped: " + err.Error())
		}
	}()
	return nil
}

// Address is where the server is actually listening, which is not the address
// it was asked for when the caller passed port zero.
func (s *Server) Address() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// StartTunnel puts this surface on the internet and returns its stable
// origin.
//
// Idempotent on purpose. Route add is idempotent for the same target and the
// identity behind the origin persists, so a restart returns the same address;
// recording the tunnel here as well means a second caller is handed that
// address without another round trip to the client.
//
// The whole start runs under tunnelMu, so a second caller waits for the first
// rather than racing it. That is also why the handshake does not run inside
// close: the caller above holds nothing while it waits, and closing cancels the
// context the wait is on.
func (s *Server) StartTunnel() (string, error) {
	s.tunnelMu.Lock()
	defer s.tunnelMu.Unlock()
	s.tunnelDesired = true
	s.tunnelActivity = time.Now()
	if s.tunnel != nil {
		return s.tunnel.Origin(), nil
	}
	// Checked before anything else, because a surface that has been closed
	// keeps the fields that made it work: the listener address still reads
	// back and would happily be advertised for a port nobody is accepting on.
	if s.base.Err() != nil {
		return "", errors.New("the Mini App surface has been shut down")
	}
	if s.listener == nil {
		return "", errors.New("the Mini App surface is not listening")
	}
	address := "http://" + s.Address()
	// Resolved once rather than per attempt, so that a copy fetched for
	// this request is logged by something that knows it was this request
	// that fetched it.
	command, provisioning := resolveTunnelClient()
	if command == "" {
		return "", errors.New(provisioning)
	}
	if provisioning != "" {
		note("Mini App tunnel client: " + provisioning)
	}
	start := func() (*Tunnel, error) {
		return startTunnel(s.base, command, address)
	}
	tunnel, err := retryTunnel(s.base, start)
	if err != nil {
		return "", err
	}
	s.tunnel = tunnel
	return tunnel.Origin(), nil
}

// EnsureTunnel returns the public origin, restarting the tunnel when the
// service behind it has stopped or the address no longer answers. The origin
// is stable, so the restart returns the same address it replaces.
//
// StartTunnel alone cannot do this, because it hands back the recorded origin
// whenever a tunnel is recorded, including one whose service stopped minutes
// ago. That is the difference between a caller that recovers and one that
// republishes a corpse on every tick.
func (s *Server) EnsureTunnel() (string, error) {
	s.tunnelMu.Lock()
	if !s.tunnelDesired {
		// Sleeping on purpose. Repairing this would undo the idle
		// shutdown within one watchdog tick.
		s.tunnelMu.Unlock()
		return "", nil
	}
	if s.tunnel != nil {
		if !s.tunnel.Gone() {
			origin := s.tunnel.Origin()
			// A connected service can still front a dead address: the
			// connection drops without the status noticing it is unserved.
			// Probe before trusting the origin.
			if err := probeOrigin(origin); err == nil {
				s.tunnelMu.Unlock()
				return origin, nil
			} else {
				logger.Info("Mini App tunnel address unreachable (" + err.Error() + "); restarting the tunnel")
			}
		} else {
			// The service is stopped. Closing runs down, which is harmless
			// over a stopped service, and the restart below brings the same
			// origin back.
			logger.Info("Mini App tunnel service stopped; restarting the tunnel")
		}
		s.tunnel.Close()
		s.tunnel = nil
	}
	s.tunnelMu.Unlock()
	return s.StartTunnel()
}

// probeOrigin checks that a tunnel's public address still answers over the
// internet.
//
// Gone only sees what the client's status reports. A tunnel can die the other
// way: the service reports connected while its connection has dropped,
// leaving a stable origin that answers nothing behind a status that looks
// perfectly alive. Probing is the read that distinguishes the two, so a
// caller that would otherwise republish a corpse asks here first.
//
// Conservative on purpose: transport errors and 5xx count as dead, anything
// else, including the 4xx a healthy surface can answer to an unusual client,
// counts as alive. Two attempts ride out a momentary blip so a live tunnel is
// not torn down behind a caller's back.
func probeOrigin(origin string) error {
	client := httppool.With(6 * time.Second)
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		resp, probeErr := client.Get(origin)
		if probeErr != nil {
			err = probeErr
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode >= 500 {
			err = fmt.Errorf("status %d", resp.StatusCode)
			continue
		}
		return nil
	}
	return err
}

// TunnelGone reports whether a tunnel was opened and its service has since stopped.
func (s *Server) TunnelGone() bool {
	s.tunnelMu.Lock()
	defer s.tunnelMu.Unlock()
	return s.tunnel != nil && s.tunnel.Gone()
}

// TunnelAddress is the public origin, or "" when the surface has none. It
// never starts one: reading a value and creating a process are different
// requests, and a handler that does both has a side effect its method name
// does not admit to.
func (s *Server) TunnelAddress() string {
	s.tunnelMu.Lock()
	defer s.tunnelMu.Unlock()
	if s.tunnel == nil {
		return ""
	}
	return s.tunnel.Origin()
}

// CloseTunnel disconnects the current tunnel and reports the origin that was
// in use.
//
// Closing runs down: the service disconnects, while the identity and route
// persist. The next StartTunnel therefore brings back the same stable
// address, which is what makes a purge a restart of the tunnel rather than a
// change of address.
func (s *Server) CloseTunnel() string {
	s.tunnelMu.Lock()
	tunnel := s.tunnel
	s.tunnel = nil
	s.tunnelDesired = false
	s.tunnelMu.Unlock()
	if tunnel == nil {
		return ""
	}
	origin := tunnel.Origin()
	tunnel.Close()
	return origin
}

// PrewarmTunnel wakes the tunnel in the background on owner interaction,
// so by the time Dashboard is tapped it is already warm. Nonblocking and
// idempotent: a warm tunnel just gets its keep-warm window refreshed.
func (s *Server) PrewarmTunnel() {
	if !TunnelEnabled() || s.base.Err() != nil {
		return
	}
	s.tunnelMu.Lock()
	already := s.tunnel != nil && !s.tunnel.Gone()
	s.tunnelDesired = true
	s.tunnelActivity = time.Now()
	s.tunnelMu.Unlock()
	if already {
		return
	}
	go func() {
		if _, err := s.EnsureTunnel(); err != nil {
			logger.Warn("Mini App tunnel prewarm: " + err.Error())
		}
	}()
}

// NoteTunnelActivity refreshes the keep-warm window.
func (s *Server) NoteTunnelActivity() {
	s.tunnelMu.Lock()
	s.tunnelActivity = time.Now()
	s.tunnelMu.Unlock()
}

// TunnelDesired reports whether the tunnel should be up right now.
func (s *Server) TunnelDesired() bool {
	s.tunnelMu.Lock()
	defer s.tunnelMu.Unlock()
	return s.tunnelDesired
}

// IdleShutdownTunnel sleeps the tunnel when the keep-warm window has run
// out. Identity and route persist, so the next wake returns the same origin.
func (s *Server) IdleShutdownTunnel(now time.Time) bool {
	idle := TunnelIdleTimeout()
	if idle <= 0 {
		return false
	}
	s.tunnelMu.Lock()
	if s.tunnel == nil || !s.tunnelDesired || now.Sub(s.tunnelActivity) < idle {
		s.tunnelMu.Unlock()
		return false
	}
	tunnel := s.tunnel
	s.tunnel = nil
	s.tunnelDesired = false
	s.tunnelMu.Unlock()
	origin := tunnel.Origin()
	tunnel.Close()
	logger.Info("Mini App tunnel sleeping after " + idle.String() + " idle")
	if s.cfg.OnTunnelSleep != nil {
		go s.cfg.OnTunnelSleep(origin)
	}
	return true
}

func (s *Server) idleTunnelLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.base.Done():
			return
		case now := <-ticker.C:
			s.IdleShutdownTunnel(now)
		}
	}
}

// handleTunnel reports where this surface is reachable from outside the
// machine, so the page can show the address it is being read through without
// the answer having to come back through chat.
func (s *Server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"url": s.TunnelAddress()})
}

// Close shuts the listener down. It runs before whatever owns the process tears
// down the tools, so nothing observes a port that still accepts while the
// process is half gone.
// Close stops a run in flight before the listener goes. The deferred chain
// shuts this down before the tools it started are torn down, and a run left
// going through that would be working on a process nobody is listening to.
func (s *Server) Close() error {
	s.stopMu.Lock()
	cancel := s.stop
	s.stopMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return s.close()
}

// close is the part of Close that touches the listener.
func (s *Server) close() error {
	// Before the mutex below, not after: a handshake still holding it has to
	// give up first, and cancelling its context is what makes it. Taking the
	// lock first would wait out the whole startup allowance on the way down.
	s.baseCancel()
	s.tunnelMu.Lock()
	tunnel := s.tunnel
	s.tunnel = nil
	s.tunnelMu.Unlock()
	if tunnel != nil {
		tunnel.Close()
	}
	s.stopLog()
	if s.http == nil {
		return nil
	}
	return s.http.Close()
}

// handleIndex serves the page.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	s.serveAsset(w, r, "index.html")
}

// handleAsset serves anything else on disk under the asset directory.
func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(filepath.Clean(r.URL.Path), "/")
	if name == "" || name == "." {
		s.serveAsset(w, r, "index.html")
		return
	}
	s.serveAsset(w, r, name)
}

// serveAsset sends the copy inside the binary.
//
// The binary is authoritative on purpose. It used to lose to a file in the data
// directory, which made the page an unversioned override with no marker: a
// stale copy sat there unnoticed and every fix lost an argument with it. That
// was not hypothetical. A rebuilt binary was restarted with a corrected shell
// and kept serving the old page from disk, because the disk copy outranked the
// binary and nothing said so. The fix looked applied, the button stayed broken,
// and the evidence pointed the wrong way.
//
// There is no override, and there used to be one twice over. It was first a copy
// in the data directory, then a directory named by an environment variable, and
// both were ways for a file on disk to become the page a user is shown. A brief
// opt-in variable was not enough of an answer: an installed copy has no business
// serving different content than the binary it was installed from, and every
// override is a versioned page nobody versioned.
//
// So the page is the binary, only. Editing it means rebuilding, which is the
// honest cost of a page that has to match the binary that serves it. That is the
// same rule the system prompt follows for its own reason, and the opposite rule
// the old build script claimed it followed.
//
// Editable without a rebuild and cacheable are opposites, so this says not to
// cache. Serving from disk sent Last-Modified and answered 304 from
// If-Modified-Since, and a WebView holding that chain can go on rendering an
// older revision indefinitely, which looks exactly like a fix that did not work.
func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request, name string) {
	data, contentType, found := embeddedAsset(name)
	if !found {
		http.Error(w, "I could not find that. Refresh and try again.", http.StatusNotFound)
		return
	}
	// Fonts are content-stable subsets shipped with the binary, so the
	// WebView may keep them; the page itself stays no-store above.
	if strings.HasSuffix(name, ".woff2") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-store, must-revalidate")
	}
	w.Header().Set("Content-Type", contentType)
	// Content-Length on every asset, and the pre-gzipped bytes when the
	// client accepts them. Without a length Go streams the 419KB page
	// chunked through the tunnel, and a tunnel reset mid-stream surfaces
	// in the WebView as ERR_INCOMPLETE_CHUNKED_ENCODING with no page at
	// all. Framed and gzipped it is 141KB with an exact end the proxy
	// and the client can both verify, which is also the opening speed.
	if gz, ok := embeddedAssetGz(name); ok && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
		w.Write(gz)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

// handleSessions lists what is on disk, most recently used first.
//
// The summary index answers for sessions it holds; a record that predates the
// index loads whole, and a store without an index falls back to loading every
// session the old way.
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	records, err := s.cfg.Store.Memories()
	if err != nil {
		s.handleSessionsByLoad(w, r)
		return
	}
	{
		top := records[:0]
		for _, rec := range records {
			if !sessionstore.IsSubagentID(rec.ID) {
				top = append(top, rec)
			}
		}
		records = top
	}
	sort.Slice(records, func(i, j int) bool {
		if !records[i].UpdatedAt.Equal(records[j].UpdatedAt) {
			return records[i].UpdatedAt.After(records[j].UpdatedAt)
		}
		return records[i].ID > records[j].ID
	})
	if len(records) > maxSessions {
		records = records[:maxSessions]
	}
	summaries := make([]sessionSummary, 0, len(records))
	for _, rec := range records {
		if rec.Meta != nil {
			summaries = append(summaries, sessionSummary{
				ID:        rec.ID,
				Title:     rec.Meta.Title,
				Messages:  rec.Meta.Messages,
				Runs:      rec.Meta.Runs,
				UpdatedAt: rec.UpdatedAt,
			})
			continue
		}
		sess, err := s.cfg.Store.Load(rec.ID)
		if err != nil {
			// A file another writer is mid-way through is not a reason to fail
			// the whole list; it is one entry fewer.
			continue
		}
		summaries = append(summaries, summarise(sess))
	}
	writeJSON(w, map[string]any{"sessions": summaries})
}

// handleSessionsByLoad is the pre-index list: every session loaded whole.
func (s *Server) handleSessionsByLoad(w http.ResponseWriter, r *http.Request) {
	ids, err := s.cfg.Store.ListTopLevel()
	if err != nil {
		http.Error(w, "Your chats are not available right now. Try again in a moment.", http.StatusInternalServerError)
		return
	}
	summaries := make([]sessionSummary, 0, len(ids))
	for _, id := range ids {
		sess, err := s.cfg.Store.Load(id)
		if err != nil {
			// A file another writer is mid-way through is not a reason to fail
			// the whole list; it is one entry fewer.
			continue
		}
		summaries = append(summaries, summarise(sess))
	}
	sort.Slice(summaries, func(i, j int) bool {
		if !summaries[i].UpdatedAt.Equal(summaries[j].UpdatedAt) {
			return summaries[i].UpdatedAt.After(summaries[j].UpdatedAt)
		}
		return summaries[i].ID > summaries[j].ID
	})
	if len(summaries) > maxSessions {
		summaries = summaries[:maxSessions]
	}
	writeJSON(w, map[string]any{"sessions": summaries})
}

// handleChatSession reports which session the telegram chat opens next.
func (s *Server) handleChatSession(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ChatSession == nil {
		http.Error(w, "Switching chats is not available here right now. Try again in a moment.", http.StatusNotImplemented)
		return
	}
	chatID, sessionID, err := s.cfg.ChatSession()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"chat_id": chatID, "session_id": sessionID})
}

// handleSetChatSession rebinds the telegram chat to the named session. The
// session must exist in the store: a typo should fail here rather than strand
// the chat on an id nothing loads.
func (s *Server) handleSetChatSession(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetChatSession == nil {
		http.Error(w, "Switching chats is not available here right now. Try again in a moment.", http.StatusNotImplemented)
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	id := strings.TrimSpace(body.SessionID)
	if id == "" {
		http.Error(w, "Pick a chat first, then try again.", http.StatusBadRequest)
		return
	}
	if !s.cfg.Store.Exists(id) {
		http.Error(w, "That chat is gone. Refresh to see your chats.", http.StatusNotFound)
		return
	}
	if err := s.cfg.SetChatSession(id); err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "session_id": id})
}

// handleSession returns one session's transcript beside its context and cost.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.cfg.Store.Exists(id) {
		http.Error(w, "That chat is gone. Refresh to see your chats.", http.StatusNotFound)
		return
	}
	sess, err := s.cfg.Store.Load(id)
	if err != nil {
		http.Error(w, "That chat is gone. Refresh to see your chats.", http.StatusNotFound)
		return
	}
	writeJSON(w, detailOf(sess))
}

// maxImportBytes bounds one uploaded bundle. A session with its files is
// large, but not unbounded, and an unbounded body is a disk-filling request
// from anyone holding a valid initData.
const maxImportBytes = 512 << 20

// bundleRoots are the only trees a bundle may read from or restore into.
func (s *Server) bundleRoots() []sessionbundle.Root {
	roots := []sessionbundle.Root{{Name: "files", Path: paths.FilesDir()}}
	if s.cfg.WorkspaceRoot != "" {
		roots = append([]sessionbundle.Root{{Name: "workspace", Path: s.cfg.WorkspaceRoot}}, roots...)
	}
	return roots
}

// handleSessionExport streams one session as a bundle. The bundle is built in
// a temporary file first, so an error while reading a file becomes an HTTP
// error instead of a truncated download that looks complete.
func (s *Server) handleSessionExport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.cfg.Store.Exists(id) {
		http.Error(w, "That chat is gone. Refresh to see your chats.", http.StatusNotFound)
		return
	}
	withFiles := r.URL.Query().Get("files") != "0"
	tmp, err := os.CreateTemp(s.cfg.Store.Dir(), ".export-*")
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	manifest, err := sessionbundle.Export(s.cfg.Store, id, tmp, sessionbundle.Options{WithFiles: withFiles, Roots: s.bundleRoots()})
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", id+".session.tar.gz"))
	w.Header().Set("X-Ceraa-Bundle-Files", strconv.Itoa(len(manifest.Files)))
	if info, err := tmp.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	if _, err := io.Copy(w, tmp); err != nil {
		warn("Mini App session export: " + err.Error())
	}
}

// handleSessionImport restores a bundle uploaded as the raw request body.
// Nothing is written until the whole bundle validates, so a bad upload
// leaves the store as it was.
func (s *Server) handleSessionImport(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "1"
	body := http.MaxBytesReader(w, r.Body, maxImportBytes)
	result, err := sessionbundle.Import(s.cfg.Store, body, sessionbundle.ImportOptions{
		Roots:   s.bundleRoots(),
		Force:   force,
		TempDir: s.cfg.Store.Dir(),
	})
	if err != nil {
		var exists *sessionbundle.ExistsError
		if errors.As(err, &exists) {
			writePlainError(w, err, http.StatusConflict)
			return
		}
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, result)
}

type sessionSummary struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Messages  int       `json:"messages"`
	Runs      int       `json:"runs"`
	UpdatedAt time.Time `json:"updated_at"`
}

type contextInfo struct {
	EstimatedTokens int `json:"estimated_tokens"`
	Limit           int `json:"limit"`
	Percent         int `json:"percent"`
	Messages        int `json:"messages"`
}

type costInfo struct {
	TotalUSD float64 `json:"total_usd"`
	Known    bool    `json:"known"`
}

type sessionDetail struct {
	ID       string             `json:"id"`
	Title    string             `json:"title"`
	Messages []sessionMsg       `json:"messages"`
	Context  contextInfo        `json:"context"`
	Cost     costInfo           `json:"cost"`
	Runs     []sessionstore.Run `json:"runs"`
}

// sessionMsg is a transcript entry reduced to what a chat surface renders. The
// stored message also carries usage, compaction and reasoning detail, none of
// which a transcript needs and all of which would be re-sent on every open.
type sessionMsg struct {
	Role       string `json:"role"`
	Content    string `json:"content,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`
	ToolResult string `json:"tool_result,omitempty"`
	Status     string `json:"status,omitempty"`
}

// summarise is the list view of a session.
func summarise(sess *sessionstore.Session) sessionSummary {
	summary := sessionSummary{
		ID:       sess.ID,
		Title:    sess.DisplayTitle(),
		Messages: len(sess.Messages),
		Runs:     len(sess.Runs),
	}
	if len(sess.Runs) > 0 {
		summary.UpdatedAt = sess.Runs[len(sess.Runs)-1].UpdatedAt
	}
	return summary
}

// detailOf is the open view of a session.
//
// The token estimate is the same character-count heuristic /status prints, kept
// identical on purpose: two surfaces dividing the same text differently is how
// a number stops being believed.
//
// System messages are not part of the transcript. They carry the operator's own
// instructions to the model, they are re-sent on every turn, and a chat surface
// that prints them hands the whole prompt to whoever has the session open. They
// still count toward the estimate, because they are in the context window.
func detailOf(sess *sessionstore.Session) sessionDetail {
	detail := sessionDetail{
		ID:       sess.ID,
		Title:    sess.DisplayTitle(),
		Messages: make([]sessionMsg, 0, len(sess.Messages)),
		Runs:     sess.Runs,
	}
	estimated := 0
	for _, message := range sess.Messages {
		estimated += (len(message.Content) + len(message.ToolResult) + len(message.Reasoning)) / 4
		if message.Role == llm.RoleSystem {
			continue
		}
		detail.Messages = append(detail.Messages, sessionMsg{
			Role:       string(message.Role),
			Content:    message.Content,
			ToolName:   message.ToolName,
			ToolResult: message.ToolResult,
			Status:     string(message.ResultStatus),
		})
	}
	limit := 0
	if len(sess.Runs) > 0 {
		last := sess.Runs[len(sess.Runs)-1]
		limit = last.ModelContextWindow
		if last.Cost.Known {
			detail.Cost.Known = true
		}
		for i := range sess.Runs {
			if !sess.Runs[i].Cost.Known {
				continue
			}
			detail.Cost.TotalUSD += sess.Runs[i].Cost.TotalUSD
		}
	}
	percent := 0
	if limit > 0 {
		percent = estimated * 100 / limit
	}
	detail.Context = contextInfo{
		EstimatedTokens: estimated,
		Limit:           limit,
		Percent:         percent,
		Messages:        len(sess.Messages),
	}
	return detail
}

// handleEvents streams the log as server-sent events.
//
// It reads from the buffer rather than subscribing to the bus itself, which
// is what lets a reader resume. The bus drops what nobody is listening to, so
// a reader that reconnects has been listening to nothing for the whole length
// of the gap and would otherwise rejoin part way through an answer.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Live updates are not available here right now. Refresh in a moment.", http.StatusInternalServerError)
		return
	}
	if s.cfg.Bus == nil {
		http.Error(w, "Live updates are not available right now. Refresh in a moment.", http.StatusServiceUnavailable)
		return
	}
	s.ensureLog()
	cursor, ok := cursorFrom(r, s.log.head())
	if !ok {
		http.Error(w, "That update marker did not make sense. Refresh and try again.", http.StatusBadRequest)
		return
	}

	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
		return
	}
	// The hello is what a reader measures the transport by, so it goes out
	// before anything has to happen. On a path that forwards a response as it
	// is produced the hello arrives at once; on one that holds a response
	// until it ends it never arrives at all, and the reader stops waiting.
	if _, err := fmt.Fprintf(w, "event: hello\ndata: {\"seq\":%d}\n\n", cursor); err != nil {
		return
	}
	flusher.Flush()

	// A browser left open across a network hiccup otherwise sits silent for a
	// very long time. The comment costs nothing and the client's own reconnect
	// needs to know the socket is alive.
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		items, stale, wake := s.log.since(cursor)
		if stale {
			// The buffer no longer reaches the number this reader asked from.
			// Say so, then move the cursor to the head: what follows is still
			// worth delivering, but the reader has to be told the middle is
			// gone so it can re-read the transcript rather than keep the hole.
			cursor = s.log.head()
			if _, err := fmt.Fprintf(w, "event: stale\ndata: {}\n\n"); err != nil {
				return
			}
			flusher.Flush()
			continue
		}
		if len(items) > 0 {
			for _, one := range items {
				payload, err := json.Marshal(one.Event)
				if err != nil {
					continue
				}
				if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n",
					one.Seq, one.Event.Type, payload); err != nil {
					return
				}
				cursor = one.Seq
			}
			flusher.Flush()
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-wake:
		}
	}
}

// maxPollWait is the longest one poll holds its connection open. Short enough
// that a proxy with an idle timeout of its own does not cut it first, and long
// enough that a quiet session costs one request rather than one a second.
const maxPollWait = 25 * time.Second

// pollWait turns a requested wait in milliseconds into a duration no longer
// than maxPollWait.
//
// The clamp happens on the millisecond value before the conversion. A
// time.Duration is int64 nanoseconds, so a large ms (9223372036855 is enough)
// multiplied by time.Millisecond overflows and wraps negative; the poll then
// sees a non-positive wait and answers an empty 200 at once instead of holding
// the connection open. Capping first keeps every input positive and bounded.
func pollWait(ms int) time.Duration {
	if ms < 0 {
		return 0
	}
	if limit := int64(maxPollWait / time.Millisecond); int64(ms) > limit {
		return maxPollWait
	}
	return time.Duration(ms) * time.Millisecond
}

// handlePoll answers with what a reader has not seen, and then ends.
//
// It exists because a proxy between the browser and this process can hold a
// response until it completes, which makes a stream that never completes a
// response that never arrives. A request that returns is a response that
// arrives on every path there is, so the reader asks for a batch, waits as
// long as it is willing to, and asks again.
func (s *Server) handlePoll(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Bus == nil {
		http.Error(w, "Live updates are not available right now. Refresh in a moment.", http.StatusServiceUnavailable)
		return
	}
	s.ensureLog()
	cursor, ok := cursorFrom(r, s.log.head())
	if !ok {
		http.Error(w, "That update marker did not make sense. Refresh and try again.", http.StatusBadRequest)
		return
	}
	wait := maxPollWait
	if raw := strings.TrimSpace(r.URL.Query().Get("wait")); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms < 0 {
			http.Error(w, "That wait did not make sense. Refresh and try again.", http.StatusBadRequest)
			return
		}
		if asked := pollWait(ms); asked < wait {
			wait = asked
		}
	}

	items, stale, wake := s.log.since(cursor)
	for len(items) == 0 && !stale && wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-wake:
			if !timer.Stop() {
				<-timer.C
			}
			items, stale, wake = s.log.since(cursor)
		case <-timer.C:
			wait = 0
		case <-r.Context().Done():
			timer.Stop()
			return
		}
	}

	// The cursor in the answer is where to ask from next: the last event
	// handed over when there were any, and unchanged when there were not. A
	// reader that times out on an idle session therefore asks from the same
	// place again rather than sliding forward over events it never saw.
	seq := cursor
	if stale {
		// Nothing is handed over across a gap. Replaying what still fits in
		// the buffer would put the tail of the answer on top of a transcript
		// the reader is about to re-read from disk, and the two would disagree
		// about how much of it has already been said.
		seq = s.log.head()
		items = nil
	}
	events := make([]loggedEvent, 0, len(items))
	for _, one := range items {
		events = append(events, one)
		seq = one.Seq
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(struct {
		Seq    int64         `json:"seq"`
		Stale  bool          `json:"stale,omitempty"`
		Events []loggedEvent `json:"events"`
	}{Seq: seq, Stale: stale, Events: events})
}

// maxPromptChars bounds one message. The model context window is the real
// limit, but a request that is wrong by a factor of a thousand should be
// refused before it reaches a tokenizer rather than after.
const maxPromptChars = 200_000

// handlePrompt starts one turn in this surface's session and answers
// immediately, because the reply is on the event stream and not here.
//
// A long request would tie the run to the connection: closing the tab would
// cancel work that had already been paid for. 202 says the turn was taken, and
// every subsequent line, tool call and failure is on GET /events.
func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Prompt == nil {
		http.Error(w, "Sending a message is not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPromptChars+1024))
	if err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(req.Text)
	switch {
	case text == "":
		http.Error(w, "Write something first, then send it.", http.StatusBadRequest)
		return
	case len(text) > maxPromptChars:
		http.Error(w, fmt.Sprintf("That message is too long to send here. Shorten it to under %d bytes and try again.", maxPromptChars), http.StatusRequestEntityTooLarge)
		return
	case !s.running.CompareAndSwap(false, true):
		// The equivalent of Telegram's queue, minus the queue: a second message
		// here would interleave with the first in one transcript, so the honest
		// answer is that this surface is busy.
		http.Error(w, "I am already working on something. Wait for it to finish, or stop it first.", http.StatusConflict)
		return
	}

	sessionID := s.cfg.SessionID
	// Detached from the request on purpose, for the reason above: background
	// rather than the request context, which the caller is free to abandon.
	// It is this server's context and not the caller's so that the run can be
	// stopped afterwards by somebody who did not start the request.
	ctx, cancel := context.WithCancel(context.Background())
	s.stopMu.Lock()
	s.stop = cancel
	s.stopMu.Unlock()

	go func() {
		defer func() {
			cancel()
			s.stopMu.Lock()
			s.stop = nil
			s.stopMu.Unlock()
			s.running.Store(false)
		}()
		if err := s.cfg.Prompt(ctx, text); err != nil {
			// A cancelled run is somebody pressing stop, not a failure, and
			// saying so in the stream would turn an intended action into an
			// error the reader has to interpret.
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return
			}
			warn("Mini App run failed: " + err.Error())
			// The bus here rather than the package default, so a caller that
			// supplied its own bus does not leak into a stranger's stream.
			if s.cfg.Bus != nil {
				s.cfg.Bus.Publish(event.Event{Type: event.TypeError, SessionID: sessionID, Data: map[string]any{
					"message": plainErrorText(err, http.StatusBadGateway), "stage": "dispatch",
				}})
			}
		}
	}()

	writeJSONAt(w, http.StatusAccepted, map[string]any{"accepted": true, "session": sessionID})
}

func writeJSON(w http.ResponseWriter, body any) {
	writeJSONAt(w, http.StatusOK, body)
}

// decisionRequest is the shared body of the two POSTs a run can be waiting on.
type decisionRequest struct {
	RequestID string `json:"request_id"`
	// Decision is a permission choice, Answer a question reply. They share a
	// struct because they share a shape and a set of failure modes, not because
	// a decision and an answer mean the same thing.
	Decision string `json:"decision"`
	Answer   string `json:"answer"`
}

func readDecision(w http.ResponseWriter, r *http.Request) (decisionRequest, bool) {
	var req decisionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return decisionRequest{}, false
	}
	if strings.TrimSpace(req.RequestID) == "" {
		http.Error(w, "Pick a request first, then try again.", http.StatusBadRequest)
		return decisionRequest{}, false
	}
	return req, true
}

// handlePermission relays a tool decision. The run is already waiting; this is
// only the answer to a question it asked some seconds ago.
func (s *Server) handlePermission(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AnswerPermission == nil {
		http.Error(w, "Approvals cannot be answered here right now. Answer in chat instead.", http.StatusServiceUnavailable)
		return
	}
	req, ok := readDecision(w, r)
	if !ok {
		return
	}
	if _, ok := permission.ParseDecision(req.Decision); !ok {
		http.Error(w, "Pick allow once, always allow, or deny, then try again.", http.StatusBadRequest)
		return
	}
	// The manager owns the pending table and answers false for a request that
	// is already gone: expired, answered from the chat, or never existed. A 409
	// says so without inventing a second answer.
	if !s.cfg.AnswerPermission(req.RequestID, req.Decision) {
		http.Error(w, "That request is gone. Refresh and try again.", http.StatusConflict)
		return
	}
	writeJSON(w, map[string]any{"accepted": true, "receipt_id": s.receiptIDForRequest(req.RequestID)})
}

// handleAnswer relays a question reply. The text is passed through untouched:
// this surface does not decide what a good answer is, it decides who may give
// one.
func (s *Server) handleAnswer(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AnswerQuestion == nil {
		http.Error(w, "Questions cannot be answered here right now. Answer in chat instead.", http.StatusServiceUnavailable)
		return
	}
	req, ok := readDecision(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(req.Answer) == "" {
		http.Error(w, "Write an answer first, then send it.", http.StatusBadRequest)
		return
	}
	if !s.cfg.AnswerQuestion(req.RequestID, req.Answer) {
		http.Error(w, "That question is gone. Refresh and try again.", http.StatusConflict)
		return
	}
	writeJSON(w, map[string]any{"accepted": true})
}

// handleSettings reads and writes what a run will use.
//
// One handler for both verbs: the read and the write answer the same question
// from opposite ends, and a write that does not know what a good read looks
// like drifts. A body that changes nothing is rejected rather than accepted as
// a no-op, because a save that silently did nothing is worse than an error.
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Settings == nil {
		http.Error(w, "Settings are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodGet {
		snapshot := s.cfg.Settings()
		if snapshot == nil {
			snapshot = map[string]any{}
		}
		writeJSON(w, map[string]any{"settings": snapshot})
		return
	}
	if s.cfg.SetSettings == nil {
		http.Error(w, "Settings cannot be changed here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Settings map[string]any `json:"settings"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if len(body.Settings) == 0 {
		http.Error(w, "Nothing changed. Edit a setting first, then save.", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetSettings(body.Settings); err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"settings": s.cfg.Settings()})
}

// maxSecretName and maxSecretValue bound an entry before it is encrypted. The
// store has no limits of its own, and a surface that can write should not be
// able to hand it a megabyte under a name nobody can read in a menu.
const (
	maxSecretName  = 64
	maxSecretValue = 8 << 10
)

func (s *Server) secretName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := strings.TrimSpace(r.PathValue("name"))
	switch {
	case name == "":
		http.Error(w, "Name the secret first, then try again.", http.StatusBadRequest)
		return "", false
	case len(name) > maxSecretName:
		http.Error(w, fmt.Sprintf("That secret name is too long. Shorten it to under %d bytes and try again.", maxSecretName), http.StatusBadRequest)
		return "", false
	case strings.ContainsAny(name, "\n\r\t"):
		http.Error(w, "A secret name cannot contain spaces. Fix the name and try again.", http.StatusBadRequest)
		return "", false
	case secret.IsInternal(name):
		// The same reserve the model's tools face. A name this process uses for
		// itself is not a credential the person at this page owns, and letting
		// it be overwritten from here would be how a bot token gets replaced by
		// something an attacker chose.
		http.Error(w, "That name is reserved by Ceraa. Pick another name.", http.StatusForbidden)
		return "", false
	}
	return name, true
}

// validSecretName is the shape a written name must take: SCREAMING_SNAKE_CASE,
// the form the page normalizes typed names into. It is checked on writes
// only, so a legacy entry under another shape can still be listed and
// deleted. Reserved names are refused before this runs, keeping their 403.
func validSecretName(name string) bool {
	if name == "" || len(name) > maxSecretName {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
		case i > 0 && ((r >= '0' && r <= '9') || r == '_'):
		default:
			return false
		}
	}
	return true
}

// handleSecrets lists user secrets with lengths, never values. The lengths
// are computed by the injected function, server-side, so the response carries
// numbers: a leaked response body is not a leaked key.
func (s *Server) handleSecrets(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Secrets == nil {
		http.Error(w, "Secrets are not available here right now. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	entries, err := s.cfg.Secrets()
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []SecretEntry{}
	}
	writeJSON(w, map[string]any{"secrets": entries})
}

func (s *Server) handleSecretPut(w http.ResponseWriter, r *http.Request) {
	name, ok := s.secretName(w, r)
	if !ok {
		return
	}
	if !validSecretName(name) {
		http.Error(w, "A secret name uses uppercase letters, digits, and underscores, and starts with a letter. Fix the name and try again.", http.StatusBadRequest)
		return
	}
	var body struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxSecretValue+1024)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	if body.Value == "" {
		http.Error(w, "Enter a value first, then try again.", http.StatusBadRequest)
		return
	}
	if len(body.Value) > maxSecretValue {
		http.Error(w, fmt.Sprintf("That secret value is too long to save here. Shorten it to under %d bytes and try again.", maxSecretValue), http.StatusRequestEntityTooLarge)
		return
	}
	if err := secret.SetUser(name, body.Value); err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	// The value is not echoed back, and it is not in the list either. This
	// surface can write a credential and show that one exists; it cannot read
	// one, so a leaked response body is not a leaked key.
	writeJSON(w, map[string]any{"name": name, "stored": true})
}

// handleSecretPatch edits a stored secret: rename it, replace its value, or
// both. The current value is never read back to the page; a rename moves the
// encrypted entry server-side, and a replacement is write-only like the put.
func (s *Server) handleSecretPatch(w http.ResponseWriter, r *http.Request) {
	name, ok := s.secretName(w, r)
	if !ok {
		return
	}
	var body struct {
		Name  *string `json:"name"`
		Value *string `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxSecretValue+1024)).Decode(&body); err != nil {
		http.Error(w, "That request did not make sense, so nothing changed. Refresh and try again.", http.StatusBadRequest)
		return
	}
	newName := name
	if body.Name != nil {
		newName = strings.TrimSpace(*body.Name)
		if secret.IsInternal(newName) {
			http.Error(w, "That name is reserved by Ceraa. Pick another name.", http.StatusForbidden)
			return
		}
		if !validSecretName(newName) {
			http.Error(w, "A secret name uses uppercase letters, digits, and underscores, and starts with a letter. Fix the name and try again.", http.StatusBadRequest)
			return
		}
	}
	if body.Value != nil {
		if *body.Value == "" {
			http.Error(w, "Enter a value first, then try again.", http.StatusBadRequest)
			return
		}
		if len(*body.Value) > maxSecretValue {
			http.Error(w, fmt.Sprintf("That secret value is too long to save here. Shorten it to under %d bytes and try again.", maxSecretValue), http.StatusRequestEntityTooLarge)
			return
		}
	}
	if newName == name && body.Value == nil {
		http.Error(w, "Nothing changed. Edit something first, then save.", http.StatusBadRequest)
		return
	}
	exists := false
	for _, existing := range secret.ListUser() {
		if existing == name {
			exists = true
		}
		if existing == newName && newName != name {
			http.Error(w, "A secret with that name already exists. Pick another name, or edit the one that is there.", http.StatusConflict)
			return
		}
	}
	if !exists {
		http.Error(w, "I could not find that secret. Refresh and try again.", http.StatusNotFound)
		return
	}
	if newName != name {
		if err := secret.RenameUser(name, newName); err != nil {
			writePlainError(w, err, http.StatusInternalServerError)
			return
		}
	}
	if body.Value != nil {
		if err := secret.SetUser(newName, *body.Value); err != nil {
			writePlainError(w, err, http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, map[string]any{"name": newName, "stored": true})
}

func (s *Server) handleSecretDelete(w http.ResponseWriter, r *http.Request) {
	name, ok := s.secretName(w, r)
	if !ok {
		return
	}
	found := false
	for _, existing := range secret.ListUser() {
		if existing == name {
			found = true
			break
		}
	}
	if !found {
		http.Error(w, "I could not find that secret. Refresh and try again.", http.StatusNotFound)
		return
	}
	if err := secret.Delete(name); err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"name": name, "deleted": true})
}

// handleCancel stops the run this surface started.
//
// Any other session id is a 404 rather than a 403: this surface has no handle
// on a chat's run and should not appear to. Telling a caller the route exists
// for a conversation it cannot reach would be a small lie that costs somebody
// an afternoon.
func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	if _, ok := actorFromContext(r.Context()); !ok {
		http.Error(w, "That is not yours to see.", http.StatusForbidden)
		return
	}
	if id := r.PathValue("id"); id != s.cfg.SessionID {
		http.Error(w, "That chat cannot be stopped from here. Open it and try again.", http.StatusNotFound)
		return
	}
	s.stopMu.Lock()
	cancel := s.stop
	s.stopMu.Unlock()
	if cancel == nil {
		http.Error(w, "Nothing is running, so there is nothing to stop.", http.StatusConflict)
		return
	}
	cancel()
	writeJSON(w, map[string]any{"cancelled": true})
}

func writeJSONAt(w http.ResponseWriter, status int, body any) {
	payload, err := json.Marshal(body)
	if err != nil {
		http.Error(w, "That reply could not be put together. Refresh and try again.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// Framed, never chunked: same tunnel-reset failure as the page.
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}
