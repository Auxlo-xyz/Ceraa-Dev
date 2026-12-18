package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ceraa/harness/cachewarm"
	"ceraa/harness/compaction"
	"ceraa/harness/coordinator"
	"ceraa/harness/evaluation"
	"ceraa/harness/event"
	"ceraa/harness/inbox"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/operation"
	"ceraa/harness/permission"

	"ceraa/harness/question"
	"ceraa/harness/redact"
	"ceraa/harness/sessioncontrol"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
	"ceraa/internal"
	"ceraa/internal/agent"
	"ceraa/internal/auditlog"
	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/namedagents"
	"ceraa/internal/prompt"
	"ceraa/internal/providerresolve"
	"ceraa/internal/secret"
	"ceraa/internal/subagent"
)

func credentialDebugTag(value string) string {
	return redact.Tag(value)
}

// goalObjectiveFromOutput reads the objective back out of a create_goal
// result (the goal JSON, optionally wrapped with a note) so the chat line
// can name what was set without threading tool args through the callbacks.
// scheduledTimeFromOutput reads the next run back out of the schedule tool's
// confirmation and shows it on the chat's clock with its zone.
func scheduledTimeFromOutput(output string) string {
	_, rest, ok := strings.Cut(output, "next run ")
	if !ok {
		return ""
	}
	stamp, _, _ := strings.Cut(rest, " ")
	when, err := time.Parse(time.RFC3339, strings.TrimSuffix(stamp, "."))
	if err != nil {
		return ""
	}
	return when.Local().Format("03:04 pm MST")
}

func goalObjectiveFromOutput(output string) string {
	var decoded struct {
		Objective string `json:"objective"`
		Goal      struct {
			Objective string `json:"objective"`
		} `json:"goal"`
	}
	if err := json.NewDecoder(strings.NewReader(output)).Decode(&decoded); err != nil {
		return ""
	}
	if decoded.Objective != "" {
		return strings.TrimSpace(decoded.Objective)
	}
	return strings.TrimSpace(decoded.Goal.Objective)
}

// cacheWarmers keeps one keepalive warmer per session, so a conversation's
// cache stays alive between messages and a second conversation's run cannot
// cancel the first's pending refresh.
//
// One per session rather than one per run, because the thing being kept warm
// outlives the run that wrote it: the runner is rebuilt for every turn, and the
// cache entry it wrote dies with the provider's TTL rather than with the process
// that made it. A Telegram conversation is the case this exists for. The owner
// reads, thinks, and replies minutes later, and a five-minute entry is gone by
// then, so every message re-bills the whole prompt at write price. The refresh
// is a real request with a one-token output budget: a cache read and a token,
// against the full rewrite the next turn would otherwise pay. The Mini App surface records its own recipe into the same registry, so every
// surface keeps its own prefix warm.
var cacheWarmers = cachewarm.NewRegistry(sessionCacheWarmRefresh, func(format string, args ...any) {
	logger.Info(fmt.Sprintf(format, args...))
})

// sessionCacheWarmRefresh builds the keepalive for one session: it replays the
// recipe that session's last run recorded, never another session's.
func sessionCacheWarmRefresh(sessionID string) cachewarm.Refresh {
	return func(ctx context.Context, signature string) error {
		return refreshAgentCache(sessionID, ctx, signature)
	}
}

// cacheWarmRecipe is the config one keepalive replays, kept per session.
//
// Guarded, because the timer that consumes it fires on its own goroutine while
// the next run may already be writing a new one. A stale recipe is safe rather
// than dangerous: the signature check refuses it, which costs a keepalive and
// nothing else.
//
// The recipe survives the fire rather than being dropped after it: the
// recurring re-arm re-reads the same recipe on every refresh, and it is only
// ever replaced by the same session's next run recording a fresh one. Two
// sessions interleaving cannot clobber each other any more, which is the point
// of the map.
type cacheWarmRecipe struct {
	rc       coordinator.RunnerConfig
	store    *sessionstore.Store
	registry *tool.Registry
	at       time.Time
}

const (
	// cacheWarmMaxAge bounds how long a keepalive recipe may sit unused; the
	// session it warmed has almost certainly moved on by then.
	cacheWarmMaxAge = time.Hour
	// cacheWarmMaxEntries bounds how many recipes the map holds at once.
	cacheWarmMaxEntries = 8
)

var (
	cacheWarmMu      sync.Mutex
	cacheWarmRecipes = map[string]cacheWarmRecipe{}
)

// recordCacheWarmRecipe keeps the config a keepalive needs, with the callbacks
// already stripped by the caller.
func recordCacheWarmRecipe(rc coordinator.RunnerConfig, store *sessionstore.Store, registry *tool.Registry) {
	cacheWarmMu.Lock()
	defer cacheWarmMu.Unlock()
	now := time.Now()
	for id, r := range cacheWarmRecipes {
		if now.Sub(r.at) > cacheWarmMaxAge {
			delete(cacheWarmRecipes, id)
		}
	}
	for len(cacheWarmRecipes) >= cacheWarmMaxEntries {
		oldestID, oldestAt := "", time.Time{}
		for id, r := range cacheWarmRecipes {
			if oldestAt.IsZero() || r.at.Before(oldestAt) {
				oldestID, oldestAt = id, r.at
			}
		}
		delete(cacheWarmRecipes, oldestID)
	}
	cacheWarmRecipes[rc.SessionID] = cacheWarmRecipe{rc: rc, store: store, registry: registry, at: now}
}

// refreshAgentCache is the keepalive itself. It refuses when the recipe is
// missing or the conversation moved on, which is the whole safety property.
func refreshAgentCache(sessionID string, ctx context.Context, signature string) error {
	cacheWarmMu.Lock()
	recipe := cacheWarmRecipes[sessionID]
	cacheWarmMu.Unlock()
	if recipe.store == nil || recipe.registry == nil || recipe.rc.SessionID == "" {
		return cachewarm.ErrStale
	}
	return coordinator.RefreshPromptCache(ctx, recipe.rc, recipe.registry, recipe.store, signature)
}

// agentRunDeps is everything one Telegram run's RunnerConfig is built from.
//
// A struct rather than a parameter list because the literal below reads nearly
// all of them, and a signature that long invites a transposed argument, which
// would wire the wrong store into the runner with nothing failing to compile.
type agentRunDeps struct {
	sessionID           string
	chatID              int64
	actor               runActor
	cfg                 *config.Config
	providerConfig      config.LLMProvider
	modelConfig         llm.ProviderConfig
	resolveModel        func(context.Context) (llm.ProviderConfig, error)
	reasoning           llm.ReasonLevel
	planMode            bool
	projectRoot         string
	instructionProposer instruction.Proposer
	evaluationStore     *evaluation.Store
	compactor           *compaction.Compactor
	onContent           func(string)
	onReasoning         func(string)
	onTool              func(string, toolLine)
	onAnswer            func(string)
	onStepReasoningOnly func()
	onStreamRestart     func()
	onRunStarted        func(string)
	onRunFinished       func(string, sessionstore.RunStatus)
}

// permissionPromptSubscribers counts live run event subscribers per
// session, so authorizeToolFor knows whether publishing the permission
// event will actually render a prompt.
var permissionPromptSubscribers sync.Map // sessionID -> *int32 count via atomic

func markPermissionPromptSubscriber(sessionID string) func() {
	counter, _ := permissionPromptSubscribers.LoadOrStore(sessionID, new(int32))
	n := counter.(*int32)
	atomic.AddInt32(n, 1)
	return func() { atomic.AddInt32(n, -1) }
}

func permissionPromptSubscribed(sessionID string) bool {
	counter, ok := permissionPromptSubscribers.Load(sessionID)
	return ok && atomic.LoadInt32(counter.(*int32)) > 0
}

// needsAuthorizationFor is the permission gate for one actor. Owner runs
// use the shared table. A restricted member run gates every bash call
// (bash is the universal bypass around the tool layer) and every
// connector or mcp call, read-shaped or not: those tools are removed
// from a member registry outright, and this is the second wall if one
// ever reaches the gate anyway.
func needsAuthorizationFor(actor runActor) func(string, map[string]any) bool {
	if !actor.restricted {
		return tool.NeedsPermission
	}
	return func(name string, args map[string]any) bool {
		if name == "bash" || name == "one" || name == "mcp_use" || strings.Contains(name, ".") {
			return true
		}
		return tool.NeedsPermission(name, args)
	}
}

// memberBashScope reports whether a scope+permission-key pair is a
// restricted member's call whose allow-always must never be recorded
// anywhere: bash, connector and mcp keys. The key, not the bare tool
// name, is what pending callbacks carry.
func memberBashScope(scope, permKey string) bool {
	if permKey != "bash" && !strings.HasPrefix(permKey, "one:") &&
		!strings.HasPrefix(permKey, "mcp_use:") && !strings.Contains(permKey, ".") {
		return false
	}
	owner := ownerID()
	return owner <= 0 || !strings.HasPrefix(scope, fmt.Sprintf("u%d:", owner))
}

// memberForcedCall reports whether this actor's call must be approved
// individually every time, with allow-always never recorded.
func memberForcedCall(actor runActor, name string) bool {
	return actor.restricted &&
		(name == "bash" || name == "one" || name == "mcp_use" || strings.Contains(name, "."))
}

// authorizeToolFor parks gated calls for the owner's decision, scoped to
// this actor in this chat. Allow-always is recorded in that scope only,
// and never for a restricted member's bash: that grant would silently
// convert every later command into a pre-approved one.
func authorizeToolFor(sessionID string, chatID int64, actor runActor, token string) func(context.Context, string, string, map[string]any) (bool, error) {
	scope := alwaysAllowScope(actor.userID, chatID)
	return func(ctx context.Context, callID, name string, args map[string]any) (bool, error) {
		// Remembered decisions bind to the permission key, finer than
		// the tool name (tool.PermissionKey); the prompt still shows
		// the name a human recognises.
		permKey := tool.PermissionKey(name, args)
		requester := approvalRequesterLabel(actor)
		ready := func(receiptID string) {
			event.Default.Publish(event.Event{Type: event.TypePermission, SessionID: sessionID, Data: map[string]any{"tool": name, "perm_key": permKey, "args": args, "request_id": callID, "scope": scope, "receipt_id": receiptID, "requester": requester}})
			// A background child can ask after the parent run (and its
			// event subscriber) ended. Without a live subscriber the
			// prompt would never render and the call would time out
			// denied, so send it directly to the owner. A member's
			// prompt lands in the owner's DM, naming the member.
			if token != "" && !permissionPromptSubscribed(sessionID) {
				promptChatID, promptPrefix := promptDestination(chatID)
				if promptChatID != 0 {
					sendWithKeyboard(token, promptChatID,
						permissionPromptText(promptPrefix, name, args, receiptID, requester),
						permissionKeyboard(pendingCallback{SessionID: sessionID, RequestID: callID, ChatID: promptChatID, UserID: promptAnswerer(promptChatID), Tool: permKey, Scope: scope, ReceiptID: receiptID}))
				}
			}
		}
		decision, _, err := permission.Default.CreateReceipt(ctx, permission.Request{
			SessionID: sessionID, RequestID: callID, Tool: name, PermKey: permKey,
			Scope: scope, AuditScope: approvalAuditScope(chatID),
			ChatID: strconv.FormatInt(chatID, 10),
			Requester: auditlog.Actor{
				ID: actorIDString(actor), Role: actorRoleName(actor), Source: "telegram",
			},
			Args: args, Forced: memberForcedCall(actor, name), Timeout: 5 * time.Minute,
		}, ready)
		if err != nil {
			return false, err
		}
		if decision == "allowAlways" && !memberForcedCall(actor, name) {
			permission.Default.AllowAlwaysScoped(scope, permKey)
			_ = defaultState.setAlwaysAllowScoped(scope, permKey, true)
		}
		return decision == "allowOnce" || decision == "allowAlways", nil
	}
}

// agentRunnerConfig builds the RunnerConfig for one Telegram run.
//
// Extracted whole from the run path so the memory wiring can be asserted on the
// config a run actually receives rather than on a copy assembled in a test.
// telegramPrivacyScope names a run's memory privacy scope from its
// chat. No chat known fails closed to shared-only, never owner.
func telegramPrivacyScope(chatID int64) string {
	if chatID == 0 {
		return config.PrivacyNone
	}
	return config.PrivacyScopeForChatID(chatID)
}

func agentRunnerConfig(d agentRunDeps) coordinator.RunnerConfig {
	rc := agent.BuildSessionRunner(agent.SessionRunnerDeps{
		SessionID:           d.sessionID,
		Cfg:                 d.cfg,
		Provider:            d.providerConfig,
		Model:               d.modelConfig,
		ResolveModel:        d.resolveModel,
		Reasoning:           d.reasoning,
		PlanMode:            d.planMode,
		WorkDir:             d.projectRoot,
		InstructionRoot:     d.projectRoot,
		InstructionProposer: d.instructionProposer,
		EvaluationStore:     d.evaluationStore,
		Compactor:           d.compactor,
		ForcedCompaction:    func() bool { return consumeForcedCompaction(d.sessionID) },
		NeedsAuthorization:  needsAuthorizationFor(d.actor),
		AuthorizeTool:       authorizeToolFor(d.sessionID, d.chatID, d.actor, mediaTokenOrEmpty(d.cfg)),
	})
	rc.ActorSource = "telegram"
	rc.ActorRole = actorRoleName(d.actor)
	if d.actor.userID != 0 {
		rc.ActorID = strconv.FormatInt(d.actor.userID, 10)
	} else {
		// An unresolved group actor stays unattributed rather than
		// inheriting the local-owner default: the audit log must not
		// credit the owner with a member's run.
		rc.ActorID = "unknown"
	}
	if d.chatID != 0 {
		rc.ChatID = strconv.FormatInt(d.chatID, 10)
	} else {
		// No chat known for this session: clear the owner default the
		// shared builder stamped. A group session whose binding is
		// lost must resolve to no scope, never to owner.
		rc.Scope = ""
	}
	rc.UserTimezone = defaultState.timezoneForSession(d.sessionID)
	// Telegram is the user-facing surface that renders summaries.
	rc.ToolSummaries = true
	rc.ToolWindowGeneration = defaultState.devModeGeneration()
	rc.Callbacks = coordinator.Callbacks{
		OnRunStarted:  d.onRunStarted,
		OnRunFinished: d.onRunFinished,
		// Structured events go on the bus for every surface, not just the
		// one that asked for this run. A subscriber that has no renderer of
		// its own still has to be able to watch, which is what the Mini App
		// does; it gets a delta and a call id rather than a line that was
		// already flattened into a sentence.
		OnContent: func(content string) {
			event.Default.Publish(event.Event{Type: event.TypeContent, SessionID: d.sessionID, Data: map[string]any{"delta": content}})
			if d.onContent != nil {
				d.onContent(content)
			}
		},
		OnReasoning: func(reasoning string) {
			event.Default.Publish(event.Event{Type: event.TypeThinking, SessionID: d.sessionID, Data: map[string]any{"delta": reasoning}})
			if d.onReasoning != nil {
				d.onReasoning(reasoning)
			}
		},
		OnStepReasoningOnly: func() {
			if d.onStepReasoningOnly != nil {
				d.onStepReasoningOnly()
			}
		},
		OnStreamRestart: func() {
			// The preview is emptied before OnRetry announces the wait, so
			// the fragment the dropped connection left behind is gone rather
			// than sitting on screen until the resend overwrites it.
			if d.onStreamRestart != nil {
				d.onStreamRestart()
			}
		},
		OnTaskResult: func(id, kind, state string) {
			event.Default.Publish(event.Event{Type: event.TypeSubagent, SessionID: d.sessionID, Data: map[string]any{"task_id": id, "kind": kind, "state": state}})
			if d.onTool != nil {
				d.onTool("task:"+id, toolLine{text: "\U0001F916 " + taskResultLabel(kind, state)})
			}
		},
		OnSteerPrompt: func(text string) {
			// The bus carries the full text for surfaces that render
			// structured events; the chat line stays a summary, because a
			// pasted paragraph would flood the thread it was injected into.
			event.Default.Publish(event.Event{Type: event.TypeSteer, SessionID: d.sessionID, Data: map[string]any{"text": text}})
			if d.onTool != nil {
				d.onTool("steer", toolLine{text: "\U0001F4E8 " + steerLabel(text)})
			}
		},
		OnToolStart: func(callID, name string, args map[string]any, summary string) {
			if silentTools[name] {
				return
			}
			event.Default.Publish(event.Event{Type: event.TypeToolStart, SessionID: d.sessionID, Data: map[string]any{"call_id": callID, "tool": name, "args": args, "summary": summary}})
			if d.onTool != nil {
				// The tool name is carried ahead of the label so the line can
				// read "💻 bash <command>" rather than the harness's sentence
				// about the call. parseToolActivity splits the two back apart.
				label := toolDisplayName(name)
				shown := name
				if name == "schedule" {
					// The verb is the useful bold word here, not the noun.
					shown, label = label, ""
				}
				d.onTool(callID, toolLine{text: "🔄 " + toolNameToken(shown) + label + toolArgsSummary(name, args), summary: summary})
			}
		},
		OnToolDone: func(callID, name string, result operation.ResultEvent) {
			if silentTools[name] {
				return
			}
			status := "✅"
			label := toolDisplayName(name)
			if result.Status != operation.StatusCompleted {
				status = "⚠️"
			}
			event.Default.Publish(event.Event{Type: event.TypeToolEnd, SessionID: d.sessionID, Data: map[string]any{
				"call_id": callID, "tool": name, "label": label,
				"status": string(result.Status), "outcome": toolResultLabel(result),
			}})
			if d.onTool != nil {
				// The counts ride at the end of the line and are pulled off by
				// parseToolActivity. They go here rather than into the label
				// because the rendered word is the tool name, so a label
				// suffix would be parsed and then never shown.
				counts := ""
				if delta := formatLineDelta(result); delta != "" {
					counts = " " + lineDeltaTokenPrefix + " " + delta
				}
				if name == "schedule" {
					// The job's own clock is what the reader needs, not the tool's
					// name, so the confirmation replaces the generic line.
					switch {
					case result.Status != operation.StatusCompleted:
						d.onTool(callID, toolLine{text: "✕ " + toolNameToken("Setting schedule failed")})
					case strings.HasPrefix(result.Output, "Scheduled "):
						if when := scheduledTimeFromOutput(result.Output); when != "" {
							d.onTool(callID, toolLine{text: "✓ " + toolNameToken("Schedule set") + "at · " + when})
						} else {
							d.onTool(callID, toolLine{text: "✓ " + toolNameToken("Schedule set")})
						}
					case strings.HasPrefix(result.Output, "Cancelled "):
						d.onTool(callID, toolLine{text: "✓ " + toolNameToken("Schedule cancelled")})
					default:
						d.onTool(callID, toolLine{text: "✓ " + toolNameToken("Schedule")})
					}
				} else if name == "create_goal" && result.Status == operation.StatusCompleted {
					// A goal commits the conversation, not just this run: name
					// it and say how to pause or cancel it, in the same line.
					objective := goalObjectiveFromOutput(result.Output)
					if objective != "" {
						d.onTool(callID, toolLine{text: fmt.Sprintf("%s %s🎯 Goal set: %s. It stays active across replies until done; say 'pause the goal' to pause it or 'stop the goal' to cancel it.", status, toolNameToken(name), truncateStatus(objective, 160))})
					} else {
						d.onTool(callID, toolLine{text: fmt.Sprintf("%s %s%s %s%s", status, toolNameToken(name), label, toolResultLabel(result), counts)})
					}
				} else {
					d.onTool(callID, toolLine{text: fmt.Sprintf("%s %s%s %s%s", status, toolNameToken(name), label, toolResultLabel(result), counts)})
				}
			}
		},
		OnRetry: func(err error, attempt int, delay time.Duration) {
			if d.onTool == nil {
				return
			}
			// Shown rather than logged, because a gateway backoff can be a
			// minute and the alternative is a silent wait.
			d.onTool("retry", toolLine{text: fmt.Sprintf("\u23f3 Upstream error, retrying (%d) in %s: %s",
				attempt, delay.Round(time.Second), shortProviderError(err)), kind: "retry"})
		},
		OnCompactionStart: func() {
			if d.onTool != nil {
				d.onTool("compaction", toolLine{text: "⚡ Compacting context...", kind: "compaction"})
			}
		},
		OnCompactionDone: func(ok bool, err error) {
			// The chat message is transient; the log is what survives to be
			// grepped when a morning of compaction loops needs explaining.
			// A failed fold used to leave nothing here at all.
			if !ok {
				why := "unknown"
				if d.compactor != nil {
					why = string(d.compactor.LastOutcome)
				}
				if err != nil {
					logger.Error("compaction failed (" + why + "): " + err.Error())
				} else {
					logger.Warn("compaction made no changes (" + why + ")")
				}
			}
			if d.onTool == nil {
				return
			}
			switch {
			case ok:
				d.onTool("compaction", toolLine{text: "✅ Compaction completed", kind: "compaction"})
			case err != nil:
				// The detail matters: "skipped" without it sent me looking
				// for a cooldown when the fold had failed for want of a
				// summary.
				d.onTool("compaction", toolLine{text: "⚠️ Compaction failed: " + err.Error(), kind: "compaction"})
			default:
				// ok=false with no error is a real outcome, four of them,
				// and this branch used to be absent, so the chat was left
				// showing a spinner that resolved into silence.
				// "unknown" covers a caller that wired no compactor,
				// which is the only way the outcome cannot be read.
				outcome := "unknown"
				if d.compactor != nil {
					outcome = string(d.compactor.LastOutcome)
				}
				d.onTool("compaction", toolLine{text: "⚠️ Compaction made no changes (" + outcome + ")", kind: "compaction"})
			}
		},
		// Usage and cost still stay off the bus. That was written when the
		// only production subscriber answered permission and question
		// requests, so TypeTokens and TypeCost fired on every usage delta of
		// every run into nobody; the subscriber changed, the noise did not.
		// Both are per-run totals in the session record now, which is where
		// the Mini App reads them from, so a live surface pays nothing to
		// know what a run cost.
		OnDone: func(answer string) {
			if answer != "" {
				event.Default.Publish(event.Event{Type: event.TypeComplete, SessionID: d.sessionID, Data: map[string]any{"text": answer}})
			}
			if d.onAnswer != nil && answer != "" {
				d.onAnswer(answer)
			}
		},
	}
	return rc
}

// steerLabel renders a steered prompt as the short line the chat sees. The
// full text goes into the conversation itself; the first line, trimmed, is
// what confirms it landed.
// telegramSessionControls holds the session-control service for each live
// telegram session, so sessioncontrol's full surface (Status, PendingDecisions,
// Resume, AddAttempt, AddEvidence) is reachable from the surfaces that talk to
// the bridge, not only from the CLI inspector.
var telegramSessionControls = struct {
	sync.Mutex
	m map[string]sessioncontrol.Service
}{m: map[string]sessioncontrol.Service{}}

func telegramSessionControl(sessionID string, store *sessionstore.Store, launch sessioncontrol.LaunchFunc) sessioncontrol.Service {
	telegramSessionControls.Lock()
	defer telegramSessionControls.Unlock()
	if existing, ok := telegramSessionControls.m[sessionID]; ok {
		return existing
	}
	control, err := sessioncontrol.New(sessioncontrol.Dependencies{Store: store, Launch: launch})
	if err != nil {
		return nil
	}
	telegramSessionControls.m[sessionID] = control
	return control
}

// reportOrphanTasks delivers an interrupted note for children of this session
// that never reported, which can only mean the process died with them live.
// The child's own record is the ledger: a child with no TaskState is either
// running right now or was lost, and at the start of a run nothing of this
// session's can still be running. It also marks them, so the note is not
// repeated on every later run.
func reportOrphanTasks(sessionID string, store *sessionstore.Store, runInbox *inbox.Inbox) {
	ids, err := store.List()
	if err != nil {
		return
	}
	for _, id := range ids {
		child, loadErr := store.Load(id)
		if loadErr != nil || child.ParentID != sessionID || child.Kind == "" || child.TaskState != "" {
			continue
		}
		child.TaskState = "interrupted"
		if saveErr := store.Save(child); saveErr != nil {
			continue
		}
		payload, err := json.Marshal(map[string]any{
			"task_id": id,
			"kind":    child.Kind,
			"state":   "interrupted",
			"final":   "The background task was lost when the process restarted. Re-run it if its result is still needed.",
		})
		if err != nil {
			continue
		}
		_ = runInbox.Submit(context.Background(), inbox.Submission{
			ID:       inbox.RequestID("task:" + id),
			Kind:     inbox.KindTaskResult,
			Payload:  payload,
			Received: time.Now(),
		})
	}
}

// taskResultLabel is the one-line summary of a background child's outcome.
// The full report is in the transcript; the chat line only says what happened.
func taskResultLabel(kind, state string) string {
	if kind == "" {
		kind = "task"
	}
	verb := "finished"
	switch state {
	case "failed":
		verb = "failed"
	case "stopped":
		verb = "stopped early"
	case "interrupted":
		verb = "was interrupted"
	}
	return fmt.Sprintf("Background %s %s", kind, verb)
}

func steerLabel(text string) string {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(text), "\n", 2)[0])
	runes := []rune(line)
	if len(runes) > 96 {
		return string(runes[:96]) + "\u2026"
	}
	return line
}

func runAgentContext(parent context.Context, sessionID string, user string, onContent func(string), onReasoning func(string), onTool func(string, toolLine), onAnswer func(string), onStepReasoningOnly func(), onStreamRestart func()) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	return runAgentWithConfigContext(parent, sessionID, user, cfg, onContent, onReasoning, onTool, onAnswer, onStepReasoningOnly, onStreamRestart)
}

func runAgentWithConfigContext(parent context.Context, sessionID string, user string, cfg *config.Config, onContent func(string), onReasoning func(string), onTool func(string, toolLine), onAnswer func(string), onStepReasoningOnly func(), onStreamRestart func()) error {
	return runAgentWithConfigContextAt(parent, sessionID, user, cfg, "", onContent, onReasoning, onTool, onAnswer, onStepReasoningOnly, onStreamRestart)
}

func runAgentWithConfigContextAt(parent context.Context, sessionID string, user string, cfg *config.Config, workdirOverride string, onContent func(string), onReasoning func(string), onTool func(string, toolLine), onAnswer func(string), onStepReasoningOnly func(), onStreamRestart func()) error {
	if err := parent.Err(); err != nil {
		return err
	}
	if cfg.EvaluationFile == "" {
		cfg.EvaluationFile = "evaluations.json"
	}
	store, err := sessionstore.Shared(cfg.SessionFile)
	if err != nil {
		return err
	}
	evaluationStore, err := evaluation.New(cfg.EvaluationFile)
	if err != nil {
		return err
	}
	projectRoot := workdirOverride
	if projectRoot == "" {
		projectRoot = defaultState.projectForSession(sessionID)
	}
	if projectRoot == "" {
		return errors.New("no project selected")
	}
	userText := user
	_, agentMode := defaultState.values()
	if agentMode == "plan" {
		userText = "[PLAN MODE] Do not modify files or execute commands. Produce a concrete implementation plan and ask before any state-changing action.\n\n" + userText
	}
	// One source of truth: config.json names the active provider, and this is the
	// only place a run learns it.
	//
	// This used to prefer the Telegram state and then let cfg.ActiveProvider
	// override it, so a run could use a different provider from the one the menu
	// had just saved, with no error anywhere. There is now nothing to override.
	providerID := cfg.EffectiveProviderID()
	providerConfig := activeProviderConfig(cfg, providerID)
	modelConfig := llm.FromProvider(providerConfig.URL, providerConfig.APIKey, providerConfig.Model)
	modelConfig.PromptCacheMode = providerConfig.PromptCacheMode
	modelConfig.PromptCacheTTL = providerConfig.PromptCacheTTL
	modelConfig.ServiceTier = providerConfig.ServiceTier
	modelConfig.GeminiThoughtSignatures = telegramProviderUsesGeminiThoughtSignatures(providerID, providerConfig)
	compactor := newCompactor(cfg, providerID, sessionID)
	resolveModel := providerModelResolver(providerConfig, sessionID)
	compactor.ResolveModel = resolveModel
	compactor.Learn = compaction.ChainLearn(compactor.Learn, internal.NoteLearner(internal.NoteLearnConfig{
		Main:       modelConfig,
		NotesDir:   config.NotesDir(),
		WorkDir:    projectRoot,
		SessionDir: cfg.SessionFile,
	}))

	reasoning := llm.ReasonLevel(effectiveReasoning(providerConfig, defaultState))
	// Recorded because a provider may reject or ignore a level, and the only way
	// to tell a rejected level from a model that chose not to think is to know
	// what was asked for.
	logger.Info(fmt.Sprintf("agent run: provider=%s model=%s reasoning=%q native_gemini=%v host=%s",
		providerID, providerConfig.Model, string(reasoning), llm.UsesGeminiNative(providerConfig.Model, providerConfig.URL), providerConfig.URL))
	chatID, hasChat := telegramRunOwner(parent)
	if !hasChat {
		chatID = defaultState.chatIDForSession(sessionID)
	}
	actor, hasActor := runActorFrom(parent)
	if !hasActor {
		actor = actorForChat(chatID)
	}
	compactor.PrivacyScope = telegramPrivacyScope(chatID)
	// Named agent shape: a run in an agent's dedicated session or its
	// bound topic carries the role overlay under the core prompt, the
	// profile's tool allowlist, the daily cap, and any queued
	// handoffs as a scoped prompt block. Scope is rechecked against
	// the chat, so a group agent never runs as an owner agent.
	namedAgent, hasNamedAgent := resolveNamedAgent(sessionID, chatID, actor.threadID)
	if hasNamedAgent {
		prepared, err := prepareNamedAgentRun(namedAgent, userText)
		if err != nil {
			return err
		}
		userText = prepared
	}
	registry := telegramRegistryForActor(cfg, user, chatID, actor)
	if hasNamedAgent {
		restrictRegistryForAgent(registry, namedAgent)
	}
	// Subagents are attached here, where a run knows its provider, its project and
	// its stores. Without this the task tool is registered and answers every call
	// with "no factory is attached", which is the same failure the browser tool had:
	// a tool the model can see and use that cannot do anything.
	//
	// The factory lives in internal/subagent because neither front-end may own it;
	// the wrapper below is what keeps a Telegram child on Telegram's own tool set.
	// Rule scoping is opt-in and off by default. Without credentials the
	// deterministic pass alone runs, which scopes every rule that names a real
	// path - no model, no network. Adding credentials asks a model for the rest
	// and the filesystem still decides what survives.
	instructionProposer, _ := internal.ProposeScopes(modelConfig)
	subagent.Attach(registry, &subagent.Factory{
		Cfg:             cfg,
		User:            user,
		ParentSession:   sessionID,
		ProjectRoot:     projectRoot,
		ProviderID:      providerID,
		ProviderCfg:     providerConfig,
		ResolveModel:    resolveModel,
		Reasoning:       reasoning,
		ParentPrompt:    namedAgentPrompt(namedAgent, hasNamedAgent),
		EvaluationStore: evaluationStore,
		Store:           store,
		WallClock:       operation.TaskTimeout,
		NewRegistry: func(user string) *tool.Registry {
			// Children inherit the parent's restricted registry too:
			// delegation must not widen the tool surface.
			child := telegramRegistryForActor(cfg, user, chatID, actor)
			if hasNamedAgent {
				restrictRegistryForAgent(child, namedAgent)
			}
			return child
		},
		NeedsAuthorization: needsAuthorizationFor(actor),
		PrivacyScope:       telegramPrivacyScope(chatID),
		ActorID:            actorIDString(actor),
		ActorRole:          actorRoleName(actor),
		ActorSource:        "telegram",
		ChatID:             chatID,
		AuthorizeTool:      authorizeToolFor(sessionID, chatID, actor, resolveMediaToken(cfg)),
		// Children inherit the project's rules, resolved from the same root
		// the parent's instruction store reads.
		InstructionRules: internal.InstructionRules(projectRoot, instructionProposer),
		InstructionStale: internal.InstructionStale(projectRoot),
	})

	runConfig := agentRunnerConfig(agentRunDeps{
		sessionID:           sessionID,
		chatID:              chatID,
		actor:               actor,
		cfg:                 cfg,
		providerConfig:      providerConfig,
		modelConfig:         modelConfig,
		resolveModel:        resolveModel,
		reasoning:           reasoning,
		planMode:            agentMode == "plan",
		projectRoot:         projectRoot,
		instructionProposer: instructionProposer,
		evaluationStore:     evaluationStore,
		compactor:           compactor,
		onContent:           onContent,
		onReasoning:         onReasoning,
		onTool:              onTool,
		onAnswer:            onAnswer,
		onStepReasoningOnly: onStepReasoningOnly,
		onStreamRestart:     onStreamRestart,
		onRunStarted: func(runID string) {
			if chatID, ok := telegramRunOwner(parent); ok {
				actor := sessioncontrol.Actor{ID: fmt.Sprintf("telegram:%d", chatID), Source: "telegram", ChatID: chatID}
				h := sessioncontrol.NewRunHandle(sessioncontrol.SessionID(sessionID), sessioncontrol.RunID(runID), nil, nil, permission.Default, question.Default)
				if telegramLiveRuns.Register(h) == nil && telegramLiveRuns.BindActor(h, actor) == nil {
					if value, ok := activeRuns.Load(chatID); ok {
						if active, ok := value.(*activeRun); ok {
							active.runID = runID
						}
					}
				}
			}
		},
		onRunFinished: func(runID string, _ sessionstore.RunStatus) {
			if h, found := telegramLiveRuns.LookupRun(sessioncontrol.SessionID(sessionID), sessioncontrol.RunID(runID)); found {
				h.MarkDone()
				_ = telegramLiveRuns.Unregister(h)
			}
		},
	})
	if hasNamedAgent {
		runConfig.SystemPrompt = namedAgentPrompt(namedAgent, true)
	}
	// The warmer is attached here rather than inside agentRunnerConfig: it is
	// this session's warmer, not a property of the config a test asserts on,
	// and the recipe recorded below is the thing the keepalive actually replays.
	runConfig.CacheWarmer = cacheWarmers.For(sessionID)
	// The run's inbox is its front door for mid-run prompts: the surfaces
	// submit into it while the run is live, and the runner reads it at every
	// tool boundary, so a message typed into a running task rides into that
	// task instead of queueing behind it. The registry makes it findable by
	// session for exactly the life of the run.
	// One inbox per chat for the session's whole life: the supervisor and the
	// live run take turns reading it, and it is never cleared at run end, so a
	// report delivered in the run's last moments still lands.
	var runInbox *inbox.Inbox
	if hasChat {
		runInbox = sessionRuns.inbox(chatID)
	}
	if runInbox == nil {
		var inboxErr error
		runInbox, inboxErr = inbox.New(parent, nil, 0)
		if inboxErr != nil {
			return inboxErr
		}
	}
	// Session control rides the same store and prompt queue this bridge
	// already owns: a Resume submitted against this session launches by
	// queueing a continuation note, the exact path a user message takes, so
	// an interrupted long-horizon run can be picked back up through the
	// structured control surface instead of only by retyping to the bot.
	telegramSessionControl(sessionID, store, func(_ context.Context, req sessioncontrol.LaunchRequest) (sessioncontrol.LaunchResult, error) {
		if chatID, ok := telegramRunOwner(parent); ok {
			sessionRuns.requeue(chatID,
				fmt.Sprintf("Resume the interrupted run %s: pick the work up where it stopped and finish it, or report what remains.", req.ParentRunID))
			return sessioncontrol.LaunchResult{}, nil
		}
		return sessioncontrol.LaunchResult{}, sessioncontrol.ErrNoLauncher
	})
	runConfig.Inbox = runInbox
	inbox.RegisterActive(sessionID, runInbox)
	// A background child reports through the run's inbox: the runner drains it
	// at the next tool boundary exactly like a steer. Its context derives from
	// the run, so a stop that cancels the run still stops the child, and the
	// stable per-child id makes a redelivered report dedupe instead of doubling.
	if entry, found := registry.Get("subagent"); found {
		taskTool, ok := entry.(*tool.TaskTool)
		if !ok {
			return fmt.Errorf("subagent tool has unexpected type %T", entry)
		}
		if hasChat {
			// Children derive from the session, not the run: a normal run end
			// must not cancel them. Only an explicit stop cancels this.
			taskTool.BaseContext = sessionRuns.workContext(chatID)
		} else {
			taskTool.BaseContext = parent
		}
		taskTool.Deliver = func(done tool.TaskCompletion) {
			report := inbox.TaskReport{TaskID: done.ID, Kind: done.Kind, State: done.State, Requests: done.Requests, Final: done.Final}
			// Record the outcome on the child before delivering it: a
			// restart between here and the next run must not report a
			// finished child as interrupted, and this is the only durable
			// trace that its report was handed over.
			if child, loadErr := store.Load(done.ID); loadErr == nil && child.TaskState == "" {
				child.TaskState = done.State
				_ = store.Save(child)
			}
			if hasChat {
				// Live run: read at its next boundary. Idle session: the
				// supervisor starts a run on it instead of dropping it.
				sessionRuns.submitTaskResult(chatID, report)
				return
			}
			payload, err := json.Marshal(report)
			if err != nil {
				return
			}
			_ = runInbox.Submit(context.Background(), inbox.Submission{
				ID:       inbox.RequestID("task:" + done.ID),
				Kind:     inbox.KindTaskResult,
				Payload:  payload,
				Received: time.Now(),
			})
		}
	}
	reportOrphanTasks(sessionID, store, runInbox)
	runner := coordinator.New(runConfig, store, registry)
	// A keepalive has no observer. The callbacks publish content and tool events
	// to the bus, and a ghost turn that emitted them would look like a real one
	// on every surface including the Mini App. The recipe keeps the config that
	// shapes the request and drops the config that reports it.
	//
	// It is a copy on purpose: the runner above must keep its callbacks, or the
	// live turn stops reporting and the answer never reaches the user.
	recipe := runConfig
	recipe.Callbacks = coordinator.Callbacks{}
	recordCacheWarmRecipe(recipe, store, registry)
	_, err = runner.Run(parent, userText)
	inbox.ClearActive(sessionID)
	// Steerings that arrived after the run's last tool boundary were never
	// read. They queue for the next run rather than vanishing; the chat's
	// own drain at the end of handlePrompt picks them up.
	for _, text := range inbox.DrainSteers(runInbox) {
		if hasChat {
			sessionRuns.requeue(chatID, text)
		}
	}
	if err != nil {
		event.Default.Publish(event.Event{Type: event.TypeError, SessionID: sessionID, Data: map[string]any{"message": err.Error()}})
	}
	return err
}

// silentTools are tool calls that never reach the activity feed or the event
// bus. tg_react exists to be invisible: its whole effect is a reaction on a
// message, and a running line for it would undo that, so both the bus event
// and the tool line are dropped here.
var silentTools = map[string]bool{"tg_react": true}

// telegramRegistry builds the tool set for a Telegram run.
//
// send_media is added here and not to the default registry: it needs a
// destination, and on the command line there is nowhere to send to. The sender
// closes over the token and the chat, so the model is handed a tool that can
// deliver a file without ever being able to read either.
//
// The destination is the run's actual chat, bound here so the model can
// never address another chat, least of all the owner DM from a group run.
// resolveMediaToken is the credential the send_media tool delivers with. It
// resolves in the same order the daemon does: environment first, config
// second. A stale config value must never shadow a working environment one,
// or the bot talks while its own media tool answers 401 on the same chat.
func mediaTokenOrEmpty(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return resolveMediaToken(cfg)
}

func resolveMediaToken(cfg *config.Config) string {
	if token := os.Getenv("TELEGRAM_BOT_TOKEN"); token != "" {
		return token
	}
	return config.Secret(cfg.Telegram.BotToken)
}

// memberRestrictedTools are removed from a restricted group member's
// registry outright, not merely gated: secret access, scheduling, media
// to the owner's chat, connected apps, the mcp face, goal and memory
// mutation, questions to the owner, and direct file writes. What stays
// is read-leaning: read, webfetch, websearch, recall, get_goal, bash
// (every command owner-approved), and delegation, whose children inherit
// this same registry and gate.
var memberRestrictedTools = []string{
	"list_secrets", "run_command_with_secret",
	"schedule", "send_media", "tg_react",
	"one", "mcp_use",
	"write", "edit_line", "batch_edit_file", "delete_file",
	"create_goal", "update_goal", "remember", "question",
}

func restrictRegistryForMember(registry *tool.Registry) {
	for _, name := range memberRestrictedTools {
		registry.Remove(name)
	}
	// Direct config-mcp tools are namespaced name.tool; none of them are
	// member-safe by default, mutating or not.
	for _, t := range registry.All() {
		if strings.Contains(t.Name(), ".") {
			registry.Remove(t.Name())
		}
	}
}

func telegramRegistryForActor(cfg *config.Config, user string, chatID int64, actor runActor) *tool.Registry {
	registry := telegramRegistry(cfg, user, chatID, actor)
	if actor.restricted {
		restrictRegistryForMember(registry)
	}
	return registry
}

// telegramRegistry binds chat-addressed tools to the run's actual chat and
// actor, never silently to the owner DM: an owner run in a group schedules
// and sends media in that group, under group scope. Only a run with no
// chat (owner surfaces like the Mini App) falls back to the owner DM.
func telegramRegistry(cfg *config.Config, user string, chatID int64, actor runActor) *tool.Registry {
	registry := tool.DefaultRegistryForUser(user)
	token := resolveMediaToken(cfg)
	owner := cfg.Telegram.AllowedUserID
	if owner == 0 {
		owner = defaultState.allowedUserID()
	}
	if owner == 0 {
		if parsed, err := strconv.ParseInt(os.Getenv("TELEGRAM_ALLOWED_USER_ID"), 10, 64); err == nil {
			owner = parsed
		}
	}
	if chatID == 0 {
		chatID = owner
		if actor.userID == 0 {
			actor.userID = owner
		}
	}
	role := "owner"
	if actor.restricted {
		role = "member"
	}
	registry.Register(&tool.ScheduleTool{
		SchedulerFile: cfg.SchedulerFile,
		ChatID:        chatID,
		CreatorID:     actor.userID,
		CreatorRole:   role,
		Scope:         telegramPrivacyScope(chatID),
	})
	if token != "" && chatID != 0 {
		registry.Register(&tool.SendMediaTool{Sender: newTelegramMediaSenderThread(token, chatID, actor.threadID)})
		registry.Register(&tool.TgReactTool{Reactor: newTelegramReactorThread(token, chatID, actor.threadID)})
	}
	return registry
}

// effectiveReasoning picks the reasoning level for a run. A provider profile may
// pin one; otherwise the runtime value chosen from the Thinking menu applies, and
// an empty result leaves the provider on its own default.
func effectiveReasoning(provider config.LLMProvider, state *bridgeState) string {
	if trimmed := strings.TrimSpace(provider.Reasoning); trimmed != "" {
		return trimmed
	}
	if state != nil {
		return state.reasoning()
	}
	return ""
}

// telegramProviderUsesGeminiThoughtSignatures is kept as a named seam for the
// runner's tests, but the rule itself lives in the transport and depends only
// on the model and host. It used to return false for the "default" provider,
// which silently disabled the signature round-trip for any env-configured
// Gemini model and made every follow-up turn fail with a 400.
func telegramProviderUsesGeminiThoughtSignatures(_ string, provider config.LLMProvider) bool {
	return llm.UsesGeminiThoughtSignatures(provider.Model, provider.URL)
}

func activeProviderConfig(cfg *config.Config, providerID string) config.LLMProvider {
	result := cfg.LLM
	// "default" and "config" both name the base block itself (the latter is
	// what EffectiveProviderID reports when the base block serves without a
	// named active provider). Both keep the legacy merge so existing
	// base-block installs keep working. Every other id resolves standalone:
	// no field inherits the base block, and an empty URL stays empty and
	// fails closed as unconfigured instead of silently running on another
	// provider's endpoint and key.
	if providerID != "default" && providerID != "config" {
		result = config.LLMProvider{}
	}
	profile, ok := cfg.ProviderProfile(providerID)
	if custom, exists := defaultState.providerProfiles()[providerID]; exists {
		profile = custom
		ok = true
	}
	if !ok {
		return result
	}
	if profile.URL != "" {
		result.URL = profile.URL
	}
	if profile.APIKey != "" {
		result.APIKey = profile.APIKey
	} else if providerID == "opencode" {
		// OpenCode credentials have their own encrypted namespace. Do not inherit
		// the generic base-provider key, which CredentialFor would prefer.
		result.APIKey = ""
	} else if providerID != "default" {
		// A key held in the secret store for this provider wins over the
		// inherited base key. Without this a provider onboarded with a
		// store-held key sends the base provider's key on every run while
		// verification, which uses the pasted key, passes: a valid key and
		// a 401 on every real call. That was the custom-provider incident.
		if key, err := secret.Get("provider_api_key_" + providerID); err == nil {
			result.APIKey = key
		}
	}
	if profile.Model != "" {
		result.Model = profile.Model
	}
	if profile.Reasoning != "" {
		result.Reasoning = profile.Reasoning
	}
	if profile.ContextLimit > 0 {
		result.ContextLimit = profile.ContextLimit
	}
	if profile.MaxOutputTokens > 0 {
		result.MaxOutputTokens = profile.MaxOutputTokens
	}
	if profile.PromptCacheMode != "" {
		result.PromptCacheMode = profile.PromptCacheMode
	}
	if profile.PromptCacheTTL != "" {
		result.PromptCacheTTL = profile.PromptCacheTTL
		result.ServiceTier = profile.ServiceTier
	}
	if profile.Subscription != "" {
		result.Subscription = profile.Subscription
	}
	if profile.HermesProvider != "" {
		result.HermesProvider = profile.HermesProvider
	}
	if result.APIKey == "" && providerID != "default" {
		if key, err := secret.Get("provider_api_key_" + providerID); err == nil {
			result.APIKey = key
		}
	}
	return result
}

// minimaxRegionFor picks the MiniMax region a profile belongs to.
//
// The two regions are separate account systems, so a CN profile has to be told
// rather than defaulted to global, where its credential does not exist.
// providerModelResolver hands the shared resolver a fixed provider profile:
// one resolver per construction, so the codex token manager (and its refresh
// lock) lives as long as the surface's runs do.
func providerModelResolver(provider config.LLMProvider, sessionID string) func(context.Context) (llm.ProviderConfig, error) {
	resolver := providerresolve.NewResolver(sessionID)
	return func(ctx context.Context) (llm.ProviderConfig, error) {
		return resolver(ctx, provider)
	}
}

func newCompactor(cfg *config.Config, providerID, sessionID string) *compaction.Compactor {
	provider := activeProviderConfig(cfg, providerID)
	pcfg := llm.FromProvider(provider.URL, provider.APIKey, provider.Model)
	pcfg.PromptCacheMode = provider.PromptCacheMode
	pcfg.PromptCacheTTL = provider.PromptCacheTTL
	pcfg.ServiceTier = provider.ServiceTier
	pcfg.GeminiThoughtSignatures = llm.UsesGeminiThoughtSignatures(provider.Model, provider.URL)
	compactor := compaction.New(pcfg)
	// One line per fold. The compactor used to log nothing at all, so a fold that
	// spent tens of thousands of input tokens and left no summary was
	// indistinguishable from no fold, which is exactly how a 28-second compaction
	// at 15:32 went unexamined for so long.
	compactor.Logf = func(format string, args ...any) {
		logger.Info(fmt.Sprintf(format, args...))
	}
	compactor.ContextLimit = provider.ContextLimit
	compactor.MaxOutputTokens = provider.MaxOutputTokens
	compactor.MemoryDir = cfg.SessionFile
	// Stored memories still using the old "summary" JSON key converge on
	// "memory" here; best effort, and the decode side accepts the old key.
	compaction.MigrateMemoryKeysAtBoot(cfg.SessionFile)
	compactor.GoalDir = cfg.SessionFile
	// The schedule tool writes this store from the same surface, so a
	// fold here can carry the session's set jobs across the checkpoint.
	compactor.SchedulerFile = cfg.SchedulerFile
	if percent := cfg.CompactAtPercent; percent != nil {
		compactor.Settings.CompactAtPercent = *percent
	}
	return compactor
}

// shortProviderError keeps a retry notice to one readable line.
//
// The full error carries the whole provider body, which in a status line inside a
// chat message is unreadable and, on some providers, long enough to break layout.
func shortProviderError(err error) string {
	if err == nil {
		return "unknown"
	}
	msg := err.Error()
	if i := strings.IndexByte(msg, '{'); i > 0 {
		msg = msg[:i]
	}
	msg = strings.TrimSpace(msg)
	if len(msg) > 80 {
		msg = msg[:80] + "..."
	}
	if msg == "" {
		return "unknown"
	}
	return msg
}

// namedAgentPrompt composes the system prompt for a run: the core
// prompt alone, or the core with the agent overlay layered under it
// and the identity guard after it (namedagents.ComposePrompt).
func namedAgentPrompt(agent namedagents.Agent, hasAgent bool) string {
	if !hasAgent {
		return prompt.System
	}
	return namedagents.ComposePrompt(prompt.System, agent)
}
