package auditlog

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/redact"
	"ceraa/internal/testsupport"
)

func TestMain(m *testing.M) { testsupport.Main(m) }

func useTempLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit", "audit.jsonl")
	t.Setenv("CERAA_AUDIT_FILE", path)
	t.Setenv("CERAA_AUDIT_DISABLED", "")
	t.Setenv("CERAA_AUDIT_MAX_BYTES", "")
	t.Setenv("CERAA_AUDIT_RETENTION_DAYS", "")
	return path
}

func TestChainVerifiesAndDetectsEdits(t *testing.T) {
	path := useTempLog(t)
	for _, typ := range []string{"run.started", "tool.completed", "run.finished"} {
		if err := Record(Event{Type: typ, Actor: Actor{ID: "42", Role: "owner", Source: "telegram"}}); err != nil {
			t.Fatal(err)
		}
	}
	count, head, err := Verify()
	if err != nil || count != 3 || head == "" {
		t.Fatalf("verify = %d, %q, %v", count, head, err)
	}
	events, err := Read(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if events[0].Seq != 1 || events[1].PrevHash != events[0].Hash || events[2].PrevHash != events[1].Hash {
		t.Fatalf("chain links wrong: %+v", events)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("audit file mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(raw), `"owner"`, `"member"`, 1)
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Verify(); err == nil {
		t.Fatal("verify accepted an edited record")
	}
}

func TestRecordRedactsSecretsEverywhere(t *testing.T) {
	path := useTempLog(t)
	redact.RegisterSecretValue("hunter2-secret-value")
	defer redact.ResetLiterals()
	err := Record(Event{
		Type:    "tool.completed",
		Summary: "ran with api_key=sk-ant-1234567890abcdefghij and hunter2-secret-value",
		Detail: map[string]string{
			"secret_name":  "openai",
			"secret_value": "hunter2-secret-value",
			"note":         "token hunter2-secret-value used",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"hunter2-secret-value", "sk-ant-1234567890abcdefghij"} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("audit log leaked %q:\n%s", leaked, raw)
		}
	}
	if !strings.Contains(string(raw), "openai") {
		t.Fatalf("secret name metadata was lost:\n%s", raw)
	}
}

func TestSummarizeArgsHashesContentAndMasksSecrets(t *testing.T) {
	preview, hash := SummarizeArgs(map[string]any{
		"path":       "/tmp/x.txt",
		"content":    "the whole file body",
		"api_key":    "sk-ant-1234567890abcdefghij",
		"session_id": "sess-1",
		"command":    "echo hunter2-secret-value",
	})
	redact.RegisterSecretValue("hunter2-secret-value")
	defer redact.ResetLiterals()
	preview, hash = SummarizeArgs(map[string]any{
		"path": "/tmp/x.txt", "content": "the whole file body",
		"api_key": "sk-ant-1234567890abcdefghij", "session_id": "sess-1",
		"command": "echo hunter2-secret-value",
	})
	if hash == "" {
		t.Fatal("empty args hash")
	}
	for _, leaked := range []string{"the whole file body", "sk-ant-", "sess-1", "hunter2-secret-value"} {
		if strings.Contains(preview, leaked) {
			t.Fatalf("args preview leaked %q: %s", leaked, preview)
		}
	}
	if !strings.Contains(preview, "/tmp/x.txt") || !strings.Contains(preview, "sha256") {
		t.Fatalf("args preview lost the useful part: %s", preview)
	}
}

func TestRotationKeepsChainAndRetentionPrunes(t *testing.T) {
	path := useTempLog(t)
	t.Setenv("CERAA_AUDIT_MAX_BYTES", "400")
	for i := 0; i < 12; i++ {
		if err := Record(Event{Type: "tool.completed", Summary: strings.Repeat("x", 80)}); err != nil {
			t.Fatal(err)
		}
	}
	segments, err := segmentPaths(path)
	if err != nil || len(segments) == 0 {
		t.Fatalf("segments = %v, %v; want rotation", segments, err)
	}
	count, _, err := Verify()
	if err != nil || count != 12 {
		t.Fatalf("verify across segments = %d, %v", count, err)
	}

	// Age every segment past retention; the next rotation prunes them and
	// the chain still verifies from the oldest retained record.
	old := time.Now().Add(-400 * 24 * time.Hour)
	for _, segment := range segments {
		if err := os.Chtimes(segment, old, old); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CERAA_AUDIT_RETENTION_DAYS", "365")
	for i := 0; i < 6; i++ {
		if err := Record(Event{Type: "tool.completed", Summary: strings.Repeat("y", 80)}); err != nil {
			t.Fatal(err)
		}
	}
	remaining, err := segmentPaths(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, segment := range remaining {
		if info, _ := os.Stat(segment); info != nil && info.ModTime().Before(time.Now().Add(-365*24*time.Hour)) {
			t.Fatalf("expired segment %s survived pruning", segment)
		}
	}
	if _, _, err := Verify(); err != nil {
		t.Fatalf("verify after pruning: %v", err)
	}
}

func TestReadFilterScopeAndExport(t *testing.T) {
	useTempLog(t)
	_ = Record(Event{Type: "run.started", Scope: "owner", Actor: Actor{ID: "1", Role: "owner"}})
	_ = Record(Event{Type: "run.started", Scope: "telegram-group:-100", Actor: Actor{ID: "2", Role: "member"}})
	_ = Record(Event{Type: "tool.completed", Scope: "telegram-group:-100", Actor: Actor{ID: "2", Role: "member"}})

	group, err := Read(Filter{Scope: "telegram-group:-100"})
	if err != nil || len(group) != 2 {
		t.Fatalf("group read = %d, %v", len(group), err)
	}
	for _, e := range group {
		if e.Scope == "owner" {
			t.Fatal("group-scoped read carried an owner event")
		}
	}
	latest, err := Read(Filter{Limit: 1})
	if err != nil || len(latest) != 1 || latest[0].Type != "tool.completed" {
		t.Fatalf("limit read = %+v, %v", latest, err)
	}
	var buf bytes.Buffer
	n, err := Export(&buf, Filter{Scope: "owner"}, "csv")
	if err != nil || n != 1 || !strings.Contains(buf.String(), "seq,time,type") {
		t.Fatalf("csv export = %d, %v:\n%s", n, err, buf.String())
	}
	if strings.Contains(buf.String(), "telegram-group") {
		t.Fatal("owner export carried a group event")
	}
	buf.Reset()
	n, err = Export(&buf, Filter{}, "jsonl")
	if err != nil || n != 3 {
		t.Fatalf("jsonl export = %d, %v", n, err)
	}
	if _, err := Export(&buf, Filter{}, "yaml"); err == nil {
		t.Fatal("export accepted an unknown format")
	}
}

func TestTornTailIsTruncatedNotFatal(t *testing.T) {
	path := useTempLog(t)
	if err := Record(Event{Type: "run.started"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":2,"type":"tool.comp`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// The in-process tail cache no longer matches the file size, so the
	// next append rescans, drops the torn bytes and continues the chain.
	if err := Record(Event{Type: "run.finished"}); err != nil {
		t.Fatalf("record after torn tail: %v", err)
	}
	count, _, err := Verify()
	if err != nil || count != 2 {
		t.Fatalf("verify = %d, %v", count, err)
	}
}

func TestDisabledRecordsNothing(t *testing.T) {
	path := useTempLog(t)
	t.Setenv("CERAA_AUDIT_DISABLED", "1")
	if err := Record(Event{Type: "run.started"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("disabled audit wrote %s", path)
	}
}

// The append handle stays open between records; an external rename must
// not strand later records in the unlinked inode.
func TestRecordAfterExternalRenameLandsAtPath(t *testing.T) {
	path := useTempLog(t)
	if err := Record(Event{Type: "run.started"}); err != nil {
		t.Fatal(err)
	}
	moved := path + ".moved"
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := Record(Event{Type: "run.finished"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no audit file recreated at path: %v", err)
	}
	if !strings.Contains(string(raw), "run.finished") {
		t.Fatalf("second record did not land at path: %s", raw)
	}
	movedRaw, err := os.ReadFile(moved)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(movedRaw), "run.finished") {
		t.Fatal("second record landed in the renamed file")
	}
}
