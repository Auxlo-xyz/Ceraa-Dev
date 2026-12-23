package coordinator

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

// The skill recommender. A create_goal arms it: the objective is scored
// against the installed skills off the runner's path, and the next tool
// result the model reads carries the match, so create_goal itself returns
// with zero added latency. The block is a tail append on the model-facing
// result only - persistResult keeps the bare tool output, and the system
// prompt and past messages are never touched, so prompt-cache prefixes stay
// intact. The slot is consumed under a mutex, which also keeps two parallel
// results in the same turn from injecting it twice.

// skillRecSlot holds one pending recommendation for the current run.
type skillRecSlot struct {
	mu        sync.Mutex
	armed     bool
	done      chan struct{}
	rec       *config.SkillMatch
	delivered bool
}

func newSkillRecSlot() *skillRecSlot {
	return &skillRecSlot{done: make(chan struct{})}
}

// spawn scores the objective on its own goroutine. A failed or slow match
// settles into silence: an empty result closes the slot with nothing to
// deliver.
func (s *skillRecSlot) spawn(objective string) {
	s.mu.Lock()
	s.armed = true
	s.mu.Unlock()
	go func() {
		defer close(s.done)
		objective = strings.TrimSpace(objective)
		if objective == "" {
			return
		}
		matches := config.MatchSkills(objective)
		if len(matches) == 0 {
			return
		}
		s.mu.Lock()
		s.rec = &matches[0]
		s.mu.Unlock()
	}()
}

// take returns the pending recommendation once, as a block appended to the
// tool result the model reads next. When the matcher has not settled yet it
// waits briefly - the scoring is sub-millisecond work - and then gives up: a
// missed delivery is silence, never a stale note.
func (s *skillRecSlot) take() string {
	s.mu.Lock()
	armed := s.armed
	s.mu.Unlock()
	if !armed {
		return ""
	}
	select {
	case <-s.done:
	case <-time.After(250 * time.Millisecond):
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil || s.delivered {
		return ""
	}
	s.delivered = true
	rec := *s.rec
	note := fmt.Sprintf(
		"\n\n<skill_recommendation>\nThere is a saved skill that fits this goal: %s, at %s.",
		rec.Skill.Name, rec.Skill.Path,
	)
	if about := strings.TrimSuffix(strings.TrimSpace(rec.Skill.About), "."); about != "" {
		note += " It covers " + about + "."
	}
	return note + " Read it before starting if it looks relevant.\n</skill_recommendation>"
}

// goalObjective pulls the objective the model passed to create_goal out of
// the stored operation spec, the same record goalSetupNote reads its spec
// type from.
func goalObjective(sess *sessionstore.Session, opID string) string {
	for _, op := range sess.Operations {
		if op.ID != opID {
			continue
		}
		if v, ok := op.SpecArgs["objective"]; ok {
			if text, ok := v.(string); ok {
				return strings.TrimSpace(text)
			}
		}
		return ""
	}
	return ""
}
