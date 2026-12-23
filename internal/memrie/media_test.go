package memrie

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Capture hashes the local file, builds the descriptor from the
// caption and filename, and stamps scope, author, session, and
// album onto the media_put. The marker file is what the fake
// engine actually received, so this pins the wire shape.
func TestCaptureMediaHashesAndStampsScope(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker.jsonl")
	t.Setenv("FAKE_MEMRIE_MARKER", marker)
	client := testClient(t, "ok")
	path := filepath.Join(t.TempDir(), "harbour-dusk.jpg")
	body := []byte("fake jpeg bytes")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	err := captureMediaSync(context.Background(), client, MediaCapture{
		MediaKind: "photo", Path: path, FileID: "FILE_ID_1",
		Caption: "the harbour at dusk", AlbumID: "album-1",
		Scope: "telegram-group:-1001", AuthorID: "4242",
		Session: "tg-1", Source: "telegram", Width: 1280, Height: 960,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &params); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if params["content_hash"] != hex.EncodeToString(sum[:]) {
		t.Errorf("content_hash = %v, want sha256 of the file", params["content_hash"])
	}
	if params["scope"] != "telegram-group:-1001" || params["author_id"] != "4242" ||
		params["session"] != "tg-1" || params["album_id"] != "album-1" ||
		params["file_id"] != "FILE_ID_1" || params["media_kind"] != "photo" {
		t.Errorf("stamps wrong: %v", params)
	}
	descriptor, _ := params["descriptor"].(string)
	if !strings.Contains(descriptor, "the harbour at dusk") || !strings.Contains(descriptor, "harbour dusk") {
		t.Errorf("descriptor = %q, want caption and filename words", descriptor)
	}
	if params["size_bytes"] != float64(len(body)) {
		t.Errorf("size_bytes = %v, want %d", params["size_bytes"], len(body))
	}
	if params["width"] != float64(1280) || params["height"] != float64(960) {
		t.Errorf("dims = %v x %v", params["width"], params["height"])
	}
}

// A capture with no scope is refused before the wire: the engine
// defaults a missing scope to owner, and a group file landing
// there by omission is the leak this guard exists to prevent.
func TestMediaPutRefusesMissingScopeAndHash(t *testing.T) {
	client := testClient(t, "ok")
	if _, err := client.MediaPut(context.Background(), MediaCapture{
		MediaKind: "photo", ContentHash: "abc", Caption: "x",
	}); err == nil {
		t.Error("missing scope should be refused")
	}
	if _, err := client.MediaPut(context.Background(), MediaCapture{
		MediaKind: "photo", Caption: "x", Scope: "owner",
	}); err == nil {
		t.Error("missing content_hash and path should be refused")
	}
}

// Off mode captures nothing and never spawns; an absent sidecar
// degrades to a log line and a false, never a blocked turn.
func TestCaptureMediaDegradesOffAndAbsent(t *testing.T) {
	capture := MediaCapture{MediaKind: "photo", Path: "/nonexistent/x.jpg", Scope: "owner"}
	t.Setenv("CERAA_MEMORY_ENGINE", "off")
	if CaptureMedia("/nonexistent/memrie", capture) {
		t.Error("off mode must not capture")
	}
	t.Setenv("CERAA_MEMORY_ENGINE", "shadow")
	if CaptureMedia("", capture) {
		t.Error("unresolved binary must degrade, not capture")
	}
	if CaptureMedia("/nonexistent/memrie", MediaCapture{MediaKind: "photo"}) {
		t.Error("scopeless capture must be refused")
	}
	// A dead binary is accepted into the background and fails
	// there; the call itself returns at once.
	start := time.Now()
	if !CaptureMedia("/nonexistent/memrie", capture) {
		t.Error("shadow capture should be accepted for background work")
	}
	if time.Since(start) > 2*time.Second {
		t.Error("capture blocked the caller")
	}
}

// A media hit surfaces its reattach handle in both the related
// block and recall, in send_media argument shape.
func TestMediaHitRendersReattachReference(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harbour.jpg")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_MEDIA_PATH", path)
	t.Setenv("CERAA_MEMORY_ENGINE", "memrie")
	t.Setenv("CERAA_CLAIMS_FILE", filepath.Join(t.TempDir(), "claims.jsonl"))
	bin := fakeEngine(t, "media")
	if sharedClient != nil {
		sharedClient.Close()
		sharedClient = nil
	}
	t.Cleanup(func() {
		if sharedClient != nil {
			sharedClient.Close()
			sharedClient = nil
		}
	})

	block := ConsultTurn(context.Background(), ConsultInput{
		Bin: bin, Query: "harbour", Scope: "owner", Tier: "standard",
		OldBlock: "old", BudgetChars: 4000,
	})
	if !strings.Contains(block, "available to resend: "+path) || strings.Contains(block, "send_media path=") {
		t.Errorf("related block missing plain reattach handle:\n%s", block)
	}
	if !strings.Contains(block, "from album album-1") {
		t.Errorf("related block missing album id:\n%s", block)
	}
	out, err := RecallSearch(context.Background(), bin, "harbour", "owner", "standard",
		func() (string, error) { return "old", nil })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "available to resend: "+path) {
		t.Errorf("recall missing plain reattach handle:\n%s", out)
	}
}

// Scope isolation on reattach: a media reference stamped for one
// group is stripped whole from another scope's hits, and a path
// the file tools would refuse is dropped while the file_id
// still rides.
func TestStripMediaForScopeIsolatesGroups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harbour.jpg")
	hits := []Hit{{
		ID: "clm_media", Kind: "media", Text: "harbour", Scope: "telegram-group:-1001",
		Media: &MediaRef{MediaKind: "photo", Path: path, FileID: "FILE_ID_1", Scope: "telegram-group:-1001"},
	}}
	if got := StripMediaForScope(hits, "telegram-group:-2002"); got[0].Media != nil {
		t.Errorf("another group's media reference survived: %+v", got[0].Media)
	}
	hits[0].Media = &MediaRef{MediaKind: "photo", Path: path, FileID: "FILE_ID_1", Scope: "telegram-group:-1001"}
	if got := StripMediaForScope(hits, "owner"); got[0].Media != nil {
		t.Errorf("group media reference leaked into owner scope: %+v", got[0].Media)
	}
	hits[0].Media = &MediaRef{MediaKind: "photo", Path: "/etc/passwd", FileID: "FILE_ID_1", Scope: "owner"}
	got := StripMediaForScope(hits, "owner")
	if got[0].Media == nil || got[0].Media.Path != "" || got[0].Media.FileID != "FILE_ID_1" {
		t.Errorf("refused path should drop, file_id should ride: %+v", got[0].Media)
	}
	if line := renderMediaRef(got[0]); !strings.Contains(line, `original photo available to resend with send_media using file_id "FILE_ID_1" and kind "photo"`) {
		t.Errorf("file_id reattach line = %q", line)
	}
}

// The descriptor falls back in order: existing description, then
// caption, then filename words, then a bare kind line, so even a
// captionless photo is findable.
func TestMediaDescriptorFallbacks(t *testing.T) {
	if got := mediaDescriptor(MediaCapture{MediaKind: "voice", Descriptor: "transcript words", Caption: "cap"}); !strings.HasPrefix(got, "transcript words") {
		t.Errorf("descriptor = %q, want transcript first", got)
	}
	if got := mediaDescriptor(MediaCapture{MediaKind: "document", Filename: "quarterly-report_2026.pdf"}); !strings.Contains(got, "quarterly report 2026") {
		t.Errorf("descriptor = %q, want filename words", got)
	}
	if got := mediaDescriptor(MediaCapture{MediaKind: "photo"}); got != "photo sent by the user" {
		t.Errorf("descriptor = %q, want bare kind line", got)
	}
}
