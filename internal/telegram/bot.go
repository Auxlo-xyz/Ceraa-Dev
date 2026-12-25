package telegram

import (
	"bytes"
	"ceraa/harness/event"
	"ceraa/harness/inbox"
	"ceraa/harness/llm"
	"ceraa/harness/permission"
	"ceraa/harness/question"
	"ceraa/harness/redact"
	"ceraa/harness/scheduler"
	"ceraa/harness/sessioncontrol"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
	"ceraa/internal/auditlog"
	"ceraa/internal/buddyauth"
	"ceraa/internal/claudeauth"
	"ceraa/internal/clineauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/config"
	"ceraa/internal/contextpack"
	"ceraa/internal/deepseekauth"
	"ceraa/internal/envs"
	"ceraa/internal/geminiauth"
	"ceraa/internal/health"
	"ceraa/internal/hermesauth"
	"ceraa/internal/httppool"
	"ceraa/internal/logger"
	"ceraa/internal/memtrim"
	"ceraa/internal/miniapp"
	"ceraa/internal/minimaxauth"
	"ceraa/internal/modelrefresh"
	"ceraa/internal/native"
	"ceraa/internal/oauthdevice"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/paths"
	"ceraa/internal/procfile"
	"ceraa/internal/provision"
	"ceraa/internal/secret"
	"ceraa/internal/sessiondb"
	"ceraa/internal/telegram/menus"
	"ceraa/internal/xaiauth"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// tgChat is the chat an update arrived in. Type is "private", "group",
// "supergroup" or "channel"; Title and IsForum only ride on group chats.
type tgChat struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"`
	Title   string `json:"title"`
	IsForum bool   `json:"is_forum"`
}

// tgUser is a message sender. IsBot separates the bot's own messages (and
// other bots) from people, which group gating depends on.
type tgUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

// tgEntity is one formatting or mention span. Offset and Length count
// UTF-16 code units, not bytes or runes: that is the Bot API contract, and
// slicing the Go string with them directly corrupts any text carrying an
// emoji before the entity.
type tgEntity struct {
	Type   string  `json:"type"`
	Offset int     `json:"offset"`
	Length int     `json:"length"`
	User   *tgUser `json:"user"`
}

// tgMessage is one incoming message, private or group. The group fields
// (thread, entities, reply target, migration service fields) are empty on a
// private message, which is what keeps the private path unchanged.
type tgMessage struct {
	Chat            tgChat     `json:"chat"`
	From            tgUser     `json:"from"`
	MessageID       int        `json:"message_id"`
	MediaGroupID    string     `json:"media_group_id"`
	Text            string     `json:"text"`
	Caption         string     `json:"caption"`
	Entities        []tgEntity `json:"entities"`
	CaptionEntities []tgEntity `json:"caption_entities"`
	// MessageThreadID names the forum topic, 0 outside one. IsTopicMessage
	// separates a real topic message from a reply that merely carries a
	// thread id in a non-forum supergroup.
	MessageThreadID int  `json:"message_thread_id"`
	IsTopicMessage  bool `json:"is_topic_message"`
	ReplyToMessage  *struct {
		MessageID int    `json:"message_id"`
		From      tgUser `json:"from"`
		// A message inside a topic replies to the topic's creation service
		// message, which is where the topic name lives.
		ForumTopicCreated *struct {
			Name string `json:"name"`
		} `json:"forum_topic_created"`
	} `json:"reply_to_message"`
	ForumTopicCreated *struct {
		Name string `json:"name"`
	} `json:"forum_topic_created"`
	// Migration service fields: a basic group upgraded to a supergroup gets
	// a new chat id, announced on a service message in each chat.
	MigrateToChatID   int64 `json:"migrate_to_chat_id"`
	MigrateFromChatID int64 `json:"migrate_from_chat_id"`
	Photo             []struct {
		FileID   string `json:"file_id"`
		FileSize int64  `json:"file_size"`
		Width    int64  `json:"width"`
		Height   int64  `json:"height"`
	} `json:"photo"`
	// ForwardOrigin marks a forwarded message. From is the forwarder, the
	// only authenticated sender; the origin names where the content came
	// from and must never be read as who is speaking now. A member
	// forwarding the owner's old message is still a member speaking.
	ForwardOrigin *struct {
		Type       string  `json:"type"`
		SenderUser *tgUser `json:"sender_user"`
	} `json:"forward_origin"`
	// ForwardDate is the pre-origin forwarding marker older clients and
	// local Bot API servers still send.
	ForwardDate int64 `json:"forward_date"`
	Document    *struct {
		FileID   string `json:"file_id"`
		FileName string `json:"file_name"`
		MimeType string `json:"mime_type"`
		FileSize int64  `json:"file_size"`
	} `json:"document"`
	Voice *struct {
		FileID   string `json:"file_id"`
		MimeType string `json:"mime_type"`
		Duration int64  `json:"duration"`
		FileSize int64  `json:"file_size"`
	} `json:"voice"`
	// Audio, video and animation each arrive on their own field, never as a
	// document. None of them was parsed until now, so a music file sent to
	// the bot came through with every field empty and was dropped by the
	// empty-text case below without a word.
	Audio *struct {
		FileID   string `json:"file_id"`
		FileName string `json:"file_name"`
		Title    string `json:"title"`
		MimeType string `json:"mime_type"`
		Duration int64  `json:"duration"`
		FileSize int64  `json:"file_size"`
	} `json:"audio"`
	Video *struct {
		FileID   string `json:"file_id"`
		FileName string `json:"file_name"`
		MimeType string `json:"mime_type"`
		Width    int64  `json:"width"`
		Height   int64  `json:"height"`
		Duration int64  `json:"duration"`
		FileSize int64  `json:"file_size"`
	} `json:"video"`
	Animation *struct {
		FileID   string `json:"file_id"`
		FileName string `json:"file_name"`
		MimeType string `json:"mime_type"`
		Width    int64  `json:"width"`
		Height   int64  `json:"height"`
		Duration int64  `json:"duration"`
		FileSize int64  `json:"file_size"`
	} `json:"animation"`
}

// tgChatMember is one side of a my_chat_member update: the bot's membership
// status before and after. Status is "member", "administrator", "left",
// "kicked" and friends.
type tgChatMember struct {
	Status string `json:"status"`
	User   tgUser `json:"user"`
}

type update struct {
	UpdateID        int            `json:"update_id"`
	Message         *tgMessage     `json:"message"`
	CallbackQuery   *callbackQuery `json:"callback_query"`
	MessageReaction *struct {
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		From struct {
			ID int64 `json:"id"`
		} `json:"from"`
		MessageID   int `json:"message_id"`
		OldReaction []struct {
			Type  string `json:"type"`
			Emoji string `json:"emoji"`
		} `json:"old_reaction"`
		NewReaction []struct {
			Type  string `json:"type"`
			Emoji string `json:"emoji"`
		} `json:"new_reaction"`
	} `json:"message_reaction"`
	// MyChatMember reports the bot being added to, removed from, or
	// promoted in a chat. It is the only signal that a group exists before
	// anyone speaks in it.
	MyChatMember *struct {
		Chat          tgChat       `json:"chat"`
		From          tgUser       `json:"from"`
		OldChatMember tgChatMember `json:"old_chat_member"`
		NewChatMember tgChatMember `json:"new_chat_member"`
	} `json:"my_chat_member"`
}

// allowedUpdatesParam is the getUpdates subscription, URL-encoded. Group
// support needs my_chat_member: without it the bot learns about a group only
// when a message arrives, and by then the join moment has passed.
const allowedUpdatesParam = "%5B%22message%22%2C%22callback_query%22%2C%22message_reaction%22%2C%22my_chat_member%22%5D"

var telegramAPIBase = "https://api.telegram.org/bot"
var telegramFileBase = "https://api.telegram.org/file/bot"
var telegramClient = httppool.With(60 * time.Second)
var telegramPollClient = httppool.With(45 * time.Second)

// telegramFileClient is separate from telegramClient on purpose. The shared
// client gives the whole request sixty seconds, and a19 MB attachment needs
// longer than that on an ordinary link: the deadline fires inside io.ReadAll,
// the partial body is returned with the error, and the old code wrote that
// body to disk and called the file saved.
var telegramFileClient = httppool.With(2 * time.Minute)

// telegramDownloadLimit is the largest file the hosted Bot API will hand a
// bot. Telegram's own wording is "bots can download files of up to 20MB in
// size". The pre-check exists only to name the reason before a request that
// cannot succeed, so it reads the number the way Telegram writes it and lets
// getFile have the final say in the narrow band either side of it.
const telegramDownloadLimit = 20 << 20

// humanBytes renders a size the way a chat message should read it.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func api(method, token string) string { return telegramAPIBase + token + "/" + method }

func setMyCommandsBody() ([]byte, error) {
	return json.Marshal(map[string]any{"commands": commandNames()})
}

// watchMiniAppButton keeps the menu button pointing at an address something is
// actually serving.
//
// The button is written once, when a tunnel announces itself, and the service
// behind the stable origin can stop while the origin keeps resolving on paper
// and stops answering in fact. The button is then left advertising an address
// that answers nothing, which reads as Ceraa being down.
//
// So it is checked rather than trusted. A stopped service is restarted, which
// returns the same origin, and the button is repointed only when the origin
// actually changes. The chat is not told, because a repair that sent a message
// every few minutes would be worse than the fault it fixes; the log records it.
func watchMiniAppButton(srv miniAppWatcher, token string) {
	ticker := time.NewTicker(miniAppWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-shutdown.Done():
			return
		case <-ticker.C:
		}
		sweepMiniAppTunnel(srv, token)
	}
}

// miniAppWatcher is the slice of the Mini App server the watchdog needs, so
// the sweep can be driven in a test without a live server behind it.
type miniAppWatcher interface {
	TunnelAddress() string
	EnsureTunnel() (string, error)
	TunnelDesired() bool
}

// sweepMiniAppTunnel is one pass of the watchdog over the tunnel's state.
func sweepMiniAppTunnel(srv miniAppWatcher, token string) {
	if !srv.TunnelDesired() {
		if miniapp.WakeRelayConfigured() && miniAppPublishedOrigin() != "" {
			// Sleeping, but the button points at the wake splash, which
			// is exactly how it wakes. Keep it, repairing only drift.
			if want := miniAppMenuURL(miniAppPublishedOrigin(), false); want != miniAppPublishedButtonURL() {
				if err := setChatMenuButton(token, miniAppMenuButtonText, want); err != nil {
					logger.Warn("Mini App menu button not updated: " + err.Error())
					return
				}
				noteMiniAppPublished(miniAppPublishedOrigin(), false)
			}
			return
		}
		// Sleeping on purpose. The menu button must not keep advertising
		// a dead origin, so it goes back to a plain label until wake.
		if miniAppPublishedOrigin() != "" {
			if err := clearChatMenuButton(token, miniAppMenuButtonText); err != nil {
				logger.Warn("Mini App menu button not cleared: " + err.Error())
				return
			}
			noteMiniAppPublished("", false)
		}
		return
	}
	if srv.TunnelAddress() == "" && !srv.TunnelDesired() {
		// Nothing published and nobody asked for a public surface.
		// Starting one unasked is /web's decision, not this loop's.
		return
	}
	// A failed boot handshake lands here with no tunnel at all: the want
	// recorded by the boot path is what makes this sweep keep trying rather
	// than leaving the surface dark until someone runs /web.
	origin, err := srv.EnsureTunnel()
	if err != nil {
		logger.Warn("Mini App watchdog: " + err.Error())
		return
	}
	if origin == "" || (origin == miniAppPublishedOrigin() && miniAppPublishedButtonURL() == origin) {
		return
	}
	// The origin changed, or a failed boot handshake just came back. The
	// button is moved to match, because a client holding the old address
	// keeps opening it and no API call makes it refetch. An unchanged origin
	// needs no repoint, which is the ordinary restart case.
	republishMiniAppAddress(token, origin)
}

// miniAppState is the one surface this process runs, and the address its menu
// button was last given.
//
// Package level rather than local to Run because the watchdog reads the published
// address on its own schedule. It is also what makes "exactly one surface" true
// across the two paths that can open one: /web and the boot path both come
// through the same closure, and that closure is the only writer.
var (
	miniappMu        sync.Mutex
	miniappServer    *miniapp.Server
	miniappPublished string
	// miniappPublishedButton is the exact URL last given to the menu
	// button. With the wake relay configured that is the splash URL,
	// which carries the wake tag, so it is compared but never logged.
	miniappPublishedButton string
)

// miniAppPublishedOrigin is the address the menu button was last given.
//
// Guarded by miniappMu because the watchdog reads it on its own schedule and the
// command that publishes writes it. The two run on different goroutines, so
// reading it unguarded would be a race rather than a stale value.
func miniAppPublishedOrigin() string {
	miniappMu.Lock()
	defer miniappMu.Unlock()
	return miniappPublished
}

func noteMiniAppPublished(origin string, awake bool) {
	miniappMu.Lock()
	defer miniappMu.Unlock()
	miniappPublished = origin
	if origin == "" {
		miniappPublishedButton = ""
	} else {
		miniappPublishedButton = miniAppMenuURL(origin, awake)
	}
}

func miniAppPublishedButtonURL() string {
	miniappMu.Lock()
	defer miniappMu.Unlock()
	return miniappPublishedButton
}

// miniAppMenuURL is the URL for the menu button. Awake launches go
// straight to the Mini App origin: Telegram's same-origin restriction
// blocks WebApp methods after a cross-origin splash redirect, which
// silently kills header color and fullscreen. Sleeping launches use
// the wake splash. Never log it, the splash form carries the wake tag.
func miniAppMenuURL(origin string, awake bool) string {
	if awake {
		return origin
	}
	return miniapp.WakeMenuURL(origin)
}

// miniAppWatchInterval is how often the tunnel is checked for having died.
//
// Long enough that a healthy surface costs nothing worth noticing, short enough
// that a stopped one is repaired before someone taps the button and gets an
// address that answers nothing. Two minutes is well inside the gap between
// opening the app and deciding it is broken.
const miniAppWatchInterval = 2 * time.Minute

// The menu button carries the product name in every state: published,
// cleared, asleep, and starting. One constant so no path can drift back
// to a generic label.
const miniAppMenuButtonText = "Ceraa"
const miniAppMenuButtonStartingText = "Ceraa (starting)"

// globalMenuButtonCleared records that the bot-wide default menu button has
// been reset in this process. Older builds published the tunnel URL as the
// default button for every bot user; clearing it once per process removes
// that advertisement, and the owner button below is scoped by chat_id.
var globalMenuButtonCleared atomic.Bool

// postChatMenuButton sends one setChatMenuButton call. A zero chatID omits
// the field, which Telegram reads as the bot-wide default for every user;
// that form is only ever used to clear the default, never to publish a URL.
func postChatMenuButton(token string, chatID int64, button map[string]any) error {
	payload := map[string]any{"menu_button": button}
	if chatID != 0 {
		payload["chat_id"] = chatID
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	resp, err := doTelegramPost(api("setChatMenuButton", token), body)
	if err != nil {
		return err
	}
	if resp == nil {
		return fmt.Errorf("setChatMenuButton returned no response")
	}
	defer resp.Body.Close()
	var result struct {
		Ok          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if !result.Ok {
		return fmt.Errorf("setChatMenuButton: %s", result.Description)
	}
	return nil
}

func clearGlobalMenuButton(token string) error {
	if globalMenuButtonCleared.Load() {
		return nil
	}
	if err := postChatMenuButton(token, 0, map[string]any{"type": "default", "text": miniAppMenuButtonText}); err != nil {
		return err
	}
	globalMenuButtonCleared.Store(true)
	return nil
}

// setChatMenuButton points the owner's button beside the input field at
// url. The chat_id scope is the security boundary: without it Telegram
// publishes the tunnel URL to every user who opens the bot.
func setChatMenuButton(token string, text string, url string) error {
	owner := ownerID()
	if owner <= 0 {
		return fmt.Errorf("setChatMenuButton: owner not resolved, refusing to publish the Mini App URL bot-wide")
	}
	if err := clearGlobalMenuButton(token); err != nil {
		return err
	}
	return postChatMenuButton(token, owner, map[string]any{
		"type":    "web_app",
		"text":    text,
		"web_app": map[string]any{"url": url},
	})
}

// clearChatMenuButton puts the owner's button back to a plain label with no
// web app behind it, and clears any bot-wide default an older build left.
func clearChatMenuButton(token string, text string) error {
	if err := clearGlobalMenuButton(token); err != nil {
		return err
	}
	owner := ownerID()
	if owner <= 0 {
		return nil
	}
	return postChatMenuButton(token, owner, map[string]any{
		"type": "default",
		"text": text,
	})
}

// publishMiniAppAddress tells the chat where the surface is, and moves the menu
// button to match so the next launch does not depend on remembering a hostname.
//
// One place, because the address arrives twice, immediately when a tunnel is
// already up and later when one had to be opened, and the button has to follow
// whichever happened. Sending the address and setting the button from the same
// function is what keeps them from disagreeing.
func publishMiniAppAddress(token string, chatID int64, address string) {
	send(token, chatID, "Mini App:\n"+address)
	if err := setChatMenuButton(token, miniAppMenuButtonText, miniAppMenuURL(address, true)); err != nil {
		logger.Warn("Mini App menu button not updated: " + err.Error())
		return
	}
	noteMiniAppPublished(address, true)
	logger.Info("Mini App menu button set to " + address)
}

// bootTunnel is the slice of the Mini App server the boot settle step needs,
// so the step can be driven in a test without a live server behind it.
type bootTunnel interface {
	StartTunnel() (string, error)
}

// settleBootMiniAppButton is the boot handshake's follow-through. The boot
// path clears the button to a provisional starting label before the
// handshake; whichever way the handshake ends, that label must not be the
// last word. A success points the button at the stable address. A failure
// takes it back to a plain default-type button rather than advertising an
// address nothing is serving yet. The failed handshake is recorded, and the
// watchdog retries it until a tunnel is up, then publishes the address on
// its own.
func settleBootMiniAppButton(token string, srv bootTunnel) {
	address, err := srv.StartTunnel()
	if err != nil {
		logger.Warn("Mini App tunnel unavailable: " + err.Error())
		if cerr := clearChatMenuButton(token, miniAppMenuButtonText); cerr != nil {
			logger.Warn("Mini App menu button not cleared: " + cerr.Error())
		}
		// The boot path asked for a public surface, so the failed handshake
		// is not the end of it: StartTunnel recorded the desire on the
		// server (the single owner of tunnel desired state) before the
		// attempt, so the watchdog owns the retry and moves the button to
		// the stable address once the tunnel comes back.
		return
	}
	logger.Info("Mini App shared at " + address)
	if err := setChatMenuButton(token, miniAppMenuButtonText, miniAppMenuURL(address, true)); err != nil {
		logger.Warn("Mini App menu button not updated: " + err.Error())
		return
	}
	noteMiniAppPublished(address, true)
	logger.Info("Mini App menu button set to " + address)
}

func registerCommands(token string) error {
	body, err := setMyCommandsBody()
	if err != nil {
		return err
	}
	resp, err := doTelegramPost(api("setMyCommands", token), body)
	if err != nil {
		return err
	}
	if resp == nil {
		return fmt.Errorf("setMyCommands returned no response")
	}
	defer resp.Body.Close()
	var result struct {
		Ok          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if !result.Ok {
		return fmt.Errorf("setMyCommands: %s", result.Description)
	}
	return nil
}

func applyStateOverrides() {
	// Model and provider are deliberately NOT snapshotted into CERAA_MODEL /
	// CERAA_PROVIDER here. config.Load applies the process environment over the
	// file, so pinning the boot-time selection froze every later switch: the
	// menu saved the new provider to config.json and confirmed it, while every
	// run kept using the provider that was active at boot. The file is the
	// source of truth; an operator-exported CERAA_PROVIDER still overrides it,
	// but the process must not override itself.
	defaultState.mu.RLock()
	alwaysAllow := make(map[string]bool, len(defaultState.AlwaysAllow))
	for toolName, allowed := range defaultState.AlwaysAllow {
		alwaysAllow[toolName] = allowed
	}
	defaultState.mu.RUnlock()
	for key, allowed := range alwaysAllow {
		if !allowed {
			continue
		}
		scope, toolName := splitAlwaysAllowKey(key)
		if scope == "" {
			// Legacy plain grant with no owner known at load: owner-private
			// only, never global.
			scope = defaultState.ownerPrivateScope()
		}
		permission.Default.SeedAlwaysScoped(scope, toolName)
	}
}

// doTelegramPost posts with rate-limit retry -> maps to soraacode bot/telegram-client-options.js withTelegramRateLimitRetry max 5
func doTelegramPost(url string, body []byte) (*http.Response, error) {
	return postTelegramWithTrace(url, body, methodFromURL(url))
}

// methodFromURL extracts the API method from a request URL, which is the only
// identifying part: the bot token is in the path and must never be logged.
func methodFromURL(url string) string {
	if i := strings.LastIndex(url, "/"); i >= 0 && i+1 < len(url) {
		return url[i+1:]
	}
	return "unknown"
}

// telegramHTTPError carries a rejected call's status and body.
//
// The message is byte-for-byte the one this function has always produced, so
// nothing that formats the error changes. The body is kept structured because it
// holds Telegram's own description: callers that need to tell "message is not
// modified" from a genuine rejection would otherwise be parsing JSON back out of
// a string, and every attempt to do that has read the string wrong at least once.
type telegramHTTPError struct {
	status int
	body   string
}

func (e *telegramHTTPError) Error() string {
	return fmt.Sprintf("telegram HTTP %d: %s", e.status, e.body)
}

func postTelegramWithTrace(url string, body []byte, method string) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		resp, err := telegramClient.Post(url, "application/json", bytes.NewReader(body))
		if err != nil {
			lastErr = err
			if telegramTrace.Load() {
				traceAPICall(method, body, 0, "", false, "transport: "+err.Error())
			}
			if attempt < 4 {
				time.Sleep(time.Duration(attempt+1) * time.Second)
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			if readErr != nil {
				return nil, fmt.Errorf("telegram HTTP %d: read response: %w", resp.StatusCode, readErr)
			}
			lastErr = &telegramHTTPError{status: resp.StatusCode, body: string(raw)}
			if telegramTrace.Load() {
				traceAPICall(method, body, resp.StatusCode, string(raw), false, string(raw))
			}
			if resp.StatusCode == 429 || resp.StatusCode >= 500 {
				var out struct {
					Parameters struct {
						RetryAfter int `json:"retry_after"`
					} `json:"parameters"`
				}
				_ = json.Unmarshal(raw, &out)
				if attempt < 4 {
					wait := time.Duration(out.Parameters.RetryAfter) * time.Second
					if wait == 0 {
						wait = time.Duration(attempt+1) * 2 * time.Second
					}
					time.Sleep(wait)
					continue
				}
			}
			return nil, lastErr
		}
		traceSuccessfulCall(method, body, resp)
		return resp, nil
	}
	return nil, lastErr
}

// traceSuccessfulCall records a call the API accepted. The verdict is the point:
// ok:true means Telegram accepted the request, not that a client rendered it, so a
// keyboard that was silently ignored looks exactly like a success from here.
func traceSuccessfulCall(method string, body []byte, resp *http.Response) {
	if !telegramTrace.Load() || resp == nil || resp.Body == nil {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if err != nil {
		return
	}
	// Put the body back so the caller can still read it.
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	var verdict struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(raw, &verdict)
	traceAPICall(method, body, resp.StatusCode, string(raw), verdict.OK, verdict.Description)
}

func discardTelegramResponse(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func send(token string, chatID int64, text string) int {
	return sendWithMarkup(token, chatID, text, nil)
}
func sendHub(token string, chatID int64) {
	// Named, so Back into the hub re-renders it. Replaying a snapshot left every
	// provider row showing the state it had when the hub was first opened.
	sendNamedMenuMarkup(token, chatID, "hub", "📋 Ceraa hub", menus.Hub())
}

func sendMessagePayload(token string, chatID int64, text string, parseMode string, kb map[string]any) (int, error) {
	return sendMessagePayloadThread(token, chatID, -1, text, parseMode, kb)
}

// sendMessagePayloadThread sends into an exact topic: threadID 0 is the
// group general area, a positive id is that forum topic, and -1 resolves
// the last-noted topic for synchronous command replies, which run on the
// poll loop where the last writer is the message being answered. A run
// always passes its own topic, so a command or another topic's message
// arriving mid-run cannot reroute the run's output.
func sendMessagePayloadThread(token string, chatID int64, threadID int, text string, parseMode string, kb map[string]any) (int, error) {
	payload := map[string]any{"chat_id": chatID, "text": text}
	if threadID < 0 {
		threadID = groupThreadFor(chatID)
	}
	if threadID != 0 {
		payload["message_thread_id"] = threadID
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	if kb == nil && chatID > 0 {
		// Force purge: the retired reply keyboard has no server-side
		// readback, so there is no confirmation to wait for. Every plain
		// private message carries ReplyKeyboardRemove, so any message a
		// client receives takes the keyboard down, forever. Inline
		// markup is mutually exclusive and passes through untouched.
		kb = removeKeyboardMarkup()
	}
	if kb != nil {
		payload["reply_markup"] = kb
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	resp, err := doTelegramPost(api("sendMessage", token), body)
	if err != nil {
		return 0, err
	}
	if resp == nil {
		return 0, fmt.Errorf("sendMessage: empty response")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("sendMessage response: %w", err)
	}
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			MessageID int `json:"message_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return 0, fmt.Errorf("sendMessage response: %w", err)
	}
	if !result.OK {
		return 0, fmt.Errorf("sendMessage: %s", result.Description)
	}
	if result.Result.MessageID == 0 {
		return 0, fmt.Errorf("sendMessage: missing message_id")
	}
	if chatID > 0 && kb["remove_keyboard"] == true {
		// Telegram accepted the removal, so this chat's purge version
		// is delivered: a later rich-only run creates rich directly
		// instead of plain-creating its first message for the purge.
		// Inline markup never reaches here, since it displaces the
		// removal and delivers no purge.
		defaultState.notePlainPrivateSend(chatID)
	}
	return result.Result.MessageID, nil
}

func isTelegramParseError(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "parse entities") || strings.Contains(message, "can't parse")
}

// sendChunks returns the pieces sendWithMarkup sends one at a
// time. Each piece fits sendMessage's 4096 UTF-16 code unit cap, so an emoji
// (two units) cannot push a chunk over the limit; a text that already fits is
// returned as a single piece.
func sendChunks(text string) []string {
	return chunkTelegramPlain(text, 4000)
}

func sendWithMarkup(token string, chatID int64, text string, kb map[string]any) int {
	return sendWithMarkupThread(token, chatID, -1, text, kb)
}

func sendWithMarkupThread(token string, chatID int64, threadID int, text string, kb map[string]any) int {
	chunks := sendChunks(text)
	if len(chunks) > 1 {
		for _, chunk := range chunks[:len(chunks)-1] {
			if sendWithMarkupThread(token, chatID, threadID, chunk, nil) == 0 {
				return 0
			}
		}
		text = chunks[len(chunks)-1]
	}
	messageID, err := sendMessagePayloadThread(token, chatID, threadID, text, "Markdown", kb)
	if err == nil {
		return messageID
	}
	if isTelegramParseError(err) {
		messageID, fallbackErr := sendMessagePayloadThread(token, chatID, threadID, text, "", kb)
		if fallbackErr == nil {
			return messageID
		}
		logger.Warn("Telegram Markdown fallback failed: " + fallbackErr.Error())
		return 0
	}
	logger.Warn("Telegram sendMessage failed: " + err.Error())
	return 0
}

func sendMessageWithMarkup(token string, chatID int64, text string, markup map[string]any) int {
	messageID, err := sendMessagePayload(token, chatID, text, "", markup)
	if err != nil {
		logger.Warn("Telegram sendMessage failed: " + err.Error())
		return 0
	}
	return messageID
}

// sendHTML sends text with Telegram HTML formatting.
//
// send() passes no parse_mode, so a message carrying <code> or <b> renders the
// tags literally. HTML mode is all-or-nothing though: one unescaped < or > makes
// Telegram reject the whole message, and interpolated values such as a model ID
// or a device code are not guaranteed to be tag-free. So a parse failure retries
// as plain text rather than dropping the message.
func sendHTML(token string, chatID int64, text string, kb map[string]any) int {
	messageID, err := sendMessagePayload(token, chatID, text, "HTML", kb)
	if err == nil {
		return messageID
	}
	if isTelegramParseError(err) {
		fallbackID, fallbackErr := sendMessagePayload(token, chatID, text, "", kb)
		if fallbackErr == nil {
			return fallbackID
		}
		logger.Warn("Telegram HTML fallback failed: " + fallbackErr.Error())
		return 0
	}
	logger.Warn("Telegram HTML sendMessage failed: " + err.Error())
	return 0
}

// sendPlainMessage sends without inline markup. The send choke still
// attaches ReplyKeyboardRemove in private chats.
func sendPlainMessage(token string, chatID int64, text string) int {
	return sendPlainMessageThread(token, chatID, -1, text)
}

func sendPlainMessageThread(token string, chatID int64, threadID int, text string) int {
	messageID, err := sendMessagePayloadThread(token, chatID, threadID, text, "", nil)
	if err != nil {
		logger.Warn("Telegram sendMessage failed: " + err.Error())
		return 0
	}
	return messageID
}

var activeRuns sync.Map

// telegramLiveRuns is the process-wide registry shared by Telegram entry points.
// The renderer map remains local to chat for compatibility, while this registry
// carries exact session/run identity and authenticated ownership.
var telegramLiveRuns = sessioncontrol.NewRegistry()

type telegramRunOwnerKey struct{}

func withTelegramRunOwner(ctx context.Context, chatID int64) context.Context {
	return context.WithValue(ctx, telegramRunOwnerKey{}, chatID)
}

func telegramRunOwner(ctx context.Context) (int64, bool) {
	chatID, ok := ctx.Value(telegramRunOwnerKey{}).(int64)
	return chatID, ok && chatID != 0
}

// runActor is who a run acts for. Restricted means a group member who is
// not the owner: their runs get the restricted registry and owner-approved
// bash. The zero actor is unknown and resolves fail-closed in a group.
type runActor struct {
	userID     int64
	restricted bool
	// threadID is the forum topic the run belongs to, 0 for the group
	// general area or a private chat. threadSet separates a run accepted
	// for the general area from one whose topic was never stamped (a
	// scheduled job), whose topic resolves from its session binding.
	threadID  int
	threadSet bool
}

func actorIDString(actor runActor) string {
	if actor.userID == 0 {
		return "unknown"
	}
	return strconv.FormatInt(actor.userID, 10)
}

func actorRoleName(actor runActor) string {
	if actor.restricted {
		return "member"
	}
	return "owner"
}

type runActorKey struct{}

func withRunActor(ctx context.Context, actor runActor) context.Context {
	return context.WithValue(ctx, runActorKey{}, actor)
}

func runActorFrom(ctx context.Context) (runActor, bool) {
	actor, ok := ctx.Value(runActorKey{}).(runActor)
	return actor, ok
}

// actorForChat resolves the actor for a run when the entry point did not
// stamp one: private chat is the owner, a group with no stamped actor is
// restricted and unknown, never owner.
func actorForChat(chatID int64) runActor {
	if chatID < 0 {
		return runActor{restricted: true}
	}
	return runActor{userID: chatID}
}

func scopeOfEvent(data map[string]any) string {
	scope, _ := data["scope"].(string)
	return scope
}

// activeRun is the cancellable state of the run in progress for one chat.
type activeRun struct {
	cancel context.CancelFunc
	// stop marks the renderer stopped as well as cancelling, so the run reports as
	// stopped rather than as a failure.
	stop      func()
	sessionID string
	runID     string
	// actorUserID is who started the run, so a steer or stop can be
	// refused when a different group member tries to ride into or kill
	// someone else's run.
	actorUserID int64
	// threadID is the topic the run renders into, so a stop from another
	// topic does not reach it.
	threadID int
}

// stopActiveRun cancels the chat's current run, if there is one. It reports
// whether a run was found.
func stopActiveRun(chatID int64) (bool, string) {
	value, ok := activeRuns.Load(chatID)
	if !ok {
		return false, ""
	}
	run, ok := value.(*activeRun)
	if !ok || run == nil {
		return false, ""
	}
	// Prefer the exact registry handle when the callback has published it.
	if run.runID != "" {
		actor := sessioncontrol.Actor{ID: fmt.Sprintf("telegram:%d", chatID), Source: "telegram", ChatID: chatID}
		if _, eligible := telegramLiveRuns.CancellationEligible(sessioncontrol.SessionID(run.sessionID), sessioncontrol.RunID(run.runID), actor); eligible {
			if run.stop != nil {
				run.stop()
			} else if run.cancel != nil {
				run.cancel()
			}
			return true, run.sessionID
		}
	}
	// Preserve the renderer-owned stop fallback for runs that have not published
	// their coordinator identity yet, and for legacy callers/tests.
	if run.stop != nil {
		run.stop()
		return true, run.sessionID
	}
	if run.cancel != nil {
		run.cancel()
		return true, run.sessionID
	}
	return false, ""
}

// clearStopMessage is gone along with the companion Stop message. Cancelling is
// reached with /stop, /cancel or /abort.

// defaultRunCeiling bounds a single agent run.
//
// This used to be a flat 10 minutes, which silently truncated long-horizon work:
// a refactor across twenty files, a slow test suite, or a dependency install all
// died mid-flight with "Cancelled after timeout." and no way to tell that apart
// from a hang. The ceiling is now a leak guard set far above any real task, and
// is overridable for the rare run that genuinely needs longer.
const defaultRunCeiling = 6 * time.Hour

// runCeiling returns the per-run wall-clock limit, from CERAA_RUN_TIMEOUT when
// set to a positive duration. A malformed or non-positive value falls back to the
// default rather than disabling the guard, so a typo cannot leave a run unbounded.
func runCeiling() time.Duration {
	raw := strings.TrimSpace(envs.Get("RUN_TIMEOUT"))
	if raw == "" {
		return defaultRunCeiling
	}
	if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
		return parsed
	}
	logger.Warn("ignoring CERAA_RUN_TIMEOUT=" + raw + ": expected a positive duration such as 90m")
	return defaultRunCeiling
}

type telegramStartup struct {
	token         string
	providerReady bool
}

func resolveTelegramStartup(cfg *config.Config) (telegramStartup, error) {
	token := config.ResolveTelegramBotToken(cfg)
	if token == "" {
		return telegramStartup{}, fmt.Errorf("TELEGRAM_BOT_TOKEN required")
	}
	return telegramStartup{token: token, providerReady: providerConfigured(cfg)}, nil
}

// shutdown is cancelled by SIGINT or SIGTERM. It is created here rather than
// per-call so the poll loop and every backoff can share one deadline, and so a
// signal arriving during a 30s long poll is acted on when the poll returns
// instead of being lost.
//
// Without it, SIGTERM hit a process whose only exit path was an unconditional
// for{}: the Go runtime terminated the process outright, so no deferred cleanup
// ran, and a Chromium launched for a browser tool call survived as an orphan.
// Signal handling is not the graceful option here, it is the only option.
var shutdown, stopSignals = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

// sleepCtx waits for d, returning false if a shutdown was requested first.
// A plain time.Sleep would make shutdown latency equal to the backoff.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// getUpdatesRequest builds the long-poll request against a caller-supplied
// context.
//
// The context is a parameter rather than an internal detail because this is the
// only part of the poll loop that cancellation can actually interrupt. getUpdates
// is a long poll the server holds open for 30s, so a loop that only checks for
// shutdown between iterations stays blocked for up to 30s after the signal
// arrives; a stop waiting 8s sees nothing, escalates to SIGKILL, and reports a
// kill against a daemon that was shutting down correctly.
//
// It is a separate function so a test can drive this exact construction. A test
// that builds its own cancellable request instead proves nothing about the
// production path, and will keep passing if this ever reverts to a background
// context.
func getUpdatesRequest(ctx context.Context, url string) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
}

func Run() error {
	// Released when Run returns, so a second Run in the same process is not
	// permanently wedged by a context that is already cancelled.
	defer stopSignals()
	// The CLI restart path: SIGUSR1 funnels into the same arm-and-shutdown
	// sequence /restart uses, so one shutdown path serves both surfaces.
	WatchRestartSignal()
	cfg, cfgErr := config.Load()
	if cfgErr != nil {
		return fmt.Errorf("load config: %w", cfgErr)
	}
	if err := os.MkdirAll(cfg.WorkspaceRootPath(), 0o755); err != nil {
		return fmt.Errorf("create workspace root: %w", err)
	}
	// The faze cdylib has to be beside the binary before this open: the
	// dlopen happens inside the first Open, so a box that only ever got the
	// ceraa binary heals itself here instead of failing at startup.
	provision.EnsureFazeLibrary()
	// The daemon owns the shared faze session database for the whole run, and
	// serves session reads and writes to sibling processes (the CLI) on the
	// local socket. Opening the database here takes that claim at boot instead
	// of letting the first session use race for it.
	if _, err := sessiondb.DB(); err != nil {
		return fmt.Errorf("open session database: %w", err)
	}
	sessCtx, cancelSess := context.WithCancel(context.Background())
	defer cancelSess()
	go func() {
		if err := sessionstore.Serve(sessCtx); err != nil {
			logger.Get().Warn("session socket stopped: " + err.Error())
		}
	}()
	go sweepInjectedTitles()
	startup, err := resolveTelegramStartup(cfg)
	if err != nil {
		return err
	}
	redact.RegisterLiteral(startup.token)
	token := startup.token

	// Provision before the logger, because the line below is the first thing an
	// operator sees when a machine is slow to come up, and the answer to "is
	// search broken here" is usually in it. A deliberate startup step, reported
	// once, rather than a side effect of a package init nobody can see.
	provision.Report(os.Stderr)
	// The companions the prompt drives over bash, same contract: one line
	// each, and a NOT available line that says what stopped working rather
	// than leaving the model to discover it mid-session.
	provision.ReportCompanions(os.Stderr)
	// Third-party mcps, same contract: one line each, and a pending
	// line that names the approve command instead of leaving the operator
	// to find the trust gate.
	tool.ReportMcps(os.Stderr)

	// Initialize logger -> maps to soraacode observability/logging.ts initializeLogger
	if _, err := logger.Initialize(""); err != nil {
		fmt.Printf("logger init failed: %v\n", err)
	} else {
		logger.Info("Ceraa bridge starting")
		if !startup.providerReady {
			logger.Info("Telegram token-only startup: provider onboarding required")
		}
		// Looked for in the background, so a release nobody has noticed is
		// visible in the log of the next boot without the boot waiting on it.
		go noteNewRelease()
		defer logger.Get().Flush()
	}

	// The disk guard polls quietly and only speaks (as an agent note) when
	// the device nears full, so a build or a store cannot silently run it
	// out of room. Package-level shutdown context: it lives exactly as long
	// as the process.
	startDiskWatch(shutdown)

	// The subscription model pickers stay live: a background pass reads each
	// provider's models endpoint and what it finds wins over the baked list.
	modelrefresh.Start(shutdown)

	// Initialize encrypted secret store
	if err := secret.InitDefault(); err != nil {
		return fmt.Errorf("secret store: %w", err)
	}
	// Arm exact-value redaction with everything already stored, before a single
	// tool can run. Patterns alone only catch vendor-shaped credentials, and a
	// secret a person chose has no prefix to recognise.
	armSecretRedaction(cfg)

	if defaultState.loadErr != nil {
		return fmt.Errorf("bridge state: %w", defaultState.loadErr)
	}
	allow, allowSet := envs.Lookup("TELEGRAM_ALLOWED_USER_ID")
	allowID, err := resolveAllowedUserID(allow, allowSet, cfg.Telegram.AllowedUserID, defaultState.allowedUserID())
	if err != nil {
		return err
	}
	applyStateOverrides()
	setResolvedOwnerID(allowID)
	// Group addressing needs the bot id and username; resolve them in the
	// background so a slow or failing getMe never holds up the private chat.
	startBotIdentity(token)
	if err := registerCommands(token); err != nil {
		logger.Warn("Telegram command registration failed: " + err.Error())
	} else {
		logger.Info("Telegram command list registered")
	}
	// The mascot is the bot's face and "Ceraa" its name from the first message
	// onward, including the panel a stranger sees before /start. Set in the
	// background, once per token (and image/name), so a slow Telegram never
	// holds up boot and a restart does not re-send them.
	go func() {
		if err := ensureBotProfilePhoto(token); err != nil {
			logger.Warn("Telegram profile photo not updated: " + err.Error())
		}
		if err := ensureBotName(token); err != nil {
			logger.Warn("Telegram bot name not updated: " + err.Error())
		}
		if err := ensureBotGroupSettings(token); err != nil {
			logger.Warn("Telegram group settings not updated: " + err.Error())
		}
	}()
	schedulerStore, schedulerErr := scheduler.New(cfg.SchedulerFile)
	if schedulerErr != nil {
		noteSchedulerStopped(schedulerErr)
		logger.Warn("Scheduler disabled: " + schedulerErr.Error())
	} else {
		noteSchedulerRunning()
		if rerr := schedulerStore.Recover(time.Now()); rerr != nil {
			logger.Warn("scheduler recover failed: " + rerr.Error())
		}
		schedulerCtx, cancelScheduler := context.WithCancel(context.Background())
		defer cancelScheduler()
		go func() {
			err := schedulerStore.RunWithInterval(schedulerCtx, 30*time.Second, func(ctx context.Context, job scheduler.Job) error {
				// One run slot per chat: a job that fires while you are chatting
				// waits its turn instead of running a second agent over the same
				// session. It keeps its own session, project and output path.
				key := sessionKey(job.ChatID)
				jobCtx := chatDispatcher.WorkContext(key)
				done := make(chan error, 1)
				chatDispatcher.SubmitScheduled(key, func() {
					// The run's real error travels back on done, so the
					// scheduler records it as LastStatus. Reporting nil
					// here fabricated success for failed runs, and removing
					// every Interval == 0 job deleted cron jobs (which have
					// no interval) after one firing: runScheduledJob owns
					// both rules.
					done <- runScheduledJob(schedulerStore, job, func() error {
						actor, verr := validateScheduledJob(schedulerStore, job)
						if verr != nil {
							defer chatDispatcher.Finish(key)
							return verr
						}
						if _, isRhythm := isRhythmJob(job); isRhythm {
							// Rhythm drafts are generated, not run:
							// cited numbers, quiet hours and caps
							// checked, delivered to the owner only.
							defer chatDispatcher.Finish(key)
							return runRhythmJob(token, job)
						}
						if job.ChatID != 0 {
							// The same entry as a typed prompt, as the job's
							// creator in its own chat and scope.
							return handlePromptInAs(token, job.ChatID, job.Prompt, 0, job.SessionID, job.Project, actor)
						}
						defer chatDispatcher.Finish(key)
						// Reload per job: cfg is the boot snapshot, so a
						// provider configured after daemon start was
						// invisible to chat-less jobs until restart and
						// they failed on an empty model. Chat jobs
						// already reload through handlePromptInAs.
						jobCfg := cfg
						if fresh, err := config.Load(); err == nil && fresh != nil {
							jobCfg = fresh
						}
						return runAgentWithConfigContextAt(jobCtx, job.SessionID, job.Prompt, jobCfg, job.Project, nil, nil, nil, nil, nil, nil)
					})
				})
				// Hold the attempt open until the queued run executes, so the job
				// record says what happened instead of just "submitted".
				select {
				case runErr := <-done:
					return runErr
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if err != nil && schedulerCtx.Err() == nil {
				noteSchedulerStopped(err)
				logger.Warn("Scheduler stopped: " + err.Error())
			}
		}()
	}
	// Fold long idle sessions before their prompt-cache entry lapses, so a
	// returning turn reprocesses the summary instead of the whole
	// conversation. The keepalive holds the entry while a return is likely;
	// this shrinks the session once it has not come.
	go watchIdleSessions()
	// Report completed device logins to the chat that started them.
	registerCodexCompletion(token)
	registerHermesCompletion(token)
	registerXaiCompletion(token)
	registerMinimaxCompletion(token)
	registerClineCompletion(token)

	offset := getInitialOffset(token)

	// Claim the daemon slot before the first poll, so a second start refuses
	// rather than two daemons fighting over one Telegram offset and one state
	// file. The record is removed by the deferred cleanup below, which is why
	// registering it has to happen after the defers that remove it.
	pidPath := procfile.Path(paths.DataDir())
	if ticks, err := procfile.StartTicks(os.Getpid()); err == nil {
		rec := procfile.Record{
			PID:        os.Getpid(),
			PGID:       syscall.Getpgrp(),
			StartTicks: ticks,
			Command:    "ceraa start",
		}
		if err := procfile.Write(pidPath, rec); err != nil {
			return fmt.Errorf("claim daemon slot: %w", err)
		}
		defer procfile.Remove(pidPath)
		logger.Info(fmt.Sprintf("Recorded daemon pid %d (pgid %d)", rec.PID, rec.PGID))
	}

	// The Mini App surface is opt-in at boot: this is what opens the port
	// without anyone typing /web, and what puts it on the internet. It is
	// started here rather than later, so a port that still accepts while the
	// daemon is shutting down is a port reporting a half-dead process.
	//
	// Construction lives behind one closure rather than at the call site, for
	// two reasons. There must be exactly one surface, so two paths opening it
	// would race. And /web reaches the same closure, so the command starts the
	// surface on demand instead of answering with a flag the operator has to
	// set and restart for. The gate is the same user id the bot answers to, so
	// the two surfaces can never disagree about who is admitted.
	startMiniApp := func() (*miniapp.Server, error) {
		miniappMu.Lock()
		defer miniappMu.Unlock()
		if miniappServer != nil {
			return miniappServer, nil
		}
		srv, err := buildMiniAppSurface(token, allowID, cfg.WorkspaceRootPath(), cfg.AppToken, cfg.AppFilesDir)
		if err != nil {
			return nil, err
		}
		miniappServer = srv
		// One watchdog per surface, started here rather than at either caller so
		// that /web and the boot path cannot both end up with one.
		go watchMiniAppButton(srv, token)
		logger.Info("Mini App listening on " + srv.Address())
		return srv, nil
	}
	// prewarmMiniApp wakes the tunnel on owner interaction. Private only:
	// group chatter must not spend the relay connection, and the dashboard
	// is an owner surface.
	prewarmMiniApp := func() {
		if !miniapp.Enabled() || !miniapp.TunnelEnabled() {
			return
		}
		if srv, err := startMiniApp(); err == nil {
			srv.PrewarmTunnel()
			// Republish the menu button once warm: while asleep it is a
			// plain label, so wake is what points it back at the origin.
			go func() {
				if origin, err := srv.EnsureTunnel(); err == nil && origin != "" && (origin != miniAppPublishedOrigin() || miniAppPublishedButtonURL() != origin) {
					republishMiniAppAddress(token, origin)
				}
			}()
		}
	}
	// Registered unconditionally, and before any of them can run: a surface
	// opened on demand by /web is still a surface, and one that is never closed
	// leaves a port holding a listener for a process that has already gone.
	defer func() {
		miniappMu.Lock()
		srv := miniappServer
		miniappMu.Unlock()
		if srv == nil {
			return
		}
		if err := srv.Close(); err != nil {
			logger.Warn("Mini App shutdown: " + err.Error())
		}
	}()
	if miniapp.Enabled() {
		srv, err := startMiniApp()
		switch {
		case err != nil:
			logger.Warn("Mini App disabled: " + err.Error())
		case miniapp.TunnelEnabled():
			// The public front is a separate decision from opening the port,
			// because this one puts the port on the internet. It is opened in
			// the background: a cold handshake is seconds of wall clock and the
			// poll loop below still has not started.
			//
			// The button is moved here as well as in /web, so it is correct
			// even on a boot where nobody runs a command.
			//
			// It is cleared before the handshake rather than left as it was.
			// The address is stable, but nothing serves it during the startup
			// window, and a tap in that window fails as if Ceraa were down.
			// That window is seconds on a good boot and longer on a first run
			// that creates the identity. The button is taken back to a plain
			// label first, so it is never wrong, only briefly incomplete, and
			// the same address is set back when the tunnel is up.
			if miniapp.WakeRelayConfigured() && miniapp.RecordedTunnelOrigin() != "" {
				// The splash is tappable while provisioning runs: it
				// publishes a wake ping and waits for the origin.
				origin := miniapp.RecordedTunnelOrigin()
				if err := setChatMenuButton(token, miniAppMenuButtonText, miniAppMenuURL(origin, false)); err != nil {
					logger.Warn("Mini App menu button not updated: " + err.Error())
				} else {
					noteMiniAppPublished(origin, false)
				}
			} else if err := clearChatMenuButton(token, miniAppMenuButtonStartingText); err != nil {
				logger.Warn("Mini App menu button not cleared: " + err.Error())
			}
			logger.Info("Mini App tunnel auto-provisioning on boot; sleep after " + miniapp.TunnelIdleTimeout().String() + " idle")
			go settleBootMiniAppButton(token, srv)
		}
	}

	// The health monitor rides the daemon's lifetime: it collects the
	// same report `ceraa health` prints and logs state transitions only.
	// Health never renders in chat; the Mini App, doctor, and the CLI
	// carry it. Started here, after the scheduler and Mini App exist,
	// so its first collection sees the whole install.
	startHealthMonitor(shutdown, allowID)
	// The follow-through watcher rides the same lifetime: boot reconcile
	// for preparation lost to the restart, then a one-minute tick that
	// delivers owner-private notifications and decision buttons.
	startFollowThroughWatcher(shutdown, token, allowID)
	notePollStarted()
	fmt.Printf("telegram polling start offset=%d\n", offset)
	// The boot wave of native allocations (faze engine, migration decode
	// buffers) rides glibc malloc, which never returns freed pages on its
	// own; start the trimmer so the resident set follows the live set.
	native.TrimLoop(60 * time.Second)
	// The Go half of the same idea: give the runtime's scavenger a nudge once
	// the boot wave settles and on a slow tick after that.
	memtrim.Loop(60 * time.Second)
	// A restart that nobody confirms looks identical to a crash from the
	// chat side, so the new image says it is back. Async so a slow send can
	// never hold the poll loop open.
	go sendRestartNotice(token)
	// An update swaps the binary and leaves a receipt; the new image reports
	// it, so nobody has to ask whether the swap worked.
	go sendSelfupdateNotice(token, allowID)
	// The poll loop can wedge inside an update handler while the process stays
	// alive, and a pid-only watchdog then sees nothing wrong. Two guards: the
	// loop beats a timestamp at the top of every iteration and prints a 60s
	// tick so the boot script can see silence, and a monitor exits the process
	// with a full goroutine dump once the beat goes stale, so the wedge scene
	// lands in the log and the restart happens on its own.
	var loopBeat atomic.Int64
	loopBeat.Store(time.Now().UnixNano())
	go func() {
		for {
			time.Sleep(15 * time.Second)
			d := time.Since(time.Unix(0, loopBeat.Load()))
			if d <= 3*time.Minute {
				continue
			}
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			fmt.Printf("telegram poll loop stuck %s; goroutine dump follows\n%s\n", d.Round(time.Second), buf[:n])
			os.Exit(1)
		}
	}()
	lastTick := time.Now()
	// The poll loop is an unconditional for{} with no exit, so before a signal
	// handler existed the deferred scheduler cancel and log flush above could
	// never run and the process had to be killed outright. Every clean shutdown
	// path depends on this check, and on every sleep in the loop becoming
	// interruptible, because the 30s long-poll timeout is the worst-case latency
	// between a signal arriving and the loop noticing.
	for {
		loopBeat.Store(time.Now().UnixNano())
		if shutdown.Err() != nil {
			logger.Info("Shutdown requested; stopping Telegram polling")
			return nil
		}
		if time.Since(lastTick) >= time.Minute {
			lastTick = time.Now()
			fmt.Printf("poll tick offset=%d\n", offset)
		}
		req, reqErr := getUpdatesRequest(shutdown,
			api(fmt.Sprintf("getUpdates?timeout=30&offset=%d&allowed_updates=%s", offset, allowedUpdatesParam), token))
		var resp *http.Response
		var err error
		if reqErr != nil {
			err = reqErr
		} else {
			resp, err = telegramPollClient.Do(req)
		}
		if err != nil {
			if shutdown.Err() != nil {
				logger.Info("Shutdown interrupted long poll; stopping Telegram polling")
				return nil
			}
			notePollError(err)
			logger.Warn("Telegram getUpdates request failed: " + err.Error())
			if !sleepCtx(shutdown, 2*time.Second) {
				logger.Info("Shutdown during backoff; stopping Telegram polling")
				return nil
			}
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if readErr != nil {
			notePollError(readErr)
			logger.Warn("Telegram getUpdates response read failed: " + readErr.Error())
			if !sleepCtx(shutdown, 2*time.Second) {
				return nil
			}
			continue
		}
		var out struct {
			Ok          bool     `json:"ok"`
			Result      []update `json:"result"`
			ErrorCode   int      `json:"error_code"`
			Description string   `json:"description"`
		}
		if unmarshalErr := json.Unmarshal(raw, &out); unmarshalErr != nil {
			notePollError(unmarshalErr)
			logger.Warn("Telegram getUpdates response decode failed: " + unmarshalErr.Error())
			if !sleepCtx(shutdown, 2*time.Second) {
				return nil
			}
			continue
		}
		if !out.Ok && out.ErrorCode == 0 {
			notePollError(fmt.Errorf("getUpdates returned an unsuccessful response"))
			logger.Warn("Telegram getUpdates returned an unsuccessful response")
			if !sleepCtx(shutdown, 2*time.Second) {
				return nil
			}
			continue
		}
		if out.ErrorCode == 409 {
			notePollError(fmt.Errorf("getUpdates conflict 409: %s", out.Description))
			fmt.Printf("conflict 409 - backing off 5s: %s\n", out.Description)
			if !sleepCtx(shutdown, 5*time.Second) {
				return nil
			}
			continue
		}
		if !out.Ok && out.ErrorCode != 0 {
			notePollError(fmt.Errorf("getUpdates error %d: %s", out.ErrorCode, out.Description))
			fmt.Printf("poll error %d: %s\n", out.ErrorCode, out.Description)
			if !sleepCtx(shutdown, 2*time.Second) {
				return nil
			}
			continue
		}
		notePollSuccess()
		for _, u := range out.Result {
			offset = u.UpdateID + 1
			fmt.Printf("update=%d has_callback=%t has_message=%t\n", u.UpdateID, u.CallbackQuery != nil, u.Message != nil)

			// Check local inbox cache to prevent processing duplicate updates
			if u.UpdateID > 0 && GetDefaultInbox().IsDuplicate(u.UpdateID) {
				fmt.Printf("inbox: duplicate update_id %d skipped\n", u.UpdateID)
				continue
			}

			if u.CallbackQuery != nil {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				chatID := int64(0)
				chatType := ""
				if u.CallbackQuery.Message != nil {
					chatID = u.CallbackQuery.Message.Chat.ID
					chatType = u.CallbackQuery.Message.Chat.Type
				}
				fmt.Printf("callback update=%d data=%q message=%d\n", u.UpdateID, u.CallbackQuery.Data, chatID)
				if isGroupChat(chatType) {
					// Group taps are owner-only and member taps are
					// silence, never a public refusal.
					handleGroupCallback(token, allowID, u.CallbackQuery)
					continue
				}
				if !authorized(allowID, u.CallbackQuery.From.ID, chatID) && !bootstrapClaimAuthorized(allowID, u.CallbackQuery.From.ID, chatID, u.CallbackQuery.Data) {
					send(token, chatID, "Unauthorized.")
					continue
				}
				prewarmMiniApp()
				handleCallback(token, u.CallbackQuery)
				if configured := defaultState.allowedUserID(); configured > 0 {
					allowID = configured
				}
				continue
			}
			if u.MyChatMember != nil {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleMyChatMember(token, allowID, u)
				continue
			}
			if u.Message != nil && isGroupChat(u.Message.Chat.Type) {
				handleGroupMessage(token, allowID, u)
				if configured := defaultState.allowedUserID(); configured > 0 {
					allowID = configured
					setResolvedOwnerID(allowID)
				}
				continue
			}
			if u.MessageReaction != nil {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				chatID := u.MessageReaction.Chat.ID
				// A reaction is not chat: an unauthorised one is skipped in
				// silence rather than answered, and nothing starts a run.
				reactionOK := authorized(allowID, u.MessageReaction.From.ID, chatID)
				if chatID < 0 {
					reactionOK = allowID > 0 && u.MessageReaction.From.ID == allowID && defaultState.group(chatID).enabled()
				}
				if reactionOK {
					recordIncomingReaction(incomingReaction{
						chatID:    chatID,
						messageID: int64(u.MessageReaction.MessageID),
						oldEmoji:  firstEmojiType(u.MessageReaction.OldReaction),
						newEmoji:  firstEmojiType(u.MessageReaction.NewReaction),
					})
				}
				continue
			}
			if u.Message == nil {
				continue
			}
			if !authorized(allowID, u.Message.From.ID, u.Message.Chat.ID) && !bootstrapStartAuthorized(allowID, u.Message.From.ID, u.Message.Chat.ID, u.Message.Text) {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				send(token, u.Message.Chat.ID, "Unauthorized.")
				continue
			}
			// The newest authorised user message is what tg_react's reply
			// target resolves to.
			prewarmMiniApp()
			chatReactionTargets.rememberUser(int64(u.Message.Chat.ID), int64(u.Message.MessageID))
			rememberSenderProfile(u.Message.Chat.ID, u.Message.From.FirstName, u.Message.From.Username)
			// A pending question takes precedence over a new task: the user was
			// asked something, so their next message is the answer.
			if text := strings.TrimSpace(u.Message.Text); text != "" {
				if requestID, answerSession, waiting := defaultState.takeAnswerSession(u.Message.Chat.ID, u.Message.From.ID); waiting {
					if answerSession == "" {
						answerSession = currentSessionID(u.Message.Chat.ID)
					}
					if question.Default.Answer(answerSession, requestID, text) {
						GetDefaultInbox().CheckAndRecord(u.UpdateID)
						send(token, u.Message.Chat.ID, "✓ Answered: "+text)
						continue
					}
					// The expectation was stale - the question was answered by a
					// button, or it timed out - so this message is a task, not an
					// answer. Falling through beats swallowing it and claiming the
					// question expired.
				}
			}
			// media handlers -> map to soraacode app/services/file-browser-service + document-extractor + stt-service
			if len(u.Message.Photo) > 0 {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				// An album arrives as one update per photo sharing a
				// media_group_id. Collect them and hand the run one turn with
				// every image, instead of one run per photo.
				if gid := u.Message.MediaGroupID; gid != "" {
					largest := u.Message.Photo[len(u.Message.Photo)-1]
					queueAlbumPhotoDims(token, gid, uploadKey{chatID: u.Message.Chat.ID, userID: u.Message.From.ID}, u.UpdateID, largest.FileID, largest.FileSize, largest.Width, largest.Height, u.Message.Caption, nil, nil)
					continue
				}
				// Download largest photo via getFile -> attach to harness.
				// Images get no download confirmation: the run reply is
				// the feedback. A failed download still says so.
				fileID := u.Message.Photo[len(u.Message.Photo)-1].FileID
				noticeID := downloadNoticeStartFor(token, u.Message.Chat.ID, -1, true)
				path, err := downloadTelegramFile(token, fileID, 0, "")
				if err != nil {
					logger.Warn("telegram: photo download failed: " + err.Error())
					downloadNoticeDoneFor(token, u.Message.Chat.ID, noticeID, false, true)
				} else {
					downloadNoticeDoneFor(token, u.Message.Chat.ID, noticeID, true, true)
					largest := u.Message.Photo[len(u.Message.Photo)-1]
					captureIncomingMedia(incomingMedia{
						chatID: u.Message.Chat.ID, userID: u.Message.From.ID,
						kind: "photo", path: path, fileID: fileID, caption: u.Message.Caption,
						width: largest.Width, height: largest.Height,
					})
					// A pending question takes the photo too. The typed-answer
					// path above only reads u.Message.Text, which a photo message
					// never carries, so an answer sent as a photo used to fall
					// through to the prompt path and the run kept waiting on the
					// question. The answer carries the caption and the saved path,
					// so the resumed run can read the file it was asked about.
					if requestID, answerSession, waiting := defaultState.takeAnswerSession(u.Message.Chat.ID, u.Message.From.ID); waiting {
						if answerSession == "" {
							answerSession = currentSessionID(u.Message.Chat.ID)
						}
						answer := strings.TrimSpace(u.Message.Caption)
						if answer == "" {
							answer = "The user sent a photo as the answer."
						}
						answer += "\n[photo attached: saved at " + path + ", read the file to see it]"
						if question.Default.Answer(answerSession, requestID, answer) {
							continue
						}
						// Stale expectation: fall through to the normal photo prompt.
					}
					defaultState.noteUpload(uploadKey{chatID: u.Message.Chat.ID, userID: u.Message.From.ID}, "photo", path, "")
					// A photo is a prompt, not a file waiting for one. The caption
					// is the instruction when there is one; without it the run is
					// asked to describe what it sees. Either way the user types
					// once, and withUploadContext hands the saved path to the run
					// with the instruction to read it and look at it.
					caption := strings.TrimSpace(u.Message.Caption)
					if caption == "" {
						caption = "Describe what you see in this image."
					}
					enqueuePrompt(token, u.Message.Chat.ID, caption, u.UpdateID)
				}
				continue
			}
			if u.Message.Document != nil {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				quiet := isImageUpload("document", u.Message.Document.MimeType, u.Message.Document.FileName)
				noticeID := downloadNoticeStartFor(token, u.Message.Chat.ID, -1, quiet)
				path, err := downloadTelegramFile(token, u.Message.Document.FileID, u.Message.Document.FileSize, u.Message.Document.FileName)
				if err != nil {
					logger.Warn("telegram: document download failed: " + err.Error())
					downloadNoticeDoneFor(token, u.Message.Chat.ID, noticeID, false, quiet)
				} else {
					defaultState.noteUpload(uploadKey{chatID: u.Message.Chat.ID, userID: u.Message.From.ID}, "document", path, u.Message.Document.FileName)
					captureIncomingMedia(incomingMedia{
						chatID: u.Message.Chat.ID, userID: u.Message.From.ID,
						kind: "document", path: path, fileID: u.Message.Document.FileID,
						caption: u.Message.Caption, filename: u.Message.Document.FileName,
						mimeType: u.Message.Document.MimeType,
					})
					downloadNoticeDoneFor(token, u.Message.Chat.ID, noticeID, true, quiet)
				}
				continue
			}
			if u.Message.Voice != nil {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				// Voice -> STT stub maps to soraacode stt-service.js whisper-large-v3-turbo
				noticeID := downloadNoticeStart(token, u.Message.Chat.ID)
				path, err := downloadTelegramFile(token, u.Message.Voice.FileID, u.Message.Voice.FileSize, "")
				if err != nil {
					logger.Warn("telegram: voice download failed: " + err.Error())
					downloadNoticeDone(token, u.Message.Chat.ID, noticeID, false)
				} else {
					defaultState.noteUpload(uploadKey{chatID: u.Message.Chat.ID, userID: u.Message.From.ID}, "voice", path, "")
					captureIncomingMedia(incomingMedia{
						chatID: u.Message.Chat.ID, userID: u.Message.From.ID,
						kind: "voice", path: path, fileID: u.Message.Voice.FileID,
						caption: u.Message.Caption, mimeType: u.Message.Voice.MimeType,
						durationMs: u.Message.Voice.Duration * 1000,
					})
					downloadNoticeDone(token, u.Message.Chat.ID, noticeID, true)
				}
				continue
			}
			if u.Message.Audio != nil {
				name := strings.TrimSpace(u.Message.Audio.FileName)
				if name == "" {
					name = strings.TrimSpace(u.Message.Audio.Title)
				}
				saveIncomingMedia(token, u.Message, u.UpdateID, u.Message.Audio.FileID, u.Message.Audio.FileSize,
					"audio", name)
				continue
			}
			if u.Message.Video != nil {
				saveIncomingMedia(token, u.Message, u.UpdateID, u.Message.Video.FileID, u.Message.Video.FileSize,
					"video", strings.TrimSpace(u.Message.Video.FileName))
				continue
			}
			if u.Message.Animation != nil {
				saveIncomingMedia(token, u.Message, u.UpdateID, u.Message.Animation.FileID, u.Message.Animation.FileSize,
					"animation", strings.TrimSpace(u.Message.Animation.FileName))
				continue
			}
			if u.Message.Text == "" {
				continue
			}
			txt := normalizeCommandText(strings.TrimSpace(u.Message.Text))
			setMenuTriggerPending(u.Message.Chat.ID, u.Message.MessageID)
			if handlePendingInput(token, u.Message.Chat.ID, int64(u.Message.MessageID), txt) {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				continue
			}
			// Handle harness-mapped commands with args
			if handleHarnessCommands(token, u.UpdateID, u.Message.Chat.ID, txt) {
				continue
			}

			if strings.HasPrefix(txt, "/hermes-login") || strings.HasPrefix(txt, "/hermes_login") || strings.HasPrefix(txt, "/hermes-status") || strings.HasPrefix(txt, "/hermes_status") {
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				if strings.HasPrefix(txt, "/hermes-status") || strings.HasPrefix(txt, "/hermes_status") {
					handleHermesStatus(token, u.Message.Chat.ID)
				} else {
					handleHermesLogin(token, u.Message.Chat.ID, txt)
				}
				continue
			}

			switch txt {
			case "/start":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				if !providerConfigured(cfg) {
					welcome := "Welcome to Ceraa. Pick a provider to get started."
					if hint := onboardingPromptHint(); hint != "" {
						welcome += "\n\n" + hint
					}
					sendMenuMarkup(token, u.Message.Chat.ID, welcome, menus.Onboarding())
				} else {
					sendHub(token, u.Message.Chat.ID)
					if hint := onboardingPromptHint(); hint != "" {
						send(token, u.Message.Chat.ID, hint)
					}
				}
			case "/codex-login", "/codex_login":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleCodexLogin(token, u.Message.Chat.ID)
			case "/codex-status", "/codex_status":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleCodexStatus(token, u.Message.Chat.ID)
			case "/apilog":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleAPILog(token, u.Message.Chat.ID, strings.TrimPrefix(txt, "/apilog"))
			case "/help":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleFullHelp(token, u.Message.Chat.ID)
			case "/sessions":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleSessions(token, u.Message.Chat.ID)
			case "/status":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleStatus(token, u.Message.Chat.ID)
			case "/todos":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleTodosCommand(token, u.Message.Chat.ID)

			case "/skill":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleSkillsCommand(token, u.Message.Chat.ID)
			case "/schedule":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleScheduleCommand(token, u.Message.Chat.ID, runActor{userID: ownerID()}, txt)
			case "/stop", "/cancel":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleAbort(token, u.Message.Chat.ID, u.Message.MessageID)
			case "/restart":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleRestart(token, u.Message.Chat.ID)
			case "/hub", "/menu":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				sendHub(token, u.Message.Chat.ID)
			case "/group":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				send(token, u.Message.Chat.ID, privateGroupSummary())
			case "/purge":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handlePurge(token, u.Message.Chat.ID, startMiniApp)
			case "/new":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				startNewSession(token, u.Message.Chat.ID)
			case "/model", "🧠 Model", "Model":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleModelCommand(token, u.Message.Chat.ID, "/model")
			case "/agent", "🤖 Agent", "🤖 Mode", "Agent", "Mode":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleAgentCommand(token, u.Message.Chat.ID, "/agent")
			case "📋 Hub", "📋 Menu", "Hub", "Menu":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				sendHub(token, u.Message.Chat.ID)
			case "📊 Status", "Status":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				handleStatus(token, u.Message.Chat.ID)
			case "Reasoning":
				GetDefaultInbox().CheckAndRecord(u.UpdateID)
				sendMessageWithMarkup(token, u.Message.Chat.ID, "thinking", menus.InlineForChat("thinking", 0, u.Message.Chat.ID, currentSessionID(u.Message.Chat.ID)))
			default:
				if strings.HasPrefix(txt, "/") {
					name := strings.TrimPrefix(strings.Fields(txt)[0], "/")
					for _, m := range menus.All {
						if m == name {
							GetDefaultInbox().CheckAndRecord(u.UpdateID)
							sendMessageWithMarkup(token, u.Message.Chat.ID, m, menus.InlineForChat(m, 0, u.Message.Chat.ID, currentSessionID(u.Message.Chat.ID)))
							goto next
						}
					}
					GetDefaultInbox().CheckAndRecord(u.UpdateID)
					send(token, u.Message.Chat.ID, "I do not know that command. Try /hub for the menu.")
					continue
				next:
				} else {
					// Deduplicate user prompt request before triggering agent execution
					if !GetDefaultInbox().CheckAndRecord(u.UpdateID) {
						fmt.Printf("inbox: duplicate update_id %d skipped before agent execution\n", u.UpdateID)
						continue
					}
					enqueuePrompt(token, u.Message.Chat.ID, txt, u.UpdateID)
				}
			}
		}
	}
}

// providerConfigured is the daemon's view of the one configured-provider
// definition in internal/health, resolved against the live selection.
// Subscription providers carry no API key in the profile (their
// credential comes from the encrypted store at request time) and a
// custom profile keeps its key in the store rather than the profile;
// the shared definition accounts for both, which is what stops a
// working install reading as unconfigured and looping onboarding.
func providerConfigured(cfg *config.Config) bool {
	id := defaultState.provider()
	return health.ProviderConfigured(activeProviderConfig(cfg, id), id)
}

func normalizeCommandText(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return text
	}
	command := strings.TrimPrefix(fields[0], "/")
	if at := strings.IndexByte(command, '@'); at >= 0 {
		command = command[:at]
	}
	fields[0] = "/" + command
	return strings.Join(fields, " ")
}

func resolveAllowedUserID(raw string, set bool, configID, stateID int64) (int64, error) {
	if set {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return 0, fmt.Errorf("TELEGRAM_ALLOWED_USER_ID must be a positive integer")
		}
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed <= 0 {
			return 0, fmt.Errorf("TELEGRAM_ALLOWED_USER_ID must be a positive integer")
		}
		return parsed, nil
	}
	if configID < 0 {
		return 0, fmt.Errorf("Telegram allowed user ID must be positive")
	}
	if configID > 0 {
		return configID, nil
	}
	if stateID < 0 {
		return 0, fmt.Errorf("bridge-state allowed user ID must be positive")
	}
	return stateID, nil
}

func authorized(allowID, userID, chatID int64) bool {
	return allowID > 0 && (userID == allowID || chatID == allowID)
}

func bootstrapStartAuthorized(allowID, userID, chatID int64, text string) bool {
	return allowID == 0 && userID > 0 && userID == chatID && normalizeCommandText(strings.TrimSpace(text)) == "/start"
}

func bootstrapClaimAuthorized(allowID, userID, chatID int64, data string) bool {
	return allowID == 0 && userID > 0 && userID == chatID && data == "onboarding:claim"
}

func handlePrompt(token string, chatID int64, prompt string, updateID int) {
	_ = handlePromptIn(token, chatID, prompt, updateID, "", "")
}

// handlePromptIn is handlePrompt against an explicit session and project. A
// scheduled job was created in one session and must not follow the chat if the
// user switches later; an empty override keeps the chat's current pair. The
// returned error is the run's real outcome: a typed prompt ignores it (the
// chat already saw the failure), a scheduled job records it as LastStatus.
func handlePromptIn(token string, chatID int64, prompt string, updateID int, sessionID, project string) error {
	return handlePromptInAs(token, chatID, prompt, updateID, sessionID, project, actorForChat(chatID))
}

// handlePromptInAs is handlePromptIn with the acting user stamped, so the
// run's registry and permission scope match who actually asked.
// runFailureText is the whole answer a chat sees when a run fails:
// one plain sentence naming the likely cause and what to try. The raw
// error goes to the log only; it used to be the answer, internals and
// all.
func runFailureText(err error) string {
	if err == nil {
		return "That did not work. Try again."
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "no project"):
		return "That did not work: no project is picked here. Pick one from the menu, then ask again."
	case strings.Contains(msg, "401"), strings.Contains(msg, "unauthorized"),
		strings.Contains(msg, "invalid api key"), strings.Contains(msg, "invalid credential"),
		strings.Contains(msg, "authentication"):
		return "That did not work: the provider did not accept the sign-in or key. Check it under Provider, then ask again."
	case strings.Contains(msg, "402"), strings.Contains(msg, "insufficient"),
		strings.Contains(msg, "no balance"), strings.Contains(msg, "quota"), strings.Contains(msg, "billing"):
		return "That did not work: the provider account looks out of balance or credit. Top it up, or pick another provider under Provider."
	case strings.Contains(msg, "429"), strings.Contains(msg, "rate limit"), strings.Contains(msg, "too many requests"):
		return "That did not work: the provider is asking us to slow down. Wait a minute and ask again."
	case strings.Contains(msg, "context length"), strings.Contains(msg, "too long"), strings.Contains(msg, "maximum context"):
		return "That did not work: this chat has grown too long for the model. Tidy my memory of it, or start a fresh chat with /new."
	case strings.Contains(msg, "model_not_found"), strings.Contains(msg, "model not found"), strings.Contains(msg, "no such model"):
		return "That did not work: the provider does not serve that model. Pick another under Model."
	case strings.Contains(msg, "deadline"), strings.Contains(msg, "timeout"), strings.Contains(msg, "timed out"):
		return "That did not work: it took too long and gave up. Ask again, and if it keeps happening check Provider."
	case strings.Contains(msg, "connection"), strings.Contains(msg, "no such host"),
		strings.Contains(msg, "network"), strings.Contains(msg, "dial tcp"), strings.Contains(msg, "eof"):
		return "That did not work: I could not reach the provider. Check the connection, then ask again."
	case strings.Contains(msg, "permission denied"), strings.Contains(msg, "not allowed"):
		return "That did not work: something it needed was not allowed. Ask again and approve it when I check with you."
	}
	return "That did not work. Try again, and if it keeps happening, check Provider in the menu."
}

// switchFailureText is the one line for a sign-in or switch that did
// not land. The guard errors are already plain and name the fix, so
// they are shown; anything else is logged by the caller and answered
// with the same plain next step.
func switchFailureText(name string, err error) string {
	if err != nil {
		msg := err.Error()
		if strings.HasPrefix(msg, "pick a model") || strings.HasPrefix(msg, "that model is not") || strings.HasPrefix(msg, "I do not know") {
			return "Signed in to " + name + ", but " + msg + "."
		}
	}
	return "Signed in to " + name + ", but I could not switch to it. Try Provider in the menu."
}

// plainDuration says a length of time the way a person would.
func plainDuration(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		if d == time.Hour {
			return "an hour"
		}
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	case d >= time.Minute && d%time.Minute == 0:
		if d == time.Minute {
			return "a minute"
		}
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	case d >= time.Second:
		return fmt.Sprintf("%d seconds", int(d.Round(time.Second)/time.Second))
	default:
		return "a moment"
	}
}

func handlePromptInAs(token string, chatID int64, prompt string, updateID int, sessionID, project string, actor runActor) error {
	if project == "" {
		project = defaultState.project(chatID)
	}
	if project == "" {
		sessionRuns.clear(chatID)
		sendMenuMarkup(token, chatID, "Pick a project first, then tell me what you need.", menus.InlineForChat("project", 0, chatID, currentSessionID(chatID)))
		return errors.New("no project chosen for chat")
	}
	// Runs last, after the renderer and the active-run entry are gone, so the
	// next queued run never inherits this one's cleanup.
	defer sessionRuns.finish(token, chatID)
	if sessionID == "" {
		sessionID = currentSessionID(chatID)
	}
	// The run's topic is stamped at acceptance for a group prompt. A run
	// without a stamp (a scheduled job) resolves it from the session
	// binding, never from whichever topic spoke last: last-writer routing
	// sent one topic's answer into another whenever a message landed
	// mid-run.
	threadID := actor.threadID
	if chatID < 0 && !actor.threadSet {
		threadID = groupThreadForSession(chatID, sessionID)
	}
	actor.threadID, actor.threadSet = threadID, true
	prompt = withUploadContext(uploadKey{chatID: chatID, userID: actor.userID, threadID: threadID}, prompt)
	prompt = withReactionNotes(chatID, prompt)
	runCtx, cancelRun := context.WithCancel(withRunActor(withTelegramRunOwner(context.Background(), chatID), actor))
	renderer := newRunRenderer(token, chatID)
	renderer.threadID = threadID
	renderer.sessionID = sessionID
	renderer.setCancel(cancelRun)
	defer renderer.close()

	// Cancelling is by command only: /stop, /cancel or /abort. A companion Stop
	// button was tried and removed; the typing indicator already shows that work is
	// happening, so the extra message was noise.
	active := &activeRun{
		cancel:      cancelRun,
		stop:        renderer.stop,
		sessionID:   sessionID,
		actorUserID: actor.userID,
		threadID:    threadID,
	}
	activeRuns.Store(chatID, active)
	defer activeRuns.Delete(chatID)

	// SSE-like event subscription -> maps to soraacode soraacode/events.js subscribeToEvents + event-subscription-service.js
	// Subscribe to harness event bus for this session, with reconnect like soraacode 1s->15s backoff, 30s idle
	// Permission and question prompts for a group run go to the owner's
	// private chat, named with the group: the tool request can carry paths
	// and arguments no member should see, and only the owner's tap counts.
	promptChatID, promptPrefix := promptDestination(chatID)
	defer markPermissionPromptSubscriber(sessionID)()
	eventDone := make(chan struct{})
	eventReady := make(chan struct{})
	go func() {
		backoff := time.Second
		consecutiveTimeouts := 0
		for {
			eventCh := event.Default.Subscribe(sessionID, 64)
			select {
			case <-eventReady:
			default:
				close(eventReady)
			}
			idleTimer := time.NewTimer(30 * time.Second)
			innerDone := false
			for !innerDone {
				select {
				case e, ok := <-eventCh:
					if !ok {
						innerDone = true
						break
					}
					// Reset idle on event
					if !idleTimer.Stop() {
						select {
						case <-idleTimer.C:
						default:
						}
					}
					idleTimer.Reset(30 * time.Second)
					consecutiveTimeouts = 0
					backoff = time.Second
					switch e.Type {
					case event.TypePermission:
						tool, _ := e.Data["tool"].(string)
						permKey, _ := e.Data["perm_key"].(string)
						if permKey == "" {
							permKey = tool
						}
						reqID, _ := e.Data["request_id"].(string)
						receiptID, _ := e.Data["receipt_id"].(string)
						requester, _ := e.Data["requester"].(string)
						// One token, three buttons. The request id, the tool name and
						// the decision words all used to be inlined here, which put
						// callback_data at 71 to 78 bytes against a 64 byte limit, and
						// Telegram rejects the entire message rather than the button.
						// The prompt therefore never appeared, and the tool sat on its
						// five minute timeout with nothing on screen to answer.
						sendWithMarkup(token, promptChatID,
							permissionPromptText(promptPrefix, tool, e.Data["args"], receiptID, requester),
							permissionKeyboard(pendingCallback{SessionID: sessionID, RequestID: reqID, ChatID: promptChatID, UserID: promptAnswerer(promptChatID), Tool: permKey, Scope: scopeOfEvent(e.Data), ReceiptID: receiptID}))
					case event.TypeQuestion:
						ques, _ := e.Data["question"].(string)
						if ques == "" {
							ques, _ = e.Data["args"].(string)
							if ques == "" {
								ques = "Question from " + fmt.Sprint(e.Data["tool"])
							}
						}
						reqID, _ := e.Data["request_id"].(string)
						var opts []string
						if v, ok := e.Data["options"]; ok {
							switch arr := v.(type) {
							case []string:
								opts = arr
							case []any:
								for _, o := range arr {
									if s, ok := o.(string); ok {
										opts = append(opts, s)
									}
								}
							}
						}
						freeForm, _ := e.Data["free_form"].(bool)
						header, _ := e.Data["header"].(string)
						kb := questionKeyboard(pendingCallback{SessionID: sessionID, RequestID: reqID, ChatID: promptChatID, UserID: promptAnswerer(promptChatID), Prefix: promptPrefix, Header: header, Question: ques}, opts, freeForm)
						if freeForm {
							// Mark the message as one whose next plain reply is an
							// answer, so the typed text is not mistaken for a task.
							defaultState.expectAnswerForSession(reqID, promptChatID, promptAnswerer(promptChatID), sessionID)
						}
						sendHTML(token, promptChatID, questionPromptText(promptPrefix, header, ques), kb)
					}
				case <-idleTimer.C:
					consecutiveTimeouts++
					if consecutiveTimeouts >= 5 {
						logger.Warn(fmt.Sprintf("5 consecutive idle timeouts for session %s", sessionID))
					}
					idleTimer.Reset(30 * time.Second)
				case <-eventDone:
					if !idleTimer.Stop() {
						select {
						case <-idleTimer.C:
						default:
						}
					}
					event.Default.Unsubscribe(sessionID, eventCh)
					return
				}
			}
			// Reconnect with backoff like soraacode events.js
			event.Default.Unsubscribe(sessionID, eventCh)
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			select {
			case <-eventDone:
				return
			default:
			}
			time.Sleep(backoff)
			backoff *= 2
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		}
	}()
	<-eventReady
	type promptResult struct {
		answer string
		err    error
	}
	doneCh := make(chan promptResult, 1)
	// Kept alive for the whole run. A single sendChatAction expires after about
	// five seconds, so a long task would otherwise appear to hang with no
	// feedback. Stopped on every exit path below, including the timeout.
	typing := newTypingIndicatorThread(token, chatID, threadID)
	typing.Start()
	defer typing.Stop()
	go func() {
		err := runWithThinkingContext(runCtx, sessionID, prompt, renderer.content, renderer.reasoning, renderer.tool, func(answer string) {
			doneCh <- promptResult{answer: answer}
		}, renderer.markReasoningOnly, renderer.streamRestart)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				doneCh <- promptResult{err: err}
			} else {
				logger.Error("run failed: " + err.Error())
				doneCh <- promptResult{answer: runFailureText(err), err: err}
			}
		}
	}()
	var runErr error
	select {
	case result := <-doneCh:
		runErr = result.err
		typing.Stop()
		cancelRun()
		close(eventDone)
		if renderer.isStopped() {
			renderer.fail()
			if runErr == nil {
				runErr = context.Canceled
			}
		} else if result.answer != "" {
			renderer.finish(result.answer)
		} else {
			renderer.fail()
		}
	case <-time.After(runCeiling()):
		runErr = fmt.Errorf("cancelled after %s", runCeiling())
		typing.Stop()
		cancelRun()
		select {
		case <-doneCh:
		case <-time.After(2 * time.Minute):
			// The run goroutine ignored cancellation, most likely a tool
			// child that outlives its context. Rather than park the chat
			// forever, dump the stacks and exit so the boot script's
			// watchdog restarts the process.
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			fmt.Printf("run goroutine ignored cancellation after %s; goroutine dump follows\n%s\n", runCeiling().String(), buf[:n])
			os.Exit(1)
		}
		close(eventDone)
		renderer.fail()
		send(token, chatID, "I stopped that after "+plainDuration(runCeiling())+" so it would not run forever. If it genuinely needs longer, raise CERAA_RUN_TIMEOUT and ask again.")
	}
	scheduleSessionTitle(sessionID)
	return runErr
}

func enqueuePrompt(token string, chatID int64, prompt string, updateID int) {
	sessionRuns.enqueue(token, chatID, prompt, updateID)
}

// steerPrompt submits a prompt into the chat's live run, if there is one.
func steerPrompt(chatID int64, prompt string) bool {
	value, ok := activeRuns.Load(chatID)
	if !ok {
		return false
	}
	run, ok := value.(*activeRun)
	if !ok || run == nil || run.sessionID == "" {
		return false
	}
	return inbox.Steer(run.sessionID, prompt)
}

func getInitialOffset(token string) int {
	resp, err := telegramClient.Get(api("getUpdates?timeout=0&offset=-1&allowed_updates="+allowedUpdatesParam, token))
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Result []update `json:"result"`
	}
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		logger.Warn("telegram: decode getUpdates response: " + uerr.Error())
	}
	if len(out.Result) == 0 {
		return 0
	}
	return out.Result[len(out.Result)-1].UpdateID + 1
}

// downloadTelegramFile downloads a Telegram file by file_id -> maps to soraacode app/services/file-download-service.js + document-extractor
//
// size is the file_size the update reported, or0 when it did not carry one. A
// file past the hosted Bot API's cap never reaches the Bot API network path:
// Telegram refuses it at getFile. That is the one size the built-in MTProto
// path can still take, so it runs first and its failure falls back to naming
// the cap, which turns a bare refusal into a sentence the sender can act on.
//
// name is the sender's filename when the update carried one; only the MTProto
// path reads it, to keep the extension on the saved file.
func downloadTelegramFile(token, fileID string, size int64, name string) (string, error) {
	return downloadTelegramFileCapped(token, fileID, size, name, 0)
}

// downloadTelegramFileCapped is downloadTelegramFile with a hard byte cap
// enforced before the request (reported size), at getFile (announced
// size), and while streaming (actual bytes), so neither a lying size nor
// the uncapped MTProto path can write past it. A zero cap is the owner's
// private chat, where large files are the point; the stream is still
// bounded by the announced size there.
func downloadTelegramFileCapped(token, fileID string, size int64, name string, maxBytes int64) (string, error) {
	if maxBytes > 0 && size > maxBytes {
		return "", fmt.Errorf("it is %s, over the %s group file limit; send it in the owner's private chat instead",
			humanBytes(size), humanBytes(maxBytes))
	}
	if size > telegramDownloadLimit {
		if path, err := mtprotoDownloadCapped(token, fileID, name, maxBytes); err == nil {
			return path, nil
		} else if err != errMTProtoUnavailable {
			logger.Warn("large file download: " + err.Error())
			return "", fmt.Errorf("it is %s. Telegram only lets bots fetch files up to 20 MB, and the bigger-file route did not work either; try a smaller copy", humanBytes(size))
		}
		return "", fmt.Errorf("it is %s, and Telegram only lets bots fetch files up to 20 MB; try a smaller copy", humanBytes(size))
	}
	resp, err := telegramClient.Get(api("getFile?file_id="+fileID, token))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Ok          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			FilePath string `json:"file_path"`
			FileSize int64  `json:"file_size"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if !out.Ok || out.Result.FilePath == "" {
		// The description is Telegram's own words for the refusal. Without it
		// every size rejection, expired id and bad request collapses into the
		// same three characters and the sender is left guessing.
		if out.Description != "" {
			return "", fmt.Errorf("%s", out.Description)
		}
		return "", fmt.Errorf("Telegram would not hand that file over; try sending it again")
	}
	if maxBytes > 0 && out.Result.FileSize > maxBytes {
		return "", fmt.Errorf("it is %s, over the %s group file limit; send it in the owner's private chat instead",
			humanBytes(out.Result.FileSize), humanBytes(maxBytes))
	}
	fileURL := telegramFileBase + token + "/" + out.Result.FilePath
	resp2, err := telegramFileClient.Get(fileURL)
	if err != nil {
		return "", err
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp2.Body, 512))
		detail := strings.TrimSpace(string(body))
		if detail == "" {
			detail = resp2.Status
		}
		logger.Warn(fmt.Sprintf("file download HTTP %d: %s", resp2.StatusCode, detail))
		return "", fmt.Errorf("that file did not come through; try sending it again")
	}
	// Save to the files directory, which survives reboots unlike /tmp. The
	// file is created 0600 under a name no existing upload holds: the old
	// truncate-in-place at 0644 let one sender overwrite another's file
	// and let any local account read both.
	//
	// The body streams straight into that file instead of landing in RAM
	// first: a 20 MB document read through io.ReadAll sits in the heap
	// until the next GC pass, while the streaming copy's peak stays at
	// the copy buffer. The stream is limited to one byte past the cap
	// (or the announced size), so an over-long body is refused instead
	// of filling the disk and being reported saved.
	dir := paths.FilesDir()
	f, dst, err := createUploadFile(dir, filepath.Base(out.Result.FilePath))
	if err != nil {
		return "", err
	}
	limit := maxBytes
	if limit <= 0 {
		limit = out.Result.FileSize
	}
	var body io.Reader = resp2.Body
	if limit > 0 {
		body = io.LimitReader(resp2.Body, limit+1)
	}
	written, copyErr := io.Copy(f, body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return "", closeErr
	}
	if limit > 0 && written > limit {
		_ = os.Remove(dst)
		return "", fmt.Errorf("that file came through bigger than Telegram said it was, so I refused it; try sending it again")
	}
	// A body cut short by a deadline or a dropped connection arrives complete
	// enough to look like a file. Comparing against the size Telegram announced
	// is the only thing that catches it before it is reported saved.
	if written == 0 {
		_ = os.Remove(dst)
		return "", fmt.Errorf("that file came through empty; try sending it again")
	}
	if out.Result.FileSize > 0 && written != out.Result.FileSize {
		_ = os.Remove(dst)
		return "", fmt.Errorf("that file stopped part way through (%s of %s); try sending it again", humanBytes(written), humanBytes(out.Result.FileSize))
	}
	return dst, nil
}

// isImageUpload reports whether an incoming file is an image: a photo, or
// a document carrying an image mime type or an image filename. Images get
// no download confirmation in chat; the run reply is the feedback, and a
// "Got it" line before it is noise. Failures still report.
func isImageUpload(kind, mimeType, name string) bool {
	if kind == "photo" {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "image/") {
		return true
	}
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(name))) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".tif", ".tiff", ".heic", ".heif", ".avif", ".svg":
		return true
	}
	return false
}

// downloadNoticeStart sends the unified in-progress notice an incoming
// file download shows the moment it arrives. Images are the exception:
// downloadNoticeStartFor with quiet set sends nothing. The
// message is edited in place to its outcome, so a download reads as one
// line changing state rather than a pair of chat messages. Bold rides
// Markdown parse mode.
//
// No reply keyboard rides this message: send() attaches the main reply
// keyboard, and Telegram refuses to edit a message carrying one ("message
// can't be edited"), which stranded the notice on Downloading for the
// first live document. A plain message edits cleanly; downloadNoticeDone
// still falls back to delete-plus-fresh-line if an edit ever fails.
func downloadNoticeStart(token string, chatID int64) int {
	return downloadNoticeStartThread(token, chatID, -1)
}

// downloadNoticeStartFor is downloadNoticeStart with the image rule: a
// quiet download posts no notice at all, so nothing needs resolving on
// success. The zero id it returns still lets downloadNoticeDoneFor send
// the failure line fresh.
func downloadNoticeStartFor(token string, chatID int64, threadID int, quiet bool) int {
	if quiet {
		return 0
	}
	return downloadNoticeStartThread(token, chatID, threadID)
}

// downloadNoticeStartThread posts the notice into an exact topic. A
// flush runs on a timer, after other topics may have spoken, so
// last-writer routing would put its notice in the wrong topic.
func downloadNoticeStartThread(token string, chatID int64, threadID int) int {
	id, err := sendMessagePayloadThread(token, chatID, threadID, "*…Downloading*", "Markdown", nil)
	if err != nil {
		logger.Warn("telegram: download notice send failed: " + err.Error())
		return 0
	}
	return id
}

// downloadNoticeDone resolves a download notice started by
// downloadNoticeStart. The glyphs are the text check/cross (U+2713/U+2715),
// the non-emoji variants the menus already use, not the emoji forms. If the
// in-place edit fails, the stuck notice is deleted and the outcome sent as
// a fresh line, so the chat never stays on Downloading.
func downloadNoticeDone(token string, chatID int64, messageID int, ok bool) {
	downloadNoticeDoneFor(token, chatID, messageID, ok, false)
}

// downloadNoticeDoneFor resolves a download notice. A quiet success (an
// image) sends no confirmation: any notice somehow already posted is
// deleted instead of edited into "Got it". A quiet failure still sends
// the failure line, fresh when no notice was posted.
func downloadNoticeDoneFor(token string, chatID int64, messageID int, ok, quiet bool) {
	if ok && quiet {
		if messageID > 0 {
			_ = deleteTelegramMessage(token, chatID, messageID)
		}
		return
	}
	text := "✓ Got it. Send a message when you are ready."
	if !ok {
		text = "✕ That file did not come through. Try sending it again."
	}
	if messageID > 0 {
		if err := editTelegramMessage(token, chatID, messageID, text); err == nil {
			return
		}
		_ = deleteTelegramMessage(token, chatID, messageID)
	}
	send(token, chatID, text)
}

// saveIncomingMedia downloads a sent file, keeps the sender's own filename when
// it is safe to use, records it for the next prompt and tells the chat it landed.
//
// kind is the word uploadContext shows the run. The chat notice is the unified
// download notice (see downloadNoticeStart), quiet for images; the agent
// side still carries the path and what can be done with the file.
//
// size is the file_size the update carried, or0 when it carried none. The
// failure notice repeats whatever went wrong rather than the bare words
// "download failed": a file over Telegram's cap and a request that timed out
// are different problems and the sender can only fix the first by sending
// something smaller.
func saveIncomingMedia(token string, msg *tgMessage, updateID int, fileID string, size int64, kind, name string) {
	chatID, userID := msg.Chat.ID, msg.From.ID
	GetDefaultInbox().CheckAndRecord(updateID)
	quiet := isImageUpload(kind, mediaMetaFromMessage(msg, kind, "", fileID, name).mimeType, name)
	noticeID := downloadNoticeStartFor(token, chatID, -1, quiet)
	path, err := downloadTelegramFile(token, fileID, size, name)
	if err != nil {
		logger.Warn("telegram: " + kind + " download failed: " + err.Error())
		downloadNoticeDoneFor(token, chatID, noticeID, false, quiet)
		return
	}
	path = saveWithSenderName(path, name)
	defaultState.noteUpload(uploadKey{chatID: chatID, userID: userID}, kind, path, name)
	captureIncomingMedia(mediaMetaFromMessage(msg, kind, path, fileID, name))
	downloadNoticeDoneFor(token, chatID, noticeID, true, quiet)
}

// mediaMetaFromMessage reads the capture metadata for one
// non-photo file off the message that carried it: caption,
// dimensions, duration, and mime type, whichever fields the
// kind arrived with.
func mediaMetaFromMessage(msg *tgMessage, kind, path, fileID, name string) incomingMedia {
	media := incomingMedia{
		chatID: msg.Chat.ID, userID: msg.From.ID, kind: kind,
		path: path, fileID: fileID, caption: msg.Caption, filename: name,
		albumID: msg.MediaGroupID,
	}
	switch {
	case msg.Document != nil:
		media.mimeType = msg.Document.MimeType
	case msg.Voice != nil:
		media.mimeType = msg.Voice.MimeType
		media.durationMs = msg.Voice.Duration * 1000
	case msg.Audio != nil:
		media.mimeType = msg.Audio.MimeType
		media.durationMs = msg.Audio.Duration * 1000
	case msg.Video != nil:
		media.mimeType = msg.Video.MimeType
		media.width, media.height = msg.Video.Width, msg.Video.Height
		media.durationMs = msg.Video.Duration * 1000
	case msg.Animation != nil:
		media.mimeType = msg.Animation.MimeType
		media.width, media.height = msg.Animation.Width, msg.Animation.Height
		media.durationMs = msg.Animation.Duration * 1000
	}
	return media
}

// senderFileName reduces a sender's filename to something safe to write under
// the files directory. The name arrives from the other end, so control
// characters are stripped and the result is taken as a base name: a traversal
// attempt comes back empty and the download keeps Telegram's own file_NNN
// handle instead of writing where it was pointed.
func senderFileName(name string) string {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(name))
	clean = filepath.Base(strings.ReplaceAll(clean, "\\", "/"))
	switch clean {
	case "", ".", "..":
		return ""
	}
	return clean
}

// saveWithSenderName moves a download to the filename the sender gave it, so
// the extension survives: auto-kind on send_media and ffmpeg's own detection
// both read that extension, while Telegram's file_NNN handle has none worth
// trusting. Two sends of the same track must not overwrite each other, so a
// name already taken gains a counter.
func saveWithSenderName(path, name string) string {
	want := senderFileName(name)
	if want == "" || filepath.Base(path) == want {
		return path
	}
	dir := filepath.Dir(path)
	ext := filepath.Ext(want)
	stem := strings.TrimSuffix(want, ext)
	for i := 0; i < 100; i++ {
		dst := filepath.Join(dir, want)
		if i > 0 {
			dst = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		}
		// Link, not rename: rename would silently overwrite a file
		// another sender landed under the same name between the check
		// and the move. Link fails when the name is taken, and the
		// download keeps its private mode either way.
		if err := os.Link(path, dst); err == nil {
			_ = os.Remove(path)
			_ = os.Chmod(dst, 0o600)
			return dst
		} else if !os.IsExist(err) {
			return path
		}
	}
	return path
}

// rememberSenderProfile persists the sender's Telegram first name and
// username on the current session so the prompt can carry a <user> block.
// Best effort: a profile capture failure never blocks the message, and an
// unchanged profile costs no write.
func rememberSenderProfile(chatID int64, firstName, username string) {
	firstName = strings.TrimSpace(firstName)
	username = strings.TrimSpace(username)
	if firstName == "" && username == "" {
		return
	}
	store, err := configuredStore()
	if err != nil {
		return
	}
	sess, err := store.Load(currentSessionID(chatID))
	if err != nil {
		return
	}
	timezone := defaultState.timezone(chatID)
	if sess.UserFirstName == firstName && sess.UserUsername == username && sess.UserTimezone == timezone {
		return
	}
	sess.UserFirstName = firstName
	sess.UserUsername = username
	if timezone != "" && sess.UserTimezone != timezone {
		logger.Get().Info("profile: stamping timezone " + timezone + " on " + currentSessionID(chatID))
		sess.UserTimezone = timezone
	}
	_ = store.Save(sess)
}

func runWithThinkingContext(ctx context.Context, sessionID string, prompt string, onContent func(string), onReasoning func(string), onTool func(string, toolLine), onAnswer func(string), onStepReasoningOnly func(), onStreamRestart func()) error {
	return runAgentContext(ctx, sessionID, prompt, onContent, onReasoning, onTool, onAnswer, onStepReasoningOnly, onStreamRestart)
}

// handleHarnessCommands handles harness-mapped commands with args -> maps to soraacode bot/commands
func handleHarnessCommands(token string, updateID int, chatID int64, txt string) bool {
	if txt == "/model" || strings.HasPrefix(txt, "/model ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleModelCommand(token, chatID, txt)
		return true
	}
	if txt == "/agent" || strings.HasPrefix(txt, "/agent ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleAgentCommand(token, chatID, txt)
		return true
	}
	if txt == "/snapshots" {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleSnapshotsCommand(token, chatID)
		return true
	}
	if txt == "/revert" || strings.HasPrefix(txt, "/revert ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleRevertCommand(token, chatID, txt)
		return true
	}
	if txt == "/skill" || strings.HasPrefix(txt, "/skill ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleSkillsCommand(token, chatID)
		return true
	}
	if txt == "/schedule" || strings.HasPrefix(txt, "/schedule ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleScheduleCommand(token, chatID, runActor{userID: ownerID()}, txt)
		return true
	}
	if txt == "/setup" || strings.HasPrefix(txt, "/setup ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleSetupCommand(token, chatID, txt)
		return true
	}
	if txt == "/agents" || strings.HasPrefix(txt, "/agents ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleAgentsCommand(token, chatID, txt)
		return true
	}
	if txt == "/rhythm" || strings.HasPrefix(txt, "/rhythm ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleRhythmCommand(token, chatID, txt)
		return true
	}
	if txt == "/metrics" || strings.HasPrefix(txt, "/metrics ") {
		GetDefaultInbox().CheckAndRecord(updateID)
		handleMetricsCommand(token, chatID, txt)
		return true
	}
	return false
}

var authMgr = codexauth.NewManager()
var hermesAuthMgr = hermesauth.NewLoginManager(nil)
var hermesLoginModels sync.Map

func handleHermesLogin(token string, chatID int64, text string) {
	parts := strings.Fields(strings.TrimSpace(text))
	model := ""
	if len(parts) > 1 {
		model = parts[1]
		if model == "nous" && len(parts) > 2 {
			model = parts[2]
		}
	}
	// Captured before the flow starts: by the time the id is known the poller may
	// already have finished, and the owner has to be registered in one write.
	activeAtStart := defaultState.provider()
	flow, err := hermesAuthMgr.Start(context.Background(), "nous")
	if err != nil {
		logger.Warn("start Hermes sign-in: " + err.Error())
		send(token, chatID, "I could not start the Hermes sign-in. Try again from Provider.")
		return
	}
	hermesLoginModels.Store(flow.ID, model)
	// Record the owner so the completion path can post the outcome to this chat
	// and activate the provider. A typed command used to be invisible to it.
	trackHermesFlow(flow.ID, chatID, model != "", activeAtStart)
	keyboard, _ := flow.InlineKeyboardJSON()
	var markup map[string]any
	if err := json.Unmarshal(keyboard, &markup); err != nil {
		logger.Warn("start Hermes sign-in: " + err.Error())
		send(token, chatID, "I could not start the Hermes sign-in. Try again from Provider.")
		return
	}
	// Hermes renders <code> in its login message too, so it needs HTML mode for
	// the same reason.
	sendHTML(token, chatID, flow.ResultMessage(), markup)
}

// handleHermesStatus reports whether a Nous Portal credential is stored and what
// this chat has in flight.
//
// It never changes the active provider. It used to: it walked every Hermes flow
// on the host and activated on the first that had succeeded, so typing
// /hermes-status switched the model answering underneath the conversation. The
// sign-in watchers already refuse an activation whose switch was superseded, and
// this path never went through them at all. handleCodexStatus has always been
// only a query, which is what this is now.
//
// Credential state is read first because flows are transient. Sign in yesterday
// and no flow exists today, which the old code answered with "no completed login"
// for a credential that was sitting there working. The question being asked is
// whether Hermes can be used, not whether a flow object happens to be resident.
func handleHermesStatus(token string, chatID int64) {
	if hermesauth.SignedIn() {
		if defaultState.provider() == llm.HermesSubscription {
			hermesNotify(token, chatID, "✅ Signed in to Hermes, and you are using it now.", hermesStatusKeyboard(true))
			return
		}
		hermesNotify(token, chatID, "✅ Signed in to Hermes. You are still on another provider; switch under Provider when you want it.", hermesStatusKeyboard(true))
		return
	}
	if flow := hermesFlowForChat(chatID); flow != nil {
		if status, _, userCode := flow.StatusSnapshot(); status == "waiting" || status == "checking" {
			hermesNotify(token, chatID, "<b>⟳</b> Hermes sign-in under way. Code: "+userCode, nil)
			return
		}
	}
	hermesNotify(token, chatID, "❌ Not signed in to Hermes yet. Use /hermes-login to sign in.", hermesStatusKeyboard(false))
}

func activateHermesProvider(token string, chatID int64, flowID string) {
	model := hermesModelForAccount(flowID)
	model, err := guardModel("hermes", model)
	if err != nil {
		logger.Warn("Hermes activate: " + err.Error())
		logger.Warn("Hermes switch: " + err.Error())
		send(token, chatID, switchFailureText("Hermes", err))
		return
	}
	// ContextLimit left unset so the catalog supplies the model's real window.
	//
	// The URL here is for display, not for requests: agent.go resolves the Hermes
	// credential per run and uses credential.BaseURL, which the portal may point
	// somewhere other than the default. Recording the default keeps /status and the
	// provider menu honest without pretending to be the effective endpoint.
	profile := config.ProviderProfile{URL: llm.HermesBaseURL, Model: model, MaxOutputTokens: 8192, Subscription: llm.HermesSubscription, HermesProvider: "nous"}
	if err := defaultState.setProviderProfile("hermes", profile); err != nil {
		logger.Warn("Hermes switch: " + err.Error())
		send(token, chatID, switchFailureText("Hermes", err))
		return
	}
	if err := defaultState.setProvider("hermes"); err != nil {
		logger.Warn("Hermes switch: " + err.Error())
		send(token, chatID, switchFailureText("Hermes", err))
		return
	}
	send(token, chatID, "✅ Signed in to Hermes, using model "+model+".")
}

func handleCodexLogin(token string, chatID int64) {
	// Captured before the flow starts; see handleHermesLogin.
	activeAtStart := defaultState.provider()
	state, err := authMgr.Start()
	if err != nil {
		logger.Warn("start Codex sign-in: " + err.Error())
		send(token, chatID, "I could not start the Codex sign-in. Try again from Provider.")
		return
	}
	// Registered before the menu is even built, so the watcher can post the
	// outcome to this chat without the user having to tap Check. A login started
	// from the typed command goes through here too, which is what it did not do
	// before: pendingCodexActivation was only set by the provider menu, so a
	// command-started login could never finish on its own.
	//
	// Also first for timing: the poller starts with the flow and answers on a
	// loop, so no file read belongs between Start and this registration.
	trackCodexFlow(state.Snapshot().FlowID, chatID, true, activeAtStart)
	kb, _ := state.InlineKeyboardJSON()
	var markup map[string]any
	if err := json.Unmarshal(kb, &markup); err != nil {
		logger.Warn("start Codex sign-in: " + err.Error())
		send(token, chatID, "I could not start the Codex sign-in. Try again from Provider.")
		return
	}
	sendHTML(token, chatID, codexProgressHTML(state.Snapshot()), markup)
}

// codexStatusKeyboard is the action row for a Codex status report.
//
// The status replies used to instruct the user to type /codex-login. That is a
// dead end for anyone driving the bot from its menus, which is the only surface
// available on a phone, so every state now carries the button that does whatever
// the text would have asked for.
func codexStatusKeyboard(authenticated, active bool) map[string]any {
	row := func(text, data string) map[string]string {
		return map[string]string{"text": text, "callback_data": data}
	}
	switch {
	case !authenticated:
		return map[string]any{"inline_keyboard": [][]map[string]string{
			{row("Sign in to ChatGPT", "codex:login")},
		}}
	case !active:
		return map[string]any{"inline_keyboard": [][]map[string]string{
			{row("Switch to Codex", "codex:activate"), row("Sign in again", "codex:login")},
		}}
	default:
		return map[string]any{"inline_keyboard": [][]map[string]string{
			{row("Sign in again", "codex:login")},
		}}
	}
}

func handleCodexStatus(token string, chatID int64) {
	// A stored token is the real answer, rather than a marker a login happened to
	// leave behind. It is not on its own proof that inference works, so the
	// message says which provider is actually active: a stored credential with
	// another provider selected is not a usable Codex setup.
	authenticated := codexauth.Authenticated()
	active := defaultState.provider() == llm.CodexSubscription
	_, activeModel := defaultState.values()
	// The runtime override above is empty unless the user set one, so it reports
	// a blank model and hides which model is actually answering. The profile
	// backing the active provider is the source of truth.
	if _, profile, ok := defaultState.activeProviderProfile(); ok && profile.Model != "" {
		activeModel = profile.Model
	}
	if activeModel == "" {
		activeModel = "unknown"
	}
	// Which branch ran is the first question when a status reply looks stale, and
	// it is invisible from the message alone.
	logger.Info("codex status: authenticated=" + strconv.FormatBool(authenticated) +
		" active_provider=" + defaultState.provider() + " active_model=" + activeModel +
		" expires=" + codexExpiryLabel())

	// A login already in flight is reported with that flow's own keyboard, so the
	// buttons offered match the state the user is actually in.
	if flow := codexFlowForChat(chatID); flow != nil {
		state := flow.Snapshot()
		switch state.Status {
		case codexauth.StatusWaiting:
			markup, err := flow.InlineKeyboardJSON()
			if err == nil {
				var kb map[string]any
				if json.Unmarshal(markup, &kb) == nil {
					sendHTML(token, chatID, codexProgressHTML(state), kb)
					return
				}
			}
		}
	}

	if authenticated && active {
		sendHTML(token, chatID,
			"✅ Signed in to Codex, and you are using it now.\nModel: <code>"+html.EscapeString(activeModel)+"</code>",
			codexStatusKeyboard(true, true))
		return
	}
	if authenticated {
		sendHTML(token, chatID,
			"✅ Signed in to Codex.\n\n"+
				"You are still on <b>"+html.EscapeString(defaultState.provider())+"</b>; switch under Provider when you want Codex.",
			codexStatusKeyboard(true, false))
		return
	}
	sendHTML(token, chatID,
		"❌ Not signed in to Codex yet. Sign in with ChatGPT first.",
		codexStatusKeyboard(false, false))
}

// codexProgressHTML renders an in-flight login for the chat that started it.
func codexProgressHTML(state codexauth.State) string {
	head := "<b>⟳</b> Signing in.\nOpen the link and approve the code; this will finish on its own."
	if state.UserCode != "" {
		head += "\n\nCode: <code>" + html.EscapeString(state.UserCode) + "</code>"
	}
	if state.Hint != "" {
		head += "\n\n" + html.EscapeString(state.Hint)
	}
	return head
}

// codexExpiryLabel renders the stored expiry for humans, without leaking the
// token itself.
func codexExpiryLabel() string {
	raw, err := secret.Get("codex_expires_at")
	if err != nil || raw == "" {
		return "unknown"
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return "unknown"
	}
	return time.Unix(seconds, 0).UTC().Format(time.RFC3339)
}

// selectCodexProvider handles 🧠 Codex in the provider menu. With a credential
// already stored it activates Codex straight away; otherwise it starts the
// device login and activates as soon as the code is approved.
func selectCodexProvider(token string, chatID int64) {
	if codexauth.Authenticated() {
		activateCodexProvider(token, chatID)
		return
	}
	// Captured before the flow starts; see handleHermesLogin.
	activeAtStart := defaultState.provider()
	flow, err := authMgr.Start()
	if err != nil {
		logger.Warn("start Codex sign-in: " + err.Error())
		send(token, chatID, "I could not start the Codex sign-in. Try again from Provider.")
		return
	}
	// Registered first, for the reason handleCodexLogin gives.
	trackCodexFlow(flow.Snapshot().FlowID, chatID, true, activeAtStart)
	kb, err := flow.InlineKeyboardJSON()
	if err != nil {
		logger.Warn("start Codex sign-in: " + err.Error())
		send(token, chatID, "I could not start the Codex sign-in. Try again from Provider.")
		return
	}
	var markup map[string]any
	if json.Unmarshal(kb, &markup) != nil {
		send(token, chatID, "I could not start the Codex sign-in. Try again from Provider.")
		return
	}
	sendHTML(token, chatID,
		"Sign in to ChatGPT to use Codex. Open the link and approve the code; I will switch to Codex on my own, no need to press Check.\n\n"+codexProgressHTML(flow.Snapshot()),
		markup)
}

// activateCodexProvider saves the Codex profile and makes it active. The model
// is one this account can actually serve, because the endpoint rejects anything
// else outright.
func activateCodexProvider(token string, chatID int64) {
	model := codexModelForAccount()
	if model == "" {
		codexNotify(token, chatID, "Signed in to Codex. Pick a model in the Mini App or under Model, and I will switch to it.", codexStatusKeyboard(true, false))
		return
	}
	profile := config.ProviderProfile{
		URL:             llm.CodexBaseURL,
		Model:           model,
		ContextLimit:    codexContextLimit,
		MaxOutputTokens: 8192,
		Subscription:    llm.CodexSubscription,
	}
	// Every outcome goes through codexNotify, so a caller that already reported a
	// completed login does not produce two different-looking messages, and a
	// failure is still delivered with a Codex keyboard rather than the main menu.
	//
	// The failure branches matter: the credential is already stored by the time
	// activation runs, so failing to switch leaves a usable Codex behind an
	// inactive provider. Saying so, with the switch button attached, is the only
	// way the user finds out.
	if err := defaultState.setProviderProfile(llm.CodexSubscription, profile); err != nil {
		codexNotify(token, chatID,
			"⚠️ Signed in to Codex, but I could not save the switch. You are still on the old provider. Use the button below to try again.",
			codexStatusKeyboard(true, false))
		return
	}
	if err := defaultState.setProvider(llm.CodexSubscription); err != nil {
		codexNotify(token, chatID,
			"⚠️ Signed in to Codex, but I could not switch to it. Use the button below to try again.",
			codexStatusKeyboard(true, false))
		return
	}
	pendingCodexActivation.Delete(chatID)
	codexNotify(token, chatID, "✅ Signed in to Codex, using model <code>"+html.EscapeString(model)+"</code>.\nSay something to try it.", nil)
}

// codexContextLimit is the shared default local budget. The endpoint does
// not advertise a context size, so compaction plans against the same 350k
// default as an unset profile rather than a verified figure.
const codexContextLimit = llm.FallbackContextWindow

// codexModelForAccount returns a configured Codex model when one is already
// known to work, so a re-login keeps the user's choice.
func codexModelForAccount() string { return configuredSubscriptionModel(llm.CodexSubscription) }

// hermesModelForAccount picks the model to activate.
//
// An explicit choice from the login command wins. Otherwise the currently active
// model is reused only if it is one the Nous Portal actually serves, because
// carrying over, say, an apmix model id would produce a profile the endpoint
// rejects outright. Same rule as codexModelForAccount.
// hermesModelForAccount returns the model to activate the provider with.
//
// It used to return (flowID, model) and every caller destructured it as
// (model, _), so activation wrote the login flow id — an id of the shape
// "minimax-1790571540-1" — into the provider profile. That value then went
// out as the model id, into the model-identity block, and into the pricing
// lookup, which reported model_not_found and priced nothing. One value
// means the mistake cannot be made again.
func hermesModelForAccount(flowID string) string {
	if flowID != "" {
		if value, ok := hermesLoginModels.Load(flowID); ok {
			if model, _ := value.(string); strings.TrimSpace(model) != "" {
				return strings.TrimSpace(model)
			}
		}
	}
	return configuredSubscriptionModel(llm.HermesSubscription)
}

// selectHermesProvider is the Hermes entry point, mirroring selectCodexProvider.
//
// A stored credential switches provider immediately; otherwise a device login
// starts. Both paths go through trackHermesFlow, so approving the code on the
// Nous portal page is enough: the completion callback activates the provider
// without the user coming back to press anything.
func selectHermesProvider(token string, chatID int64) {
	selectHermesProviderImpl(token, chatID)
}

// selectHermesProviderImpl is the real entry point.
//
// Indirected so a test can assert the provider menu actually routes
// provider:hermes here, without starting a device login against the live Nous
// portal. The button existing and being handled are separate facts, and only the
// first was covered.
var selectHermesProviderImpl = func(token string, chatID int64) {
	if hermesauth.SignedIn() {
		// No flow id, because there is no in-flight login to attach the activation
		// to. The profile is written directly instead.
		activateHermesProvider(token, chatID, "")
		return
	}
	startHermesLogin(token, chatID)
}

// startHermesLogin begins a Hermes device login whether or not a credential
// exists. Reachable only from an explicit "Sign in again"; see startMinimaxLogin.
func startHermesLogin(token string, chatID int64) {
	// Captured before the flow starts; see handleHermesLogin.
	activeAtStart := defaultState.provider()
	flow, err := hermesAuthMgr.Start(context.Background(), "nous")
	if err != nil {
		logger.Warn("start Hermes sign-in: " + err.Error())
		send(token, chatID, "I could not start the Hermes sign-in. Try again from Provider.")
		return
	}
	// activate: true, because reaching Hermes from the provider menu is a request
	// to use it. A typed /hermes-status is a request to look, not to switch.
	trackHermesFlow(flow.ID, chatID, true, activeAtStart)
	keyboard, err := flow.InlineKeyboardJSON()
	if err != nil {
		logger.Warn("start Hermes sign-in: " + err.Error())
		send(token, chatID, "I could not start the Hermes sign-in. Try again from Provider.")
		return
	}
	var markup map[string]any
	if json.Unmarshal(keyboard, &markup) != nil {
		send(token, chatID, "I could not start the Hermes sign-in. Try again from Provider.")
		return
	}
	sendHTML(token, chatID,
		"Sign in to Nous Portal to use Hermes. Open the link, approve the code, and I will switch to Hermes on my own, no need to press Check.\n\n"+flow.ResultMessage(),
		markup)
}

// selectXaiProvider is the xAI entry point, mirroring selectCodexProvider.
//
// A stored credential switches provider immediately; otherwise a device login
// starts. Reaching xAI from the provider menu asks to use it, so the flow is
// tracked with activate set and the completion callback switches provider on its
// own once the code is approved.
func selectXaiProvider(token string, chatID int64) { xaiEntryPoint(token, chatID) }

// xaiEntryPoint is the real xAI entry point, indirected so a test can assert the
// provider menu routes provider:xai here without starting a device login against
// the live xAI issuer.
var xaiEntryPoint = func(token string, chatID int64) {
	if xaiauth.SignedIn() {
		activateXaiProvider(token, chatID, "")
		return
	}
	startXaiLogin(token, chatID)
}

// startXaiLogin begins an xAI device login whether or not a credential exists.
// Reachable only from an explicit "Sign in again"; see startMinimaxLogin.
func startXaiLogin(token string, chatID int64) {
	// Captured before the flow starts; see handleHermesLogin.
	activeAtStart := defaultState.provider()
	flow, err := xaiLogin().Start(context.Background())
	if err != nil {
		logger.Warn("start xAI sign-in: " + err.Error())
		send(token, chatID, "I could not start the xAI sign-in. Try again from Provider.")
		return
	}
	snapshot := flow.Snapshot()
	trackXaiFlow(snapshot.ID, chatID, true, activeAtStart)
	sendHTML(token, chatID,
		"Sign in to xAI to use Grok. Open the link, approve the code, and I will switch to xAI on my own, no need to press Check.\n\n"+
			"🔐 xAI sign-in\n\n1. Open: "+snapshot.VerificationURL+"\n2. Enter code: <code>"+snapshot.UserCode+"</code>\n3. Approve in the browser, then I will switch to it on my own",
		xaiLoginKeyboard(flow))
}

func xaiLoginKeyboard(flow *oauthdevice.Flow) map[string]any {
	snapshot := flow.Snapshot()
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Open sign-in page", "url": snapshot.VerificationURL}},
		{{"text": "✗ Cancel", "callback_data": "xai:cancel:" + snapshot.ID}},
	}}
}

// activateXaiProvider saves the xAI profile and makes it active.
func activateXaiProvider(token string, chatID int64, flowID string) {
	model := xaiModelForAccount(flowID)
	model, err := guardModel("xai", model)
	if err != nil {
		logger.Warn("xAI activate: " + err.Error())
		logger.Warn("xAI switch: " + err.Error())
		send(token, chatID, switchFailureText("xAI", err))
		return
	}
	// The profile URL is for display: agent.go resolves the credential per run and
	// uses its own base URL, which is the same host.
	profile := config.ProviderProfile{
		URL:             llm.XaiBaseURL,
		Model:           model,
		ContextLimit:    llm.XaiContextWindow(model),
		MaxOutputTokens: llm.XaiMaxOutputTokens,
		Subscription:    llm.XAISubscription,
	}
	if err := defaultState.setProviderProfile("xai", profile); err != nil {
		logger.Warn("xAI switch: " + err.Error())
		send(token, chatID, switchFailureText("xAI", err))
		return
	}
	if err := defaultState.setProvider("xai"); err != nil {
		logger.Warn("xAI switch: " + err.Error())
		send(token, chatID, switchFailureText("xAI", err))
		return
	}
	send(token, chatID, "✅ Signed in to xAI/Grok, using model "+model+". Say something to try it.")
}

// xaiModelForAccount picks the model to activate.
//
// Reuses the active model only when it is one the Grok endpoint is known to
// serve, so a model left over from another provider cannot produce a profile the
// endpoint rejects. Same rule as the Codex and Hermes paths.
// xaiModelForAccount returns the model to activate the provider with.
//
// It used to return (flowID, model) and every caller destructured it as
// (model, _), so activation wrote the login flow id — an id of the shape
// "minimax-1790571540-1" — into the provider profile. That value then went
// out as the model id, into the model-identity block, and into the pricing
// lookup, which reported model_not_found and priced nothing. One value
// means the mistake cannot be made again.
func xaiModelForAccount(flowID string) string { return configuredSubscriptionModel("xai") }

// selectMinimaxProvider is the MiniMax entry point, mirroring the other
// subscription providers.
//
// A stored credential switches provider immediately; otherwise a device login
// starts. Reaching MiniMax from the provider menu asks to use it, so the flow is
// tracked with activate set and the completion callback switches provider on its
// own once the code is approved.
func selectMinimaxProvider(token string, chatID int64) {
	minimaxEntryPoint(token, chatID)
}

// minimaxEntryPoint is the real entry point, indirected so a test can assert the
// provider menu routes provider:minimax here without starting a device login
// against the live service.
var minimaxEntryPoint = func(token string, chatID int64) {
	signedIn := minimaxauth.SignedIn(minimaxauth.RegionGlobal)
	// Which branch this took was unobservable, and a wrong branch here leaves the
	// active provider pointing somewhere else while the menu says otherwise.
	logger.Info("minimax entry: signed_in=" + strconv.FormatBool(signedIn) +
		" active_before=" + defaultState.provider())
	if signedIn {
		activateMinimaxProvider(token, chatID, "")
		return
	}
	startMinimaxLogin(token, chatID)
}

// startMinimaxLogin begins a device login, whether or not a credential exists.
//
// It is reachable only from an explicit request. "Sign in again" and "Switch to"
// both arrived here, so tapping either one while a credential was stored took the
// activate branch and silently re-activated instead of re-authenticating, and
// removing the provider did not help because removal clears the profile while the
// credential lives in the encrypted store. Re-authentication was therefore
// unreachable by any route.
func startMinimaxLogin(token string, chatID int64) {
	// Captured before the flow starts; see handleHermesLogin.
	activeAtStart := defaultState.provider()
	flow, err := minimaxLogin.Start(context.Background())
	if err != nil {
		logger.Warn("start MiniMax sign-in: " + err.Error())
		send(token, chatID, "I could not start the MiniMax sign-in. Try again from Provider.")
		return
	}
	snapshot := flow.Snapshot()
	trackMinimaxFlow(snapshot.ID, chatID, true, activeAtStart)
	sendHTML(token, chatID,
		"Sign in to MiniMax to use it. Open the link, enter the code, approve, and I will switch to MiniMax on my own, no need to press Check.\n\n"+
			"🔐 MiniMax sign-in\n\n1. Open: "+snapshot.VerificationURL+"\n2. Enter code: <code>"+snapshot.UserCode+"</code>\n3. Approve in the browser, then I will switch to it on my own",
		map[string]any{"inline_keyboard": [][]map[string]string{
			{{"text": "Open sign-in page", "url": snapshot.VerificationURL}},
			{{"text": "✗ Cancel", "callback_data": "minimax:cancel:" + snapshot.ID}},
		}})
}

// activateMinimaxProvider saves the MiniMax profile and makes it active.
func activateMinimaxProvider(token string, chatID int64, flowID string) {
	model := minimaxModelForAccount(flowID)
	model, err := guardModel("minimax", model)
	if err != nil {
		logger.Warn("MiniMax activate: " + err.Error())
		logger.Warn("MiniMax switch: " + err.Error())
		send(token, chatID, switchFailureText("MiniMax", err))
		return
	}
	// The profile URL is for display: agent.go resolves the credential per run and
	// uses its own base URL, which is the same host.
	profile := config.ProviderProfile{
		URL:             llm.MiniMaxBaseURL,
		Model:           model,
		MaxOutputTokens: 8192,
		Subscription:    llm.MiniMaxSubscription,
	}
	if err := defaultState.setProviderProfile("minimax", profile); err != nil {
		logger.Warn("minimax activate: profile save failed: " + err.Error())
		logger.Warn("MiniMax switch: " + err.Error())
		send(token, chatID, switchFailureText("MiniMax", err))
		return
	}
	if err := defaultState.setProvider("minimax"); err != nil {
		logger.Warn("minimax activate: provider set failed: " + err.Error())
		logger.Warn("MiniMax switch: " + err.Error())
		send(token, chatID, switchFailureText("MiniMax", err))
		return
	}
	logger.Info("minimax activate: provider=" + defaultState.provider() + " model=" + model)
	send(token, chatID, "✅ Signed in to MiniMax, using model "+model+". Say something to try it.")
}

// deepseekCallbackBase is the redirect_uri sent at auth_init. It names the
// Mini App's own loopback listener, which does not serve /oauth/callback yet:
// until it does, the operator copies the code from the browser address bar and
// pastes it here. When the handler lands, this same URI starts completing
// automatically with no re-login, because the platform binds exactly this
// string at both initialization and exchange.
const deepseekCallbackBase = "http://127.0.0.1:8787"

// deepseekFlowOwner records which chat started a login and what it wanted.
// The flow itself — verifier, state, authorize id — must survive the round
// trip between "open this URL" and the pasted code, and no polling manager
// holds it the way the device flows do, so it lives here rather than in the
// shared provider draft, which has no field for it. The owner fields are the
// shared flowOwner; only the flow pointer is DeepSeek's own.
type deepseekFlowOwner struct {
	flowOwner
	flow *deepseekauth.Flow
}

// deepseekFlows is DeepSeek's slice of the shared flow registry, keyed by
// chat: one paste-back login per chat at a time.
var deepseekFlows = &flowRegistry[deepseekFlowOwner]{}

func trackDeepSeekFlow(chatID int64, owner deepseekFlowOwner) {
	deepseekFlows.track(chatKey(chatID), owner)
}

func deepseekFlowOwnerOf(chatID int64) (deepseekFlowOwner, bool) {
	return deepseekFlows.ownerOf(chatKey(chatID))
}

func clearDeepSeekFlow(chatID int64) { deepseekFlows.clear(chatKey(chatID)) }

// deepseekNotify posts a DeepSeek outcome to a chat. Indirected so a test can
// observe that the user was actually told, which is the requirement rather
// than only that some internal flag flipped. Every user-visible message on
// the DeepSeek paths goes through here — the start instructions, the code
// acceptance, the errors and the cancel confirmation — so no branch is
// testable only by inspection.
var deepseekNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// deepseekExchange trades a pasted code for the grant. Indirected so the
// paste-back stage is provable without reaching the live platform; the trade
// itself is covered in the auth package.
var deepseekExchange = func(ctx context.Context, flow *deepseekauth.Flow, code string) error {
	return deepseekauth.NewManager(deepseekauth.Endpoints{}).Exchange(ctx, flow, code)
}

// selectDeepSeekProvider is the DeepSeek entry point, mirroring the other
// subscription providers.
//
// A stored credential switches provider immediately; otherwise a browser
// login starts. Reaching DeepSeek from the provider menu asks to use it, so
// the flow is tracked with activate set and the pasted code switches provider
// on its own once exchanged.
func selectDeepSeekProvider(token string, chatID int64) {
	deepseekEntryPoint(token, chatID)
}

// deepseekEntryPoint is the real entry point, indirected so a test can assert
// the provider menu routes provider:deepseek here without starting a browser
// login against the live platform.
var deepseekEntryPoint = func(token string, chatID int64) {
	signedIn := deepseekauth.SignedIn()
	logger.Info("deepseek entry: signed_in=" + strconv.FormatBool(signedIn) +
		" active_before=" + defaultState.provider())
	if signedIn {
		activateDeepSeekProvider(token, chatID)
		return
	}
	startDeepSeekLogin(token, chatID)
}

// deepseekStartLoginFlow opens the browser attempt. Indirected so the entry
// path is provable without reaching the live platform; the attempt itself is
// covered in the auth package.
var deepseekStartLoginFlow = func(ctx context.Context, callbackBase, loginSource string) (*deepseekauth.Flow, error) {
	return deepseekauth.NewManager(deepseekauth.Endpoints{}).Start(ctx, callbackBase, loginSource)
}

// startDeepSeekLogin begins a browser login, whether or not a credential
// exists. Reachable only from an explicit request, for the reason
// startMinimaxLogin's comment gives: silently re-activating on "sign in
// again" would make re-authentication unreachable.
// The three paste-back subscription providers (DeepSeek, Gemini, Claude)
// share one activation shape and one login-start shape. The specs below
// carry what differs: the profile each provider writes, the model it
// reuses, the notify target a test can swap, and the login instructions.
// The named wrappers keep their old signatures so call sites and tests
// read exactly as before.

// subscriptionActivation activates a subscription provider: pick the model
// the account serves, guard it, save the profile, switch the provider.
type subscriptionActivation struct {
	providerID string
	label      string
	modelFor   func() string
	profile    func(model string) config.ProviderProfile
	notify     func(token string, chatID int64, text string, kb map[string]any)
}

func (a subscriptionActivation) activate(token string, chatID int64) {
	model, err := guardModel(a.providerID, a.modelFor())
	if err != nil {
		logger.Warn(a.label + " activate: " + err.Error())
		a.notify(token, chatID, switchFailureText(a.label, err), nil)
		return
	}
	if err := defaultState.setProviderProfile(a.providerID, a.profile(model)); err != nil {
		logger.Warn(a.providerID + " activate: profile save failed: " + err.Error())
		a.notify(token, chatID, switchFailureText(a.label, err), nil)
		return
	}
	if err := defaultState.setProvider(a.providerID); err != nil {
		logger.Warn(a.providerID + " activate: provider set failed: " + err.Error())
		a.notify(token, chatID, switchFailureText(a.label, err), nil)
		return
	}
	logger.Info(a.providerID + " activate: provider=" + defaultState.provider() + " model=" + model)
	a.notify(token, chatID, "✅ Signed in, using model "+model+". Say something to try it.", nil)
}

// activateQuiet is the activation without the announcement, for the login
// path that must switch the provider while the account is still being
// verified. The caller owns the wording that follows.
func (a subscriptionActivation) activateQuiet() (string, error) {
	model, err := guardModel(a.providerID, a.modelFor())
	if err != nil {
		logger.Warn(a.label + " activate: " + err.Error())
		return "", err
	}
	if err := defaultState.setProviderProfile(a.providerID, a.profile(model)); err != nil {
		logger.Warn(a.providerID + " activate: profile save failed: " + err.Error())
		return "", err
	}
	if err := defaultState.setProvider(a.providerID); err != nil {
		logger.Warn(a.providerID + " activate: provider set failed: " + err.Error())
		return "", err
	}
	logger.Info(a.providerID + " activate: provider=" + defaultState.provider() + " model=" + model)
	return model, nil
}

// pasteBackStart begins a browser login whose operator pastes a code back.
type pasteBackStart struct {
	providerID string
	label      string
	// draftID is what lands in pendingProvider: the subscription marker
	// the code-stage dispatch matches on.
	draftID string
	notify  func(token string, chatID int64, text string, kb map[string]any)
	start   func() (flow any, authorizeURL string, err error)
	track   func(chatID int64, activeAtStart string, flow any)
	// instructions builds the paste-back message around the authorize URL.
	instructions func(authorizeURL string) string
}

func (s pasteBackStart) begin(token string, chatID int64) {
	activeAtStart := defaultState.provider()
	flow, url, err := s.start()
	if err != nil {
		logger.Warn("start sign-in: " + err.Error())
		s.notify(token, chatID, "I could not start the "+s.label+" sign-in. Try again from Provider.", nil)
		return
	}
	s.track(chatID, activeAtStart, flow)
	pendingProvider.Store(chatID, providerDraft{ID: s.draftID, Stage: "code"})
	s.notify(token, chatID, s.instructions(url), map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "Open sign-in page", "url": url}},
	}})
}

var deepseekActivation = subscriptionActivation{
	providerID: "deepseek",
	label:      "DeepSeek",
	modelFor:   deepseekModelForAccount,
	profile: func(model string) config.ProviderProfile {
		// The profile URL is for display: the call sites resolve the
		// credential per run and use their own base URL, which is the
		// same host.
		return config.ProviderProfile{
			URL:             llm.DeepSeekBaseURL,
			Model:           model,
			MaxOutputTokens: 8192,
			Subscription:    llm.DeepSeekSubscription,
		}
	},
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		deepseekNotify(token, chatID, text, kb)
	},
}

var geminiActivation = subscriptionActivation{
	providerID: "gemini",
	label:      "Gemini",
	modelFor:   geminiModelForAccount,
	profile: func(model string) config.ProviderProfile {
		return config.ProviderProfile{
			URL:             llm.CodeAssistBaseURL,
			Model:           model,
			MaxOutputTokens: 8192,
			Subscription:    llm.GeminiSubscription,
		}
	},
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		geminiNotify(token, chatID, text, kb)
	},
}

var claudeActivation = subscriptionActivation{
	providerID: "claude",
	label:      "Claude",
	modelFor:   claudeModelForAccount,
	profile: func(model string) config.ProviderProfile {
		return config.ProviderProfile{
			URL:             llm.ClaudeBaseURL,
			Model:           model,
			MaxOutputTokens: 8192,
			PromptCacheMode: "explicit",
			Subscription:    llm.ClaudeSubscription,
		}
	},
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		claudeNotify(token, chatID, text, kb)
	},
}

var deepseekLogin = pasteBackStart{
	providerID: "deepseek",
	label:      "Deepseek",
	draftID:    llm.DeepSeekSubscription,
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		deepseekNotify(token, chatID, text, kb)
	},
	start: func() (any, string, error) {
		flow, err := deepseekStartLoginFlow(context.Background(), deepseekCallbackBase, "desktop")
		if err != nil {
			return nil, "", err
		}
		return flow, flow.AuthorizeURL, nil
	},
	track: func(chatID int64, activeAtStart string, f any) {
		trackDeepSeekFlow(chatID, deepseekFlowOwner{
			flowOwner: flowOwner{chatID: chatID, activate: true, activeAtStart: activeAtStart},
			flow:      f.(*deepseekauth.Flow),
		})
	},
	instructions: func(url string) string {
		return "Sign in to DeepSeek to use it. Open the link, approve, then paste the code from the browser address bar back here, or type cancel.\n\n" +
			"🔐 DeepSeek sign-in\n\n1. Open: " + url + "\n2. Approve, then copy the <code>code</code> value from the address bar\n3. Paste it here and I will switch to it on my own"
	},
}

var geminiLogin = pasteBackStart{
	providerID: "gemini",
	label:      "Gemini",
	draftID:    llm.GeminiSubscription,
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		geminiNotify(token, chatID, text, kb)
	},
	start: func() (any, string, error) {
		flow, err := geminiauth.Start()
		if err != nil {
			return nil, "", err
		}
		return flow, flow.AuthorizeURL, nil
	},
	track: func(chatID int64, activeAtStart string, f any) {
		trackGeminiFlow(chatID, geminiFlowOwner{
			flowOwner: flowOwner{chatID: chatID, activate: true, activeAtStart: activeAtStart},
			flow:      f.(*geminiauth.Flow),
		})
	},
	instructions: func(url string) string {
		return "Sign in to Google to use Gemini. Open the link, approve, then paste the whole address from the browser address bar back here, or type cancel. Even if the browser says it cannot connect, that page address still carries what I need.\n\n" +
			"🔐 Gemini sign-in\n\n1. Open: " + url + "\n2. Approve, then copy the whole address from the address bar\n3. Paste it here and I will switch to it on my own"
	},
}

var claudeLogin = pasteBackStart{
	providerID: "claude",
	label:      "Claude",
	draftID:    llm.ClaudeSubscription,
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		claudeNotify(token, chatID, text, kb)
	},
	start: func() (any, string, error) {
		flow, err := claudeStartLoginFlow()
		if err != nil {
			return nil, "", err
		}
		return flow, flow.AuthorizeURL, nil
	},
	track: func(chatID int64, activeAtStart string, f any) {
		trackClaudeFlow(chatID, claudeFlowOwner{
			flowOwner: flowOwner{chatID: chatID, activate: true, activeAtStart: activeAtStart},
			flow:      f.(*claudeauth.Flow),
		})
	},
	instructions: func(url string) string {
		return "Sign in to Claude to use it. Open the link, approve with your Pro/Max account, then paste the code back here, or type cancel.\n\n" +
			"🔐 Claude sign-in\n\n1. Open: " + url + "\n2. Approve, then copy the code shown (it may look like <code>code#state</code>)\n3. Paste it here and I will switch to it on my own"
	},
}

func startDeepSeekLogin(token string, chatID int64) {
	deepseekLogin.begin(token, chatID)
}

// activateDeepSeekProvider saves the DeepSeek profile and makes it active.
//
// The model is always chosen, never inherited: a model left over from another
// provider cannot produce a profile the endpoint rejects, and guardModel is
// what enforces that rather than trust.
// deepseekModelForAccount picks the model to activate.
//
// Reuses the active model only when it is one the subscription serves, so a
// model left over from another provider cannot produce a profile the endpoint
// rejects. Same rule as every other activation path: the model follows the
// provider from one source of truth, never pinned by whichever provider was
// active before.
func deepseekModelForAccount() string { return configuredSubscriptionModel(llm.DeepSeekSubscription) }

func activateDeepSeekProvider(token string, chatID int64) {
	deepseekActivation.activate(token, chatID)
}

// selectGeminiProvider is the Gemini entry point, mirroring the other
// subscription providers.
//
// A stored credential switches provider immediately; otherwise a browser
// login starts. Reaching Gemini from the provider menu asks to use it, so a
// completed paste switches provider on its own.
func selectGeminiProvider(token string, chatID int64) {
	geminiEntryPoint(token, chatID)
}

// geminiEntryPoint is the real entry point, indirected so a test can assert
// the provider menu routes provider:gemini here without starting a login.
var geminiEntryPoint = func(token string, chatID int64) {
	signedIn := geminiauth.SignedIn()
	logger.Info("gemini entry: signed_in=" + strconv.FormatBool(signedIn) +
		" active_before=" + defaultState.provider())
	if signedIn {
		activateGeminiProvider(token, chatID)
		return
	}
	startGeminiLogin(token, chatID)
}

// startGeminiLogin begins a browser login. There is no localhost listener to
// catch the redirect, so the operator pastes the callback URL back and the
// code stage exchanges it. Reachable from provider:gemini when signed out and
// from the explicit "Sign in again" route.
func startGeminiLogin(token string, chatID int64) {
	geminiLogin.begin(token, chatID)
}

// geminiModelForAccount picks the model to activate.
//
// Reuses the active model only when it is one the subscription serves, so a
// model left over from another provider cannot produce a profile the endpoint
// rejects.
func geminiModelForAccount() string { return configuredSubscriptionModel(llm.GeminiSubscription) }

// activateGeminiProvider saves the Gemini profile and makes it active.
func activateGeminiProvider(token string, chatID int64) {
	model, err := activateGeminiProviderQuiet()
	if err != nil {
		logger.Warn("gemini switch: " + err.Error())
		geminiNotify(token, chatID, switchFailureText("Gemini", err), nil)
		return
	}
	geminiNotify(token, chatID, "✅ Signed in to Gemini, using model "+model+". Say something to try it.", nil)
}

// activateGeminiProviderQuiet switches to Gemini without announcing that it
// is ready. Used by the login when Google still wants the account verified:
// the provider must be active for the next task, but "activated, send a task"
// would be a promise the account cannot keep yet.
func activateGeminiProviderQuiet() (string, error) {
	return geminiActivation.activateQuiet()
}

// geminiFlowOwner records which chat started a login and what it wanted.
// The owner fields are the shared flowOwner; the flow pointer carries the
// verifier and authorize id across the paste-back.
type geminiFlowOwner struct {
	flowOwner
	flow *geminiauth.Flow
}

// geminiFlows is Gemini's slice of the shared flow registry, keyed by chat:
// one paste-back login per chat at a time.
var geminiFlows = &flowRegistry[geminiFlowOwner]{}

func trackGeminiFlow(chatID int64, owner geminiFlowOwner) {
	geminiFlows.track(chatKey(chatID), owner)
}

func geminiFlowOwnerOf(chatID int64) (geminiFlowOwner, bool) {
	return geminiFlows.ownerOf(chatKey(chatID))
}

func clearGeminiFlow(chatID int64) { geminiFlows.clear(chatKey(chatID)) }

// geminiExchange trades a pasted code for the grant. Indirected so a test can
// assert the paste-back path without reaching Google.
var geminiExchange = func(ctx context.Context, flow *geminiauth.Flow, code string) error {
	return geminiauth.NewManager().Exchange(ctx, flow, code)
}

// geminiAccountCheck runs the post-exchange account probe. Indirected so a
// test can assert the second step without reaching Google.
var geminiAccountCheck = func(ctx context.Context) (*llm.CodeAssistValidationError, error) {
	return llm.ProbeCodeAssistAccount(ctx, geminiauth.NewTokenSource())
}

// geminiNotify posts a Gemini outcome to a chat. Indirected so a test can
// assert the user was actually told.
var geminiNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// geminiVerificationText is Google's second step. The sign-in grant is
// already valid; the account itself must be verified before Code Assist will
// serve a request, so the flow says so instead of claiming it is ready.
func geminiVerificationText(validation *llm.CodeAssistValidationError) string {
	label := strings.TrimSpace(validation.LinkText)
	if label == "" {
		label = "Verify your account"
	}
	return "<b>Step 2 of 2: " + html.EscapeString(label) + "</b>\n" +
		html.EscapeString(validation.URL) + "\n\n" +
		"Finish the check in the browser, then press \"I've verified\"."
}

// geminiVerificationKeyboard offers the link and the check. The link is
// already https-only from the parser, so it is safe as a URL button.
func geminiVerificationKeyboard(link string) map[string]any {
	rows := [][]map[string]string{}
	if strings.TrimSpace(link) != "" {
		rows = append(rows, []map[string]string{{"text": "Verify account", "url": link}})
	}
	rows = append(rows, []map[string]string{{"text": "I've verified", "callback_data": "gemini:verified"}})
	return map[string]any{"inline_keyboard": rows}
}

// checkGeminiAccount re-runs the account probe after the operator completes
// Google's verification. The grant is already stored; verification attaches
// to the account, so nothing is re-exchanged.
func checkGeminiAccount(token string, chatID int64) {
	validation, err := geminiAccountCheck(context.Background())
	if err != nil {
		logger.Warn("gemini account check failed: " + err.Error())
		geminiNotify(token, chatID, "I could not check the Gemini account just now. Try the button again in a moment.", nil)
		return
	}
	if validation != nil {
		geminiNotify(token, chatID,
			"Google still wants this account checked before Gemini will answer.\n\n"+geminiVerificationText(validation),
			geminiVerificationKeyboard(validation.URL))
		return
	}
	geminiNotify(token, chatID, "✅ Gemini is ready to use.", nil)
}

// pasteCodeStage is one provider's paste-back code stage on the shared
// shape: cancel, no live flow, exchange, cleanup, then activation or the
// not-active wording. The specs carry what differs between the three
// paste-back providers (DeepSeek, Gemini, Claude): the flow registry, the
// notify target a test can swap, how the pasted text becomes a code, the
// provider-specific exchange errors, and Gemini's account probe between
// the exchange and the activation.
type pasteCodeStage struct {
	label  string
	logID  string
	notify func(token string, chatID int64, text string, kb map[string]any)
	// ownerOf reports whether a live flow waits in this chat: an owner
	// whose flow is non-nil.
	ownerOf func(chatID int64) (flowOwner, bool)
	clear   func(chatID int64)
	// exchange trades the pasted text for the grant. It resolves its own
	// flow, so the spec stays free of the typed owner.
	exchange func(ctx context.Context, chatID int64, text string) error
	// exchangeError, when set, maps an exchange failure to a fully-worded
	// message; returning "" falls through to the generic wording.
	exchangeError func(err error) string
	// probe, when set, runs after the exchange lands and before
	// activation. Returning true means it handled the turn; a probe its
	// own check skipped returns false, which is not a failure.
	probe    func(token string, chatID int64, owner flowOwner) bool
	activate func(token string, chatID int64)
}

// handle serves one code-stage text. Returns true always: a code-stage text
// is consumed here.
func (s pasteCodeStage) handle(token string, chatID int64, text string) bool {
	if strings.EqualFold(strings.TrimSpace(text), "cancel") {
		pendingProvider.Delete(chatID)
		s.clear(chatID)
		s.notify(token, chatID, s.label+" sign-in cancelled. Nothing was saved.", nil)
		return true
	}
	owner, ok := s.ownerOf(chatID)
	if !ok {
		pendingProvider.Delete(chatID)
		s.notify(token, chatID, "No "+s.label+" sign-in is waiting for a code. Start one from Provider first.", nil)
		return true
	}
	if err := s.exchange(context.Background(), chatID, text); err != nil {
		pendingProvider.Delete(chatID)
		s.clear(chatID)
		logger.Warn(s.logID + " exchange failed: " + err.Error())
		if s.exchangeError != nil {
			if msg := s.exchangeError(err); msg != "" {
				s.notify(token, chatID, msg, nil)
				return true
			}
		}
		s.notify(token, chatID, "\u274c That "+s.label+" sign-in did not work. Nothing was saved. Start again from Provider.", nil)
		return true
	}
	pendingProvider.Delete(chatID)
	s.clear(chatID)
	if s.probe != nil && s.probe(token, chatID, owner) {
		return true
	}
	if flowActivationStillWanted(s.label, owner.activate, owner.activeAtStart) {
		s.activate(token, chatID)
		return true
	}
	s.notify(token, chatID, "\u2705 Signed in to "+s.label+".\n\n"+
		flowNotActiveReason(s.label, owner.activate), nil)
	return true
}

// expiredPasteNotice is the shared wording for an authorization window
// that closed before its code was spent.
const expiredPasteNotice = "\u274c That sign-in link expired before the code was used. Start again from Provider."

// deepseekPasteStage is the DeepSeek slice of the shared code stage. The
// pasted text may be a bare code or a full callback URL, so ExtractCode
// picks the code out of either.
var deepseekPasteStage = pasteCodeStage{
	label: "DeepSeek",
	logID: "deepseek",
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		deepseekNotify(token, chatID, text, kb)
	},
	ownerOf: func(chatID int64) (flowOwner, bool) {
		owner, ok := deepseekFlowOwnerOf(chatID)
		return owner.flowOwner, ok && owner.flow != nil
	},
	clear: clearDeepSeekFlow,
	exchange: func(ctx context.Context, chatID int64, text string) error {
		owner, _ := deepseekFlowOwnerOf(chatID)
		return deepseekExchange(ctx, owner.flow, deepseekauth.ExtractCode(text))
	},
	exchangeError: func(err error) string {
		if deepseekauth.ErrorCode(err) == deepseekauth.CodeExpired {
			return expiredPasteNotice
		}
		return ""
	},
	activate: activateDeepSeekProvider,
}

// handleDeepSeekCodeStage exchanges the pasted code or callback URL for the
// grant. Commands routes the DeepSeek draft's code stage here.
func handleDeepSeekCodeStage(token string, chatID int64, text string) bool {
	return deepseekPasteStage.handle(token, chatID, text)
}

// geminiPasteStage is the Gemini slice of the shared code stage, with the
// account probe between the exchange and the activation.
var geminiPasteStage = pasteCodeStage{
	label: "Gemini",
	logID: "gemini",
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		geminiNotify(token, chatID, text, kb)
	},
	ownerOf: func(chatID int64) (flowOwner, bool) {
		owner, ok := geminiFlowOwnerOf(chatID)
		return owner.flowOwner, ok && owner.flow != nil
	},
	clear: clearGeminiFlow,
	exchange: func(ctx context.Context, chatID int64, text string) error {
		owner, _ := geminiFlowOwnerOf(chatID)
		return geminiExchange(ctx, owner.flow, text)
	},
	probe:    geminiVerificationStage,
	activate: activateGeminiProvider,
}

// geminiVerificationStage is Gemini's probe between the exchange and the
// activation: Google sometimes asks for account verification after the
// OAuth grant is issued. The grant is real, but Code Assist refuses to
// serve until that second step is done. A probe failure is not fatal to
// the login; the first request will surface the same requirement through
// the typed 403. Returning true means the turn was handled here.
func geminiVerificationStage(token string, chatID int64, owner flowOwner) bool {
	activationWanted := flowActivationStillWanted("Gemini", owner.activate, owner.activeAtStart)
	validation, checkErr := geminiAccountCheck(context.Background())
	if checkErr != nil {
		logger.Warn("gemini account check skipped: " + checkErr.Error())
		return false
	}
	if validation == nil {
		return false
	}
	note := ""
	if activationWanted {
		if _, err := activateGeminiProviderQuiet(); err != nil {
			logger.Warn("gemini switch: " + err.Error())
			geminiNotify(token, chatID, switchFailureText("Gemini", err), nil)
			return true
		}
	} else {
		note = "\n\n" + flowNotActiveReason("Gemini", owner.activate)
	}
	geminiNotify(token, chatID,
		"\u2705 Google sign-in complete. One more step before Gemini can answer.\n\n"+
			geminiVerificationText(validation)+note,
		geminiVerificationKeyboard(validation.URL))
	return true
}

// handleGeminiCodeStage exchanges a pasted callback URL or bare code for the
// grant. It mirrors the DeepSeek paste-back: the text belongs to the flow
// waiting for this chat, never to a flow from another chat.
func handleGeminiCodeStage(token string, chatID int64, text string) bool {
	return geminiPasteStage.handle(token, chatID, text)
}

// buddyManagerFor returns the credential manager for a product. The two
// regions are separate account systems; sharing one manager would read one
// region's credential for the other's host.
func buddyManagerFor(product buddyauth.Product) *buddyauth.Manager {
	if product.ID == "workbuddy" {
		return buddyauth.NewWorkBuddyManager()
	}
	return buddyauth.NewManager()
}

// selectBuddyProvider is the CodeBuddy/WorkBuddy entry point.
//
// A stored credential switches provider immediately; otherwise a browser
// login starts. Reaching either product from the provider menu asks to use
// it, so the flow is tracked with activate set and the background poll
// switches provider on its own once the approval lands.
func selectBuddyProvider(token string, chatID int64, product buddyauth.Product) {
	buddyEntryPoint(token, chatID, product)
}

// buddyEntryPoint is the real entry point, indirected so a test can assert
// the provider menu routes here without starting a login against the live
// service.
var buddyEntryPoint = func(token string, chatID int64, product buddyauth.Product) {
	mgr := buddyManagerFor(product)
	signedIn := mgr.Authenticated()
	logger.Info(product.ID + " entry: signed_in=" + strconv.FormatBool(signedIn) +
		" active_before=" + defaultState.provider())
	if signedIn {
		activateBuddyProvider(token, chatID, product)
		return
	}
	startBuddyLogin(token, chatID, product)
}

// startBuddyLogin begins a browser login, whether or not a credential exists.
// Reachable from the product entry when signed out and from the explicit
// "Sign in again" route.
func startBuddyLogin(token string, chatID int64, product buddyauth.Product) {
	activeAtStart := defaultState.provider()
	mgr := buddyManagerFor(product)
	flow, err := buddyBeginLogin(mgr)
	if err != nil {
		logger.Warn("start sign-in: " + err.Error())
		buddyNotify(token, chatID, "I could not start that sign-in. Try again from Provider.", nil)
		return
	}
	snapshot := flow.Snapshot()
	trackBuddyFlow(snapshot.FlowID, chatID, true, activeAtStart, product.ID)
	go func() {
		if err := buddyPollLogin(mgr, flow); err != nil {
			deliverBuddyTerminal(token, snapshot.FlowID, false, err.Error())
			return
		}
		deliverBuddyTerminal(token, snapshot.FlowID, true, "")
	}()
	buddyNotify(token, chatID,
		"Sign in to "+product.ID+" to use it. Open the link, approve, and I will switch on my own, no need to press Check. The approval expires in 5 minutes.\n\n"+
			"🔐 "+product.ID+" sign-in\n\n1. Open: "+snapshot.AuthURL+"\n2. Approve in the browser, then I will switch to it on my own",
		map[string]any{"inline_keyboard": [][]map[string]string{
			{{"text": "Open sign-in page", "url": snapshot.AuthURL}},
		}})
}

// buddyModelForAccount picks the model to activate.
//
// Reuses the active model only when it is one the product serves, so a model
// left over from another provider cannot produce a profile the endpoint
// rejects.
func buddyModelForAccount() string { return configuredSubscriptionModel(llm.WorkBuddySubscription) }

// activateBuddyProvider saves the product profile and makes it active.
func activateBuddyProvider(token string, chatID int64, product buddyauth.Product) {
	model, err := guardModel(product.ID, buddyModelForAccount())
	if err != nil {
		logger.Warn(product.ID + " activate: " + err.Error())
		logger.Warn("provider switch: " + err.Error())
		buddyNotify(token, chatID, "Signed in, but I could not switch to it. Try Provider in the menu.", nil)
		return
	}
	profile := config.ProviderProfile{
		URL:             buddyAPIEndpoint(product),
		Model:           model,
		MaxOutputTokens: 8192,
		Subscription:    subscriptionMarkerFor(product.ID),
	}
	if err := defaultState.setProviderProfile(product.ID, profile); err != nil {
		logger.Warn(product.ID + " activate: profile save failed: " + err.Error())
		logger.Warn("provider switch: " + err.Error())
		buddyNotify(token, chatID, "Signed in, but I could not switch to it. Try Provider in the menu.", nil)
		return
	}
	if err := defaultState.setProvider(product.ID); err != nil {
		logger.Warn(product.ID + " activate: provider set failed: " + err.Error())
		logger.Warn("provider switch: " + err.Error())
		buddyNotify(token, chatID, "Signed in, but I could not switch to it. Try Provider in the menu.", nil)
		return
	}
	logger.Info(product.ID + " activate: provider=" + defaultState.provider() + " model=" + model)
	buddyNotify(token, chatID, "✅ Signed in, using model "+model+". Say something to try it.", nil)
}

// buddyAPIEndpoint is the chat surface, not the login surface. Saving the
// bare product domain writes a URL with no chat route: small requests 405
// while large streaming ones are stopped by the domain WAF with a 403 page.
func buddyAPIEndpoint(product buddyauth.Product) string {
	if product.ID == "workbuddy" {
		return llm.WorkBuddyBaseURL
	}
	return product.Endpoint
}

// claudeFlowOwner records which chat started a login and what it wanted.
// The owner fields are the shared flowOwner; the flow pointer carries the
// verifier across the paste-back.
type claudeFlowOwner struct {
	flowOwner
	flow *claudeauth.Flow
}

// claudeFlows is Claude's slice of the shared flow registry, keyed by chat:
// one paste-back login per chat at a time.
var claudeFlows = &flowRegistry[claudeFlowOwner]{}

func trackClaudeFlow(chatID int64, owner claudeFlowOwner) {
	claudeFlows.track(chatKey(chatID), owner)
}

func claudeFlowOwnerOf(chatID int64) (claudeFlowOwner, bool) {
	return claudeFlows.ownerOf(chatKey(chatID))
}

func clearClaudeFlow(chatID int64) { claudeFlows.clear(chatKey(chatID)) }

// claudeNotify posts a Claude outcome to a chat. Indirected so a test can
// intercept it; production sends through the bot token.
var claudeNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// claudeExchange trades a pasted code for the grant triple. Indirected so
// the paste-back stage is provable without reaching the live platform; the
// trade itself is covered in the auth package.
var claudeExchange = func(ctx context.Context, flow *claudeauth.Flow, pasted string) error {
	return claudeauth.NewManager(claudeauth.Endpoints{}).Exchange(ctx, flow, pasted)
}

// selectClaudeProvider is the Claude entry point, mirroring the other
// subscription providers.
//
// A stored credential switches provider immediately; otherwise a browser
// login starts. Reaching Claude from the provider menu asks to use it, so
// the flow is tracked with activate set and the pasted code switches
// provider on its own once exchanged.
func selectClaudeProvider(token string, chatID int64) {
	claudeEntryPoint(token, chatID)
}

// claudeEntryPoint is the real entry point, indirected so a test can assert
// the provider menu routes provider:claude here without starting a login.
var claudeEntryPoint = func(token string, chatID int64) {
	signedIn := claudeauth.SignedIn()
	logger.Info("claude entry: signed_in=" + strconv.FormatBool(signedIn) +
		" active_before=" + defaultState.provider())
	if signedIn {
		activateClaudeProvider(token, chatID)
		return
	}
	startClaudeLogin(token, chatID)
}

// claudeStartLoginFlow builds the browser attempt. Indirected so the entry
// path is provable without network; the URL is built locally and the
// attempt itself is covered in the auth package.
var claudeStartLoginFlow = func() (*claudeauth.Flow, error) {
	return claudeauth.NewManager(claudeauth.Endpoints{}).Start()
}

// startClaudeLogin begins a browser login, whether or not a credential
// exists. Reachable only from an explicit request: silently re-activating
// on "sign in again" would make re-authentication unreachable.
func startClaudeLogin(token string, chatID int64) {
	claudeLogin.begin(token, chatID)
}

// claudeModelForAccount picks the model to activate.
//
// Reuses the active model only when it is one the subscription serves, so a
// model left over from another provider cannot produce a profile the
// endpoint rejects. Same rule as every other activation path: the model
// follows the provider from one source of truth, never pinned by whichever
// provider was active before.
func claudeModelForAccount() string { return configuredSubscriptionModel(llm.ClaudeSubscription) }

func activateClaudeProvider(token string, chatID int64) {
	claudeActivation.activate(token, chatID)
}

// claudePasteStage is the Claude slice of the shared code stage, with the
// two Claude-specific exchange errors: a lapsed authorization window and a
// spent account grant.
var claudePasteStage = pasteCodeStage{
	label: "Claude",
	logID: "claude",
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		claudeNotify(token, chatID, text, kb)
	},
	ownerOf: func(chatID int64) (flowOwner, bool) {
		owner, ok := claudeFlowOwnerOf(chatID)
		return owner.flowOwner, ok && owner.flow != nil
	},
	clear: clearClaudeFlow,
	exchange: func(ctx context.Context, chatID int64, text string) error {
		owner, _ := claudeFlowOwnerOf(chatID)
		return claudeExchange(ctx, owner.flow, text)
	},
	exchangeError: func(err error) string {
		if claudeauth.ErrorCode(err) == claudeauth.CodeExpired {
			return expiredPasteNotice
		}
		if claudeauth.ReloginRequired(err) {
			return "\u274c That sign-in has run out and cannot be renewed. Sign in again from Provider."
		}
		return ""
	},
	activate: activateClaudeProvider,
}

// handleClaudeCodeStage serves the Claude paste-back: the text is an
// authorization code, not a task, and it belongs to the flow waiting for
// this chat. Returns true always: a code-stage text is consumed here.
func handleClaudeCodeStage(token string, chatID int64, text string) bool {
	return claudePasteStage.handle(token, chatID, text)
}

// minimaxModelForAccount picks the model to activate.
//
// Reuses the active model only when it is one the subscription serves, so a model
// left over from another provider cannot produce a profile the endpoint rejects.
// minimaxModelForAccount returns the model to activate the provider with.
//
// It used to return (flowID, model) and every caller destructured it as
// (model, _), so activation wrote the login flow id — an id of the shape
// "minimax-1790571540-1" — into the provider profile. That value then went
// out as the model id, into the model-identity block, and into the pricing
// lookup, which reported model_not_found and priced nothing. One value
// means the mistake cannot be made again.
func minimaxModelForAccount(flowID string) string { return configuredSubscriptionModel("minimax") }

func configuredSubscriptionModel(providerID string) string {
	if profile, ok := currentProfile(providerID); ok && strings.TrimSpace(profile.Model) != "" {
		return strings.TrimSpace(profile.Model)
	}
	current, _ := defaultState.values()
	if llm.IsSubscriptionModel(subscriptionMarkerFor(providerID), current) {
		return current
	}
	return ""
}

// guardModel refuses to activate a provider with no model.
//
// A profile with an empty model is not a degraded provider, it is an unusable
// one: the request goes out with no model id and the endpoint answers with
// something unrelated to the actual fault. One of these reached the store during
// development, so the write is refused here rather than trusted to every caller.
// It used to check only for an empty string, while the four activation paths
// treated it as the last thing standing between a bad model and a live profile.
// Nothing checked that the provider actually served the value, so a login flow
// id written by an activation bug survived and went out as the model id.
func guardModel(providerID, model string) (string, error) {
	if subscriptionMarkerFor(providerID) == "" {
		return "", fmt.Errorf("I do not know that provider")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return "", fmt.Errorf("pick a model for %s first, from the list under Model or by typing one in the Mini App", providerID)
	}
	if profile, ok := currentProfile(providerID); ok && strings.EqualFold(strings.TrimSpace(profile.Model), model) {
		return model, nil
	}
	if live := llm.SubscriptionModels(subscriptionMarkerFor(providerID)); len(live) > 0 && !llm.IsSubscriptionModel(subscriptionMarkerFor(providerID), model) {
		return "", fmt.Errorf("that model is not on the %s list; pick one under Model, or type it in the Mini App if it is right", providerID)
	}
	return model, nil
}

// selectClineProvider is the Cline Account entry point, mirroring the others.
//
// A stored credential switches provider immediately; otherwise a device login
// starts. Reaching Cline from the provider menu asks to use it, so the flow is
// tracked with activate set and the completion callback switches provider on its
// own once the code is approved.
func selectClineProvider(token string, chatID int64) {
	clineEntryPoint(token, chatID)
}

// selectOpenCodeProvider either activates a Zen profile that already has a key
// or starts the two-step onboarding that asks for one.
func selectOpenCodeProvider(token string, chatID int64) {
	openCodeEntryPoint(token, chatID)
}

// openCodeEntryPoint is indirected the same way clineEntryPoint is, so a test
// can assert the provider menu routes provider:opencode here without reaching for
// a live endpoint.
//
// The keyless branch is first-class rather than a fallback message: the origin
// knows a keyless grant (Bearer "public" on the /inference route) and the CLI
// itself runs that way with no account, so a new user reaches a live provider on
// one tap and onboarding stays a choice, not a toll. startOpenCodeOnboarding
// remains reachable from this same screen via "Add key".
var openCodeEntryPoint = func(token string, chatID int64) {
	if opencodeauth.SignedIn() {
		activateOpenCodeProvider(token, chatID, "")
		return
	}
	activateOpenCodePublicProvider(token, chatID, "")
}

// startOpenCodeOnboarding asks for a key and nothing else, reusing the shared
// provider onboarding state machine rather than a flow of its own.
//
// It starts at "key" rather than at "model". The base URL is filled in rather
// than prompted for: Zen has one documented root and asking the user for it
// invites a near-miss on the path, which fails as a 404 instead of as a wrong
// key. The model is the same argument one stage further along. Zen serves 84 of
// them, an id is not something a person invents, and a free-form prompt here
// puts the catalog question in the one place that cannot show the catalog. The
// picker under Model lists all of them and marks the active one, so this screen
// only has to establish that a credential exists.
func startOpenCodeOnboarding(token string, chatID int64) {
	pendingProvider.Store(chatID, openCodeDraft())
	send(token, chatID, "Send your OpenCode Zen key, or type cancel.\n\nThe free models keep working meanwhile. Pick your model under Model afterwards.")
}

// openCodeDraft is the onboarding state, split out so the stage it starts at can
// be asserted without a send. The stage is the whole behaviour: starting at
// "model" is what put a free-form model prompt in front of someone who was only
// here to paste a key.
func openCodeDraft() providerDraft {
	return providerDraft{
		ID:    llm.OpenCodeSubscription,
		URL:   llm.OpenCodeBaseURL,
		Stage: "key",
	}
}

// activateOpenCodeProvider saves the Zen profile and makes it active.
//
// Reached when a key is already stored, so the only thing left to settle is the
// model. A model carried over from another provider is not assumed to exist on
// Zen: the endpoint serves a fixed list and a wrong id is a hard 400, so an
// unknown one is replaced by the default rather than sent.
func activateOpenCodeProvider(token string, chatID int64, model string) {
	if model == "" {
		if profile, ok := currentProfile(llm.OpenCodeSubscription); ok {
			model = profile.Model
		}
	}
	model, err := guardModel(llm.OpenCodeSubscription, model)
	if err != nil {
		logger.Warn("OpenCode activate: " + err.Error())
		logger.Warn("OpenCode switch: " + err.Error())
		send(token, chatID, switchFailureText("OpenCode", err))
		return
	}
	profile := config.ProviderProfile{
		URL:          llm.OpenCodeBaseURL,
		Model:        model,
		Subscription: llm.OpenCodeSubscription,
	}
	if err := defaultState.setProviderProfile(llm.OpenCodeSubscription, profile); err != nil {
		logger.Warn("OpenCode switch: " + err.Error())
		send(token, chatID, switchFailureText("OpenCode", err))
		return
	}
	if err := defaultState.setProvider(llm.OpenCodeSubscription); err != nil {
		logger.Warn("OpenCode switch: " + err.Error())
		send(token, chatID, switchFailureText("OpenCode", err))
		return
	}
	send(token, chatID, "🌌 Using OpenCode Zen with model "+model+". Say something to try it.")
}

// activateOpenCodePublicProvider saves a keyless Zen profile on the public
// route and makes it active. The model must already be configured or chosen
// manually/live; no baked free-tier default is substituted.
func activateOpenCodePublicProvider(token string, chatID int64, model string) {
	if model == "" {
		if profile, ok := currentProfile(llm.OpenCodeSubscription); ok {
			model = profile.Model
		}
	}
	if strings.TrimSpace(model) == "" {
		send(token, chatID, "Pick a model for OpenCode Zen first, in the Mini App or under Model.")
		return
	}
	profile := config.ProviderProfile{
		URL:          llm.OpenCodePublicBaseURL,
		Model:        model,
		Subscription: llm.OpenCodeSubscription,
	}
	if err := defaultState.setProviderProfile(llm.OpenCodeSubscription, profile); err != nil {
		logger.Warn("OpenCode switch: " + err.Error())
		send(token, chatID, switchFailureText("OpenCode", err))
		return
	}
	if err := defaultState.setProvider(llm.OpenCodeSubscription); err != nil {
		logger.Warn("OpenCode switch: " + err.Error())
		send(token, chatID, switchFailureText("OpenCode", err))
		return
	}
	send(token, chatID, "🌌 Using OpenCode Zen (free models) with model "+model+".\n\nYou can add a key later under Provider, then OpenCode Zen, for the full model list.")
}

// clineEntryPoint is the real entry point, indirected so a test can assert the
// provider menu routes provider:cline here without starting a device login
// against the live service.
var clineEntryPoint = func(token string, chatID int64) {
	if clineauth.SignedIn() {
		activateClineProvider(token, chatID, "")
		return
	}
	startClineLogin(token, chatID)
}

// startClineLogin begins a Cline device login whether or not a credential exists.
// Reachable only from an explicit "Sign in again"; see startMinimaxLogin.
func startClineLogin(token string, chatID int64) {
	// Captured before the flow starts; see handleHermesLogin.
	activeAtStart := defaultState.provider()
	flow, err := clineLogin.Start(context.Background())
	if err != nil {
		logger.Warn("start Cline sign-in: " + err.Error())
		send(token, chatID, "I could not start the Cline sign-in. Try again from Provider.")
		return
	}
	snapshot := flow.Snapshot()
	trackClineFlow(snapshot.ID, chatID, true, activeAtStart)
	sendHTML(token, chatID,
		"Sign in to your Cline Account to use the Cline gateway. Open the link, enter the code, approve, and I will switch on my own, no need to press Check.\n\n"+
			"🔐 Cline sign-in\n\n1. Open: "+snapshot.VerificationURL+"\n2. Enter code: <code>"+snapshot.UserCode+"</code>\n3. Approve in the browser, then I will switch to it on my own",
		map[string]any{"inline_keyboard": [][]map[string]string{
			{{"text": "Open sign-in page", "url": snapshot.VerificationURL}},
			{{"text": "✗ Cancel", "callback_data": "cline:cancel:" + snapshot.ID}},
		}})
}

// activateClineProvider saves the Cline profile and makes it active.
func activateClineProvider(token string, chatID int64, flowID string) {
	model := clineModelForAccount(flowID)
	model, err := guardModel("cline", model)
	if err != nil {
		logger.Warn("Cline activate: " + err.Error())
		logger.Warn("Cline switch: " + err.Error())
		send(token, chatID, switchFailureText("Cline", err))
		return
	}
	// The profile URL is the gateway root; the chat transport appends the path.
	profile := config.ProviderProfile{
		URL:             llm.ClineGatewayBase,
		Model:           model,
		MaxOutputTokens: 8192,
		Subscription:    llm.ClineSubscription,
	}
	if err := defaultState.setProviderProfile("cline", profile); err != nil {
		logger.Warn("Cline switch: " + err.Error())
		send(token, chatID, switchFailureText("Cline", err))
		return
	}
	if err := defaultState.setProvider("cline"); err != nil {
		logger.Warn("Cline switch: " + err.Error())
		send(token, chatID, switchFailureText("Cline", err))
		return
	}
	send(token, chatID, "✅ Signed in to Cline, using model "+model+". Say something to try it.")
}

// clineModelForAccount picks the model to activate.
//
// Reuses the active model only when it is one the gateway's free tier serves, so
// a model left over from another provider cannot produce a profile the gateway
// rejects.
// clineModelForAccount returns the model to activate the provider with.
//
// It used to return (flowID, model) and every caller destructured it as
// (model, _), so activation wrote the login flow id — an id of the shape
// "minimax-1790571540-1" — into the provider profile. That value then went
// out as the model id, into the model-identity block, and into the pricing
// lookup, which reported model_not_found and priced nothing. One value
// means the mistake cannot be made again.
func clineModelForAccount(flowID string) string { return configuredSubscriptionModel("cline") }

// selectSubscriptionModel writes a chosen model into a subscription profile.
//
// The model catalog is a shared list keyed on OpenAI-compatible hosts, so it
// never carried these providers' models and there was no way to change the
// default one a provider activated with. The lists behind this picker are the
// same ones the transports validate against, so a choice cannot be one the
// endpoint rejects.
//
// Switching is left to a separate press: picking a model is a common thing to do
// while comparing, and making every tap also change the answering provider would
// surprise someone mid-sentence.
func selectSubscriptionModel(token string, chatID int64, providerID, model string) {
	marker := subscriptionMarkerFor(providerID)
	if marker == "" {
		send(token, chatID, "I do not know that provider.")
		return
	}
	// Only a model this provider is known to serve, so a crafted callback cannot
	// write a profile the endpoint will reject.
	if !llm.IsSubscriptionModel(marker, model) {
		send(token, chatID, "That model is not on the "+providerID+" list. Type it in the Mini App if it is right.")
		return
	}
	profile := config.ProviderProfile{Model: model, Subscription: marker}
	if existing, ok := currentProfile(providerID); ok {
		profile = existing
		profile.Model = model
		profile.Subscription = marker
	}
	profile.MaxOutputTokens = 8192
	if err := defaultState.setProviderProfile(providerID, profile); err != nil {
		logger.Warn("save model: " + err.Error())
		send(token, chatID, "I could not save that model. Try again under Model.")
		return
	}
	active := defaultState.provider()
	verb := "saved for"
	if active == providerID {
		verb = "applied to"
	}
	send(token, chatID, "✅ Model "+model+" "+verb+" "+providerID+". Switch to it under 🔌 Provider when you want it.")
}

// openCodeKeyed reports whether the OpenCode Zen grant in force is the keyed
// one, mirroring menus.openCodeKeyless from the telegram side. A stored key or
// a profile api_key means the keyed catalog; anything else is the free tier.
func openCodeKeyed() bool {
	if opencodeauth.SignedIn() {
		return true
	}
	if profile, ok := currentProfile(llm.OpenCodeSubscription); ok {
		return strings.TrimSpace(profile.APIKey) != ""
	}
	return false
}

// subscriptionMarkerFor maps a profile id to its subscription marker.
func subscriptionMarkerFor(providerID string) string {
	switch providerID {
	case "codex":
		return llm.CodexSubscription
	case "hermes":
		return llm.HermesSubscription
	case "xai":
		return llm.XAISubscription
	case "minimax":
		return llm.MiniMaxSubscription
	case "cline":
		return llm.ClineSubscription
	case "opencode":
		return llm.OpenCodeSubscription
	case "deepseek":
		return llm.DeepSeekSubscription
	case "claude":
		return llm.ClaudeSubscription
	case "gemini":
		return llm.GeminiSubscription
	case "workbuddy":
		return llm.WorkBuddySubscription
	default:
		return ""
	}
}

// currentProfile reads a provider's stored profile.
//
// Reads config, which is where provider profiles live. It used to reach into the
// bridge state instead, with a comment explaining that reading the config file
// "returned nothing" — the profiles were in the other file, so the config reader
// could not see them. Both copies are now one, and this reads the same one the
// run path reads.
func currentProfile(providerID string) (config.ProviderProfile, bool) {
	return providers.profiles()[providerID], providers.hasProfile(providerID)
}

// ownerChatID is the owner's private chat id for dashboard surfaces. It
// must be the resolved owner (env, config, or state), never the raw
// bridge-state allowed id alone: an owner configured by env or config
// never lands in bridge state, so that read returns 0 and the dashboard
// would bind sessions to chat "0" while Telegram reads the real chat,
// leaving the switch showing ACTIVE and the chat on the old session.
func ownerChatID(fallback int64) int64 {
	if id := ownerID(); id > 0 {
		return id
	}
	return fallback
}

// buildMiniAppSurface constructs and opens the Mini App surface.
//
// Separate from the decision to open it, because two paths now open it: boot,
// when the flag is set, and /web, when someone asks for the link. Built in one
// place they share the same session, allow list and settings; built twice one
// of them would eventually drift and the two would disagree about who is
// admitted or which transcript the page writes to.
func buildMiniAppSurface(token string, allowID int64, workspaceRoot, appToken, appFilesDir string) (*miniapp.Server, error) {
	store, err := configuredStore()
	if err != nil {
		return nil, fmt.Errorf("I cannot see my chats right now")
	}
	cfg := miniapp.Config{
		Token:         token,
		AllowID:       allowID,
		Store:         store,
		WorkspaceRoot: workspaceRoot,
		AppToken:      appToken,
		FilesDir:      appFilesDir,
		// Pairing writes go through the config Store, the single writer
		// of config.json, so a phone-minted token survives restart and
		// cannot clobber a concurrent menu edit.
		SetAppToken: func(token string) error {
			return config.NewStore().Update(func(cfg *config.Config) error {
				cfg.AppToken = token
				return nil
			})
		},
		Bus:       event.Default,
		SessionID: miniapp.WebSessionID,
		// Its own session, and callbacks that say nothing: the reply reaches
		// the page on the event bus as structured deltas, not as a line a
		// renderer was asked to print. Reusing the chat session here would put
		// two frontends in one transcript.
		Prompt: func(ctx context.Context, text string) error {
			return runAgentContext(ctx, miniapp.WebSessionID, text, nil, nil, nil, nil, nil, nil)
		},
		AnswerPermission: func(requestID, decision string) bool {
			parsed, ok := permission.ParseDecision(decision)
			if !ok {
				return false
			}
			return permission.Default.AnswerBy(miniapp.WebSessionID, requestID, parsed, auditlog.Actor{
				ID: strconv.FormatInt(allowID, 10), Role: "owner", Source: "miniapp",
			})
		},
		AnswerQuestion: func(requestID, answer string) bool {
			return question.Default.Answer(miniapp.WebSessionID, requestID, answer)
		},
		Settings:    webSettings,
		SetSettings: applyWebSettings,
		// The third-page session switcher reaches the same chat binding the
		// hub's session menu writes, so both surfaces agree about which
		// transcript the next chat message opens.
		ChatSession: func() (int64, string, error) {
			chatID := ownerChatID(allowID)
			_ = defaultState.adoptOrphanSessionBinding(chatID)
			return chatID, currentSessionID(chatID), nil
		},
		SetChatSession: func(sessionID string) error {
			chatID := ownerChatID(allowID)
			_ = defaultState.adoptOrphanSessionBinding(chatID)
			previous := currentSessionID(chatID)
			if err := defaultState.setSession(chatID, sessionID); err != nil {
				return err
			}
			if previous != sessionID {
				flushHarvestOnSessionClose(chatID, previous)
			}
			return nil
		},
	}
	control, err := telegramControl(store)
	if err != nil {
		return nil, fmt.Errorf("I cannot control that chat right now")
	}
	cfg.Control = control
	// The dashboard's backend. Wired before New copies the config, with the
	// tunnel address resolving late through the holder: the tunnel does not
	// exist until Start runs, and the status function must ask the live server
	// rather than the address at build time. One line per concern inside
	// webControl, so a missing wire is visible there rather than as a 503
	// discovered from the page.
	var surface *miniapp.Server
	webControl(&cfg, token, func() string {
		if surface == nil {
			return ""
		}
		return surface.TunnelAddress()
	})
	// Health collects through the daemon, with the surface resolving
	// late through the same holder: tunnel desire lives on the server
	// that does not exist until New returns.
	cfg.Health = func(ctx context.Context) (health.Report, error) {
		return collectDaemonHealth(ctx, surface)
	}
	if svc, err := onboardingService(); err == nil {
		svc.OwnerID = cfg.AllowID
		cfg.Onboarding = svc
	}
	cfg.OnTunnelSleep = func(origin string) {
		if origin == "" || miniAppPublishedOrigin() != origin {
			return
		}
		if err := setChatMenuButton(token, miniAppMenuButtonText, miniAppMenuURL(origin, false)); err != nil {
			logger.Warn("Mini App menu button not moved to wake splash: " + err.Error())
			return
		}
		noteMiniAppPublished(origin, false)
	}
	cfg.ContextPacks = &contextpack.Service{Dir: contextpack.DefaultDir(), OwnerID: cfg.AllowID}
	if svc, err := metricsService(); err == nil {
		svc.OwnerID = cfg.AllowID
		cfg.Metrics = svc
	}
	// Follow-through registry beside metrics: the shared store, so
	// the card and the watcher read one registry. Nil when
	// proactivity is off, which the routes answer 503 and the card
	// hides.
	cfg.FollowThrough = FollowThroughStore()
	seedNamedAgentsIfFresh()
	if svc, err := namedAgentsService(); err == nil {
		svc.OwnerID = cfg.AllowID
		cfg.Agents = svc
	}
	srv := miniapp.New(cfg)
	surface = srv
	if err := srv.Start(); err != nil {
		return nil, err
	}
	return srv, nil
}
