package sessionstore

// OperationIndex returns the position of the first operation with id,
// or -1. Hot paths look operations up by call id several times per
// tool result; scanning the whole slice each time made that quadratic
// over a run. The index is cached on the session and validated before
// use: a length change (append, fold prune), a new backing array
// (fold rewrite), or an id at the cached position that no longer
// matches (in-place edit) rebuilds it. Status and output edits in
// place keep the index valid, which is the common case.
func (s *Session) OperationIndex(id string) int {
	if s == nil || id == "" {
		return -1
	}
	if s.opIndex != nil && s.opIndexBase == operationsBase(s.Operations) && len(s.Operations) >= s.opIndexLen {
		// Append-only growth keeps existing positions; index just
		// the new tail instead of rebuilding over the whole slice.
		for i := s.opIndexLen; i < len(s.Operations); i++ {
			if _, exists := s.opIndex[s.Operations[i].ID]; !exists {
				s.opIndex[s.Operations[i].ID] = i
			}
		}
		s.opIndexLen = len(s.Operations)
		if pos, ok := s.opIndex[id]; ok {
			if pos >= 0 && pos < len(s.Operations) && s.Operations[pos].ID == id {
				return pos
			}
		} else {
			// A cached miss is only trusted when the slice shape is
			// unchanged, which the checks above established. An
			// in-place id edit to a previously absent id would be
			// missed here; ids are assigned at creation and never
			// rewritten in place, and the position check above
			// catches edits to ids that were present.
			return -1
		}
	}
	s.opIndex = make(map[string]int, len(s.Operations))
	for i := range s.Operations {
		if _, exists := s.opIndex[s.Operations[i].ID]; !exists {
			s.opIndex[s.Operations[i].ID] = i
		}
	}
	s.opIndexLen = len(s.Operations)
	s.opIndexBase = operationsBase(s.Operations)
	if pos, ok := s.opIndex[id]; ok {
		return pos
	}
	return -1
}

func operationsBase(ops []Operation) *Operation {
	if len(ops) == 0 {
		return nil
	}
	return &ops[0]
}
