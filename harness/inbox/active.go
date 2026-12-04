package inbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The registry of inboxes that belong to runs live right now, keyed by
// session. A surface holding a message for a busy session looks the session up
// here and submits into the live run; with no entry there is no run to receive
// the message and the surface keeps its own queueing behavior.
//
// Entries go in just before a run starts and come out just after it returns,
// so a submission that races the run's exit is either still read (the runner
// drains at every tool boundary) or left in the inbox for the caller to drain
// as leftover prompts.
var activeInboxes sync.Map

// steerSubmits counts successful steer submissions. Pure diagnostics for the
// run-end inbox flood: every 1000th lands on stdout with the session and a
// text sample so the next balloon names its source.
var steerSubmits int64

// steerSeq keeps concurrent steer IDs distinct. UnixNano alone can repeat when
// several surfaces steer in the same clock tick, and the inbox deduplicates by
// ID, so the loser was dropped without a word (TestSteerConcurrent saw 4 of 5).
var steerSeq uint64

// RegisterActive remembers the inbox of the run about to serve a session.
func RegisterActive(sessionID string, in *Inbox) {
	if sessionID == "" || in == nil {
		return
	}
	activeInboxes.Store(sessionID, in)
}

// ActiveInbox returns the live run's inbox for a session.
func ActiveInbox(sessionID string) (*Inbox, bool) {
	value, ok := activeInboxes.Load(sessionID)
	if !ok {
		return nil, false
	}
	in, ok := value.(*Inbox)
	if !ok || in == nil {
		return nil, false
	}
	return in, true
}

// ClearActive forgets a session's run inbox. The run calls it on its way out;
// a caller that wants the unread steers drains the inbox itself.
func ClearActive(sessionID string) {
	if sessionID == "" {
		return
	}
	activeInboxes.Delete(sessionID)
}

// Steer submits a user prompt into the session's live run. The runner reads it
// at the next tool boundary and continues with it in context. It reports
// whether the prompt was delivered; false means no run is live for the
// session, or the run's inbox has already closed, and the caller should handle
// the prompt its own way.
func Steer(sessionID, text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	in, ok := ActiveInbox(sessionID)
	if !ok || in == nil {
		return false
	}
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return false
	}
	// The submit is bounded: a run that has stopped reading its inbox (its
	// last tool boundary is behind it) fails the delivery instead of holding
	// the caller, and the surface falls back to its own queueing.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := in.Submit(ctx, Submission{
		ID:       RequestID(fmt.Sprintf("steer:%s:%d:%d", sessionID, time.Now().UnixNano(), atomic.AddUint64(&steerSeq, 1))),
		Kind:     KindSteer,
		Payload:  payload,
		Received: time.Now(),
	}); err != nil {
		return false
	}
	n := atomic.AddInt64(&steerSubmits, 1)
	if n%1000 == 0 {
		fmt.Printf("inbox steer flood n=%d session=%s text=%.40q\n", n, sessionID, text)
	}
	return true
}

// DrainSteers returns the text of every steer submission still waiting in an
// inbox, oldest first. A run that finished without reading one leaves it here,
// and the surface that owns the run decides what happens next: Telegram puts
// it on the prompt queue, WhatsApp parks it for the next turn, the terminal
// keeps the line for the next prompt.
func DrainSteers(in *Inbox) []string {
	if in == nil {
		return nil
	}
	texts := make([]string, 0, 4)
	counts := map[Kind]int{}
	for _, sub := range in.Drain() {
		counts[sub.Kind]++
		if sub.Kind != KindSteer {
			continue
		}
		var payload struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(sub.Payload, &payload)
		if text := strings.TrimSpace(payload.Text); text != "" {
			texts = append(texts, text)
		}
	}
	fmt.Printf("inbox drain steers=%d kinds=%v\n", len(texts), counts)
	return texts
}
