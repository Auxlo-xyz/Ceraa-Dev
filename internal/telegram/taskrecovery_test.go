package telegram

import (
	"context"
	"testing"
	"time"

	"ceraa/harness/inbox"
	"ceraa/harness/sessionstore"
)

// A child left without a task state by a crash is reported interrupted once,
// and only for children of this session.
func TestReportOrphanTasks(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, child := range []*sessionstore.Session{
		{ID: "orphan", ParentID: "parent", Kind: "explore", Version: 2},
		{ID: "finished", ParentID: "parent", Kind: "general", TaskState: "completed", Version: 2},
		{ID: "foreign", ParentID: "someone-else", Kind: "explore", Version: 2},
	} {
		if err := store.Save(child); err != nil {
			t.Fatal(err)
		}
	}
	ib, err := inbox.New(context.Background(), nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()

	reportOrphanTasks("parent", store, ib)

	orphan, err := store.Load("orphan")
	if err != nil {
		t.Fatal(err)
	}
	if orphan.TaskState != "interrupted" {
		t.Errorf("orphan task state = %q, want interrupted", orphan.TaskState)
	}
	finished, _ := store.Load("finished")
	if finished.TaskState != "completed" {
		t.Errorf("a delivered child was relabelled: %q", finished.TaskState)
	}
	foreign, _ := store.Load("foreign")
	if foreign.TaskState != "" {
		t.Errorf("another session's child was touched: %q", foreign.TaskState)
	}
	select {
	case sub := <-ib.Output():
		if sub.Kind != inbox.KindTaskResult {
			t.Fatalf("delivered kind = %q", sub.Kind)
		}
	case <-time.After(time.Second):
		t.Fatal("no interrupted note was delivered")
	}

	// A second run must not repeat the note.
	reportOrphanTasks("parent", store, ib)
	select {
	case sub := <-ib.Output():
		t.Fatalf("the interrupted note was delivered twice: %+v", sub)
	case <-time.After(50 * time.Millisecond):
	}
}
