package authstore

import (
	"path/filepath"
	"testing"
	"time"

	"ceraa/internal/secret"
)

type demoRecord struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func isolateSecrets(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := secret.Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatalf("secret init: %v", err)
	}
}

func TestStoreRoundTripsARecord(t *testing.T) {
	isolateSecrets(t)
	store := Store[demoRecord]{Key: "ceraa_test_grant"}
	if _, ok, err := store.Load(); ok || err != nil {
		t.Fatalf("empty store read gave (%v, %v); want a clean miss", ok, err)
	}
	if err := store.Save(demoRecord{AccessToken: "a", RefreshToken: "r"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	rec, ok, err := store.Load()
	if err != nil || !ok || rec.AccessToken != "a" || rec.RefreshToken != "r" {
		t.Fatalf("load gave (%#v, %v, %v)", rec, ok, err)
	}
	if err := store.Save(demoRecord{AccessToken: "a2"}); err != nil {
		t.Fatalf("resave: %v", err)
	}
	if rec, _, _ := store.Load(); rec.AccessToken != "a2" || rec.RefreshToken != "" {
		t.Fatalf("overwrite gave %#v", rec)
	}
	if err := store.Delete(); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok, _ := store.Load(); ok {
		t.Error("the record survived its delete")
	}
}

func TestExpiredWithinAppliesTheSkew(t *testing.T) {
	now := time.Unix(1000, 0)
	if ExpiredWithin(now.Add(90*time.Second), now, time.Minute) {
		t.Error("a token 90 seconds out died under a 60 second skew")
	}
	if !ExpiredWithin(now.Add(30*time.Second), now, time.Minute) {
		t.Error("a token 30 seconds out survived a 60 second skew")
	}
}

func TestFirstNonEmptySkipsEmpties(t *testing.T) {
	if got := FirstNonEmpty("", "b", "c"); got != "b" {
		t.Errorf("got %q, want b", got)
	}
	if got := FirstNonEmpty("", ""); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestFirstNonEmptyTrimmed(t *testing.T) {
	if got := FirstNonEmptyTrimmed("", "  ", " Bearer ", "other"); got != "Bearer" {
		t.Errorf("FirstNonEmptyTrimmed = %q, want Bearer", got)
	}
	if got := FirstNonEmptyTrimmed("", " "); got != "" {
		t.Errorf("FirstNonEmptyTrimmed blank = %q, want empty", got)
	}
	if got := FirstNonEmpty("", " x "); got != " x " {
		t.Errorf("FirstNonEmpty = %q, want the raw value", got)
	}
}
