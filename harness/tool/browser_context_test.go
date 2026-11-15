package tool

import (
	"context"
	"strings"
	"testing"
)

// The old driver kept one page object whose context the launch had bound, and
// actions that used it directly reported "context canceled" once the operation
// that opened the page had returned.
//
// This failed in production and looked like a screenshot capability problem:
// open, eval, status and close all worked while screenshot, text, html, click and
// type failed against the same open page, so the agent routed around it to
// headless Chrome via bash. The direct-protocol driver passes the operation's
// own context into every command, so the failure mode is gone; what must hold
// instead is that a driver with no session refuses every action cleanly.
func TestEveryActionBindsItsOwnContext(t *testing.T) {
	driver := &cdpDriver{}
	ctx := context.Background()
	if _, err := driver.Navigate(ctx, "https://example.com"); err == nil ||
		!strings.Contains(err.Error(), "no page") {
		t.Fatalf("navigate on a driver with no page: %v", err)
	}
	if _, err := driver.Info(ctx); err == nil ||
		!strings.Contains(err.Error(), "no page") {
		t.Fatalf("info on a driver with no page: %v", err)
	}
	if err := driver.Screenshot(ctx, "/tmp/shot.png", false, ""); err == nil ||
		!strings.Contains(err.Error(), "no page") {
		t.Fatalf("screenshot on a driver with no page: %v", err)
	}
	if _, err := driver.Text(ctx, ""); err == nil ||
		!strings.Contains(err.Error(), "no page") {
		t.Fatalf("text on a driver with no page: %v", err)
	}
	if _, err := driver.HTML(ctx, ""); err == nil ||
		!strings.Contains(err.Error(), "no page") {
		t.Fatalf("html on a driver with no page: %v", err)
	}
	if err := driver.Click(ctx, "a"); err == nil ||
		!strings.Contains(err.Error(), "no page") {
		t.Fatalf("click on a driver with no page: %v", err)
	}
	if err := driver.Type(ctx, "input", "x", false); err == nil ||
		!strings.Contains(err.Error(), "no page") {
		t.Fatalf("type on a driver with no page: %v", err)
	}
	if _, err := driver.Eval(ctx, "document.title"); err == nil ||
		!strings.Contains(err.Error(), "no page") {
		t.Fatalf("eval on a driver with no page: %v", err)
	}
	if err := driver.Close(); err != nil {
		t.Fatalf("close on a driver with no page: %v", err)
	}
}

// This is the production sequence, and reproducing it needed the operation
// layer's own behaviour.
//
// Navigate used to rebind the driver's page to *its* context, which the
// operation layer cancelled when the call returned, so every later action that
// used the stored page failed with "context canceled". That is why open worked
// and then screenshot, text, html, click and type all failed against the same
// open page, while eval kept working: eval rebinds. The agent read that as a
// missing screenshot capability and routed around it to headless Chrome via
// bash.
func TestActionSurvivesTheNextOperationCancellingTheLast(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a real browser")
	}
	driver, err := newCDPDriver(context.Background())
	if err != nil {
		t.Skipf("no browser available: %v", err)
	}
	defer func() { _ = driver.Close() }()

	// The open, in its own operation context, cancelled on return exactly as the
	// operation layer does.
	openCtx, openCancel := context.WithCancel(context.Background())
	if _, err := driver.Navigate(openCtx, "https://example.com"); err != nil {
		openCancel()
		t.Skipf("navigate failed, cannot exercise the rest: %v", err)
	}
	openCancel()

	// The next operation, with a live context of its own.
	next := context.Background()

	// These are the calls that failed in production, in the order they were made.
	if err := driver.Screenshot(next, t.TempDir()+"/shot.png", false, ""); err != nil {
		t.Errorf("screenshot in the next operation: %v", err)
	}
	if _, err := driver.Text(next, ""); err != nil {
		t.Errorf("read text in the next operation: %v", err)
	}
	if _, err := driver.HTML(next, ""); err != nil {
		t.Errorf("read html in the next operation: %v", err)
	}
	if _, err := driver.Eval(next, "document.title"); err != nil {
		t.Errorf("eval in the next operation: %v", err)
	}
	if _, err := driver.Info(next); err != nil {
		t.Errorf("info in the next operation: %v", err)
	}
}

// The error the agent saw verbatim, so a regression is recognisable in a log rather
// than looking like an environment problem.
func TestCancelledContextIsNoLongerWhatFails(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a real browser")
	}
	driver, err := newCDPDriver(context.Background())
	if err != nil {
		t.Skipf("no browser available: %v", err)
	}
	defer func() { _ = driver.Close() }()

	openCtx, openCancel := context.WithCancel(context.Background())
	if _, err := driver.Navigate(openCtx, "https://example.com"); err != nil {
		openCancel()
		t.Skipf("navigate failed: %v", err)
	}
	openCancel()

	if _, err := driver.Text(context.Background(), ""); err != nil &&
		strings.Contains(err.Error(), "context canceled") {
		t.Errorf("read text still reports the cancelled previous operation: %v", err)
	}
}
