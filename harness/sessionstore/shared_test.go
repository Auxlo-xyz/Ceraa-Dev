package sessionstore

import "testing"

// The daemon shares one store per session file; a second file must not
// receive the first caller's store. Before this was per-path, a test that
// opened Shared on one directory pinned every later caller to it.
func TestSharedIsolatesSessionFiles(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()

	sa1, err := Shared(a)
	if err != nil {
		t.Fatal(err)
	}
	sa2, err := Shared(a)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := Shared(b)
	if err != nil {
		t.Fatal(err)
	}

	if sa1 != sa2 {
		t.Fatal("same session file returned different stores")
	}
	if sa1 == sb {
		t.Fatal("different session files share one store")
	}
}
