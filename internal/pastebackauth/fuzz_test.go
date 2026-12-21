package pastebackauth

import "testing"

// FuzzPastebackTransitions drives the shared paste-back phase machine
// through arbitrary transition sequences. Invariants: terminal phases are
// absorbing, exchange begins at most once, cancel and exchange never both
// win, and a grant is committed exactly when the machine succeeded. This is
// the P0 cancelled-exchange break as a property, not one example.
func FuzzPastebackTransitions(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5})
	f.Add([]byte{5, 4, 3, 2, 1, 0, 0, 1, 2})
	f.Add([]byte{255, 128, 64, 32, 16, 8, 4})
	f.Fuzz(func(t *testing.T, ops []byte) {
		const waiting = "waiting-code"
		m := New(waiting)
		known := map[string]bool{
			waiting: true, PhaseInitializing: true, PhaseExchanging: true,
			PhaseCommitting: true, PhaseSucceeded: true, PhaseCancelled: true,
			PhaseExpired: true, PhaseFailed: true,
		}
		terminal := map[string]bool{
			PhaseSucceeded: true, PhaseCancelled: true,
			PhaseExpired: true, PhaseFailed: true,
		}
		exchanges, cancels := 0, 0
		terminalPhase := ""
		for step, b := range ops {
			before := m.Phase()
			var moved bool
			switch b % 6 {
			case 0:
				moved = m.BeginExchange()
				if moved {
					exchanges++
					if before != waiting {
						t.Fatalf("step %d: exchange began from %q", step, before)
					}
				}
			case 1:
				moved = m.Cancel()
				if moved {
					cancels++
					if before != waiting {
						t.Fatalf("step %d: cancel won from %q", step, before)
					}
				}
			case 2:
				moved = m.Expire()
			case 3:
				moved = m.BeginCommit()
				if moved && before != PhaseExchanging {
					t.Fatalf("step %d: commit began from %q", step, before)
				}
			case 4:
				moved = m.Fail()
			case 5:
				moved = m.Succeed()
				if moved && before != PhaseCommitting {
					t.Fatalf("step %d: succeed from %q", step, before)
				}
			}
			phase := m.Phase()
			if !known[phase] {
				t.Fatalf("step %d: phase %q outside the vocabulary", step, phase)
			}
			if terminalPhase != "" && phase != terminalPhase {
				t.Fatalf("step %d: terminal phase %q moved to %q", step, terminalPhase, phase)
			}
			if terminal[phase] {
				terminalPhase = phase
			}
			if exchanges > 1 {
				t.Fatalf("step %d: exchange began %d times", step, exchanges)
			}
			if exchanges > 0 && cancels > 0 {
				t.Fatalf("step %d: cancel and exchange both won", step)
			}
			if m.Committed() != (phase == PhaseSucceeded) {
				t.Fatalf("step %d: committed=%v in phase %q", step, m.Committed(), phase)
			}
			if moved && phase == before {
				t.Fatalf("step %d: transition reported success but phase stayed %q", step, phase)
			}
		}
	})
}
