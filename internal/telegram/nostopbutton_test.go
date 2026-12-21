package telegram

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Cancelling a run is by command only. A companion "tap Stop" message was tried
// and removed as clutter, so nothing in the package may post a Stop button again.
func TestNoStopButtonIsEverPosted(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	fset := token.NewFileSet()
	var offenders []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			// Both a declaration and a call are an offence. Checking calls alone
			// misses the worse case: a helper defined to post a Stop button and then
			// never called is dead code that looks like the feature is still there.
			switch typed := node.(type) {
			case *ast.FuncDecl:
				if isStopButtonHelper(typed.Name.Name) {
					position := fset.Position(typed.Pos())
					offenders = append(offenders, position.Filename+":"+strconv.Itoa(position.Line)+" declares "+typed.Name.Name+"()")
				}
			case *ast.CallExpr:
				ident, ok := typed.Fun.(*ast.Ident)
				if !ok || !isStopButtonHelper(ident.Name) {
					return true
				}
				position := fset.Position(typed.Pos())
				offenders = append(offenders, position.Filename+":"+strconv.Itoa(position.Line)+" calls "+ident.Name+"()")
			}
			return true
		})
	}
	if len(offenders) > 0 {
		t.Errorf("a Stop button is being posted again: %v", offenders)
	}
}

// isStopButtonHelper recognises a helper whose job is posting a Stop control.
func isStopButtonHelper(name string) bool {
	return strings.HasPrefix(name, "sendStop") || strings.HasPrefix(name, "postStop")
}

// The run:stop callback is retained only to answer buttons that predate the
// removal, and it must not cancel anything. This invokes the real handler
// with a live run registered for the chat: renaming the cancel helper, or
// wiring the legacy tap back into it under any name, fails here because the
// run's stop and cancel hooks are observed directly.
func TestLegacyRunStopCallbackDoesNotCancel(t *testing.T) {
	var mu sync.Mutex
	var edited []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.HasSuffix(r.URL.Path, "/editMessageText") {
			mu.Lock()
			edited = append(edited, body.Text)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer server.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = oldBase }()

	const chatID = int64(424242)
	var stops, cancels atomic.Int32
	activeRuns.Store(chatID, &activeRun{
		stop:      func() { stops.Add(1) },
		cancel:    func() { cancels.Add(1) },
		sessionID: "sess-legacy-stop",
	})
	t.Cleanup(func() { activeRuns.Delete(chatID) })

	q := &callbackQuery{ID: "cb-legacy", Data: "run:stop"}
	q.From.ID = chatID
	q.Message = &tgCallbackMessage{MessageID: 7}
	q.Message.Chat.ID = chatID
	handleCallback("token", q)

	if got := stops.Load(); got != 0 {
		t.Errorf("the legacy run:stop tap stopped the run %d times; it should only point at /stop", got)
	}
	if got := cancels.Load(); got != 0 {
		t.Errorf("the legacy run:stop tap cancelled the run %d times; it should only point at /stop", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(edited) != 1 {
		t.Fatalf("the legacy tap produced %d message edits, want exactly 1 answering the old button", len(edited))
	}
	if !strings.Contains(edited[0], "/stop") {
		t.Errorf("the legacy handler reply %q does not tell the user about /stop", edited[0])
	}
}
