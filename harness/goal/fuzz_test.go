package goal

import (
	"fmt"
	"os"
	"testing"
)

// FuzzGoalKeyingAndLifecycle drives save/load/clear through every key shape
// a surface has used (raw id, canonical session key, padded raw id) against
// a model. The P0 break was two keying conventions for one record, so the
// invariant is shape-independence: whatever shape writes, every shape reads
// the same record, clear through any shape removes it for all, and sessions
// never see each other's goal.
func FuzzGoalKeyingAndLifecycle(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{10, 20, 30, 40, 50, 60})
	f.Add([]byte{255, 128, 64, 32, 16, 8, 4, 2, 1, 0})
	f.Fuzz(func(t *testing.T, ops []byte) {
		dir, err := os.MkdirTemp("", "goal-fuzz-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		store, err := New(dir)
		if err != nil {
			t.Fatal(err)
		}
		sessions := []string{"alpha", "beta"}
		shapes := func(id string) []string {
			return []string{id, SessionKey(id), " " + id + " ", "session:" + id}
		}
		type record struct {
			objective string
			status    Status
		}
		model := map[string]*record{}
		statuses := []Status{"", StatusActive, StatusPaused, StatusCompleted, StatusBlocked}
		saves := 0
		for _, b := range ops {
			id := sessions[int(b>>4)%len(sessions)]
			shape := shapes(id)[int(b>>2)%4]
			// Key normalisation is idempotent and shape-independent.
			if normalizeKey(normalizeKey(shape)) != normalizeKey(shape) {
				t.Fatalf("normalizeKey not idempotent for %q", shape)
			}
			if normalizeKey(shape) != SessionKey(id) {
				t.Fatalf("normalizeKey(%q) = %q, want %q", shape, normalizeKey(shape), SessionKey(id))
			}
			switch b % 4 {
			case 0: // save through this shape
				saves++
				objective := fmt.Sprintf("objective-%d", saves)
				status := statuses[int(b>>5)%len(statuses)]
				saved, err := store.Save(shape, Goal{Objective: objective, Status: status})
				if err != nil {
					t.Fatalf("Save(%q): %v", shape, err)
				}
				wantStatus := status
				if wantStatus == "" {
					wantStatus = StatusActive
				}
				if saved.Status != wantStatus {
					t.Fatalf("Save(%q) status = %q, want %q", shape, saved.Status, wantStatus)
				}
				model[id] = &record{objective: objective, status: wantStatus}
			case 1: // load through this shape, compare with the model
				got, exists, err := store.Load(shape)
				if err != nil {
					t.Fatalf("Load(%q): %v", shape, err)
				}
				want := model[id]
				if want == nil {
					if exists {
						t.Fatalf("Load(%q) found %q, model has no record for %s", shape, got.Objective, id)
					}
				} else {
					if !exists {
						t.Fatalf("Load(%q) found nothing, model has %q", shape, want.objective)
					}
					if got.Objective != want.objective || got.Status != want.status {
						t.Fatalf("Load(%q) = %q/%q, want %q/%q", shape, got.Objective, got.Status, want.objective, want.status)
					}
				}
			case 2: // clear through this shape removes it for every shape
				if err := store.Clear(shape); err != nil {
					t.Fatalf("Clear(%q): %v", shape, err)
				}
				model[id] = nil
				for _, other := range shapes(id) {
					if _, exists, err := store.Load(other); err != nil || exists {
						t.Fatalf("after Clear(%q), Load(%q) exists=%v err=%v", shape, other, exists, err)
					}
				}
			case 3: // isolation: the other session is untouched by this one
				other := sessions[0]
				if id == other {
					other = sessions[1]
				}
				got, exists, err := store.Load(other)
				if err != nil {
					t.Fatal(err)
				}
				if want := model[other]; want == nil && exists {
					t.Fatalf("session %s sees %q written under %s", other, got.Objective, id)
				} else if want != nil && (!exists || got.Objective != want.objective) {
					t.Fatalf("session %s record disturbed by %s: exists=%v got=%q want=%q", other, id, exists, got.Objective, want.objective)
				}
			}
		}
	})
}
