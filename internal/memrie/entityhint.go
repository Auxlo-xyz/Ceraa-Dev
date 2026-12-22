package memrie

import "sync"

// Session entity hint carry. The engine tells us which entity
// the top kept hit was about (Hit.Entity); the harness remembers
// it per session so a pronoun follow-up ("what does she eat?")
// can hint the engine instead of guessing names from user text.
// The prior itself is shadow-gated engine-side
// (MEMRIE_ENTITY_PRIOR_MODE), so carrying the hint changes no
// production ranking until that gate flips; shadow events then
// show exactly what the hint would have done on real traffic.
//
// Scope safety: state is keyed by session and stamped with the
// privacy scope it was learned in. A hint is only ever returned
// for that same scope, so a group-scope entity can never hint
// an owner-scope match or the reverse. Recording under a new
// scope replaces the state wholesale.
//
// Turns advance once per related-memory consult (one user
// message). The engine decays the prior by turns-ago and cuts
// it off past 8; state older than that is dropped here too.

type entityState struct {
	scope    string
	entity   string
	seenTurn int
	turn     int
}

var entityHints = struct {
	sync.Mutex
	bySession map[string]*entityState
}{bySession: map[string]*entityState{}}

const entityHintMaxSessions = 512
const entityHintMaxTurnsAgo = 8

// AdvanceEntityTurn opens a new user turn for the session and
// returns the hint to send with this turn's match, if a live
// entity is carried under the same scope.
func AdvanceEntityTurn(session, scope string) EntityHint {
	if session == "" || scope == "" {
		return EntityHint{}
	}
	entityHints.Lock()
	defer entityHints.Unlock()
	st := entityHints.bySession[session]
	if st == nil {
		if len(entityHints.bySession) >= entityHintMaxSessions {
			// Bounded memory over perfect recall: the hint is a
			// soft prior, losing it costs one pronoun turn.
			entityHints.bySession = map[string]*entityState{}
		}
		st = &entityState{scope: scope}
		entityHints.bySession[session] = st
	}
	st.turn++
	return hintLocked(st, scope)
}

// CurrentEntityHint returns the carried hint without advancing
// the turn, for recall-tool searches inside a turn.
func CurrentEntityHint(session, scope string) EntityHint {
	if session == "" || scope == "" {
		return EntityHint{}
	}
	entityHints.Lock()
	defer entityHints.Unlock()
	st := entityHints.bySession[session]
	if st == nil {
		return EntityHint{}
	}
	return hintLocked(st, scope)
}

func hintLocked(st *entityState, scope string) EntityHint {
	if st.entity == "" || st.scope != scope {
		return EntityHint{}
	}
	ago := st.turn - st.seenTurn
	if ago < 0 || ago > entityHintMaxTurnsAgo {
		return EntityHint{}
	}
	return EntityHint{Entity: st.entity, TurnsAgo: ago}
}

// RecordTopEntity stores the entity of the top kept hit for the
// session under its scope. An empty entity (note or episode on
// top, older engine) leaves the carried entity to decay.
func RecordTopEntity(session, scope, entity string) {
	if session == "" || scope == "" || entity == "" {
		return
	}
	entityHints.Lock()
	defer entityHints.Unlock()
	st := entityHints.bySession[session]
	if st == nil {
		if len(entityHints.bySession) >= entityHintMaxSessions {
			entityHints.bySession = map[string]*entityState{}
		}
		st = &entityState{}
		entityHints.bySession[session] = st
	}
	st.scope = scope
	st.entity = entity
	st.seenTurn = st.turn
}

// TopEntity is the entity of the first kept hit that carries
// one, or "" when none does.
func TopEntity(hits []Hit) string {
	for _, h := range hits {
		if h.Entity != "" {
			return h.Entity
		}
	}
	return ""
}
