package miniapp

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/internal/auditlog"
)

// Android pairing from the Mini App, for the owner who has a phone and no
// terminal. The app token used to exist only as a config value or an
// environment variable, which made the Android app unpairable for exactly
// the person it was built for. These three routes are the whole surface:
// status, generate or rotate, revoke.
//
// Every route sits behind the Handler's initData owner gate like the rest
// of /api, so an unauthenticated caller and a non-owner are refused before
// any handler here runs, and the app bearer is never accepted as proof: a
// paired phone must not be able to rotate its own credential. The token is
// returned exactly once, in the generate response, and never appears in
// status, logs, or the audit record.

func (s *Server) currentAppToken() string {
	s.appTokenMu.RLock()
	defer s.appTokenMu.RUnlock()
	return s.appToken
}

// applyAppToken swaps the live token. The app surface reads it per request,
// so generate turns pairing on and revoke turns it off with no restart and
// no mux rebuild.
func (s *Server) applyAppToken(token string) {
	s.appTokenMu.Lock()
	s.appToken = token
	s.appTokenMu.Unlock()
}

// pairingCooldown bounds generate and revoke to one write every two
// seconds. Owner-only routes do not need a guessing budget, but a stuck
// double-tap must not rotate the token twice and strand the phone with
// the first code it scanned.
var pairingMu sync.Mutex
var pairingLastWrite time.Time

func pairingCooldownOK() bool {
	pairingMu.Lock()
	defer pairingMu.Unlock()
	if time.Since(pairingLastWrite) < 2*time.Second {
		return false
	}
	pairingLastWrite = time.Now()
	return true
}

func (s *Server) handlePairingStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"paired":      s.currentAppToken() != "",
		"host":        pairingOrigin(r),
		"can_persist": s.cfg.SetAppToken != nil,
	})
}

type pairingRequest struct {
	Confirm bool `json:"confirm"`
}

func decodePairingRequest(r *http.Request) pairingRequest {
	var req pairingRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req)
	return req
}

// handlePairingGenerate mints a fresh token, persists it through the
// config Store, hot-applies it, and returns it once with the pairing
// payload and its QR. Rotating over an existing pairing needs an explicit
// confirm, because the old code stops working the moment this returns.
func (s *Server) handlePairingGenerate(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetAppToken == nil {
		writeJSONAt(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Pairing cannot save on this install yet, so nothing changed.",
		})
		return
	}
	req := decodePairingRequest(r)
	rotating := s.currentAppToken() != ""
	if rotating && !req.Confirm {
		writeJSONAt(w, http.StatusConflict, map[string]any{
			"error":          "A phone is already paired. Rotating signs it out until it pairs again with the new code.",
			"needs_confirm":  true,
			"already_paired": true,
		})
		return
	}
	if !pairingCooldownOK() {
		w.Header().Set("Retry-After", "2")
		writeJSONAt(w, http.StatusTooManyRequests, map[string]any{
			"error": "That was very fast. Wait a moment and try again.",
		})
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		writeJSONAt(w, http.StatusInternalServerError, map[string]any{
			"error": "I could not make a pairing code just now, so nothing changed.",
		})
		return
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	if err := s.cfg.SetAppToken(token); err != nil {
		writeJSONAt(w, http.StatusInternalServerError, map[string]any{
			"error": "I could not save the pairing code, so nothing changed.",
		})
		return
	}
	s.applyAppToken(token)
	s.auditPairing("pairing.generated", "paired")
	origin := pairingOrigin(r)
	payload := "ceraa://pair?host=" + url.QueryEscape(origin) + "&token=" + url.QueryEscape(token)
	body := map[string]any{
		"paired":  true,
		"host":    origin,
		"token":   token,
		"payload": payload,
	}
	if svg, err := qrSVG(payload); err == nil {
		body["qr_svg"] = svg
	}
	writeJSON(w, body)
}

// handlePairingRevoke clears the token everywhere: config first, then the
// live surface, so a crash between the two cannot resurrect a revoked
// pairing on restart. Needs the same explicit confirm as a rotate.
func (s *Server) handlePairingRevoke(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SetAppToken == nil {
		writeJSONAt(w, http.StatusServiceUnavailable, map[string]any{
			"error": "Pairing cannot save on this install yet, so nothing changed.",
		})
		return
	}
	req := decodePairingRequest(r)
	if s.currentAppToken() == "" {
		writeJSON(w, map[string]any{"paired": false})
		return
	}
	if !req.Confirm {
		writeJSONAt(w, http.StatusConflict, map[string]any{
			"error":         "Revoking signs the paired phone out until it pairs again.",
			"needs_confirm": true,
		})
		return
	}
	if !pairingCooldownOK() {
		w.Header().Set("Retry-After", "2")
		writeJSONAt(w, http.StatusTooManyRequests, map[string]any{
			"error": "That was very fast. Wait a moment and try again.",
		})
		return
	}
	if err := s.cfg.SetAppToken(""); err != nil {
		writeJSONAt(w, http.StatusInternalServerError, map[string]any{
			"error": "I could not clear the pairing code, so nothing changed.",
		})
		return
	}
	s.applyAppToken("")
	s.auditPairing("pairing.revoked", "unpaired")
	writeJSON(w, map[string]any{"paired": false})
}

// pairingOrigin is the public origin the phone should dial: the host this
// request arrived on, which behind the tunnel is the stable public name.
// Scheme is https unless the request itself says otherwise, because the
// Android app only accepts an https host.
func pairingOrigin(r *http.Request) string {
	scheme := "https"
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto == "http" || proto == "https" {
		scheme = proto
	} else if r.TLS == nil && isLoopbackHost(hostOnly(r.Host)) {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

func hostOnly(host string) string {
	if i := strings.LastIndex(host, ":"); i > 0 && !strings.Contains(host[i:], "]") {
		return strings.Trim(host[:i], "[]")
	}
	return strings.Trim(host, "[]")
}

// auditPairing records that pairing changed, never the token. Key names
// only, the same rule the config audit follows.
func (s *Server) auditPairing(eventType, outcome string) {
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    eventType,
		Actor:   auditlog.Actor{ID: strconv.FormatInt(s.cfg.AllowID, 10), Role: "owner", Source: "miniapp"},
		Scope:   "owner",
		Outcome: outcome,
		Summary: "changed: app_token",
		Detail:  map[string]string{"changed_keys": "app_token"},
	})
}
