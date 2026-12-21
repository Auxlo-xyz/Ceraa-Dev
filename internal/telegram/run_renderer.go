package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/redact"
	"ceraa/internal/envs"
	"ceraa/internal/logger"
	"ceraa/internal/textutil"
)

// toolLine is one activity report crossing from the agent bridge to the
// renderer: the flattened raw line, the model-written summary beside it
// (never encoded into the text, where the detail splitter would mangle
// it), and a kind for notices that are not tool calls.
type toolLine struct {
	text    string
	summary string
	kind    string
}

type toolActivity struct {
	id string
	// name is the tool as the harness named it, so the line can carry the same
	// icon and the same word Soraa Code shows. label is the sentence the harness
	// wrote ("Read file", "Run command"), which is what the call is matched on.
	name   string
	status string
	label  string
	detail string
	// counts is the finished mutation's line count, formatted, and empty for
	// everything that did not change a file. It arrives on the completion line
	// rather than the start line, so it is only present once the call is done.
	counts string
	// summary is the model-written intent line, empty when the model
	// omitted it and the template line stands in.
	summary string
	// startedAt is when this call first appeared. A tool that blocks without
	// printing anything emits no events at all, so elapsed time has to be read
	// off a clock rather than off the event stream.
	startedAt time.Time
	// shownBucket is the bucketed duration already on screen, in milliseconds,
	// and -1 until the first one is shown. The live line is only re-rendered
	// when the bucket actually changes, so a running tool costs an edit when the
	// displayed number would change and not before.
	shownBucket int64
	elapsed     string
	// dirty marks a line whose rendered text may have moved since
	// the API accepted it. version moves with every mutation, so a
	// render that sent version N only clears dirty when the line is
	// still at N; a report landing mid-send stays dirty for the
	// next signal.
	dirty   bool
	version int
}

type runRenderer struct {
	token  string
	chatID int64
	// threadID is the exact forum topic this run renders into, stamped
	// at acceptance. Every send the renderer makes carries it, so a
	// message in another topic mid-run cannot reroute this run's tool
	// lines, preview, or final answer. Zero is the general area (or a
	// private chat), never last-writer resolution.
	threadID int
	// groupRedacted withholds detailed activity from a group whose owner
	// has not opted into it: tool lines render the generic action only
	// and interim prose is not previewed, because a model-written
	// summary or a half-finished answer can carry paths, names, and
	// recalled context every member then reads. The final answer is
	// addressed to the group either way. Private chats never redact.
	groupRedacted bool
	// sessionID names the run in the log line a published answer preview
	// leaves behind. Empty when the caller does not know it.
	sessionID string
	// devMode is snapshotted at creation: flipping the toggle mid-run
	// applies to the next run, never half-converts a live trail. Groups
	// are always clean, whatever the toggle says.
	devMode bool
	// started is when the run began. The outbound throttle widens with the age
	// of the run rather than staying flat, so a long run slows its own cadence
	// down instead of walking into Telegram's rate limit.
	started time.Time
	// throttleOverride replaces the age-based outbound floor. Production leaves it
	// zero and gets streamThrottle(runAge). It exists because the floor is a whole
	// second in the first minute of a run, and a test that needs two signals
	// through had no option but to sleep past it: five tests spent about a second
	// each waiting for a timer rather than for behaviour. A test sets it to
	// something small and asserts on what was sent, not on how long it took.
	throttleOverride time.Duration

	mu sync.Mutex
	// createMu serializes answer-message creation and the block
	// boundaries that retire it. Creation sends outside mu so
	// producers never stall on the network; boundaries take
	// createMu first, the same order creation does.
	createMu sync.Mutex
	// streamSrc/streamRendered and thoughtSrc/thoughtRendered cache
	// the last rendered text by its source, so a signal that changed
	// nothing skips narration stripping and formatting. Source
	// equality is the invalidation: any edit misses.
	streamSrc       string
	streamRendered  string
	thoughtSrc      string
	thoughtRendered string
	// messageID is the streamed answer. It carries the reply keyboard and is
	// edited down to the final answer when the run completes.
	messageID int
	// toolMessageIDs is one message per tool call, keyed by call id, and
	// toolSent is the text last accepted on each. One message for the whole run
	// made every call a line in a list that grew into a wall, and reusing that
	// one message across calls meant the record of what the run did was the last
	// call only. The reference maps entry index to message id for the same
	// reason: an entry is a message.
	toolMessageIDs map[string]int
	toolSent       map[string]string
	// thoughtID is the current thinking block's message, and thoughtSent is what
	// the API accepted on it. A run reasons in several blocks, and each is its own
	// message rather than one message redrawn for the whole run.
	thoughtID     int
	thoughtSent   string
	streamContent string
	thought       string
	tools         []toolActivity
	lastStatus    time.Time
	// Last text accepted by the API for each message, used to skip no-op edits.
	//
	// The stream loop re-sends the whole accumulated buffer on every signal,
	// because Telegram has no append. Without this, any signal that did not change
	// the rendered text still PUT the entire buffer, and Telegram answered
	// "message is not modified". Live cost: 404 such rejections, and a run that
	// ended in 429 retry after 227s because a single 3k answer was re-sent around
	// thirty times.
	//
	// sentStreamID is the message that text was accepted on. The comparison has
	// to be per message: the preview replacement swaps messageID underneath the
	// buffer, and a text-only comparison would take the new message's seeded
	// content as already delivered. That case used to be settled by timing,
	// which made TestReasoningDoesNotResendThePreviewItJustCreated pass on a
	// race rather than on the invariant.
	sentStream   string
	sentStreamID int
	sentThought  string
	lastSignal   time.Time
	// lastThoughtPush is when the thought block was last redrawn. It exists
	// separately from the redraw floor because the two count different things:
	// the floor paces how often a block is redrawn, and this one
	// paces what the reader is shown.
	lastThoughtPush time.Time
	stopped         bool
	cancel          context.CancelFunc
	streamSignal    chan struct{}
	streamDone      chan struct{}
	streamMu        sync.Mutex
	streamClosed    bool
	// richEditUnavailable latches once this run has been refused a rich edit, so
	// the remaining ticks take the plain path without paying for a round trip
	// that is known to come back 400.
	richEditUnavailable bool
	// draftEnabled streams the answer preview as a native Telegram draft
	// (sendRichMessageDraft, Bot API 10.1) instead of a created message
	// edited in place. Drafts are private-chat only, ephemeral, and carry
	// the native stop button (can_stop, Bot API 10.3): pressing it delivers
	// a stopped_message_generation update that cancels the run. The final
	// answer is still persisted with sendRichMessage, exactly as a preview
	// message would have been completed. CERAA_DRAFT_STREAMING=off restores
	// the legacy edit path; groups always use it.
	draftEnabled bool
	// draftID identifies this reply's one draft for the whole run.
	// It is minted once at creation and never changes mid-run:
	// updates carrying the same id animate in place, while a new id
	// replaces the slot without animation and a retired id leaves
	// the client scrolled to where the slot used to be, a viewport
	// of blank. Block boundaries publish their fragment as a real
	// message and then re-send this same draft underneath it, as
	// the empty-text Thinking placeholder while a tool runs or as
	// the next block's prose. Only the final real send replaces it.
	draftID int64
	// draftSent is the text the API last accepted on the draft, and
	// draftLastPush when. Empty text is the Thinking placeholder, so
	// draftSentSet distinguishes "placeholder accepted" from "never
	// sent". A draft expires after about 30 seconds, so an unchanged
	// text is re-sent once it goes stale rather than skipped.
	draftSent     string
	draftSentSet  bool
	draftLastPush time.Time
	// draftGen moves only when the draft is retired for good: the
	// final answer, a failure resolution, or the legacy fallback
	// latch. A draft send captures it and rechecks before any
	// fallback send, so a send that started before retirement can
	// never recreate the slot below the final message.
	draftGen int64
	// draftDone records that retirement. After it, no refresh or
	// placeholder may re-send the draft: the real final message
	// owns the bottom of the chat.
	draftDone bool
	// draftLive records that the draft slot is on screen, or owed a
	// re-send below a real message that just removed it. Only a
	// real message send removes the slot, so every mid-run send is
	// followed by a re-send of this same draft.
	draftLive bool
	// draftResend records that a real message send (a tool line, a
	// thought block) removed the live draft slot from the screen.
	// The unchanged-text skip must not apply then, or the interim
	// prose stays gone for the whole tool call and the chat is left
	// scrolled to where the draft used to be: a viewport of blank.
	draftResend bool
	// draftPlainOnly latches when the rich draft endpoint refuses, so later
	// ticks go straight to sendMessageDraft. draftUnavailable latches when
	// both draft endpoints refuse, and the run falls back to the legacy
	// created-message edit path for its remainder.
	draftPlainOnly   bool
	draftUnavailable bool
}

// draftStreamingEnabled reports whether native draft streaming is on.
// It defaults on for private chats; the env switch exists so a broken
// draft endpoint on a given install can be turned off without a rebuild.
func draftStreamingEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(envs.Get("DRAFT_STREAMING"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// draftRenderers maps a private chat to the renderer currently streaming
// into it, so a stopped_message_generation update can find the run its
// draft belongs to. The draft_id in the update must still match the
// renderer's current block before anything is cancelled, so a stale stop
// press can never kill a newer run in the same chat.
var draftRenderers sync.Map // chatID int64 -> *runRenderer

var draftSeq atomic.Int64

// nextDraftID mints a non-zero draft identifier. The time component keeps
// ids distinct across restarts, the sequence within one millisecond.
func nextDraftID() int64 {
	return time.Now().UnixMilli()*1000 + draftSeq.Add(1)%1000
}

// handleStoppedGeneration cancels the run whose draft the user stopped.
// It reports whether a matching live draft was found.
func handleStoppedGeneration(chatID int64, threadID int, draftID int64) bool {
	value, ok := draftRenderers.Load(chatID)
	if !ok {
		return false
	}
	r, ok := value.(*runRenderer)
	if !ok || r == nil {
		return false
	}
	r.mu.Lock()
	match := r.draftID != 0 && r.draftID == draftID && r.threadID == threadID && !r.stopped && !r.draftDone
	r.mu.Unlock()
	if !match {
		return false
	}
	logger.Info(fmt.Sprintf("Telegram draft generation stopped by user chat=%d draft=%d", chatID, draftID))
	r.stop()
	return true
}

// truncateStatus shortens a status line to fit a button label.
//
// It lived in pinned.go, which this change removed: it was the one symbol there
// still in use, so deleting the file would not have compiled and moving it next to
// its single caller is where a reader will look for it.
func truncateStatus(value string, limit int) string {
	return textutil.TruncateRunes(value, limit, "...")
}

func newRunRenderer(token string, chatID int64) *runRenderer {
	renderer := &runRenderer{
		token:         token,
		chatID:        chatID,
		groupRedacted: chatID < 0 && !groupDetailedActivity(chatID),
		devMode:       chatID >= 0 && defaultState.devModeEnabled(),
		draftEnabled:  chatID > 0 && draftStreamingEnabled(),
		started:       time.Now(),
		streamSignal:  make(chan struct{}, 1),
		streamDone:    make(chan struct{}),
	}
	if renderer.draftEnabled {
		renderer.draftID = nextDraftID()
		draftRenderers.Store(chatID, renderer)
	}
	// No message is created here. The assistant message is created by
	// ensureMessage the first time there is something to put in it: the first
	// reasoning, the first content, or the final answer.
	//
	// It used to be created up front carrying a bare cursor, so that the reply
	// keyboard could be attached before the run produced anything. That put an
	// empty cursor bubble at the top of every run, visible in a screenshot as a
	// lone cursor sitting between the prompt and the thought. The keyboard is
	// attached on the same call that creates the message, and a run that produces
	// nothing gets no bubble at all.
	go renderer.runStream()
	go renderer.runToolTicker()
	if renderer.draftEnabled {
		go renderer.runDraftTicker()
		// Open the draft immediately as the empty-text Thinking
		// placeholder, so the slot exists from the first moment
		// and the stop button is live before the first token.
		renderer.signalStreamForce()
	}
	return renderer
}

// ensureMessage creates the assistant message once.
//
// The send runs outside r.mu: producers appending deltas or tool
// reports must not stall behind a network call. createMu serializes
// creation against itself and against the block boundaries that
// retire the message, which is the ordering the old under-lock send
// provided.
func (r *runRenderer) ensureMessage() int {
	r.createMu.Lock()
	defer r.createMu.Unlock()
	r.mu.Lock()
	if r.messageID != 0 {
		id := r.messageID
		r.mu.Unlock()
		return id
	}
	// Never create a message with nothing in it. The cursor that used to stand in
	// for absent text is gone, so an empty seed has to be refused here rather than
	// posted as a bubble containing nothing.
	seed := strings.TrimSpace(textutil.StripGoalNarration(r.streamContent))
	r.mu.Unlock()
	if seed == "" {
		return 0
	}
	messageID, err := sendRichMessageThread(r.token, r.chatID, r.threadID, seed)
	if err != nil {
		// Carry the reply keyboard from creation. Every later step of the run only
		// edits this message, and an edit that omits reply_markup leaves the existing
		// one in place, so this one call covers the streamed text and the final answer.
		messageID = sendWithKeyboardThread(r.token, r.chatID, r.threadID, seed, mainKeyboardFor(r.chatID))
	}
	r.mu.Lock()
	r.messageID = messageID
	r.mu.Unlock()
	if messageID != 0 {
		// A created message removes any draft slot left over
		// from the fallback latch; the legacy message owns the
		// preview now, so the draft is retired for good.
		r.mu.Lock()
		r.clearDraftLocked()
		r.retireDraftSlotLocked()
		r.mu.Unlock()
	}
	return messageID
}

func (r *runRenderer) runStream() {
	defer close(r.streamDone)
	// A final render once the channel is closed.
	//
	// Pacing means the last state change can have had its signal dropped: a tool
	// that completes inside the interval never gets a signal of its own, and the
	// queued one may already have been consumed against the earlier state. Without
	// this the live preview can show a tool as still running right up to the final
	// answer, which is the only place the completed state would otherwise appear.
	defer r.renderCurrentState()
	for range r.streamSignal {
		r.renderCurrentState()
	}
}

// renderCurrentState pushes the thought, the tool trail and the answer, skipping
// each when the API already has it.
//
// Shared by the loop and the final render so the three cannot drift on what
// counts as changed. Each keeps its own message and its own last-accepted text,
// so a tool line moving costs one edit of one message and leaves the answer the
// reader is watching alone.
func (r *runRenderer) renderCurrentState() {
	r.renderThought()
	r.renderTools()
	r.renderStream()
}

func (r *runRenderer) renderThought() {
	r.mu.Lock()
	thoughtID := r.thoughtID
	thoughtText := r.thoughtTextLocked()
	skip := thoughtID != 0 && thoughtText == r.sentThought
	lastThoughtPush := r.lastThoughtPush
	age := r.runAge()
	r.mu.Unlock()
	if thoughtID == 0 || thoughtText == "" || skip || time.Since(lastThoughtPush) < r.throttleAt(age) {
		return
	}
	if err := editTelegramHTMLMessage(r.token, r.chatID, thoughtID, thoughtText); err != nil {
		if fallbackErr := editTelegramMessage(r.token, r.chatID, thoughtID, thoughtFallbackText(thoughtText)); fallbackErr != nil {
			logger.Warn("Telegram thought preview fallback failed: " + fallbackErr.Error())
		}
	}
	r.mu.Lock()
	// Both values move together: sentThought keeps the next signal from spending
	// itself on identical text, and lastThoughtPush keeps a busy answer from
	// redrawing the thought faster than a reader can follow it. A signal refused
	// by the floor leaves sentThought alone, so the newer accumulated text goes
	// out on the next one instead of being lost.
	r.sentThought = thoughtText
	r.lastThoughtPush = time.Now()
	r.mu.Unlock()
}

// renderTools gives every tool call a message of its own.
//
// It used to be one message for the whole run, with each call a line inside it.
// That made a twenty minute run a single unreadable wall, and it meant the chat
// held no record of individual calls once the last one overwrote the text. The
// reference maps each entry to its own message id for the same reason.
//
// A message is created when the call first reports, edited in place while the
// call runs so the elapsed time ticks on the message it belongs to, and left
// alone once the call is over. That is why a running line updates rather than
// appends, and why the duration can be frozen onto a message that is not going
// to be edited again.
func (r *runRenderer) renderTools() {
	r.mu.Lock()
	type pending struct {
		callID  string
		text    string
		message int
		sent    string
		version int
	}
	work := make([]pending, 0, len(r.tools))
	for _, tool := range r.tools {
		// A clean line with a message and accepted text cannot have
		// moved: skip formatting it. Lines built directly (tests,
		// restored state) carry no dirty flag but also no sent text,
		// so they still render.
		if !tool.dirty && r.toolMessageIDs[tool.id] != 0 && r.toolSent[tool.id] != "" {
			continue
		}
		if r.groupRedacted {
			// Generic action only: the model-written summary is the
			// disclosure, so it never reaches a group the owner has
			// not opted into detail.
			tool.summary = ""
			tool.detail = ""
			tool.counts = ""
		}
		text := formatToolActivityMode([]toolActivity{tool}, r.devMode)
		if text == "" {
			continue
		}
		message := r.toolMessageIDs[tool.id]
		sent := r.toolSent[tool.id]
		if message != 0 && text == sent {
			continue
		}
		work = append(work, pending{callID: tool.id, text: text, message: message, sent: sent, version: tool.version})
	}
	r.mu.Unlock()

	for _, item := range work {
		if item.message == 0 {
			id, err := sendRichMessageThread(r.token, r.chatID, r.threadID, item.text)
			if err != nil {
				id = sendWithKeyboardThread(r.token, r.chatID, r.threadID, item.text, nil)
			}
			if id == 0 {
				logger.Warn("Telegram tool message could not be created")
				continue
			}
			r.mu.Lock()
			if r.toolMessageIDs == nil {
				r.toolMessageIDs = make(map[string]int)
				r.toolSent = make(map[string]string)
			}
			r.toolMessageIDs[item.callID] = id
			r.toolSent[item.callID] = item.text
			r.clearToolDirtyLocked(item.callID, item.version)
			r.mu.Unlock()
			// The tool message landing removed any live draft
			// slot; renderStream runs after this in the same
			// render pass and re-sends the draft below it.
			r.noteRealSend()
			continue
		}
		if err := r.editRichOrUnavailable(item.message, item.text); err != nil {
			if fallbackErr := editTelegramMessage(r.token, r.chatID, item.message, item.text); fallbackErr != nil {
				logger.Warn("Telegram tool message fallback failed: " + fallbackErr.Error())
				continue
			}
		}
		// Recorded only after the API accepted the text, so a rejected edit leaves
		// the last known good value in place and the next signal retries it.
		r.mu.Lock()
		r.toolSent[item.callID] = item.text
		r.clearToolDirtyLocked(item.callID, item.version)
		r.mu.Unlock()
	}
}

// clearToolDirtyLocked marks a line clean after the API accepted its
// text, unless a newer report landed while the send was in flight.
func (r *runRenderer) clearToolDirtyLocked(callID string, version int) {
	for i := range r.tools {
		if r.tools[i].id == callID {
			if r.tools[i].version == version {
				r.tools[i].dirty = false
			}
			return
		}
	}
}

func (r *runRenderer) renderStream() {
	if r.groupRedacted {
		// No live answer preview in a group without the owner's opt-in:
		// interim prose is published only as the final answer.
		return
	}
	r.mu.Lock()
	draft := r.draftEnabled && !r.draftUnavailable && !r.draftDone && !r.stopped && r.messageID == 0
	if strings.TrimSpace(r.streamContent) == "" && r.sentStream == "" && !draft {
		// Nothing to draw yet means nothing to create. An empty
		// message is not worth posting. The draft path is the
		// exception: empty draft text is Telegram's native
		// Thinking placeholder, and keeping that slot on screen
		// through tool calls is what stops the chat sitting
		// scrolled to blank space where a retired slot was.
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	if draft && r.renderDraft() {
		return
	}
	messageID := r.ensureMessage()
	r.mu.Lock()
	text := r.streamTextLocked()
	if messageID != 0 && r.sentStreamID != messageID {
		// The message was just created carrying exactly this text, so there is
		// nothing to edit: recording it as delivered and returning is the only
		// correct reading. It used to get away with falling through because the
		// preview appended a cursor the creation seed did not, so the two always
		// differed and the redundant edit looked like a real update. Telegram
		// answered "message is not modified" to the copy.
		r.sentStream = text
		r.sentStreamID = messageID
		r.mu.Unlock()
		return
	}
	skip := messageID == r.sentStreamID && text == r.sentStream
	r.mu.Unlock()
	if messageID == 0 || skip {
		return
	}
	if err := r.editRichOrUnavailable(messageID, text); err != nil {
		if fallbackErr := editTelegramMessage(r.token, r.chatID, messageID, text); fallbackErr != nil {
			logger.Warn("Telegram streaming preview fallback failed: " + fallbackErr.Error())
			return
		}
	}
	// Recorded only after the API accepted the text. A rejected edit leaves the
	// last-known-good value in place, so the next signal retries it instead of
	// treating the message as already up to date. The id is recorded with it:
	// what was accepted was accepted on this message, and no other.
	r.mu.Lock()
	r.sentStream = text
	r.sentStreamID = messageID
	r.mu.Unlock()
}

// draftRefreshAfter is how old an accepted draft may get before the same
// text is re-sent to keep it alive. Telegram expires a draft after about
// 30 seconds, and a real message send from anywhere (a tool line, a
// thought block, an approval prompt) removes the slot outright. The
// draft ticker looks every second and forces a render past this age, so
// the slot is refreshed continuously, far inside the expiry, and a slot
// removed by a send the renderer did not make is back within seconds
// instead of leaving the chat scrolled to blank space.
const draftRefreshAfter = 3 * time.Second

// draftTickerInterval is how often the draft ticker checks staleness.
const draftTickerInterval = time.Second

// draftPreviewMaxLines caps the height of a draft slot. The preview is
// tail-truncated by characters already, but 4000 characters of short
// lines is a slot taller than the viewport, and when it collapses at a
// boundary the client keeps the scroll offset it had anchored to it.
// Keeping the last lines bounds how far the chat can jump.
const draftPreviewMaxLines = 24

// capDraftPreview bounds a draft to its last lines and collapses blank
// runs, so the slot height stays near one screenful.
func capDraftPreview(text string) string {
	for strings.Contains(text, "\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= draftPreviewMaxLines {
		return text
	}
	return "...\n" + strings.Join(lines[len(lines)-draftPreviewMaxLines:], "\n")
}

// renderDraft pushes the current preview as a native draft. It reports
// whether the draft path handled the render; false means both draft
// endpoints refused and the caller should take the legacy edit path,
// which also latches for the rest of the run.
//
// The send holds createMu, the same lock every block boundary takes, so
// a draft send and the fragment or final publish that retires it are
// serialized: the draft always lands before the real send that removes
// its slot, never after it. The generation recheck before the plain
// fallback covers any future caller that clears the draft without
// createMu.
func (r *runRenderer) renderDraft() bool {
	r.createMu.Lock()
	defer r.createMu.Unlock()
	return r.renderDraftLocked()
}

// renderDraftLocked is renderDraft for callers already holding
// createMu: the block boundaries, which publish a fragment as a real
// send (removing the slot) and must put the placeholder back
// underneath it before they return, not on some later signal.
func (r *runRenderer) renderDraftLocked() bool {
	r.mu.Lock()
	if !r.draftEnabled || r.draftUnavailable || r.draftDone || r.stopped || r.messageID != 0 {
		r.mu.Unlock()
		return true
	}
	text := capDraftPreview(r.streamTextLocked())
	if r.draftID == 0 {
		r.draftID = nextDraftID()
	}
	draftID := r.draftID
	gen := r.draftGen
	plainOnly := r.draftPlainOnly
	skip := r.draftSentSet && text == r.draftSent && !r.draftResend &&
		time.Since(r.draftLastPush) < draftRefreshAfter
	r.mu.Unlock()
	if skip {
		return true
	}
	if text == "" {
		// The Thinking placeholder: empty plain draft text. It
		// carries the stop button like any other draft update,
		// on the same id, so a tool call reads as the agent
		// working below the tool line instead of blank space.
		if err := sendMessageDraft(r.token, r.chatID, r.threadID, draftID, ""); err != nil {
			logger.Warn("Telegram draft placeholder unavailable, falling back to message edits: " + err.Error())
			r.mu.Lock()
			r.draftUnavailable = true
			r.clearDraftLocked()
			r.mu.Unlock()
			return false
		}
		r.recordDraftSent(draftID, gen, text)
		return true
	}
	if !plainOnly {
		err := sendRichMessageDraft(r.token, r.chatID, r.threadID, draftID, text)
		if err == nil {
			r.recordDraftSent(draftID, gen, text)
			return true
		}
		logger.Warn("Telegram rich draft refused, falling back to plain draft: " + err.Error())
		r.mu.Lock()
		r.draftPlainOnly = true
		current := r.draftID == draftID && r.draftGen == gen
		r.mu.Unlock()
		if !current {
			// The block was retired while the rich send was in
			// flight. Sending the plain fallback now would
			// recreate the slot below the published text.
			return true
		}
	}
	if err := sendMessageDraft(r.token, r.chatID, r.threadID, draftID, text); err != nil {
		logger.Warn("Telegram draft streaming unavailable, falling back to message edits: " + err.Error())
		r.mu.Lock()
		r.draftUnavailable = true
		r.clearDraftLocked()
		r.mu.Unlock()
		return false
	}
	r.recordDraftSent(draftID, gen, text)
	return true
}

func (r *runRenderer) recordDraftSent(draftID int64, gen int64, text string) {
	r.mu.Lock()
	if r.draftID == draftID && r.draftGen == gen && !r.draftDone {
		r.draftSent = text
		r.draftSentSet = true
		r.draftLastPush = time.Now()
		r.draftLive = true
		r.draftResend = false
	}
	r.mu.Unlock()
}

// draftStale reports whether a live draft is close enough to its expiry
// that the ticker should signal a refresh render.
func (r *runRenderer) draftStale() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.draftEnabled && r.draftID != 0 && !r.stopped &&
		!r.draftDone && !r.draftUnavailable && r.messageID == 0 &&
		(r.draftResend || time.Since(r.draftLastPush) >= draftRefreshAfter)
}

// clearDraftLocked retires the draft for good and moves the
// generation, so any send still in flight is known stale. It is only
// for terminal paths: the final answer, a failure resolution, or the
// legacy fallback latch. Mid-run boundaries must never call it: the
// one draft_id lives for the whole reply, and retiring it at a tool
// boundary is what left the chat scrolled to blank space. The id
// itself is kept so a late stop press can be recognised and refused
// by draftDone instead of matching nothing.
func (r *runRenderer) clearDraftLocked() {
	r.draftDone = true
	r.draftSent = ""
	r.draftSentSet = false
	r.draftLastPush = time.Time{}
	r.draftGen++
	r.draftResend = false
}

// retireDraftSlotLocked records that a real message send removed the
// draft slot from the screen. Callers pair it with clearDraftLocked
// once their publish send has landed.
func (r *runRenderer) retireDraftSlotLocked() {
	r.draftLive = false
	r.draftResend = false
}

// noteRealSend records a real message send elsewhere in the renderer:
// a tool line or thought block landing in the chat removes the draft
// slot. The next render must re-send the same draft below the new
// message instead of skipping on unchanged text, or the chat sits
// scrolled to where the slot was for the whole tool call.
func (r *runRenderer) noteRealSend() {
	r.mu.Lock()
	if r.draftEnabled && !r.draftDone && !r.draftUnavailable && !r.stopped {
		// The send removed the slot, or landed before the first
		// placeholder did. Either way the draft is owed a
		// re-send below it, placeholder or prose, same id.
		r.draftResend = true
	}
	r.mu.Unlock()
}

// shrinkDraftSlot collapses a live draft slot that has no publish send
// coming, by replacing it with the empty-text placeholder. The slot
// still expires on its own, but at placeholder height instead of the
// full preview height the chat had scrolled to. Best effort: a refusal
// leaves the old expiry behaviour, nothing worse.
func (r *runRenderer) shrinkDraftSlot(draftID int64) {
	if draftID == 0 {
		return
	}
	payload := map[string]any{
		"chat_id":      r.chatID,
		"draft_id":     draftID,
		"can_stop":     false,
		"keep_on_stop": false,
		"text":         "",
	}
	if r.threadID != 0 {
		payload["message_thread_id"] = r.threadID
	}
	if err := postTelegramDraft(r.token, "sendMessageDraft", payload); err != nil {
		logger.Warn("Telegram draft slot shrink failed: " + err.Error())
	}
}

// sendRichMessageDraft streams a partial rich message. can_stop shows the
// native stop button and keep_on_stop keeps the partial visible briefly
// after it is pressed; resolvePreview then persists the partial as a real
// message, which is what the API docs recommend for full preservation.
func sendRichMessageDraft(token string, chatID int64, threadID int, draftID int64, markdown string) error {
	payload := map[string]any{
		"chat_id":      chatID,
		"draft_id":     draftID,
		"can_stop":     true,
		"keep_on_stop": true,
		"rich_message": map[string]any{
			"markdown": fixTables(markdown),
		},
	}
	if threadID != 0 {
		payload["message_thread_id"] = threadID
	}
	return postTelegramDraft(token, "sendRichMessageDraft", payload)
}

// sendMessageDraft is the plain-text draft, the fallback when the rich
// draft endpoint refuses. The text is already capped by truncateStream.
func sendMessageDraft(token string, chatID int64, threadID int, draftID int64, text string) error {
	payload := map[string]any{
		"chat_id":      chatID,
		"draft_id":     draftID,
		"can_stop":     true,
		"keep_on_stop": true,
		"text":         text,
	}
	if threadID != 0 {
		payload["message_thread_id"] = threadID
	}
	return postTelegramDraft(token, "sendMessageDraft", payload)
}

func postTelegramDraft(token, method string, payload map[string]any) error {
	body, _ := json.Marshal(payload)
	resp, err := doTelegramPost(api(method, token), body)
	if err != nil {
		return err
	}
	if resp == nil {
		return fmt.Errorf("%s: empty response", method)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s: HTTP %d: %s", method, resp.StatusCode, raw)
	}
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("%s response: %w", method, err)
	}
	if !result.OK {
		return &telegramAPIError{method: method, description: result.Description}
	}
	return nil
}

// streamMinInterval is the floor between two outbound stream edits in the first
// minute of a run.
//
// The three producers used to pace themselves independently: content at 350ms,
// reasoning at 300ms, and tool with no limit at all. A burst of tool results
// therefore signalled on every single event, and each signal cost a full-buffer
// edit. Coalescing here, at the one point every producer funnels through, bounds
// the rate regardless of which producer is busy.
//
// Dropping a signal is safe: streamContent keeps accumulating, so the next one
// that is let through renders the newer text rather than losing it. The final
// answer does not go through here at all, so a dropped tail is always superseded
// by the real answer.
const streamMinInterval = time.Second

// thoughtMinInterval is the floor between two redraws of the thought block, and
// is the first tier of the same ladder the stream paces itself on.
//
// The thought used to ride the stream signal, so it was redrawn as often as the
// answer even while the reasoning itself barely moved. Every redraw is a full
// replacement of a block the reader may be in the middle of, so the thought now
// paces itself, and a signal inside that window is left alone rather than spent,
// because the accumulated text is still there for the next one.
const thoughtMinInterval = time.Second

// streamThrottle is the floor between two outbound edits for a run of the given
// age.
//
// A flat floor is right for the opening minute and wrong for everything after
// it: the recorded incident ended in a 429 with retry after 227s, and a run that
// has been going for twenty minutes is a run Telegram has been receiving
// full-buffer PUTs from for twenty minutes. Widening the floor with the age of
// the run lets a long run slow its own cadence down instead of borrowing the
// budget from its next edit.
//
// The ladder and its tier lengths are Soraa Code's, which is where this shape
// came from. Every tier is at least thoughtMinInterval, so the once-a-second
// floor the thought is pinned to still holds.
// throttleAt is the outbound floor for this run, honouring the test override.
func (r *runRenderer) throttleAt(age time.Duration) time.Duration {
	if r.throttleOverride > 0 {
		return r.throttleOverride
	}
	return streamThrottle(age)
}

func streamThrottle(age time.Duration) time.Duration {
	switch {
	case age < time.Minute:
		return streamMinInterval
	case age < 5*time.Minute:
		return 2 * time.Second
	case age < 15*time.Minute:
		return 5 * time.Second
	default:
		return 10 * time.Second
	}
}

// runAge reports how long this run has been going. started is written once,
// before either goroutine starts, so reading it needs no lock. A renderer built
// by a test as a struct literal has no start time, and its age is reported as
// zero rather than as the age of the Unix epoch, which would pin it to the
// slowest tier for no reason.
func (r *runRenderer) runAge() time.Duration {
	if r.started.IsZero() {
		return 0
	}
	return time.Since(r.started)
}

// Tool elapsed timing, ported from Soraa Code's RunningToolTracker and
// duration-formatter.
//
// A tool that blocks without printing anything emits no events at all, so a live
// line driven only by the event stream sits frozen with nothing to say whether
// the run had stalled or the tool was simply still working. Elapsed time has to
// come from an own ticker, never from incoming events.
var (
	// toolElapsedThreshold is how long a call runs before any duration appears.
	// Below it the line reads exactly as it did before, so a call that finishes
	// in under twenty seconds never looks like it was waiting on anything.
	toolElapsedThreshold = 20 * time.Second
	// toolElapsedTick is how often the ticker looks. It is slower than a human
	// expects, on purpose: the displayed number is bucketed below, so a faster
	// tick would only spend API calls re-sending a value that has not moved.
	toolElapsedTick = 10 * time.Second
	// toolElapsedMax stops tracking. Past this the line reads ">2h" and stays
	// there, rather than growing a digit nobody reads.
	toolElapsedMax = 2 * time.Hour

	// toolTimingsMu guards the three knobs above. Each renderer's ticker reads
	// them on its own goroutine, and a ticker can outlive the test that started
	// it, so a test restoring a value raced the read. Every access, tests
	// included, goes through the lock.
	toolTimingsMu sync.Mutex
)

// toolTimings reads the elapsed-time knobs as one consistent set.
func toolTimings() (threshold, tick, max time.Duration) {
	toolTimingsMu.Lock()
	defer toolTimingsMu.Unlock()
	return toolElapsedThreshold, toolElapsedTick, toolElapsedMax
}

// setToolTimings writes the two values tests tune, and returns the previous
// ones so a test can restore them without touching the variables directly.
func setToolTimings(threshold, tick time.Duration) (oldThreshold, oldTick time.Duration) {
	toolTimingsMu.Lock()
	defer toolTimingsMu.Unlock()
	oldThreshold, oldTick = toolElapsedThreshold, toolElapsedTick
	toolElapsedThreshold, toolElapsedTick = threshold, tick
	return oldThreshold, oldTick
}

// runDraftTicker keeps the one draft slot alive for the whole reply.
// Drafts expire after about 30 seconds and any real message send
// removes the slot, including sends this renderer did not make, so
// staleness is checked every second and a refresh render is forced
// well inside the expiry. Without it a long tool call outlived the
// slot and the chat sat scrolled to blank space.
func (r *runRenderer) runDraftTicker() {
	ticker := time.NewTicker(draftTickerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.streamDone:
			return
		case <-ticker.C:
			if r.draftStale() {
				r.signalStreamForce()
			}
		}
	}
}

func (r *runRenderer) runToolTicker() {
	for {
		_, interval, _ := toolTimings()
		if interval <= 0 {
			interval = time.Second
		}
		timer := time.NewTimer(interval)
		select {
		case <-r.streamDone:
			timer.Stop()
			return
		case <-timer.C:
			toolTick := r.tickToolElapsed()
			if r.draftStale() {
				// A refresh signal must not be dropped by the
				// stream throttle: on a long run the floor is
				// 10 seconds, and a dropped refresh is how the
				// slot reached its 30 second expiry unseen.
				r.signalStreamForce()
			} else if toolTick {
				r.signalStream()
			}
		}
	}
}

// tickToolElapsed advances the duration on every running line whose displayed
// number would change, and reports whether a duration is on screen to publish.
//
// It reports on every look rather than only on a change. The first look can
// land inside the throttle window, and a change swallowed there would otherwise
// never reach the message: the next look finds nothing left to change, so it
// would have nothing to announce, and the number would sit in memory while the
// chat showed nothing. renderCurrentState skips text the API already holds, so
// a repeated signal costs no call.
func (r *runRenderer) tickToolElapsed() bool {
	now := time.Now()
	threshold, _, max := toolTimings()
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.tools {
		tool := &r.tools[i]
		if tool.status != "🔄" && tool.status != "⚡" {
			continue
		}
		elapsed := now.Sub(tool.startedAt)
		if elapsed < threshold {
			continue
		}
		bucket := int64(-2)
		if elapsed < max {
			bucket = int64(bucketElapsed(elapsed) / time.Millisecond)
		}
		if bucket != tool.shownBucket {
			tool.shownBucket = bucket
			tool.dirty = true
			tool.version++
			if bucket == -2 {
				tool.elapsed = ">" + formatElapsed(max)
			} else {
				tool.elapsed = formatElapsed(time.Duration(bucket) * time.Millisecond)
			}
		}
		return tool.elapsed != ""
	}
	return false
}

// bucketElapsed rounds a duration down to a display step that grows with the
// value. The live line is rendered from the bucketed number, so it is only
// edited when the shown number actually changes.
func bucketElapsed(elapsed time.Duration) time.Duration {
	if elapsed <= 0 {
		return 0
	}
	switch {
	case elapsed < time.Minute:
		return elapsed / (10 * time.Second) * (10 * time.Second)
	case elapsed < 10*time.Minute:
		return elapsed / time.Minute * time.Minute
	case elapsed < time.Hour:
		return elapsed / (5 * time.Minute) * (5 * time.Minute)
	default:
		return elapsed / (15 * time.Minute) * (15 * time.Minute)
	}
}

// formatElapsed renders a duration as "1h 2m 3s", dropping the parts that are
// zero. A zero duration reads as "0s" rather than as an empty string so a line
// that has just crossed the threshold says something.
func formatElapsed(elapsed time.Duration) string {
	total := int64(elapsed / time.Second)
	if total < 0 {
		total = 0
	}
	parts := make([]string, 0, 3)
	if hours := total / 3600; hours > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if minutes := (total % 3600) / 60; minutes > 0 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
	}
	if seconds := total % 60; seconds > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%ds", seconds))
	}
	return strings.Join(parts, " ")
}

func (r *runRenderer) signalStream() {
	r.streamMu.Lock()
	defer r.streamMu.Unlock()
	if r.streamClosed {
		return
	}
	if time.Since(r.lastSignal) < r.throttleAt(r.runAge()) {
		return
	}
	r.lastSignal = time.Now()
	select {
	case r.streamSignal <- struct{}{}:
	default:
	}
}

// signalStreamForce queues a render without the throttle floor. Only
// the draft refresh uses it: the render itself skips unchanged text,
// so the cost of an unthrottled signal is one comparison, while the
// cost of a dropped one is an expired draft slot.
func (r *runRenderer) signalStreamForce() {
	r.streamMu.Lock()
	defer r.streamMu.Unlock()
	if r.streamClosed {
		return
	}
	r.lastSignal = time.Now()
	select {
	case r.streamSignal <- struct{}{}:
	default:
	}
}

// streamTextLocked is the answer preview, and nothing else. The tool trail
// used to ride in front of it in the same message, which meant every tool line
// redraw re-PUT the answer and the final answer had to shed the trail on the
// way out.
func (r *runRenderer) streamTextLocked() string {
	// No cursor. Telegram already draws a typing indicator on the bot's own
	// message while it is being edited, so a block cursor appended to the text
	// showed up twice, and when the run ended without publishing it was left
	// standing in the message as a stray "▌" on a line of its own. The reference
	// sends plain text and relies on the indicator too.
	if r.streamContent == r.streamSrc {
		return r.streamRendered
	}
	content := strings.TrimSpace(textutil.StripGoalNarration(r.streamContent))
	rendered := ""
	if content != "" {
		rendered = truncateStream(content)
	}
	r.streamSrc = r.streamContent
	r.streamRendered = rendered
	return rendered
}

// toolTextLocked is the tool trail, empty while no tool has reported.
func (r *runRenderer) toolTextLocked() string {
	if len(r.tools) == 0 {
		return ""
	}
	if r.groupRedacted {
		generic := make([]toolActivity, len(r.tools))
		for i, tool := range r.tools {
			tool.summary, tool.detail, tool.counts = "", "", ""
			generic[i] = tool
		}
		return formatToolActivityMode(generic, r.devMode)
	}
	return formatToolActivityMode(r.tools, r.devMode)
}

func (r *runRenderer) thoughtTextLocked() string {
	if r.thought == r.thoughtSrc {
		return r.thoughtRendered
	}
	rendered := ""
	if strings.TrimSpace(r.thought) != "" {
		rendered = formatThought(r.thought, true)
	}
	r.thoughtSrc = r.thought
	r.thoughtRendered = rendered
	return rendered
}

// thoughtHeader is the line above the blockquote, and a header is what tells
// the reader that the message below it is reasoning rather than an answer.
const thoughtHeader = "<b>Thought</b>"

// encryptedThoughtPattern matches an encrypted reasoning envelope the way some
// providers ship it inside a thought block: an "rt<major>.<minor>." version
// stamp followed by one long base64 run with no whitespace in it. The payload
// is ciphertext by design, so the reader would only ever see a wall of letters
// and numbers; the renderer drops it instead of publishing it.
var encryptedThoughtPattern = regexp.MustCompile(`rt[0-9]+\.[0-9]+\.[A-Za-z0-9+/=]{256,}`)

// encryptedThoughtOpening matches the head of such an envelope at the start of
// a chunk, even while its base64 run is still short, so a stream that splits
// the envelope across chunks never publishes its head either.
var encryptedThoughtOpening = regexp.MustCompile(`^\s*rt[0-9]+\.[0-9]+\.[A-Za-z0-9+/=]{64,}`)

// stripEncryptedThought removes encrypted reasoning envelopes from thought
// text. A chunk that was only ciphertext comes back empty, which the callers
// treat as nothing to render.
func stripEncryptedThought(value string) string {
	if encryptedThoughtOpening.MatchString(value) {
		return ""
	}
	return encryptedThoughtPattern.ReplaceAllString(value, "")
}

func formatThought(value string, streaming bool) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	value = strings.TrimSpace(stripEncryptedThought(value))
	if value == "" {
		return ""
	}
	var clipped, wrapper string
	if streaming {
		value += " ▌"
		clipped = truncateStream(value)
		// Plain while the run is live. An expandable blockquote is collapsed by
		// default to three lines, and every redraw re-applies that default, so a
		// reader watching it open is shut again on the next tick. Nothing in a
		// plain blockquote has state to reset, so the redraw has nothing to snap.
		wrapper = "<blockquote>"
	} else {
		// The header counts against the same ceiling as the body, so the room it
		// takes is taken off the body first. Truncating the body alone let the
		// finished message finish 45 runes over the limit the API refuses.
		clipped = truncateThought(value)
		// The published thought is written once and never redrawn, so it can
		// afford to fold itself out of the way.
		wrapper = "<blockquote expandable>"
	}
	return wrapper + thoughtHeader + "\n\n" + html.EscapeString(clipped) + "</blockquote>"
}

func (r *runRenderer) setCancel(cancel context.CancelFunc) {
	r.mu.Lock()
	r.cancel = cancel
	stopped := r.stopped
	r.mu.Unlock()
	if stopped && cancel != nil {
		cancel()
	}
}

func (r *runRenderer) close() {
	if r.draftEnabled {
		// Only unregister ourselves: a newer run in the same chat may
		// already have taken the slot, and its stop button must keep
		// working after this renderer closes.
		if value, ok := draftRenderers.Load(r.chatID); ok && value == any(r) {
			draftRenderers.Delete(r.chatID)
		}
	}
	if r.streamSignal == nil {
		return
	}
	r.streamMu.Lock()
	if !r.streamClosed {
		r.streamClosed = true
		close(r.streamSignal)
	}
	r.streamMu.Unlock()
	<-r.streamDone
}

// endThoughtBlock closes the current thinking block, so the reasoning that comes
// after it opens a message of its own.
//
// The boundary is a tool call, because that is where the model stops reasoning
// and starts acting. One message for the whole run forced every block of
// reasoning into a single bubble that was redrawn for the entire run, so the last
// block overwrote the first and the reader could only ever see the tail of the
// thinking. The closing block is published on the way out, not left carrying a
// live cursor.
func (r *runRenderer) endThoughtBlock() {
	r.mu.Lock()
	thoughtID := r.thoughtID
	thought := r.thought
	empty := strings.TrimSpace(thought) == "" || strings.TrimSpace(stripEncryptedThought(thought)) == ""
	r.thoughtID = 0
	r.thought = ""
	r.sentThought = ""
	r.mu.Unlock()
	if thoughtID == 0 || empty {
		return
	}
	if err := editTelegramHTMLMessage(r.token, r.chatID, thoughtID, formatThought(thought, false)); err != nil {
		if fallbackErr := editTelegramMessage(r.token, r.chatID, thoughtID, thoughtFallbackText(formatThought(thought, false))); fallbackErr != nil {
			logger.Warn("Telegram thought block publication failed: " + fallbackErr.Error())
		}
	}
}

// endAnswerBlock publishes whatever the model wrote before this tool call and
// releases the message, so the next thing it writes opens a bubble of its own.
//
// A tool call is the boundary here for the same reason it is for the thought: the
// model stopped writing prose and started acting. Without this, every fragment the
// model produced during a run was written into one message, each edit overwriting
// the last, so the run ended showing only its final fragment and the chat held no
// record of what it said along the way.
func (r *runRenderer) endAnswerBlock() {
	r.createMu.Lock()
	defer r.createMu.Unlock()
	if r.groupRedacted {
		r.mu.Lock()
		r.streamContent = ""
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	messageID := r.messageID
	content := strings.TrimSpace(textutil.StripGoalNarration(r.streamContent))
	draftLive := r.draftLive
	if content == "" {
		r.mu.Unlock()
		// No fragment to publish, but a tool is about to run:
		// the placeholder goes back under whatever real send
		// removed the slot, on the same draft id.
		r.renderDraftLocked()
		return
	}
	r.mu.Unlock()
	if messageID == 0 {
		// The fragment lived only as a draft. Persist it as a real
		// message, and record it as the sent fragment so finish can
		// complete it in place when the final answer supersedes it.
		// The publish send removes the draft slot, so the same
		// draft goes straight back underneath as the Thinking
		// placeholder for the tool call that follows: retiring
		// the slot here and waiting for the next prose block is
		// what left a viewport of blank under the tool line.
		publishedID, err := sendRichMessageThread(r.token, r.chatID, r.threadID, truncateStream(content))
		if err != nil {
			publishedID = sendWithKeyboardThread(r.token, r.chatID, r.threadID, truncateStream(content), mainKeyboardFor(r.chatID))
		}
		if publishedID != 0 {
			r.logAnswerPreview(truncateStream(content))
			r.mu.Lock()
			r.streamContent = ""
			r.sentStream = truncateStream(content)
			r.sentStreamID = publishedID
			r.draftResend = true
			r.mu.Unlock()
		} else {
			// Publication failed, so nothing removed the slot.
			// The draft keeps its identity either way; the
			// placeholder replaces the fragment text in place
			// and the refresh keeps it alive meanwhile.
			logger.Warn("Telegram draft fragment publication failed")
			r.mu.Lock()
			r.streamContent = ""
			r.mu.Unlock()
		}
		r.renderDraftLocked()
		return
	}
	if draftLive {
		// A live draft slot beside a legacy message is removed by
		// a send, not by the edit below. Publish as a new message,
		// remove the preview it supersedes, and put the same
		// draft back underneath as the placeholder.
		publishedID, err := sendRichMessageThread(r.token, r.chatID, r.threadID, truncateStream(content))
		if err != nil {
			publishedID = sendWithKeyboardThread(r.token, r.chatID, r.threadID, truncateStream(content), mainKeyboardFor(r.chatID))
		}
		if publishedID != 0 {
			r.logAnswerPreview(truncateStream(content))
			if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
				logger.Warn("Telegram preview cleanup failed: " + err.Error())
			}
			r.mu.Lock()
			r.messageID = 0
			r.streamContent = ""
			r.sentStream = truncateStream(content)
			r.sentStreamID = publishedID
			r.draftResend = true
			r.mu.Unlock()
			r.renderDraftLocked()
			return
		}
		logger.Warn("Telegram draft fragment publication failed")
	}
	published := true
	if err := r.editRichOrUnavailable(messageID, truncateStream(content)); err != nil {
		if err := editTelegramMessage(r.token, r.chatID, messageID, truncateStream(content)); err != nil {
			published = false
			logger.Warn("Telegram answer block publication failed: " + err.Error())
		}
	}
	if published {
		r.logAnswerPreview(truncateStream(content))
	}
	r.mu.Lock()
	r.messageID = 0
	r.streamContent = ""
	// sentStream and sentStreamID are deliberately kept. They identify the message
	// now holding the published fragment, so finish can complete that message in
	// place when the final answer supersedes it, instead of sending a duplicate.
	// Clearing them here is what left the fragment orphaned while the final went
	// out as a brand new message beside it.
	r.mu.Unlock()
	// A no-op on the legacy path, where the draft is unavailable or
	// done; on the draft path it restores the placeholder.
	r.renderDraftLocked()
}

// streamRestart drops what a connection that died mid-answer left on screen, so
// the resent answer arrives without repeating it.
//
// The answer preview keeps its message and forgets its text: the resend starts
// the answer again, and editing the same bubble with it replaces the fragment
// instead of leaving a second bubble beside a truncated first one. The thought
// block is closed rather than emptied, because a thought is a record and not a
// draft - publishing it without its cursor and letting the resend open a block
// of its own says where the gap came from, where an emptied block would leave
// the cursor of an answer that is no longer coming.
func (r *runRenderer) streamRestart() {
	r.endThoughtBlock()
	r.createMu.Lock()
	defer r.createMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	r.streamContent = ""
	// The draft keeps its id across a resend, so the replacement animates
	// over the fragment instead of cutting to a new bubble. Only the
	// accepted-text record resets, or an identical opening would read as
	// already delivered.
	r.draftSent = ""
	r.draftSentSet = false
	r.draftLastPush = time.Time{}
	if r.messageID != 0 {
		// Recorded as this message's text with nothing current on it, so the
		// first delta of the resend is pushed as an edit. Leaving the previous
		// fragment in sentStream would make an identical opening read as already
		// delivered, and leaving sentStreamID at zero would take the just-created
		// short-circuit, which records a text it never sent.
		r.sentStream = ""
		r.sentStreamID = r.messageID
	}
}

func (r *runRenderer) reasoning(value string) {
	value = stripEncryptedThought(value)
	if strings.TrimSpace(value) == "" {
		return
	}
	now := time.Now()
	if !r.devMode {
		// Clean mode: reasoning still accumulates for bookkeeping, but no
		// thought message is ever opened.
		r.mu.Lock()
		if !r.stopped {
			r.thought += value
			r.lastStatus = now
		}
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.thought += value
	thoughtID := r.thoughtID
	r.lastStatus = now
	r.mu.Unlock()
	// Opening a message is never rate limited. The floor below paces redraws of
	// a block that already exists, and applying it to creation meant a new block
	// of reasoning that arrived inside the window never got a message at all: the
	// text was accumulated into a thought with no message to show it on.
	if thoughtID == 0 {
		thoughtMessageID, err := sendHTMLMessageThread(r.token, r.chatID, r.threadID, formatThought(value, true))
		if err != nil {
			thoughtMessageID = sendPlainMessageThread(r.token, r.chatID, r.threadID, thoughtFallbackText(formatThought(value, true)))
		}
		if thoughtMessageID == 0 {
			return
		}
		r.mu.Lock()
		r.thoughtID = thoughtMessageID
		// Seeded with what was actually posted. Leaving it empty cost one
		// identical redraw at the start of every block, which Telegram answered
		// "message is not modified" to, and which the reader saw as the block
		// flashing before it started moving.
		r.sentThought = formatThought(r.thought, true)
		r.lastThoughtPush = now
		r.mu.Unlock()
		// The thought message landing removed the draft slot;
		// force the render that re-sends it underneath instead
		// of leaving the gap to the stream throttle.
		r.noteRealSend()
		r.signalStreamForce()
		return
	}
	r.signalStream()
}

func (r *runRenderer) tool(callID string, line toolLine) {
	if !r.devMode {
		switch line.kind {
		case "compaction":
			return
		case "retry":
			line = toolLine{text: "⚡ " + toolNameToken("Retrying") + "upstream hiccup, trying again"}
		}
	}
	activity, ok := parseToolActivity(line.text)
	if ok && line.summary != "" {
		activity.summary = line.summary
	}
	if !ok {
		return
	}
	activity.id = callID
	now := time.Now()
	running := activity.status == "🔄" || activity.status == "⚡"
	// A tool call is a block boundary: the model stopped reasoning and started
	// acting, so whatever reasons next is a new block and gets its own message.
	// Taken outside the lock below, because publishing the closing block is a
	// network call and holding the mutex across one would stall every producer.
	if !running {
		r.endThoughtBlock()
		r.endAnswerBlock()
	}
	r.mu.Lock()
	// streamContent is deliberately NOT cleared here. It used to be, because the
	// tool trail rode in front of the answer in one message and a tool result
	// ended the prose paragraph. With the trail in a message of its own, clearing
	// it dropped the answer the reader was watching down to a bare cursor for as
	// long as the tool ran, which is the lone "\u258c" bubble a screenshot showed
	// sitting under the prompt.
	// A running line is updated in place, not appended. Soraa Code keys the live
	// line on the call id for the same reason: a tool that reports progress more
	// than once is one line that moves, and a list that grew on every report made
	// a busy run unreadable while pushing the answer off the bottom of the
	// message. The label fallback only applies when there is no call id to key
	// on, and never for a running line, where merging two concurrent calls that
	// happen to share a label would silently drop one.
	index := findToolLocked(r.tools, callID, activity.label, !running || callID == "")
	switch {
	case index < 0:
		activity.startedAt = now
		activity.shownBucket = -1
		activity.dirty = true
		activity.version = 1
		r.tools = append(r.tools, activity)
	default:
		entry := &r.tools[index]
		entry.dirty = true
		entry.version++
		entry.status = activity.status
		if activity.name != "" {
			entry.name = activity.name
		}
		if activity.detail != "" {
			entry.detail = activity.detail
		}
		if activity.counts != "" {
			entry.counts = activity.counts
		}
		if activity.summary != "" {
			entry.summary = activity.summary
		}
		// The elapsed time shown on a running line is frozen when the call ends.
		// A call that never crossed the threshold has nothing on screen to freeze,
		// and stays as it was, which is how a fast call reads as fast.
		if !running && entry.shownBucket >= 0 {
			entry.elapsed = formatElapsed(now.Sub(entry.startedAt))
		}
	}
	r.mu.Unlock()
	// Signalled unconditionally: the tool trail is created by the render, so the
	// first report has to reach it before any message exists.
	r.signalStream()
}

// findToolLocked locates the entry a tool event belongs to, newest first.
//
// allowLabelMatch covers the case where a completion arrives for a call whose
// start was never seen, so the id lookup has nothing to land on.
func findToolLocked(tools []toolActivity, callID, label string, allowLabelMatch bool) int {
	if callID != "" {
		for i := len(tools) - 1; i >= 0; i-- {
			if tools[i].id == callID {
				return i
			}
		}
		if !allowLabelMatch {
			return -1
		}
	}
	if !allowLabelMatch {
		return -1
	}
	for i := len(tools) - 1; i >= 0; i-- {
		if tools[i].label == label {
			return i
		}
	}
	return -1
}

func (r *runRenderer) content(delta string) {
	if delta == "" {
		return
	}
	r.mu.Lock()
	r.streamContent += delta
	r.mu.Unlock()
	// Pacing lives in signalStream now, so a stream tick cannot outrun the others.
	r.signalStream()
}

// markReasoningOnly records that the step which just ended carried tool calls, so
// it was continuing work rather than answering, and everything the content channel
// held at that point was reasoning.
//
// A provider is free to put its reasoning on the content channel and Atria does
// exactly that when no reasoning level was requested, which the run log recorded
// as reasoning="" next to an answer message that opened with the same sentence as
// the thought block above it. The two channels cannot be told apart from the deltas
// alone, because they interleave and the split lands mid-word, so the coordinator
// reports the boundary and the renderer does not guess.
//
// The text stays where the reader was watching it. Folding it into the thought and
// deleting the preview made a sentence that was on screen vanish mid-run and
// reappear inside the collapsed thought block, which reads as the run dropping
// what it had just written. So a preview that has a message keeps that message,
// and a step whose preview never opened one folds instead, because there is
// nothing on screen to keep and discarding the text would lose it.
//
// Clean mode is the exception. The fold lands in a thought block clean mode
// never opens, so interim prose whose preview bubble had not opened yet (the
// stream throttle drops signals, and a short step ends inside the window)
// vanished entirely: the chat showed summary tool lines with none of the
// couple of sentences between them. Clean mode hides thoughts and raw tool
// arguments, not the assistant's prose, so there the unopened preview is
// published as a message of its own instead of folded.
func (r *runRenderer) markReasoningOnly() {
	r.createMu.Lock()
	defer r.createMu.Unlock()
	r.mu.Lock()
	content := r.streamContent
	messageID := r.messageID
	sent := r.sentStream
	sentID := r.sentStreamID
	draftLive := r.draftLive
	// Cleared under the same lock that read them. Releasing the message matters as
	// much as keeping the text: holding it meant the next content delta landed on
	// the message carrying this reasoning and overwrote it. Holding sentStream let
	// finish reuse the reasoning bubble for the final answer whenever the answer
	// happened to open with the same words, which would take the reasoning back off
	// the screen. The buffer has to go at the same time, or the render goroutine
	// could open a message for this text after the branch below chose where it
	// belongs and show it in both places.
	r.messageID = 0
	r.streamContent = ""
	r.sentStream = ""
	r.sentStreamID = 0
	// The draft is not retired with the block: its one id lives for
	// the whole reply. The publish or fold below sends a real
	// message, which removes the slot, and the same draft goes back
	// underneath as the placeholder for the tool calls that follow.
	r.mu.Unlock()
	content = textutil.StripGoalNarration(content)
	if strings.TrimSpace(content) == "" {
		r.renderDraftLocked()
		return
	}
	if messageID == 0 {
		if !r.devMode || draftLive {
			// A draft the reader was watching is published,
			// not folded, matching the legacy path where a
			// shown preview keeps its message.
			r.publishPreviewBlock(truncateStream(strings.TrimSpace(content)))
			r.renderDraftLocked()
			return
		}
		r.logAnswerPreview(truncateStream(strings.TrimSpace(content)))
		r.reasoning(content)
		r.renderDraftLocked()
		return
	}
	if draftLive {
		// Same rule beside a legacy message: publish by send, then
		// restore the placeholder underneath.
		final := truncateStream(strings.TrimSpace(content))
		publishedID, err := sendRichMessageThread(r.token, r.chatID, r.threadID, final)
		if err != nil {
			publishedID = sendWithKeyboardThread(r.token, r.chatID, r.threadID, final, mainKeyboardFor(r.chatID))
		}
		if publishedID != 0 {
			r.logAnswerPreview(final)
			if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
				logger.Warn("Telegram preview cleanup failed: " + err.Error())
			}
			r.mu.Lock()
			r.draftResend = true
			r.mu.Unlock()
			r.renderDraftLocked()
			return
		}
		logger.Warn("Telegram reasoning preview publication failed")
	}
	final := truncateStream(strings.TrimSpace(content))
	// The creation seed already carries this text when the render goroutine got
	// there first, and Telegram rejects a byte-identical edit as "message is not
	// modified" (404 of those in the recorded incident, ending in 429 retry after
	// 227s). The comparison is per message, not per text: the seed of a replacement
	// message would otherwise read as this text already having been delivered.
	published := true
	if sentID != messageID || sent != final {
		if err := r.editRichOrUnavailable(messageID, final); err != nil {
			if fallbackErr := editTelegramMessage(r.token, r.chatID, messageID, final); fallbackErr != nil {
				published = false
				logger.Warn("Telegram reasoning preview publication failed: " + fallbackErr.Error())
			}
		}
	}
	if published {
		r.logAnswerPreview(final)
	}
	r.renderDraftLocked()
}

// logAnswerPreview records one published interim preview in ceraa.log, once
// per step at finalisation, never per streaming edit. The agent debugging its
// own rendering reads the log, and a preview that left no trace there is how
// a phantom character limit got invented. Text is secret-redacted and quoted,
// so one preview is always one grep-able line.
func (r *runRenderer) logAnswerPreview(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	session := r.sessionID
	if session == "" {
		session = "unknown"
	}
	chat := "private"
	if r.chatID < 0 {
		chat = "group"
	}
	mode := "clean"
	if r.devMode {
		mode = "dev"
	}
	// Length and hash only: the log must not become a second transcript.
	logger.Info(fmt.Sprintf("Telegram answer preview published session=%s chat=%s mode=%s chars=%d texthash=%s",
		session, chat, mode, len([]rune(text)), redact.Tag(text)))
}

// publishPreviewBlock posts interim prose whose preview bubble never opened,
// so clean mode shows the sentences between tool calls instead of folding
// them into a thought block it hides. The message is released immediately:
// the next block opens a bubble of its own, and finish does not reuse this
// one, matching a preview that was kept on screen.
func (r *runRenderer) publishPreviewBlock(text string) {
	if r.groupRedacted {
		return
	}
	r.mu.Lock()
	stopped := r.stopped
	r.mu.Unlock()
	if stopped || text == "" {
		return
	}
	if _, err := sendRichMessageThread(r.token, r.chatID, r.threadID, text); err != nil {
		if sendWithKeyboardThread(r.token, r.chatID, r.threadID, text, mainKeyboardFor(r.chatID)) == 0 {
			logger.Warn("Telegram answer preview publication failed")
			return
		}
	}
	// The publish send removed the draft slot; the caller re-sends
	// the placeholder underneath it.
	r.noteRealSend()
	r.logAnswerPreview(text)
}

func (r *runRenderer) finish(answer string) {
	r.mu.Lock()
	stopped := r.stopped
	r.mu.Unlock()
	if stopped {
		r.close()
		return
	}
	r.close()
	r.mu.Lock()
	stopped = r.stopped
	messageID := r.messageID
	fragmentID := r.sentStreamID
	fragment := r.sentStream
	thoughtID := r.thoughtID
	thought := r.thought
	r.mu.Unlock()
	if stopped {
		return
	}
	answer = textutil.StripGoalNarration(answer)
	if thoughtID != 0 && strings.TrimSpace(thought) != "" {
		if !r.publishThoughtMessage(formatThought(thought, false), thoughtID) {
			logger.Warn("Telegram final thought publication failed")
		}
	}
	// When the live preview was released (a tool call closed the block) but the
	// final answer is that same text grown to completion, the final belongs on the
	// preview's message. Sending it as a new message left the chat holding the
	// fragment and the final side by side, which is the duplication a run log
	// showed as an 829-rune streaming message next to its own 855-rune final.
	// A fragment the final does not contain is independent history and is left
	// alone; only a preview the final supersedes is completed in place.
	if messageID == 0 && fragmentID != 0 && fragment != "" && strings.HasPrefix(strings.TrimSpace(answer), strings.TrimSpace(fragment)) {
		messageID = fragmentID
	}
	r.publishFinalAnswer(answer, messageID)
}

// publishFinalAnswer delivers the answer and makes sure the keyboard follows it.
//
// Extracted so the contract is testable: the answer is the message the user
// reads, and the one that has to end up carrying the keyboard. A green suite that
// only exercised message creation passed while this path silently stopped
// attaching anything.
func (r *runRenderer) publishFinalAnswer(answer string, messageID int) {
	r.mu.Lock()
	draftLive := r.draftLive
	draftID := r.draftID
	partial := strings.TrimSpace(textutil.StripGoalNarration(r.streamContent))
	r.mu.Unlock()
	if answer == "" && draftLive {
		// No final answer, but a draft slot is on screen. Persist
		// what it showed as a real message: the send retires the
		// slot explicitly instead of leaving it to expire as
		// blank space under the last user message.
		if partial != "" {
			if _, err := sendRichMessageThread(r.token, r.chatID, r.threadID, truncateStream(partial)); err != nil {
				sendPlainFallbackThread(r.token, r.chatID, r.threadID, truncateStream(partial))
			}
		} else {
			r.shrinkDraftSlot(draftID)
		}
		r.mu.Lock()
		r.clearDraftLocked()
		r.retireDraftSlotLocked()
		r.mu.Unlock()
		return
	}
	if draftLive && answer != "" && len(answer) <= telegramRichMessageLimit {
		// A live draft slot is retired by a send, never by an
		// edit, and publishRichMessage below may complete the
		// fragment in place or find it already shown and send
		// nothing. Send the final as a new message and remove
		// the fragment it supersedes, so exactly one copy stays
		// and the slot is gone with it.
		if _, err := sendRichMessageThread(r.token, r.chatID, r.threadID, answer); err == nil {
			if messageID != 0 {
				if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
					logger.Warn("Telegram preview cleanup failed: " + err.Error())
				}
			}
			r.mu.Lock()
			r.clearDraftLocked()
			r.retireDraftSlotLocked()
			r.mu.Unlock()
			return
		}
		// Rich send refused: fall through to the edit and plain
		// paths. A plain send still retires the slot; an edit
		// leaves it to expire at capped height.
	}
	if answer != "" {
		if len(answer) <= telegramRichMessageLimit {
			if !r.publishRichMessage(answer, messageID) {
				if messageID == 0 {
					sendPlainFallbackThread(r.token, r.chatID, r.threadID, answer)
				} else {
					if err := editTelegramMessage(r.token, r.chatID, messageID, answer); err != nil {
						logger.Warn("Telegram final message fallback failed: " + err.Error())
						// The edit failed, so nothing is carrying the keyboard. Fall
						// back to a fresh send, which does. Once that lands the
						// preview is stale: it still shows the truncated fragment,
						// so leaving it would have the user reading both.
						if sendPlainFallbackThread(r.token, r.chatID, r.threadID, answer) == 0 {
							logger.Warn("Telegram final answer could not be delivered")
						} else if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
							logger.Warn("Telegram preview cleanup failed: " + err.Error())
						}
					}
					// An edit that succeeds leaves the content in place. No
					// keyboard call follows: a reply keyboard cannot be put on
					// an existing message, and the persistent keyboard rides
					// on sends.
				}
			}
		} else {
			chunks := chunkByBytes(answer, telegramRichMessageLimit)
			if messageID == 0 {
				for _, chunk := range chunks {
					if _, err := sendRichMessageThread(r.token, r.chatID, r.threadID, chunk); err != nil {
						sendPlainFallbackThread(r.token, r.chatID, r.threadID, chunk)
					}
				}
			} else {
				first := chunks[0]
				if !r.publishRichMessage(first, messageID) {
					if err := editTelegramMessage(r.token, r.chatID, messageID, first); err != nil {
						logger.Warn("Telegram long message fallback failed: " + err.Error())
						// A byte-bounded chunk can still exceed the edit cap in
						// UTF-16 units, and the rich path already refused it.
						// Deliver it as plain messages instead of dropping it,
						// then retire the preview so the chat keeps neither the
						// stale fragment nor a duplicate of this chunk.
						if sendPlainFallbackThread(r.token, r.chatID, r.threadID, first) > 0 {
							if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
								logger.Warn("Telegram preview cleanup failed: " + err.Error())
							}
						}
					}
				}
				for _, chunk := range chunks[1:] {
					if _, err := sendRichMessageThread(r.token, r.chatID, r.threadID, chunk); err != nil {
						sendPlainFallbackThread(r.token, r.chatID, r.threadID, chunk)
					}
				}
			}
		}
	}
	if draftLive {
		// The chunk sends above retired the slot; record it so
		// no later path treats the draft as still on screen.
		r.mu.Lock()
		r.clearDraftLocked()
		r.retireDraftSlotLocked()
		r.mu.Unlock()
	}
}

func (r *runRenderer) fail() {
	r.close()
	r.mu.Lock()
	stopped := r.stopped
	thoughtID := r.thoughtID
	thought := r.thought
	r.mu.Unlock()
	if stopped {
		return
	}
	if thoughtID != 0 && strings.TrimSpace(thought) != "" {
		if !r.publishThoughtMessage(formatThought(thought, false), thoughtID) {
			logger.Warn("Telegram failed thought publication failed")
		}
	}
	r.resolvePreview()
}

// resolvePreview retires the live answer preview when no final answer is coming.
//
// A run that errors, or that a new prompt supersedes, never reaches finish, so
// the preview kept the streaming cursor forever: a message in the chat claiming
// to still be typing, minutes after the run was over, with nothing to replace it.
// The text produced so far is published without the cursor when there is any, and
// the message is deleted when there is not, because an empty bubble is worse than
// no bubble.
func (r *runRenderer) resolvePreview() {
	r.createMu.Lock()
	defer r.createMu.Unlock()
	r.mu.Lock()
	messageID := r.messageID
	content := strings.TrimSpace(textutil.StripGoalNarration(r.streamContent))
	draftID := r.draftID
	draftLive := r.draftLive
	if content == "" {
		r.messageID = 0
		r.sentStream = ""
		r.sentStreamID = 0
		r.clearDraftLocked()
	}
	r.mu.Unlock()
	if messageID == 0 && draftLive && content != "" {
		// The partial answer lived only as a draft. keep_on_stop holds it
		// on screen briefly, but a draft still expires: persist the
		// partial as a real message so stopping a run keeps what it had
		// written, the same record the legacy preview message left.
		// The publish send explicitly retires the slot.
		if _, err := sendRichMessageThread(r.token, r.chatID, r.threadID, truncateStream(content)); err != nil {
			if sendPlainFallbackThread(r.token, r.chatID, r.threadID, truncateStream(content)) == 0 {
				logger.Warn("Telegram stopped draft could not be preserved")
			}
		}
		r.mu.Lock()
		r.clearDraftLocked()
		r.retireDraftSlotLocked()
		r.mu.Unlock()
		return
	}
	if messageID == 0 {
		if draftLive && content == "" {
			// Nothing to persist and no send coming: collapse
			// the slot to placeholder height now instead of
			// leaving the full preview height as blank space
			// until expiry.
			r.shrinkDraftSlot(draftID)
			r.mu.Lock()
			r.retireDraftSlotLocked()
			r.mu.Unlock()
		}
		return
	}
	if content == "" {
		if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
			logger.Warn("Telegram empty preview cleanup failed: " + err.Error())
		}
		if draftLive {
			r.shrinkDraftSlot(draftID)
			r.mu.Lock()
			r.retireDraftSlotLocked()
			r.mu.Unlock()
		}
		return
	}
	if draftLive {
		// Retire by send, not by the edit below, for the same
		// reason as the final answer.
		publishedID, err := sendRichMessageThread(r.token, r.chatID, r.threadID, truncateStream(content))
		if err != nil {
			publishedID = sendPlainFallbackThread(r.token, r.chatID, r.threadID, truncateStream(content))
		}
		if publishedID != 0 {
			if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
				logger.Warn("Telegram preview cleanup failed: " + err.Error())
			}
			r.mu.Lock()
			r.clearDraftLocked()
			r.retireDraftSlotLocked()
			r.mu.Unlock()
			return
		}
		logger.Warn("Telegram abandoned preview could not be finalised")
	}
	if err := r.editRichOrUnavailable(messageID, truncateStream(content)); err != nil {
		if err := editTelegramMessage(r.token, r.chatID, messageID, truncateStream(content)); err != nil {
			logger.Warn("Telegram abandoned preview could not be finalised: " + err.Error())
		}
	}
}

func (r *runRenderer) stop() {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// A stopped run never reaches finish, so its preview is retired here for the
	// same reason fail() does it. Without this, stopping a run to ask something else
	// left the old preview claiming to still be typing.
	go func() {
		<-r.streamDone
		r.resolvePreview()
	}()
}

func (r *runRenderer) isStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

func (r *runRenderer) publishThoughtMessage(text string, messageID int) bool {
	if messageID != 0 {
		// Publishing text the message is already showing is the one edit Telegram
		// answers "message is not modified". It started happening once the cursor
		// came off the live preview, because the live and published forms became
		// identical for a thought whose last delta had already been drawn.
		r.mu.Lock()
		alreadyShown := r.sentThought == text
		r.mu.Unlock()
		if alreadyShown {
			return true
		}
		if err := editTelegramHTMLMessage(r.token, r.chatID, messageID, text); err == nil {
			return true
		}
	}
	newMessageID, err := sendHTMLMessageThread(r.token, r.chatID, r.threadID, text)
	if err != nil {
		newMessageID = sendPlainMessageThread(r.token, r.chatID, r.threadID, thoughtFallbackText(text))
	}
	if newMessageID == 0 {
		return false
	}
	if messageID != 0 && messageID != newMessageID {
		if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
			logger.Warn("Telegram thought replacement cleanup failed: " + err.Error())
		}
	}
	return true
}

func (r *runRenderer) publishRichMessage(markdown string, messageID int) bool {
	// The answer message is what tg_react's self target resolves to: the
	// newest thing the bot published in this chat, stream message included,
	// since that is the message the user is looking at when they react.
	if messageID != 0 {
		chatReactionTargets.rememberBotThread(r.chatID, r.threadID, int64(messageID))
	}
	if messageID != 0 {
		// The streaming preview may already show exactly this text, because the
		// message was created carrying it and the creation was recorded as
		// delivered. Re-PUTting it is the one edit Telegram answers "message is
		// not modified", and in production the rich edit then fails loudly enough
		// to trigger the replacement path below, which sends a duplicate and
		// deletes the original for no reason at all.
		r.mu.Lock()
		alreadyShown := messageID == r.sentStreamID && strings.TrimSpace(markdown) == strings.TrimSpace(r.sentStream)
		r.mu.Unlock()
		if alreadyShown {
			return true
		}
		if err := r.editRichOrUnavailable(messageID, markdown); err == nil {
			return true
		} else {
			// Named with the id and the refusal, because the fallback below sends a
			// brand new message and deletes this one: if the delete then fails or
			// targets the wrong id, the chat holds two copies of the same answer,
			// and without this line there is no way to tell why the edit path was
			// abandoned.
			logger.Warn(fmt.Sprintf("Telegram rich edit of message %d refused (%s); sending replacement", messageID, err.Error()))
		}
	}
	if _, err := sendRichMessageThread(r.token, r.chatID, r.threadID, markdown); err != nil {
		return false
	}
	if messageID != 0 {
		if err := deleteTelegramMessage(r.token, r.chatID, messageID); err != nil {
			logger.Warn("Telegram replacement message cleanup failed: " + err.Error())
		}
	}
	return true
}

// telegramRichMessageLimit is the safe ceiling on one rich message body, in
// UTF-8 bytes. The endpoint refuses anything over 32768 bytes
// (RICH_MESSAGE_TEXT_TOO_LONG), and its cap is bytes, not runes, so a body full
// of emoji or other multibyte text crossed it while its rune count still looked
// legal. 30000 leaves margin below the edge.
const telegramRichMessageLimit = 30000

// chunkByBytes splits text into pieces of at most maxBytes UTF-8 bytes, cutting
// at rune boundaries. A cut prefers the last newline before the cap when one is
// reasonably close, so a chunk boundary usually lands between paragraphs
// instead of tearing open a code fence or list item.
func chunkByBytes(text string, maxBytes int) []string {
	if len(text) <= maxBytes {
		return []string{text}
	}
	var chunks []string
	for len(text) > maxBytes {
		cut := maxBytes
		for cut > 0 && text[cut]&0xC0 == 0x80 {
			cut--
		}
		if cut == 0 {
			// The first rune alone is wider than the cap; advance by it anyway
			// so the loop makes progress.
			cut = 1
			for cut < len(text) && text[cut]&0xC0 == 0x80 {
				cut++
			}
		}
		if nl := strings.LastIndexByte(text[:cut], '\n'); nl >= cut/2 {
			cut = nl + 1
		}
		chunks = append(chunks, text[:cut])
		text = text[cut:]
	}
	if text != "" {
		chunks = append(chunks, text)
	}
	return chunks
}

// sendPlainFallback delivers text the rich path refused, split into plain
// messages that each fit sendMessage's cap. The old fallback handed the whole
// body to one plain send, which Telegram rejects wholesale over the cap, so a
// long answer's tail vanished along with its head.
func sendPlainFallback(token string, chatID int64, text string) int {
	return sendPlainFallbackThread(token, chatID, -1, text)
}

func sendPlainFallbackThread(token string, chatID int64, threadID int, text string) int {
	sent := 0
	for _, piece := range chunkTelegramPlain(text, 4000) {
		if sendPlainMessageThread(token, chatID, threadID, piece) != 0 {
			sent++
		}
	}
	return sent
}

// chunkTelegramPlain splits text so each piece fits sendMessage's cap, which
// counts UTF-16 code units (4096), not bytes or runes: an astral rune such as
// an emoji is two of them.
func chunkTelegramPlain(text string, maxUnits int) []string {
	if utf16Units(text) <= maxUnits {
		return []string{text}
	}
	var (
		chunks []string
		start  int
		units  int
	)
	for index, value := range text {
		width := 1
		if value >= 0x10000 {
			width = 2
		}
		if units+width > maxUnits && index > start {
			chunks = append(chunks, text[start:index])
			start = index
			units = 0
		}
		units += width
	}
	if start < len(text) {
		chunks = append(chunks, text[start:])
	}
	return chunks
}

func utf16Units(text string) int {
	units := 0
	for _, value := range text {
		if value >= 0x10000 {
			units += 2
		} else {
			units++
		}
	}
	return units
}

func editTelegramMessage(token string, chatID int64, messageID int, text string) error {
	return postTelegramEditMessage(token, map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
	})
}

// editTelegramRichMessage keeps the original payload: no reply_markup. See
// sendRichMessage for why the rich payload is treated as fixed.
func editTelegramRichMessage(token string, chatID int64, messageID int, markdown string) error {
	markdown = fixTables(markdown)
	return postTelegramEditMessage(token, map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"rich_message": map[string]any{
			"markdown": markdown,
		},
	})
}

// errRichEditUnavailable is returned when this run has already learned that the
// API refuses rich edits, so the call is not placed at all.
var errRichEditUnavailable = errors.New("rich edit is unavailable")

// editRichOrUnavailable places one rich edit and remembers a refusal.
//
// editMessageText carrying rich_message is rejected with "rich edit is
// unavailable" by the live API, while the rich send alongside it succeeds: the
// two are recorded separately in menuhandler_test and streamedit_test from the
// same trace. Attempting it on every streaming tick therefore bought a 400 on
// each one, up to 1999 in the recorded log, and only fell through to the plain
// edit after the round trip had already been paid.
//
// The probe stays live rather than being deleted outright: one attempt per run
// is what keeps the branch honest if the endpoint ever starts accepting it.
func (r *runRenderer) editRichOrUnavailable(messageID int, markdown string) error {
	r.mu.Lock()
	known := r.richEditUnavailable
	r.mu.Unlock()
	if known {
		return errRichEditUnavailable
	}
	err := editTelegramRichMessage(r.token, r.chatID, messageID, markdown)
	if isRichEditUnavailable(err) {
		r.mu.Lock()
		r.richEditUnavailable = true
		r.mu.Unlock()
	}
	return err
}

func isRichEditUnavailable(err error) bool {
	var apiErr *telegramAPIError
	return errors.As(err, &apiErr) && apiErr.description == "rich edit is unavailable"
}

// editTelegramHTMLMessage carries no reply markup. A reply keyboard cannot be
// put on an existing message at all: editMessageReplyMarkup accepts only an
// inline keyboard and answers "inline keyboard expected" otherwise. Thought
// messages are collapsible rather than carriers, so there is nothing to gain
// and a wasted call to lose on every streaming tick.
func editTelegramHTMLMessage(token string, chatID int64, messageID int, text string) error {
	return postTelegramEditMessage(token, map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
		"parse_mode": "HTML",
	})
}

func sendHTMLMessage(token string, chatID int64, text string) (int, error) {
	return sendMessagePayload(token, chatID, text, "HTML", nil)
}

func sendHTMLMessageThread(token string, chatID int64, threadID int, text string) (int, error) {
	return sendMessagePayloadThread(token, chatID, threadID, text, "HTML", nil)
}

// thoughtFallbackText reduces a thought to the plain text it carries.
//
// Both wrappers are listed, and the expandable one first: the streaming form
// dropped "expandable" once the collapse state started resetting on every
// redraw, and a replacer that only knew the old spelling left a raw <blockquote>
// in the plain fallback.
func thoughtFallbackText(value string) string {
	value = strings.NewReplacer(
		"<blockquote expandable>", "",
		"<blockquote>", "",
		"</blockquote>", "",
		"<b>", "",
		"</b>", "",
	).Replace(value)
	return html.UnescapeString(value)
}

// telegramAPIError is a rejection the API itself described.
//
// It exists so a caller can branch on Telegram's own words instead of on a
// formatted string, and so the string a human reads in the log stays identical
// to what the call would have printed before the type existed.
type telegramAPIError struct {
	method      string
	description string
}

func (e *telegramAPIError) Error() string {
	return e.method + ": " + e.description
}

// telegramEditVerdict interprets a rejected editMessageText.
//
// Telegram answers every API-level rejection with a body carrying its own
// description, and that body survives the transport: doTelegramPost reports a
// non-2xx as an error that still holds the JSON. Reading the description there
// is what makes the two interesting cases branchable without parsing an error
// string back apart. A description saying the message already holds this exact
// text is not a failure, it is the API confirming there was nothing to write:
// calling it one left sentStream unset, so the next signal re-sent
// byte-identical text, and that loop is what took the recorded run to
// "retry after 227".
//
// fallback is returned untouched when the body is not a Telegram rejection, so
// an unrelated transport failure keeps the message it already had.
func telegramEditVerdict(fallback error, raw []byte) error {
	var result struct {
		Description string `json:"description"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Description == "" {
		return fallback
	}
	if strings.Contains(strings.ToLower(result.Description), "message is not modified") {
		return nil
	}
	return &telegramAPIError{method: "editMessageText", description: result.Description}
}

// postTelegramEditMessage runs one editMessageText call.
func postTelegramEditMessage(token string, payload map[string]any) error {
	body, _ := json.Marshal(payload)
	resp, err := doTelegramPost(api("editMessageText", token), body)
	if err != nil {
		var httpErr *telegramHTTPError
		if !errors.As(err, &httpErr) {
			return err
		}
		return telegramEditVerdict(err, []byte(httpErr.body))
	}
	if resp == nil {
		return fmt.Errorf("editMessageText: empty response")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return telegramEditVerdict(fmt.Errorf("editMessageText: HTTP %d: %s", resp.StatusCode, raw), raw)
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("editMessageText response: %w", err)
	}
	if !result.OK {
		return telegramEditVerdict(&telegramAPIError{method: "editMessageText"}, raw)
	}
	return nil
}

// sendRichMessage creates the assistant message through the rich endpoint.
//
// The payload is exactly chat_id plus rich_message and nothing else. Adding a
// reply_markup key here, to attach the reply keyboard, broke the endpoint's own
// rendering of tool calls and thoughts, so the keyboard is attached afterwards by
// a separate markup-only call instead. The endpoint is private and undocumented;
// treat its payload as fixed.
func sendRichMessage(token string, chatID int64, markdown string) (int, error) {
	return sendRichMessageThread(token, chatID, -1, markdown)
}

func sendRichMessageThread(token string, chatID int64, threadID int, markdown string) (int, error) {
	// Tables are healed at the send choke: the model's delimiter-order and
	// missing-delimiter habits break Telegram's server-side parser, and the
	// message the chat finally holds is the one written here.
	markdown = fixTables(markdown)
	payload := map[string]any{
		"chat_id": chatID,
		"rich_message": map[string]any{
			"markdown": markdown,
		},
	}
	if threadID < 0 {
		threadID = groupThreadFor(chatID)
	}
	if threadID != 0 {
		payload["message_thread_id"] = threadID
	}
	body, _ := json.Marshal(payload)
	resp, err := doTelegramPost(api("sendRichMessage", token), body)
	if err != nil {
		return 0, err
	}
	if resp == nil {
		return 0, fmt.Errorf("sendRichMessage: empty response")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("sendRichMessage: HTTP %d: %s", resp.StatusCode, raw)
	}
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			MessageID int `json:"message_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return 0, fmt.Errorf("sendRichMessage response: %w", err)
	}
	if !result.OK {
		return 0, fmt.Errorf("sendRichMessage: %s", result.Description)
	}
	return result.Result.MessageID, nil
}

func deleteTelegramMessage(token string, chatID int64, messageID int) error {
	body, _ := json.Marshal(map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	})
	resp, err := doTelegramPost(api("deleteMessage", token), body)
	if err != nil {
		return err
	}
	if resp == nil {
		return fmt.Errorf("deleteMessage: empty response")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("deleteMessage: HTTP %d: %s", resp.StatusCode, raw)
	}
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("deleteMessage response: %w", err)
	}
	if !result.OK {
		return fmt.Errorf("deleteMessage: %s", result.Description)
	}
	return nil
}

// streamPreviewLimit is the ceiling on one rendered body, in UTF-16 code
// units.
//
// Telegram caps editMessageText at 4096 UTF-16 code units, not runes: an emoji
// is two units, so a rune-counted budget let an emoji-heavy preview through at
// twice its real size and the API rejected it. The blockquote wrapper around a
// thought eats part of the 4096 too, so nothing is sent over 4000.
const streamPreviewLimit = 4000

// truncateStream keeps the newest text of a live preview.
//
// A streamed message has no append: the whole buffer is re-sent on every tick,
// so the limit has to cut somewhere. The tail is the part the reader has not
// reached yet, so the head goes, and the leading ellipsis says so instead of
// letting a truncated answer open as though it had started there. The budget is
// counted in UTF-16 code units to match the API's cap.
func truncateStream(value string) string {
	if utf16Units(value) <= streamPreviewLimit {
		return value
	}
	// Reserve three units for the leading ellipsis, then take runes from the
	// tail while they fit.
	budget := streamPreviewLimit - 3
	runes := []rune(value)
	units := 0
	start := len(runes)
	for start > 0 {
		width := 1
		if runes[start-1] >= 0x10000 {
			width = 2
		}
		if units+width > budget {
			break
		}
		units += width
		start--
	}
	return "..." + string(runes[start:])
}

// truncateThought keeps the opening of a completed thought.
//
// The published thought is a finished artifact, not a progress line, and cutting
// its start would rewrite where the reasoning began. The same ceiling applies,
// so the tail carries the ellipsis.
// truncateThought keeps the start of a finished thought within the same ceiling
// as a live one, counting the header that is added around it afterwards.
func truncateThought(value string) string {
	// The header, the blank line after it, and the ellipsis that marks a cut,
	// all counted in UTF-16 units like the ceiling itself.
	room := streamPreviewLimit - utf16Units(thoughtHeader) - 2 - 3
	if utf16Units(value) <= room {
		return value
	}
	runes := []rune(value)
	units := 0
	end := 0
	for end < len(runes) {
		width := 1
		if runes[end] >= 0x10000 {
			width = 2
		}
		if units+width > room {
			break
		}
		units += width
		end++
	}
	return string(runes[:end]) + "..."
}

func toolArgsSummary(name string, args map[string]any) string {
	raw, _ := args["args"].(string)
	if raw == "" {
		return ""
	}
	values := make(map[string]any)
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return ""
	}
	key := "value"
	switch name {
	case "read", "write", "edit", "edit_line", "batch_edit_file", "move", "copy":
		key = "path"
	case "bash":
		key = "command"
	case "glob":
		key = "pattern"
	case "grep":
		key = "pattern"
	case "goal":
		key = "objective"
	case "websearch":
		key = "query"
	case "recall":
		key = "regex"
	}
	if name == "recall" {
		// A whole-entry open carries no pattern, so show the entry number.
		if _, ok := values[key]; !ok {
			key = "entry"
		}
	}
	if name == "inspect" {
		text := inspectArgsSummary(values)
		if text == "" {
			return ""
		}
		return " · " + truncateStatus(text, 96)
	}
	if name == "run_batch" {
		if list, ok := values["calls"].([]any); ok && len(list) > 0 {
			word := "calls"
			if len(list) == 1 {
				word = "call"
			}
			return fmt.Sprintf(" · %d %s", len(list), word)
		}
		return ""
	}
	value, ok := values[key]
	if !ok {
		return ""
	}
	text := strings.Join(strings.Fields(redact.SecretsInText(fmt.Sprint(value))), " ")
	if text == "" {
		return ""
	}
	return " · " + truncateStatus(text, 96)
}

// inspectArgsSummary renders the one line a tool event shows for an inspect
// call: the search pattern when one was asked, otherwise the reads.
func inspectArgsSummary(values map[string]any) string {
	if search, ok := values["search"].(map[string]any); ok {
		if pattern, ok := search["pattern"].(string); ok && pattern != "" {
			return strings.Join(strings.Fields(redact.SecretsInText(pattern)), " ")
		}
	}
	reads, ok := values["reads"].([]any)
	if !ok || len(reads) == 0 {
		return ""
	}
	first, _ := reads[0].(map[string]any)
	p, _ := first["path"].(string)
	if len(reads) == 1 {
		return p
	}
	return fmt.Sprintf("%s + %d more reads", p, len(reads)-1)
}

// toolNameToken carries the tool name through the same string as the label.
//
// The renderer is handed one line of text per tool event and nothing else, so
// the name has to travel inside it. A space would split the name for tools whose
// name has one in it, and the label is what the entry is matched on, so the
// token is delimited and taken from the front.
func toolNameToken(name string) string {
	if name == "" {
		return toolNameTokenPrefix + " · "
	}
	return toolNameTokenPrefix + " " + name + " · "
}

// toolNameTokenPrefix opens the tool name inside an event line.
const toolNameTokenPrefix = "·tool·"

// lineDeltaTokenPrefix carries the line count of a finished mutation through
// the event line.
//
// It exists for the same reason as the tool name token: the renderer is handed
// one line of text per event and nothing else, so the counts have to travel
// inside it. The label cannot carry them, because the rendered word is the tool
// name rather than the label, so anything appended to the label is never shown.
const lineDeltaTokenPrefix = "·Δ·"

// formatLineDelta renders a mutation's line counts as they appear on the
// trail: additions alone when nothing came out, and both when something did.
//
// A mutation that changed nothing reports nothing rather than (+0 -0), because a
// no-op that announces a change trains the reader to distrust the number.
func formatLineDelta(result operation.ResultEvent) string {
	if result.LinesAdded == 0 && result.LinesRemoved == 0 {
		return ""
	}
	if result.LinesRemoved == 0 {
		return fmt.Sprintf("(+%d)", result.LinesAdded)
	}
	return fmt.Sprintf("(+%d -%d)", result.LinesAdded, result.LinesRemoved)
}

func toolDisplayName(name string) string {
	switch name {
	case "read":
		return "📚 Read file"
	case "write":
		return "📝 Write file"
	case "edit", "edit_line", "batch_edit_file":
		return "📝 Edit file"
	case "bash":
		return ">_ Run command"
	case "glob":
		return "Find files"
	case "grep":
		return "Search files"
	case "goal":
		return "🎯 Goal"
	case "schedule":
		return "Setting schedule"
	case "run_batch":
		return "⚡ Run batch"
	default:
		if name == "" {
			return "Run tool"
		}
		return strings.ReplaceAll(name, "_", " ")
	}
}

func parseToolActivity(value string) (toolActivity, bool) {
	value = strings.TrimSpace(value)
	prefixes := []struct {
		prefix string
		status string
	}{
		{"🔄 ", "🔄"},
		{"✅ ", "✓"},
		{"✓ ", "✓"},
		{"⚠️ ", "⚠"},
		{"⚠ ", "⚠"},
		{"✕ ", "✕"},
		{"⚡ ", "⚡"},
	}
	for _, item := range prefixes {
		if !strings.HasPrefix(value, item.prefix) {
			continue
		}
		body := strings.TrimSpace(strings.TrimPrefix(value, item.prefix))
		name := ""
		if rest, ok := strings.CutPrefix(body, toolNameTokenPrefix+" "); ok {
			// A token can end the line, so a missing separator still yields
			// the name instead of silently dropping it.
			between, tail, found := strings.Cut(rest, " · ")
			if !found {
				between, tail = rest, ""
			}
			name = between
			body = tail
		}
		// Pulled off the end before the label and detail are split, because the
		// detail split takes the first " · " and would otherwise claim the
		// counts as the detail.
		counts := ""
		if at := strings.LastIndex(body, lineDeltaTokenPrefix+" "); at >= 0 {
			counts = strings.TrimSpace(body[at+len(lineDeltaTokenPrefix)+1:])
			body = strings.TrimSpace(body[:at])
		}
		detail := ""
		if separator := strings.Index(body, " · "); separator >= 0 {
			detail = strings.TrimSpace(body[separator+3:])
			body = strings.TrimSpace(body[:separator])
		}
		if item.status != "🔄" && item.status != "⚡" {
			body = strings.TrimSpace(strings.TrimSuffix(body, " completed"))
			body = strings.TrimSpace(strings.TrimSuffix(body, " failed"))
			body = strings.TrimSpace(strings.TrimSuffix(body, " cancelled"))
		}
		return toolActivity{name: name, status: item.status, label: body, detail: detail, counts: counts}, true
	}
	return toolActivity{}, false
}

// formatToolActivity is one line per call: icon, tool name, then whatever
// identifies it.
//
// The bullet, the tick and the middle dot are all gone, and with them the line
// that reads "• ✓ > Run command · cd /workspace". The same call renders as
// "<b>bash</b> cd /workspace", which is the tool rather than the harness's
// sentence about it, and that is what a reader scanning the message is looking
// for. Entries are separated by a blank line for the same reason: one call per
// paragraph, so a long command does not run into the line under it.
//
// Nothing is dropped. The old six-line window existed because the lines were
// bullets sharing one paragraph, and a window over a list that grows for twenty
// minutes reads as the run forgetting what it did.
// ocellusInvocation reports whether a shell tool's command is an ocellus
// browser call. The browser lives in the standalone ocellus CLI and is driven
// through bash, so a command like "ocellus open https://example.com" renders
// as the invocation itself ("ocellus open" bold, the rest plain) rather than
// as a generic shell command.
func ocellusInvocation(tool, command string) (label, rest string, ok bool) {
	if tool != "bash" && tool != "run_command_with_secret" {
		return "", "", false
	}
	fields := strings.Fields(command)
	if len(fields) < 2 || !strings.EqualFold(fields[0], "ocellus") || !ocellusActions[strings.ToLower(fields[1])] {
		return "", "", false
	}
	return "ocellus " + strings.ToLower(fields[1]), strings.Join(fields[2:], " "), true
}

// ocellusActions is the action surface of the ocellus CLI; only these second
// words mark a shell command as an ocellus call.
var ocellusActions = map[string]bool{
	"open": true, "snapshot": true, "text": true, "html": true, "click": true,
	"type": true, "eval": true, "shot": true, "viewport": true,
	"status": true, "close": true, "version": true,
}

func formatToolActivity(tools []toolActivity) string {
	return formatToolActivityMode(tools, true)
}

// cleanToolLabel is the generic action shown in clean mode when the model
// wrote no summary. It names the kind of action and nothing else: the raw
// arguments are exactly what clean mode exists to hide, so the fallback must
// never borrow the dev line.
func cleanToolLabel(name string) string {
	switch name {
	case "bash", "run_command_with_secret":
		return "Running a command"
	case "read":
		return "Reading a file"
	case "write":
		return "Writing a file"
	case "edit", "edit_line", "batch_edit_file":
		return "Editing a file"
	case "glob":
		return "Finding files"
	case "grep":
		return "Searching files"
	case "webfetch":
		return "Fetching a page"
	case "websearch":
		return "Searching the web"
	case "one":
		return "Using a connected app"
	case "mcp_use":
		return "Using a connected tool"
	case "subagent":
		return "Delegating a task"
	case "research":
		return "Researching"
	case "question":
		return "Asking a question"
	case "goal":
		return "Updating the goal"
	case "schedule":
		return "Setting a schedule"
	case "recall":
		return "Recalling memory"
	case "forget":
		return "Forgetting that as asked"
	case "list_secrets":
		return "Listing stored secrets"
	case "send_media":
		return "Sending media"
	case "tg_react":
		return "Reacting"
	case "run_batch":
		return "Running a batch"
	default:
		if name == "" {
			return "Working"
		}
		return "Using " + strings.ReplaceAll(name, "_", " ")
	}
}

// lowerSummaryFirst lowercases the first letter of a rendered summary,
// preserving acronyms: WAL and API keep their shape because the second
// letter is uppercase too.
func lowerSummaryFirst(text string) string {
	runes := []rune(text)
	if len(runes) == 0 {
		return text
	}
	if len(runes) > 1 && runes[1] >= 'A' && runes[1] <= 'Z' {
		return text
	}
	if runes[0] >= 'A' && runes[0] <= 'Z' {
		runes[0] += 'a' - 'A'
	}
	return string(runes)
}

// formatToolActivityMode renders the trail. Dev Mode: summary headline over
// the raw line, so a lying summary is visible against the real call. Clean:
// summary, counts, elapsed, and nothing raw, no status marks; a missing
// summary falls back to a generic action label, never the raw call, never
// blank. Failed calls carry a plain failed suffix instead of a mark.
func formatToolActivityMode(tools []toolActivity, dev bool) string {
	if !dev {
		lines := make([]string, 0, len(tools))
		for _, tool := range tools {
			text := tool.summary
			if text == "" {
				name := tool.name
				if name == "" {
					name = tool.label
				}
				text = cleanToolLabel(name)
			}
			line := html.EscapeString(lowerSummaryFirst(text))
			if tool.status == "⚠" || tool.status == "✕" {
				line += " (failed)"
			}
			if tool.counts != "" {
				line += " " + tool.counts
			}
			if tool.elapsed != "" {
				line += " · 🕐 " + tool.elapsed
			}
			lines = append(lines, line)
		}
		return strings.Join(lines, "\n\n")
	}
	raw := formatToolActivityRaw(tools)
	lines := strings.Split(raw, "\n\n")
	for i, tool := range tools {
		if tool.summary != "" && i < len(lines) {
			lines[i] = html.EscapeString(lowerSummaryFirst(tool.summary)) + "\n" + lines[i]
		}
	}
	return strings.Join(lines, "\n\n")
}

func formatToolActivityRaw(tools []toolActivity) string {
	lines := make([]string, 0, len(tools))
	for _, tool := range tools {
		name := tool.name
		if name == "" {
			name = tool.label
		}
		// ocellus rides the shell tool, so a browser call renders as the
		// invocation itself: "ocellus open" bold, the rest plain text.
		if label, rest, ok := ocellusInvocation(name, tool.detail); ok {
			line := "<b>" + label + "</b>"
			if rest != "" {
				line += " " + rest
			}
			if tool.counts != "" {
				line += " " + tool.counts
			}
			if tool.elapsed != "" {
				line += " · 🕐 " + tool.elapsed
			}
			lines = append(lines, line)
			continue
		}
		// Underscores read as code, not language: send_media renders as send
		// media. The icon and the bolding key off the raw name, so only the
		// displayed word changes.
		display := strings.ReplaceAll(name, "_", " ")
		// A tool with no glyph of its own is still a verb: it reads as a bold
		// word with the same status mark as the status-marked tools, instead
		// of a generic gear that says nothing about what happened.
		bare := !boldWordTool(name) && toolIcon(name) == "⚙️"
		line := display
		if boldWordTool(name) || bare {
			line = "<b>" + display + "</b>"
			if name == "goal" {
				line = "⟳ " + line
			}
		} else {
			line = toolIcon(name) + " " + line
		}
		if statusMarkedTool(name) || bare {
			mark := "…"
			switch tool.status {
			case "✓":
				mark = "✓"
			case "⚠", "✕":
				mark = "✕"
			}
			line = mark + " " + line
		}
		if tool.detail != "" {
			line += " " + tool.detail
		}
		// After the path, because that is what the count describes, and before
		// the clock, so the two are not read as one number.
		if tool.counts != "" {
			line += " " + tool.counts
		}
		if tool.elapsed != "" {
			line += " · 🕐 " + tool.elapsed
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n\n")
}

// boldWordTool reports whether a tool renders as a bold word with no glyph,
// which is how the verbs of a run are marked against its nouns.
//
// Grouped by family rather than listed flat, because the earlier flat list was
// internally inconsistent and that is the only thing worth being careful about
// here. File mutation was split: apply_patch was bold while write, edit,
// edit_line and batch_edit_file were not, so a run that edited five files showed
// five glyph lines and one bold line and the reader could not tell which tool
// did the work. Search was split the same way, with grep and fts_search bold and
// glob not.
//
// Bold stays selective on purpose. It takes 19 of the registered tools to cover
// these, so the weight is real, and widening it further dilutes the signal until
// bold means nothing. The line drawn here is whether a tool acts: it changes
// something outside the conversation or goes looking for it. Reading a known path,
// asking the user a question, and the goal, todo and compaction bookkeeping are
// not that, and they keep their marks.
func statusMarkedTool(name string) bool {
	return name == "send_media" || name == "list_secrets" || name == "run_command_with_secret" || name == "recall"
}

func boldWordTool(name string) bool {
	switch name {
	// Shell and the secret-carrying runner.
	case "bash", "run_command_with_secret":
		return true
	// File mutation, every route into it.
	case "write", "edit", "edit_line", "batch_edit_file", "apply_patch":
		return true
	// Search, every route into it. inspect is one too: it replaces the
	// bash rg -> read -> read drill, so it goes looking the same way.
	case "grep", "glob", "inspect":
		return true
	// Outbound: fetching, searching and sending.
	case "webfetch", "websearch", "send_media":
		return true
	// One envelope standing for several calls: it is a dispatch, so it reads
	// like the calls it carries.
	case "run_batch":
		return true
	// The secret inventory: the agent reaching for its own stored credentials.
	case "list_secrets":
		return true
	// The archive search: going looking for what a summary replaced.
	case "recall":
		return true
	// Goals: creation commits the whole conversation, and its read/update
	// follow-ups render the same way so the set reads as one family. The
	// update glyph is retained by the formatter, not this list.
	case "goal":
		return true
	}
	return false
}

// toolIcon is the per-tool glyph, so a call reads as a mark plus a name rather
// than a sentence. The gear is the "no glyph of its own" sentinel: it is never
// shown, because formatToolActivity renders those tools as a bold word with a
// status mark instead.
func toolIcon(name string) string {
	switch name {
	case "read":
		return "📚"
	case "write":
		return "✏️"
	case "edit", "edit_line", "batch_edit_file":
		return "✏️"
	case "apply_patch":
		return "🛠"
	case "bash":
		return "⚡"
	case "glob":
		return "📂"
	case "grep", "fts_search":
		return "🔎"
	case "subagent":
		return "🎯"
	case "question":
		return "❓"
	case "todowrite":
		return "📌"
	case "webfetch":
		return "🔍"

	case "websearch":
		return "🔍"
	case "goal":
		return "🎯"
	case "run_command_with_secret":
		return "🔐"
	case "list_secrets":
		return "🔑"
	case "send_media":
		return "📤"
	case "compaction":
		return "⚡"
	default:
		return "⚙️"
	}
}

func toolResultLabel(result operation.ResultEvent) string {
	switch result.Status {
	case operation.StatusCompleted:
		return "completed"
	case operation.StatusCanceled:
		return "cancelled"
	default:
		return "failed"
	}
}
