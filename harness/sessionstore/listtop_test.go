package sessionstore

import (
	"slices"
	"testing"
)

func TestListTopLevelExcludesSubagentChildren(t *testing.T) {
	store, err := newTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	save := func(sess *Session) {
		t.Helper()
		if err := store.Save(sess); err != nil {
			t.Fatal(err)
		}
	}
	save(&Session{ID: "tg-1", Version: 2})
	save(&Session{ID: "tg-1-sub-explore-1", ParentID: "tg-1", Kind: "explore", Version: 2})
	save(&Session{ID: "tg-1-sub-general-2", ParentID: "tg-1", Kind: "general", Version: 2})
	save(&Session{ID: "tg-1-fork-3", ParentID: "tg-1", Version: 2})

	all, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("List = %v, want all four raw records", all)
	}
	top, err := store.ListTopLevel()
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 2 || !slices.Contains(top, "tg-1") || !slices.Contains(top, "tg-1-fork-3") {
		t.Fatalf("ListTopLevel = %v, want tg-1 and tg-1-fork-3 only", top)
	}

	// Children stay resumable by direct id.
	child, err := store.Load("tg-1-sub-explore-1")
	if err != nil {
		t.Fatal(err)
	}
	if !child.IsSubagent() {
		t.Fatalf("child session %q does not report IsSubagent", child.ID)
	}
}

func TestIsSubagentID(t *testing.T) {
	cases := map[string]bool{
		"tg-1":                             false,
		"tg-1-fork-3":                      false,
		"tg-1-sub-explore-1":               true,
		"tg-1-sub-general-2":               true,
		"tg-1-sub-review-12":               true,
		"tg-1-sub-explore-1-sub-general-2": true,
		"tg-1-subagent-1":                  false,
		"tg-1-sub-explore-x":               false,
		"tg-1-sub-unknown-1":               false,
		"tg-1-SUB-explore-1":               false,
	}
	for id, want := range cases {
		if got := IsSubagentID(id); got != want {
			t.Errorf("IsSubagentID(%q) = %v, want %v", id, got, want)
		}
	}
}
