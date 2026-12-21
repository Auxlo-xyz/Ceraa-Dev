package config

import (
	"strconv"
	"strings"
)

// Privacy scopes for durable memory. A run's scope names whose memory it
// may see: "owner" for the operator's own surfaces, "telegram-group:<id>"
// for one group, "shared" for records explicitly shared with every scope.
// A record with no privacy stamp is legacy and reads as owner-private:
// memory written before scopes existed was the owner's, and guessing
// otherwise would hand it to the first group that asked.
// RunScope is the typed privacy scope a surface must state explicitly
// when it builds a runner. The zero value is deliberately not owner:
// it means unresolved, and resolution falls to the session stamp or
// fails closed. A builder that defaulted this to owner once let a
// Mini App compaction of a group session summarise with the owner bond.
type RunScope string

const (
	ScopeUnresolved RunScope = ""
	ScopeOwner      RunScope = "owner"
	ScopeShared     RunScope = "shared"
	ScopeNone       RunScope = "none"
)

// ScopeForChat names the run scope for a Telegram chat id.
func ScopeForChat(chatID int64) RunScope {
	return RunScope(PrivacyScopeForChatID(chatID))
}

// GroupScope names one group's run scope.
func GroupScope(chatID int64) RunScope {
	return RunScope("telegram-group:" + strconv.FormatInt(chatID, 10))
}

const (
	PrivacyOwner  = "owner"
	PrivacyShared = "shared"
	// PrivacyNone is the fail-closed run scope for a surface that could
	// not resolve who it is serving. It sees shared records only.
	PrivacyNone = "none"
)

// NormalizePrivacy maps a stored privacy stamp to its effective value.
func NormalizePrivacy(privacy string) string {
	if p := strings.TrimSpace(privacy); p != "" {
		return p
	}
	return PrivacyOwner
}

// PrivacyVisible reports whether a run in runScope may see a record
// stamped privacy. Shared is visible everywhere; owner records only in
// owner runs; a group record only in that group, including when the
// owner is the one speaking there, because the answer lands in front of
// every member. An empty runScope is the legacy caller shape and reads
// as owner; surfaces that cannot resolve a scope pass PrivacyNone.
func PrivacyVisible(runScope, privacy string) bool {
	p := NormalizePrivacy(privacy)
	if p == PrivacyShared {
		return true
	}
	scope := strings.TrimSpace(runScope)
	if scope == "" {
		scope = PrivacyOwner
	}
	return scope == p
}

// PrivacyWritable reports whether a run in runScope may create or retire
// a record stamped privacy. A run writes its own scope; an owner run may
// also write shared. Nobody writes another group's scope, and a group
// run cannot promote a record to shared or owner.
func PrivacyWritable(runScope, privacy string) bool {
	p := NormalizePrivacy(privacy)
	scope := strings.TrimSpace(runScope)
	if scope == "" {
		scope = PrivacyOwner
	}
	if scope == PrivacyNone {
		return false
	}
	if p == PrivacyShared {
		return scope == PrivacyOwner
	}
	return scope == p
}

// WritePrivacy resolves the stamp for a record written by a run in
// runScope that asked for requested: the run's own scope, or shared when
// an owner run explicitly asks. Anything else is refused by returning
// the run scope, so a model-supplied value can never widen where a
// record lands.
func WritePrivacy(runScope, requested string) string {
	scope := strings.TrimSpace(runScope)
	if scope == "" {
		scope = PrivacyOwner
	}
	if scope == PrivacyOwner && strings.TrimSpace(requested) == PrivacyShared {
		return PrivacyShared
	}
	return scope
}

// PrivacyScopeForChatID names the run scope for a Telegram chat.
func PrivacyScopeForChatID(chatID int64) string {
	if chatID < 0 {
		return "telegram-group:" + strconv.FormatInt(chatID, 10)
	}
	return PrivacyOwner
}
