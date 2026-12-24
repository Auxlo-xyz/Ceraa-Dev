package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ceraa/harness/inbox"
	"ceraa/harness/operation"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

func TestThrashNudgesOnRepeatedSignature(t *testing.T) {
	tr := newThrashTracker()
	if n, _ := tr.observe("bash", "build failed\n more detail", nil, false); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	if n, _ := tr.observe("bash", "build failed\n other", nil, false); n != "" {
		t.Fatalf("second failure must not nudge: %s", n)
	}
	n, tripped := tr.observe("bash", "build failed\n again", nil, false)
	if !strings.Contains(n, "come up 3 times") || !tripped {
		t.Fatalf("third failure must nudge and trip rollback: %s tripped=%v", n, tripped)
	}
	// The same streak does not nudge twice.
	if n, _ := tr.observe("bash", "build failed", nil, false); strings.Contains(n, "come up") {
		t.Fatalf("re-nudge on the same streak: %s", n)
	}
	// A success resets the streak.
	if n, _ := tr.observe("bash", "", nil, false); n != "" {
		t.Fatalf("success must not nudge: %s", n)
	}
	if n, _ := tr.observe("bash", "build failed", nil, false); n != "" {
		t.Fatalf("streak should restart after success: %s", n)
	}
	// A different signature restarts the streak.
	tr.observe("bash", "build failed", nil, false)
	tr.observe("bash", "build failed", nil, false)
	if n, _ := tr.observe("edit_file", "permission denied", nil, false); strings.Contains(n, "come up") {
		t.Fatalf("a different signature must not carry the streak: %s", n)
	}
}

func TestThrashNudgesOnRepeatedFileEdits(t *testing.T) {
	tr := newThrashTracker()
	for i := 0; i < editRepeatNudgeLimit-1; i++ {
		if n, _ := tr.observe("edit_file", "", []string{"/tmp/main.go"}, false); n != "" {
			t.Fatalf("edit %d must not nudge: %s", i+1, n)
		}
	}
	n, tripped := tr.observe("edit_file", "", []string{"/tmp/main.go"}, false)
	if !strings.Contains(n, "/tmp/main.go") || !strings.Contains(n, "3 times") || tripped {
		t.Fatalf("the third distinct successful edit must nudge only, no rollback: %s tripped=%v", n, tripped)
	}
	// Edits four and five stay quiet and still do not roll back.
	for i := editRepeatNudgeLimit + 1; i < editRepeatRollbackLimit; i++ {
		if n, tripped := tr.observe("edit_file", "", []string{"/tmp/main.go"}, false); n != "" || tripped {
			t.Fatalf("edit %d must not re-nudge or roll back: %s tripped=%v", i, n, tripped)
		}
	}
	// The sixth unverified edit trips rollback exactly once.
	n, tripped = tr.observe("edit_file", "", []string{"/tmp/main.go"}, false)
	if !strings.Contains(n, "6 times") || !tripped {
		t.Fatalf("the sixth unverified edit must trip rollback: %s tripped=%v", n, tripped)
	}
	if n, tripped := tr.observe("edit_file", "", []string{"/tmp/main.go"}, false); n != "" || tripped {
		t.Fatalf("rollback must not re-trip on the same file: %s tripped=%v", n, tripped)
	}
	// Other files are unaffected.
	if n, _ := tr.observe("edit_file", "", []string{"/tmp/other.go"}, false); n != "" {
		t.Fatalf("other file must not nudge: %s", n)
	}
}

// A multi-file batch counts each path it touched, so one call that edits three
// files is three files of churn, not one invisible operation.
func TestThrashCountsEveryPathOfABatch(t *testing.T) {
	tr := newThrashTracker()
	paths := []string{"/tmp/a.go", "/tmp/b.go"}
	for i := 0; i < editRepeatNudgeLimit-1; i++ {
		if n, _ := tr.observe("batch_edit_file", "", paths, false); n != "" {
			t.Fatalf("batch %d must not nudge: %s", i+1, n)
		}
	}
	n, tripped := tr.observe("batch_edit_file", "", paths, false)
	if !strings.Contains(n, "/tmp/a.go") || !strings.Contains(n, "/tmp/b.go") || tripped {
		t.Fatalf("the nudge must name every path over the limit without rollback: %s tripped=%v", n, tripped)
	}
}

// A passing check is what the edit-repeat nudge asks for between edits, so a
// bash success clears the count and a fresh round of edits can nudge again.
func TestThrashBashSuccessClearsEditGrind(t *testing.T) {
	tr := newThrashTracker()
	for i := 0; i < editRepeatNudgeLimit; i++ {
		if n, _ := tr.observe("bash", "exit status 1\nboom", []string{"core.go"}, false); i < editRepeatNudgeLimit-1 && n != "" {
			t.Fatalf("edit %d must not nudge yet: %s", i+1, n)
		}
	}
	if n, _ := tr.observe("bash", "", nil, false); n != "" {
		t.Fatalf("the passing check itself must not nudge: %s", n)
	}
	if n, _ := tr.observe("bash", "exit status 1\nboom", []string{"core.go"}, false); n != "" {
		t.Fatalf("a post-check edit starts fresh, got: %s", n)
	}
	if n, _ := tr.observe("bash", "exit status 1\nboom", []string{"core.go"}, false); n != "" {
		t.Fatalf("still under the limit after the reset, got: %s", n)
	}
	if n, _ := tr.observe("bash", "exit status 1\nboom", []string{"core.go"}, false); !strings.Contains(n, "without a check passing") {
		t.Fatalf("third post-check edit must nudge again: %s", n)
	}
}

// An unrelated non-zero exit must not read as the same grinding failure: the
// bare error of both is "exit status 1". The command distinguishes them, so
// the signature the runner hands observe differs and the streak stays honest.
func TestThrashBashCommandsDoNotCollide(t *testing.T) {
	rgErr := "rg no-matches\nexit status 1"
	compilerErr := "go build ./...\nexit status 1: cannot find package"
	if n := trObserveCmd("rg no-matches", rgErr, false); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	if n := trObserveCmd("go build ./...", compilerErr, false); n != "" {
		t.Fatalf("a different command is a different attempt, got: %s", n)
	}
}

// trObserveCmd feeds observe the way the runner does: command first line, then
// the bare error.
func trObserveCmd(cmd, errText string, expensive bool) string {
	tr := newThrashTracker()
	note, _ := tr.observe("bash", cmd+"\n"+errText, nil, expensive)
	return note
}

func TestSigForNormalisesNoise(t *testing.T) {
	a := sigFor("bash", "go build: exit 1\n\tmain.go:42: error")
	b := sigFor("bash", "go build: exit 1\n\tmain.go:43: error")
	if a != b {
		t.Fatalf("the first line is the signature, not the detail:\n%s\n%s", a, b)
	}
	if sigFor("bash", "  spaced\t\terr  ") != "bash: spaced err" {
		t.Fatalf("whitespace not collapsed: %q", sigFor("bash", "  spaced\t\terr  "))
	}
}

func TestThrashNudgesEarlierOnExpensiveTurns(t *testing.T) {
	tr := newThrashTracker()
	if n, _ := tr.observe("bash", "build failed", nil, true); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	n, _ := tr.observe("bash", "build failed", nil, true)
	if !strings.Contains(n, "come up 2 times") {
		t.Fatalf("second failure on an expensive turn must nudge: %s", n)
	}
	if n, _ := tr.observe("bash", "build failed", nil, true); strings.Contains(n, "come up") {
		t.Fatalf("re-nudge on the same streak: %s", n)
	}
}

func TestThrashCheapTurnKeepsThreeStreak(t *testing.T) {
	tr := newThrashTracker()
	tr.observe("bash", "build failed", nil, false)
	if n, _ := tr.observe("bash", "build failed", nil, false); n != "" {
		t.Fatalf("cheap turn must not nudge at two: %s", n)
	}
}

// Rejected tool summaries are corrective schema errors: the tool never ran.
// Two of them in a row on an expensive turn used to trip the two-strike
// pacing breaker and roll back edits the run had already made. They also
// armed the generic corrective forced final, disabling tools on the next
// request and stopping the run mid-task until the user said continue.
// Rollback and forced finals are for real execution failures and six
// unverified edits, not for a summary the harness refused: the model
// repairs the label inside the run and the work continues.
func TestCorrectiveSummaryRejectionsNeverRollBackEdits(t *testing.T) {
	workDir := t.TempDir()
	target := filepath.Join(workDir, "notes.txt")
	if err := os.WriteFile(target, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CERAA_SESSION_FILE", t.TempDir())

	var requests atomic.Int32
	var sawRollbackNote atomic.Bool
	var sawToolsDisabled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["tool_choice"] == "none" {
			sawToolsDisabled.Store(true)
		}
		if encoded, err := json.Marshal(body); err == nil &&
			(strings.Contains(string(encoded), "Rolled back:") || strings.Contains(string(encoded), "pacing_breaker")) {
			sawRollbackNote.Store(true)
		}
		call := func(id, name, args string) map[string]any {
			return map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": 0, "id": id,
						"function": map[string]any{"name": name, "arguments": args},
					}},
				}}},
				// An expensive turn: past the 40k context line, where the
				// same-error breaker trips at two instead of three.
				"usage": map[string]any{"prompt_tokens": 50000, "completion_tokens": 10, "total_tokens": 50010},
			}
		}
		var payload map[string]any
		switch requests.Add(1) {
		case 1:
			args, _ := json.Marshal(map[string]any{
				"summary": "Writing the draft notes",
				"path":    target,
				"content": "edited\n",
			})
			payload = call("write-1", "write", string(args))
		case 2, 3:
			// The exact live shape: a bash call whose summary is a raw
			// command line, rejected before bash ever runs.
			args, _ := json.Marshal(map[string]any{
				"summary": "running cd /path && go test",
				"command": "true",
			})
			payload = call(fmt.Sprintf("bash-bad-%d", requests.Load()), "bash", string(args))
		case 4:
			// The repair lands in-run, with a natural slash summary:
			// tools must still be live after two rejections.
			args, _ := json.Marshal(map[string]any{
				"summary": "Checking the file I/O behavior",
				"command": "true",
			})
			payload = call("bash-good", "bash", string(args))
		default:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("CERAA_API_URL", server.URL)
	t.Setenv("CERAA_API_KEY", "test")
	t.Setenv("CERAA_MODEL", "test")
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	done := make(chan string, 1)
	// New().Run directly: RunAsync drops ToolSummaries on the floor, and the
	// summary gate is the whole point of this test.
	_, err = New(RunnerConfig{
		SessionID: "corrective-no-rollback", SystemPrompt: "test",
		ModelCatalogURL: "http://127.0.0.1:1", ToolSummaries: true, WorkDir: workDir,
		Inbox: ib, OperationPool: operation.New(nil),
		Callbacks: Callbacks{OnDone: func(answer string) { done <- answer }},
	}, store, tool.DefaultRegistry()).Run(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case answer := <-done:
		if answer != "done" {
			t.Fatalf("answer=%q requests=%d", answer, requests.Load())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish")
	}
	if sawRollbackNote.Load() {
		t.Fatal("corrective summary rejections produced a pacing breaker or rollback note")
	}
	if sawToolsDisabled.Load() {
		t.Fatal("corrective summary rejections disabled tools and stopped the run")
	}
	if requests.Load() != 5 {
		t.Fatalf("requests=%d, want 5 (write, two rejections, repaired call, final)", requests.Load())
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "edited\n" {
		t.Fatalf("edit was rolled back by corrective errors: file=%q", got)
	}
}

// Credential redaction is a warning, never a rollback: repeated failures the
// filter touched do not trip the breaker, and the note tells the model to
// notify the user the credentials were redacted with edits kept.
func TestCredentialRedactionWarnsAndNeverRollsBack(t *testing.T) {
	tr := newThrashTracker()
	for i := 0; i < thrashLimit+2; i++ {
		n, tripped := tr.observe("bash", "auth failed for «redacted 12 chars»", nil, false, true)
		if tripped {
			t.Fatalf("redacted failure %d tripped rollback: %s", i+1, n)
		}
		if !strings.Contains(n, "credentials in that result were redacted") ||
			!strings.Contains(n, "Nothing was rolled back") ||
			!strings.Contains(n, "Tell the user the credentials were redacted") {
			t.Fatalf("redacted failure %d missing warning/notify note: %s", i+1, n)
		}
	}
	if tr.Trips() != 0 {
		t.Fatalf("redacted failures counted as trips: %d", tr.Trips())
	}
	// Six unverified edits with a redaction on the sixth: warn only, the
	// edits stand.
	tr = newThrashTracker()
	var n string
	var tripped bool
	for i := 0; i < editRepeatRollbackLimit; i++ {
		n, tripped = tr.observe("edit", "", []string{"/tmp/decoded.xml"}, false, i == editRepeatRollbackLimit-1)
	}
	if tripped {
		t.Fatalf("sixth edit with redaction tripped rollback: %s", n)
	}
	if !strings.Contains(n, "Nothing was rolled back") || strings.Contains(n, "being put back") {
		t.Fatalf("sixth edit note must warn and preserve edits: %s", n)
	}
}
