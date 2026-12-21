package memrie

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ceraa/internal/config"
)

// Item 3: migration must carry status, trust, the supersedes link,
// and the author, or the engine inserts retired claims active and
// key supersession has no ordering to retire by.

func TestClaimParamsCarryStatusTrustLinkAuthor(t *testing.T) {
	base := config.Claim{
		ID: "clm_1", Type: config.ClaimPreference, Text: "editor = nano",
		Key: "editor", Source: "compaction", Confidence: "high",
		Privacy: config.PrivacyOwner, CreatedAt: time.UnixMilli(1000).UTC(),
	}
	for _, status := range []config.ClaimStatus{config.ClaimActive, config.ClaimSuperseded, config.ClaimForgotten} {
		c := base
		c.Status = status
		p := claimParams(c)
		if p["status"] != string(status) {
			t.Errorf("status %s sent as %v", status, p["status"])
		}
		if _, ok := p["valid_from"]; ok {
			t.Errorf("valid_from must not be sent: it would settle equal-trust conflicts by age")
		}
	}
	// Owner-scope legacy claim stamps the owner; a group claim with
	// no known speaker stays unattributed, never promoted.
	if got := claimParams(base)["author_id"]; got != "owner" {
		t.Errorf("owner author = %v", got)
	}
	group := base
	group.Privacy = "telegram-group:42"
	if _, ok := claimParams(group)["author_id"]; ok {
		t.Errorf("group claim without speaker must not stamp an author")
	}
	group.AuthorID = "tg:777"
	p := claimParams(group)
	if p["author_id"] != "tg:777" || p["scope"] != "telegram-group:42" {
		t.Errorf("group author/scope = %v %v", p["author_id"], p["scope"])
	}
	shared := base
	shared.Privacy = config.PrivacyShared
	if _, ok := claimParams(shared)["author_id"]; ok {
		t.Errorf("shared claim without speaker must not stamp an author")
	}
	topic := base
	topic.Scope = "project:acme"
	if got := claimParams(topic)["key"]; got != "project:acme|editor" {
		t.Errorf("topic-namespaced key = %v", got)
	}
	if got := claimParams(base)["key"]; got != "editor" {
		t.Errorf("global key = %v", got)
	}
	link := base
	link.Supersedes = "clm_0"
	if got := claimParams(link)["supersedes"]; got != "clm_0" {
		t.Errorf("supersedes = %v", got)
	}
}

func TestTrustRankPreservesClaimTrustOrder(t *testing.T) {
	cases := []struct {
		source, confidence string
		want               int
	}{
		{"remember", "high", 8},
		{"goal-close", "high", 7},
		{"remember", "medium", 6},
		{"", "high", 5},
		{"compaction", "high", 4},
		{"goal-close", "medium", 4},
		{"micro-harvest", "high", 4},
		{"", "medium", 3},
		{"compaction", "medium", 2},
		{"extractor", "high", 2},
		{"extractor", "medium", 1},
	}
	for _, tc := range cases {
		c := config.Claim{Source: tc.source, Confidence: tc.confidence}
		if got := trustRank(c); got != tc.want {
			t.Errorf("trustRank(%q,%q) = %d, want %d (ClaimTrust %v)", tc.source, tc.confidence, got, tc.want, config.ClaimTrust(c))
		}
		if got := claimParams(c)["trust"]; got != tc.want {
			t.Errorf("claimParams trust = %v, want %d", got, tc.want)
		}
	}
}

// recordingEngine is a protocol-1 fake that appends every claim
// call's params to a marker file, so the test reads what migration
// actually sent.
func recordingEngine(t *testing.T, marker string) string {
	t.Helper()
	script := `#!/usr/bin/env python3
import sys, json, os
marker = __MARKER__
for line in sys.stdin:
    req = json.loads(line)
    m, p = req.get("method"), req.get("params") or {}
    if m == "hello":
        result = {"protocol": 1, "version": "9.9.9", "capabilities": ["hello","match","bond","hot_delta","harvest","forget","recall","feedback","doctor","stats","consolidate","claim","bond_manual","note","episode","export","media_put"]}
    elif m == "claim":
        open(marker, "a").write(json.dumps(p) + "\n")
        result = {"claim": {"id": p.get("id",""), "status": p.get("status","")}, "outcome": {"inserted": True}}
    elif m == "forget":
        open(marker, "a").write(json.dumps({"forget": p}) + "\n")
        result = {"forgotten": [], "count": 0}
    else:
        result = {"ok": True}
    print(json.dumps({"id": req["id"], "ok": True, "result": result}), flush=True)
`
	script = strings.ReplaceAll(script, "__MARKER__", strconv.Quote(marker))
	path := filepath.Join(t.TempDir(), "memrie")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMigrateSendsRetiredStatusAndNeverForgetsAfter(t *testing.T) {
	dir := t.TempDir()
	claims := filepath.Join(dir, "claims.jsonl")
	// Newer active first in the file, retired versions after: the
	// wire must carry each status regardless of file order, and
	// migration must not lean on a follow-up forget (the old code
	// forgot forgotten claims after inserting them active and
	// never retired superseded ones at all).
	os.WriteFile(claims, []byte(strings.Join([]string{
		`{"id":"clm_new","type":"preference","text":"editor = vim","key":"editor","privacy":"owner","source":"compaction","confidence":"high","supersedes":"clm_old","status":"active","created_at":"2026-12-19T02:00:00Z","updated_at":"2026-12-19T02:00:00Z"}`,
		`{"id":"clm_old","type":"preference","text":"editor = nano","key":"editor","privacy":"owner","source":"compaction","confidence":"high","status":"superseded","created_at":"2026-12-19T01:00:00Z","updated_at":"2026-12-19T02:00:00Z"}`,
		`{"id":"clm_gone","type":"profile","text":"forgotten thing","privacy":"owner","status":"forgotten","created_at":"2026-12-19T01:30:00Z","updated_at":"2026-12-19T01:30:00Z"}`,
		`{"id":"clm_grp","type":"fact","text":"group standup friday","privacy":"telegram-group:42","author_id":"tg:777","status":"active","created_at":"2026-12-19T03:00:00Z","updated_at":"2026-12-19T03:00:00Z"}`,
	}, "\n")+"\n"), 0o644)

	marker := filepath.Join(dir, "sent.jsonl")
	c := NewClient(recordingEngine(t, marker), filepath.Join(dir, "memrie.db"))
	t.Cleanup(c.Close)
	layout := Layout{ClaimsFile: claims}
	// Twice: re-migration sends the same retired statuses, so the
	// engine converges instead of resurrecting.
	for run := 0; run < 2; run++ {
		rep, err := c.Migrate(context.Background(), layout)
		if err != nil || rep.Claims != 4 || rep.Skipped != 0 {
			t.Fatalf("migrate run %d: %+v err=%v", run, rep, err)
		}
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	sent := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var p map[string]any
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			t.Fatal(err)
		}
		if _, isForget := p["forget"]; isForget {
			t.Fatalf("migration must not forget after insert: %s", line)
		}
		sent[p["id"].(string)] = p
	}
	if sent["clm_old"]["status"] != "superseded" || sent["clm_gone"]["status"] != "forgotten" ||
		sent["clm_new"]["status"] != "active" || sent["clm_new"]["supersedes"] != "clm_old" {
		t.Fatalf("sent statuses wrong: %v", sent)
	}
	if sent["clm_new"]["trust"] != float64(4) {
		t.Fatalf("compaction-high trust rank = %v, want 4", sent["clm_new"]["trust"])
	}
	if sent["clm_grp"]["author_id"] != "tg:777" || sent["clm_grp"]["scope"] != "telegram-group:42" {
		t.Fatalf("group claim author/scope wrong: %v", sent["clm_grp"])
	}
	if sent["clm_new"]["author_id"] != "owner" {
		t.Fatalf("owner claim author = %v", sent["clm_new"]["author_id"])
	}
}
