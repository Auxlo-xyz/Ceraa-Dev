package tool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stepsDriver records each action in order and can fail on a named event.
type stepsDriver struct {
	events []string
	info   pageInfo
	text   string
	failOn map[string]error
}

func (d *stepsDriver) do(event string) error {
	d.events = append(d.events, event)
	if err, ok := d.failOn[event]; ok {
		return err
	}
	return nil
}

func (d *stepsDriver) Navigate(ctx context.Context, rawURL string) (pageInfo, error) {
	return d.info, d.do("open:" + rawURL)
}
func (d *stepsDriver) Screenshot(ctx context.Context, path string, fullPage bool, selector string) error {
	return d.do("screenshot")
}
func (d *stepsDriver) Text(ctx context.Context, selector string) (string, error) {
	return d.text, d.do("text")
}
func (d *stepsDriver) HTML(ctx context.Context, selector string) (string, error) {
	return "", d.do("html")
}
func (d *stepsDriver) Click(ctx context.Context, selector string) error {
	return d.do("click:" + selector)
}
func (d *stepsDriver) Type(ctx context.Context, selector, text string, submit bool) error {
	return d.do("type")
}
func (d *stepsDriver) Eval(ctx context.Context, script string) (string, error) {
	return "", d.do("eval")
}
func (d *stepsDriver) Info(ctx context.Context) (pageInfo, error) {
	return d.info, nil
}
func (d *stepsDriver) Close() error {
	return nil
}

func newStepsTool(d browserDriver) *BrowserTool {
	return &BrowserTool{manager: &BrowserManager{
		idle: time.Hour,
		newDriver: func(context.Context) (browserDriver, error) {
			return d, nil
		},
	}}
}

func TestBrowserStepsTranslate(t *testing.T) {
	b := &BrowserTool{}
	spec, err := b.Translate(map[string]any{"steps": []any{
		map[string]any{"action": "open", "url": "https://example.com"},
		map[string]any{"action": "type", "selector": "#q", "text": "hi"},
		map[string]any{"action": "click", "selector": "#go"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	steps := specBrowserSteps(spec.Args["steps"])
	if len(steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(steps))
	}
	if steps[0]["action"] != "open" || steps[2]["action"] != "click" {
		t.Fatalf("order lost: %v", steps)
	}
	if _, err := b.Translate(map[string]any{"action": "open", "url": "https://example.com", "steps": []any{map[string]any{"action": "status"}}}); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("action+steps = %v, want the exclusivity error", err)
	}
	if _, err := b.Translate(map[string]any{"steps": []any{map[string]any{"action": "close"}}}); err == nil || !strings.Contains(err.Error(), "step 1") {
		t.Errorf("close inside steps = %v, want it rejected against step 1", err)
	}
	// The snapshot alias still resolves to the text action inside a step.
	spec, err = b.Translate(map[string]any{"steps": []any{map[string]any{"action": "snapshot"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := specBrowserSteps(spec.Args["steps"])[0]["action"]; got != "text" {
		t.Errorf("snapshot alias resolved to %v", got)
	}
}

func TestBrowserStepsRun(t *testing.T) {
	d := &stepsDriver{info: pageInfo{URL: "https://example.com/", Title: "Example"}, text: "hello"}
	b := newStepsTool(d)
	spec, err := b.Translate(map[string]any{"steps": []any{
		map[string]any{"action": "open", "url": "https://example.com"},
		map[string]any{"action": "type", "selector": "#q", "text": "hi"},
		map[string]any{"action": "click", "selector": "#go"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := b.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(d.events, ",")
	if !strings.Contains(joined, "open:") || !strings.Contains(joined, "type") || !strings.Contains(joined, "click:") {
		t.Fatalf("events = %q", joined)
	}
	if !strings.Contains(out, "Example") || !strings.Contains(out, "hello") {
		t.Fatalf("final state missing from output %q", out)
	}
}

// The first failure stops the sequence, and the error names which step died.
func TestBrowserStepsStopsOnFailure(t *testing.T) {
	d := &stepsDriver{failOn: map[string]error{"click:button": errors.New("no element matched")}}
	b := newStepsTool(d)
	spec, err := b.Translate(map[string]any{"steps": []any{
		map[string]any{"action": "open", "url": "https://example.com"},
		map[string]any{"action": "click", "selector": "button"},
		map[string]any{"action": "eval", "script": "1+1"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.RunContext(context.Background(), spec)
	if err == nil || !strings.Contains(err.Error(), "step 2 (click) failed") {
		t.Fatalf("err = %v, want step 2 named", err)
	}
	if strings.Contains(strings.Join(d.events, ","), "eval") {
		t.Fatal("the sequence kept running after the failure")
	}
}

func TestBrowserWaitAction(t *testing.T) {
	d := &stepsDriver{}
	b := newStepsTool(d)
	spec, err := b.Translate(map[string]any{"action": "wait", "wait_ms": float64(5)})
	if err != nil {
		t.Fatal(err)
	}
	out, err := b.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if out != "waited 5ms" {
		t.Fatalf("out = %q", out)
	}
	if _, err := b.Translate(map[string]any{"action": "wait"}); err == nil {
		t.Fatal("wait without wait_ms must be refused at translation")
	}
}

// stepsMover adds the file-transfer surface to the fake.
type stepsMover struct {
	stepsDriver
	uploaded   []string
	downloaded string
}

func (m *stepsMover) Upload(ctx context.Context, selector string, files []string) error {
	m.events = append(m.events, "upload")
	m.uploaded = files
	return nil
}

func (m *stepsMover) Download(ctx context.Context, selector, url, dir string) (string, error) {
	m.events = append(m.events, "download")
	m.downloaded = filepath.Join(dir, "out.zip")
	return m.downloaded, nil
}

func TestBrowserUpload(t *testing.T) {
	file := filepath.Join(t.TempDir(), "doc.pdf")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := &stepsMover{}
	b := newStepsTool(d)
	spec, err := b.Translate(map[string]any{"action": "upload", "selector": "input[type=file]", "files": []any{file}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := b.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "uploaded 1 file(s) into input[type=file]") {
		t.Fatalf("out = %q", out)
	}
	if len(d.uploaded) != 1 || d.uploaded[0] != file {
		t.Fatalf("uploaded = %v", d.uploaded)
	}
	// A missing file is refused before the browser is driven at all.
	spec, err = b.Translate(map[string]any{"action": "upload", "selector": "input", "files": []any{filepath.Join(t.TempDir(), "nope.txt")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.RunContext(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "nope.txt") {
		t.Fatalf("err = %v, want the missing file named", err)
	}
	// A driver without the file-transfer surface says so plainly.
	bare := newStepsTool(&stepsDriver{})
	spec, err = bare.Translate(map[string]any{"action": "upload", "selector": "input", "files": []any{file}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bare.RunContext(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "does not support file upload") {
		t.Fatalf("err = %v, want the unsupported-driver line", err)
	}
}

func TestBrowserDownload(t *testing.T) {
	d := &stepsMover{}
	b := newStepsTool(d)
	if _, err := b.Translate(map[string]any{"action": "download"}); err == nil || !strings.Contains(err.Error(), "requires exactly one of") {
		t.Fatalf("err = %v, want the either/or error", err)
	}
	spec, err := b.Translate(map[string]any{"action": "download", "url": "https://example.com/file.zip", "path": "/tmp/steps-dl-test"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := b.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "downloaded /tmp/steps-dl-test/out.zip") {
		t.Fatalf("out = %q", out)
	}
}
