package miniapp

import (
	"net/http"
	"strings"
)

// writePlainError is the one way a Mini App handler reports a failure
// to the page: one plain sentence naming what did not happen and what
// to do next. The raw error goes to the log only. Domain errors that
// are already plain and actionable (a field name the person must fix,
// a choice they must make) pass through as that one sentence, so the
// page never stacks its own label on top of the server's.
func writePlainError(w http.ResponseWriter, err error, status int) {
	http.Error(w, plainErrorText(err, status), status)
}

// plainErrorText maps an error to the sentence the page shows.
func plainErrorText(err error, status int) string {
	if err != nil && isPlainUserError(err.Error()) {
		return sentenceCase(err.Error())
	}
	if err != nil {
		warn("Mini App request failed: " + err.Error())
	}
	switch status {
	case http.StatusBadRequest:
		return "That request did not make sense, so nothing changed. Check it and try again."
	case http.StatusUnauthorized:
		return "This dashboard is locked. Open it again from the Ceraa Telegram bot."
	case http.StatusForbidden:
		return "That is not yours to change, so nothing changed."
	case http.StatusNotFound:
		return "I could not find that. Refresh and try again."
	case http.StatusConflict:
		return "That changed while you were looking, so nothing changed. Refresh and try again."
	case http.StatusTooManyRequests:
		return "Too many tries just now. Wait a moment and try again."
	case http.StatusServiceUnavailable:
		return "That is not available here right now. Try again in a moment."
	default:
		return "That did not work, so nothing changed. Try again in a moment."
	}
}

// isPlainUserError reports whether an error message is already a
// plain, actionable sentence fragment rather than raw internals:
// no store or config vocabulary, no paths, no status codes, no
// wrapped causes. Exact field and setting names stay, because the
// person needs them to act.
func isPlainUserError(message string) bool {
	msg := strings.TrimSpace(message)
	if msg == "" || len(msg) > 240 || !strings.Contains(msg, " ") {
		return false
	}
	lower := strings.ToLower(msg)
	for _, marker := range []string{
		"failed:", "unavailable:", "unknown ", "invalid ", "load config",
		"open secret", "secret store", "session store", "config unavailable",
		"no such file", "permission denied", "dial tcp", "no such host",
		"connection refused", "exit status", "context deadline",
		"context canceled", "context cancelled", "panic", "goroutine",
		".go:", ": /", "http ", "error:", "eof", "store:", "decode ",
		"encode ", "unmarshal", "marshal", "sql", "database is locked",
	} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	return true
}

// sentenceCase turns a plain fragment into one sentence without
// touching the names inside it.
func sentenceCase(message string) string {
	msg := strings.TrimSpace(message)
	if msg == "" {
		return msg
	}
	first := msg[0]
	if first >= 'a' && first <= 'z' {
		msg = string(first-'a'+'A') + msg[1:]
	}
	if last := msg[len(msg)-1]; last != '.' && last != '!' && last != '?' {
		msg += "."
	}
	return msg
}
