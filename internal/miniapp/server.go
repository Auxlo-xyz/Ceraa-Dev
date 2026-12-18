package miniapp

import (
	"context"
	"crypto/rand"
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
	"ceraa/harness/llm"
	"ceraa/harness/sessionbundle"
	"ceraa/harness/sessioncontrol"
	"ceraa/harness/sessionstore"
	"ceraa/internal/envs"
	"ceraa/internal/httppool"
	"ceraa/internal/logger"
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

// sessionTTL bounds a minted session. It matches what a page used to get from
// initData alone, so a page left open keeps working. Sessions live in memory:
// a restart revokes every one, which is the revocation initData never had.
const sessionTTL = 24 * time.Hour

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
	// AppToken is the bearer token the Ceraa Android app presents. Empty
	// disables the app surface rather than admitting everyone.
	AppToken string
	// FilesDir is where app uploads and the app transcript live.
	FilesDir string
	// Control surface. One function per dashboard concern, all injected for
	// the same reason as Settings: the stores live with the bot. Each has a
	// handler in control.go, and a nil function answers 503 so a build
	// without the wiring reports itself instead of an empty account.
	Meta              func() map[string]any
	Providers         func() (string, []ProviderEntry, error)
	SetActiveProvider func(id string) error
	SaveProvider      func(id string, profile map[string]any) error
	DeleteProvider    func(id string) error
	Subscriptions     func() ([]SubscriptionEntry, error)
	Catalog           func() (map[string]any, error)
	RefreshCatalog    func() (map[string]any, error)
	RunParams         func() map[string]any
	SetRunParams      func(update map[string]any) error
	Tools             func() ([]string, []ToolEntry, error)
	SetToolAllowed    func(name string, allowed bool) error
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
	// sessions holds the sessions minted from fresh initData, keyed by a
	// random token. In memory on purpose: a restart revokes all of them.
	sessionsMu sync.Mutex
	sessions   map[string]miniSession
	// authFailures is the refusal budget. authMu guards the window and its
	// count; both are process-wide because the tunnel makes every caller
	// look like loopback, so there is no per-address distinction to make.
	authMu     sync.Mutex
	authWindow time.Time
	authCount  int
	// appAuthWindow/appAuthCount are the tighter refusal budget for the
	// Android app credential endpoints, where a guess is a pairing-code
	// attempt rather than a page probe.
	appAuthWindow time.Time
	appAuthCount  int
	// app is the transcript behind the Ceraa Android app surface.
	app *appTranscript
	// system samples host CPU, memory, network and battery for the
	// Activity board, holding previous counters for delta rates.
	system *systemSampler
}

// miniSession is one minted session: who it belongs to and when it ends.
type miniSession struct {
	user    User
	expires time.Time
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
	s := &Server{cfg: cfg, log: newEventLog(), system: newSystemSampler()}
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
	mux.HandleFunc("GET /api/catalog", s.handleCatalog)
	mux.HandleFunc("POST /api/catalog/refresh", s.handleRefreshCatalog)
	mux.HandleFunc("GET /api/providers", s.handleProviders)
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
	// App surface: the Ceraa Android app's chat contract. Only registered
	// when a token exists, so an unconfigured surface is a 404 rather than
	// an open door.
	if s.cfg.AppToken != "" {
		mux.HandleFunc("POST /v1/account/otp/send", s.handleAppOTPSend)
		mux.HandleFunc("POST /v1/account/otp/verify", s.handleAppOTPVerify)
		mux.HandleFunc("POST /api/auth/email-otp/send-verification-otp", s.handleAppOTPSend)
		mux.HandleFunc("POST /api/auth/sign-in/email-otp", s.handleAppOTPVerify)
		mux.HandleFunc("POST /api/auth/token", s.handleAppToken)
		mux.HandleFunc("POST /v1/messages", s.handleAppMessages)
		mux.HandleFunc("GET /v1/messages", s.handleAppMessagesSync)
		mux.HandleFunc("GET /v1/users/me", s.handleAppUser)
		mux.HandleFunc("POST /v1/files", s.handleAppUpload)
		mux.HandleFunc("GET /ws", s.handleAppWS)
	}
	mux.HandleFunc("GET /api/stats", s.handleStats)
	mux.HandleFunc("GET /api/activity", s.handleActivity)
	mux.HandleFunc("GET /api/files", s.handleFiles)
	mux.HandleFunc("GET /api/files/read", s.handleFileRead)
	mux.HandleFunc("POST /api/files/write", s.handleFileWrite)
	mux.HandleFunc("POST /api/files/delete", s.handleFileDelete)
	mux.HandleFunc("POST /api/files/diff", s.handleFileDiff)
	mux.HandleFunc("POST /api/files/suggest", s.handleFileSuggest)
	mux.HandleFunc("GET /api/status", s.handleStatus)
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
		// The Ceraa app has no Telegram initData. Its handlers check the app
		// bearer token themselves, so its paths skip this gate rather than
		// failing it.
		if s.cfg.AppToken != "" && isAppPath(r.URL.Path) {
			s.mux.ServeHTTP(w, r)
			return
		}
		if s.servesShell(r) {
			s.mux.ServeHTTP(w, r)
			return
		}
		if s.tooManyFailures() {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		user, minted, err := s.identify(r)
		if err != nil {
			if !errors.Is(err, ErrMissingInitData) {
				warn("Mini App request refused: " + err.Error())
			}
			s.recordFailure()
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		actor, err := actorForUser(user, s.cfg.AllowID)
		if err != nil {
			s.recordFailure()
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !s.admitted(user) {
			s.recordFailure()
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if minted {
			s.mintSession(w, user)
		}
		// An authenticated dashboard request is the keep-warm signal. The
		// shell alone does not count: the watchdog probes it, and a probe
		// resetting the timer would keep the tunnel up forever.
		s.NoteTunnelActivity()
		s.mux.ServeHTTP(w, r.WithContext(withActor(r.Context(), actor)))
	})
}

// setSecurityHeaders applies the responses that cost nothing and close the
// browser's default allowances.
//
// A script CSP is not among them: the page runs inline scripts and compiles JSX
// with Babel from a CDN, so any policy strict enough to stop an injected script
// would stop the page too. object-src and base-uri are the two directives that
// do not touch the scripts the page needs.
func setSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "object-src 'none'; base-uri 'none'")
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
func (s *Server) identify(r *http.Request) (*User, bool, error) {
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
					return &user, false, nil
				}
				return nil, false, errSession
			case "tma":
				initData = value
			}
		}
	}
	if initData == "" && s.servesShell(r) {
		initData = r.URL.Query().Get("initData")
	}
	if initData == "" {
		return nil, false, ErrMissingInitData
	}
	user, err := Verify(initData, s.cfg.Token, initDataBootstrap, time.Now())
	if err != nil {
		return nil, false, err
	}
	return user, true, nil
}

// sessionUser resolves a session token, dropping it if it has expired.
func (s *Server) sessionUser(token string) (User, bool) {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	entry, ok := s.sessions[token]
	if !ok {
		return User{}, false
	}
	if time.Now().After(entry.expires) {
		delete(s.sessions, token)
		return User{}, false
	}
	return entry.user, true
}

// mintSession stores a session for user and announces it in a response
// header. The map is pruned here rather than on a timer: minting is rare, and
// expired entries are exactly what a mint is about to make more of.
func (s *Server) mintSession(w http.ResponseWriter, user *User) {
	token, err := newSessionToken()
	if err != nil {
		warn("Mini App session could not be minted: " + err.Error())
		return
	}
	now := time.Now()
	s.sessionsMu.Lock()
	if s.sessions == nil {
		s.sessions = map[string]miniSession{}
	}
	for key, entry := range s.sessions {
		if now.After(entry.expires) {
			delete(s.sessions, key)
		}
	}
	s.sessions[token] = miniSession{user: *user, expires: now.Add(sessionTTL)}
	s.sessionsMu.Unlock()
	w.Header().Set(sessionHeader, token)
}

func newSessionToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// recordFailure spends one unit of the refusal budget.
func (s *Server) recordFailure() {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	now := time.Now()
	if s.authWindow.IsZero() || now.Sub(s.authWindow) >= authFailureWindow {
		s.authWindow = now
		s.authCount = 0
	}
	s.authCount++
}

const (
	appAuthFailureLimit  = 10
	appAuthFailureWindow = time.Minute
)

// recordAppAuthFailure spends one unit of the app-auth refusal budget.
func (s *Server) recordAppAuthFailure() {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	now := time.Now()
	if s.appAuthWindow.IsZero() || now.Sub(s.appAuthWindow) >= appAuthFailureWindow {
		s.appAuthWindow = now
		s.appAuthCount = 0
	}
	s.appAuthCount++
}

// tooManyAppAuthFailures reports whether the app-auth budget is spent.
func (s *Server) tooManyAppAuthFailures() bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.appAuthWindow.IsZero() || time.Since(s.appAuthWindow) >= appAuthFailureWindow {
		return false
	}
	return s.appAuthCount >= appAuthFailureLimit
}

// tooManyFailures reports whether the budget for this window is spent.
func (s *Server) tooManyFailures() bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authWindow.IsZero() || time.Since(s.authWindow) >= authFailureWindow {
		return false
	}
	return s.authCount >= authFailureLimit
}

// admitted mirrors the bot's own gate on the user id alone. A Mini App has a
// user and no chat, so the chat half of the bot's comparison has nothing to
// match against and is left out rather than guessed at.
func (s *Server) admitted(user *User) bool {
	return s.cfg.AllowID > 0 && user.ID == s.cfg.AllowID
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
	already := s.tunnel != nil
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
	tunnel.Close()
	logger.Info("Mini App tunnel sleeping after " + idle.String() + " idle")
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
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	w.Header().Set("Content-Type", contentType)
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
		http.Error(w, "session store unavailable", http.StatusInternalServerError)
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
		http.Error(w, "chat session switcher not wired", http.StatusNotImplemented)
		return
	}
	chatID, sessionID, err := s.cfg.ChatSession()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"chat_id": chatID, "session_id": sessionID})
}

// handleSetChatSession rebinds the telegram chat to the named session. The
// session must exist in the store: a typo should fail here rather than strand
// the chat on an id nothing loads.
func (s *Server) handleSetChatSession(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetChatSession == nil {
		http.Error(w, "chat session switcher not wired", http.StatusNotImplemented)
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	id := strings.TrimSpace(body.SessionID)
	if id == "" {
		http.Error(w, "session_id required", http.StatusBadRequest)
		return
	}
	if !s.cfg.Store.Exists(id) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	if err := s.cfg.SetChatSession(id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "session_id": id})
}

// handleSession returns one session's transcript beside its context and cost.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.cfg.Store.Exists(id) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	sess, err := s.cfg.Store.Load(id)
	if err != nil {
		http.Error(w, "session not found", http.StatusNotFound)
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
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	withFiles := r.URL.Query().Get("files") != "0"
	tmp, err := os.CreateTemp(s.cfg.Store.Dir(), ".export-*")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	manifest, err := sessionbundle.Export(s.cfg.Store, id, tmp, sessionbundle.Options{WithFiles: withFiles, Roots: s.bundleRoots()})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", id+".session.tar.gz"))
	w.Header().Set("X-Ceraa-Bundle-Files", strconv.Itoa(len(manifest.Files)))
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
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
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
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	if s.cfg.Bus == nil {
		http.Error(w, "event stream unavailable", http.StatusServiceUnavailable)
		return
	}
	s.ensureLog()
	cursor, ok := cursorFrom(r, s.log.head())
	if !ok {
		http.Error(w, "bad after", http.StatusBadRequest)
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
		http.Error(w, "event stream unavailable", http.StatusServiceUnavailable)
		return
	}
	s.ensureLog()
	cursor, ok := cursorFrom(r, s.log.head())
	if !ok {
		http.Error(w, "bad after", http.StatusBadRequest)
		return
	}
	wait := maxPollWait
	if raw := strings.TrimSpace(r.URL.Query().Get("wait")); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms < 0 {
			http.Error(w, "bad wait", http.StatusBadRequest)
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
		http.Error(w, "prompting is not enabled on this surface", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPromptChars+1024))
	if err != nil {
		http.Error(w, "unreadable request", http.StatusBadRequest)
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "expected a JSON object", http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(req.Text)
	switch {
	case text == "":
		http.Error(w, "text is empty", http.StatusBadRequest)
		return
	case len(text) > maxPromptChars:
		http.Error(w, fmt.Sprintf("text is longer than %d bytes", maxPromptChars), http.StatusRequestEntityTooLarge)
		return
	case !s.running.CompareAndSwap(false, true):
		// The equivalent of Telegram's queue, minus the queue: a second message
		// here would interleave with the first in one transcript, so the honest
		// answer is that this surface is busy.
		http.Error(w, "a run is already in progress", http.StatusConflict)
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
					"message": err.Error(), "stage": "dispatch",
				}})
			}
		}
	}()

	writeJSONAt(w, http.StatusAccepted, map[string]any{"accepted": true, "session": sessionID})
}

func writeJSON(w http.ResponseWriter, body any) {
	writeJSONAt(w, http.StatusOK, body)
}

// decisions are the words a manager will accept. Stated here rather than
// imported so the vocabulary the user of this API can pick from is visible in
// one place, and a typo in a request body is a 400 rather than a request id that
// matches nothing and times out five minutes later.
var decisions = map[string]bool{"allowOnce": true, "allowAlways": true, "deny": true}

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
		http.Error(w, "expected a JSON object", http.StatusBadRequest)
		return decisionRequest{}, false
	}
	if strings.TrimSpace(req.RequestID) == "" {
		http.Error(w, "request_id is empty", http.StatusBadRequest)
		return decisionRequest{}, false
	}
	return req, true
}

// handlePermission relays a tool decision. The run is already waiting; this is
// only the answer to a question it asked some seconds ago.
func (s *Server) handlePermission(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AnswerPermission == nil {
		http.Error(w, "permissions are not answerable on this surface", http.StatusServiceUnavailable)
		return
	}
	req, ok := readDecision(w, r)
	if !ok {
		return
	}
	if !decisions[req.Decision] {
		http.Error(w, "decision must be allowOnce, allowAlways or deny", http.StatusBadRequest)
		return
	}
	// The manager owns the pending table and answers false for a request that
	// is already gone: expired, answered from the chat, or never existed. A 409
	// says so without inventing a second answer.
	if !s.cfg.AnswerPermission(req.RequestID, req.Decision) {
		http.Error(w, "no pending request with that id", http.StatusConflict)
		return
	}
	writeJSON(w, map[string]any{"accepted": true})
}

// handleAnswer relays a question reply. The text is passed through untouched:
// this surface does not decide what a good answer is, it decides who may give
// one.
func (s *Server) handleAnswer(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AnswerQuestion == nil {
		http.Error(w, "questions are not answerable on this surface", http.StatusServiceUnavailable)
		return
	}
	req, ok := readDecision(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(req.Answer) == "" {
		http.Error(w, "answer is empty", http.StatusBadRequest)
		return
	}
	if !s.cfg.AnswerQuestion(req.RequestID, req.Answer) {
		http.Error(w, "no pending question with that id", http.StatusConflict)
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
		http.Error(w, "settings are not exposed on this surface", http.StatusServiceUnavailable)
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
		http.Error(w, "settings cannot be changed on this surface", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Settings map[string]any `json:"settings"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, "expected a JSON object", http.StatusBadRequest)
		return
	}
	if len(body.Settings) == 0 {
		http.Error(w, "no settings to change", http.StatusBadRequest)
		return
	}
	if err := s.cfg.SetSettings(body.Settings); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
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
		http.Error(w, "secret name is empty", http.StatusBadRequest)
		return "", false
	case len(name) > maxSecretName:
		http.Error(w, fmt.Sprintf("secret name is longer than %d bytes", maxSecretName), http.StatusBadRequest)
		return "", false
	case strings.ContainsAny(name, "\n\r\t"):
		http.Error(w, "secret name contains whitespace", http.StatusBadRequest)
		return "", false
	case secret.IsInternal(name):
		// The same reserve the model's tools face. A name this process uses for
		// itself is not a credential the person at this page owns, and letting
		// it be overwritten from here would be how a bot token gets replaced by
		// something an attacker chose.
		http.Error(w, "that name is reserved by Ceraa", http.StatusForbidden)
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
		http.Error(w, "secrets are not exposed on this surface", http.StatusServiceUnavailable)
		return
	}
	entries, err := s.cfg.Secrets()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
		http.Error(w, "secret name must be uppercase letters, digits, and underscores, starting with a letter", http.StatusBadRequest)
		return
	}
	var body struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxSecretValue+1024)).Decode(&body); err != nil {
		http.Error(w, "expected a JSON object", http.StatusBadRequest)
		return
	}
	if body.Value == "" {
		http.Error(w, "value is empty", http.StatusBadRequest)
		return
	}
	if len(body.Value) > maxSecretValue {
		http.Error(w, fmt.Sprintf("value is longer than %d bytes", maxSecretValue), http.StatusRequestEntityTooLarge)
		return
	}
	if err := secret.SetUser(name, body.Value); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
		http.Error(w, "expected a JSON object", http.StatusBadRequest)
		return
	}
	newName := name
	if body.Name != nil {
		newName = strings.TrimSpace(*body.Name)
		if secret.IsInternal(newName) {
			http.Error(w, "that name is reserved by Ceraa", http.StatusForbidden)
			return
		}
		if !validSecretName(newName) {
			http.Error(w, "secret name must be uppercase letters, digits, and underscores, starting with a letter", http.StatusBadRequest)
			return
		}
	}
	if body.Value != nil {
		if *body.Value == "" {
			http.Error(w, "value is empty", http.StatusBadRequest)
			return
		}
		if len(*body.Value) > maxSecretValue {
			http.Error(w, fmt.Sprintf("value is longer than %d bytes", maxSecretValue), http.StatusRequestEntityTooLarge)
			return
		}
	}
	if newName == name && body.Value == nil {
		http.Error(w, "nothing to change", http.StatusBadRequest)
		return
	}
	exists := false
	for _, existing := range secret.ListUser() {
		if existing == name {
			exists = true
		}
		if existing == newName && newName != name {
			http.Error(w, "a secret with that name already exists", http.StatusConflict)
			return
		}
	}
	if !exists {
		http.Error(w, "no such secret", http.StatusNotFound)
		return
	}
	if newName != name {
		if err := secret.RenameUser(name, newName); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if body.Value != nil {
		if err := secret.SetUser(newName, *body.Value); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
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
		http.Error(w, "no such secret", http.StatusNotFound)
		return
	}
	if err := secret.Delete(name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if id := r.PathValue("id"); id != s.cfg.SessionID {
		http.Error(w, "only this surface's own session can be cancelled from here", http.StatusNotFound)
		return
	}
	s.stopMu.Lock()
	cancel := s.stop
	s.stopMu.Unlock()
	if cancel == nil {
		http.Error(w, "no run in progress", http.StatusConflict)
		return
	}
	cancel()
	writeJSON(w, map[string]any{"cancelled": true})
}

func writeJSONAt(w http.ResponseWriter, status int, body any) {
	payload, err := json.Marshal(body)
	if err != nil {
		http.Error(w, "encode failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}
