package llm

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A tool result over the request-text ceiling is stubbed for the request
// only: the returned copy carries the stub, the caller's slice keeps the full
// output, and nothing but tool results is touched.
func TestCapOversizedOutputsStubsOversizedToolOutput(t *testing.T) {
	big := strings.Repeat("x", MaxRequestTextBytes+1024)
	items := []Item{
		{Kind: "text", Role: RoleUser, Text: strings.Repeat("u", MaxRequestTextBytes+1024)},
		{Kind: "text", Role: RoleTool, CallID: "c1", Name: "read", Output: big},
		{Kind: "text", Role: RoleTool, CallID: "c2", Name: "read", Output: "small"},
	}
	out := CapOversizedOutputs(items)
	if got := out[1].Output; !strings.Contains(got, "exceeds the") || !strings.Contains(got, "Re-read") {
		t.Fatalf("stub = %q", got)
	}
	if strings.Contains(out[1].Output, "xxxxx") {
		t.Errorf("the stub still carries body text")
	}
	if out[1].Kind != "text" || out[1].CallID != "c1" || out[1].Name != "read" {
		t.Errorf("stub item lost its identity: %+v", out[1])
	}
	if len(items[1].Output) != len(big) {
		t.Errorf("the caller's slice was mutated")
	}
	if out[0].Text == items[0].Text[:16] && len(out[0].Text) != len(items[0].Text) {
		t.Errorf("user text was capped")
	}
	if out[2].Output != "small" {
		t.Errorf("a small tool output changed: %q", out[2].Output)
	}
}

func TestCapOversizedOutputsReturnsTheSliceWhenNothingOversized(t *testing.T) {
	items := []Item{{Kind: "text", Role: RoleTool, Output: strings.Repeat("x", 1024)}}
	if got := CapOversizedOutputs(items); len(got) != 1 || &got[0] != &items[0] {
		t.Errorf("a clean history was copied")
	}
}

// The image budget allocates chronologically: earlier images keep
// their inline decision when new ones arrive, only the newest
// overflow stubs, so a new screenshot never rewrites the prefix.
func TestPlanRequestMediaKeepsNewestWithinBudget(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	for i := 0; i < 4; i++ {
		p := filepath.Join(dir, strings.Repeat("s", i+1)+".png")
		if err := os.WriteFile(p, tinyPNG(t), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	items := []Item{{Kind: "text", Role: RoleTool, Images: paths}}
	single := base64Len(len(tinyPNGBytes(t)))
	// Room for exactly the two earliest; the two newest must become stubs.
	plan := planRequestMedia(items, single*2)
	for i, p := range paths {
		if i >= 2 {
			if _, ok := plan.AttachmentFor(p); ok {
				t.Errorf("newest image %d stayed inline past the budget", i)
			}
			if stub := plan.StubFor(p); !strings.Contains(stub, "omitted: request image budget reached") {
				t.Errorf("newest image %d stub = %q", i, stub)
			}
			continue
		}
		if _, ok := plan.AttachmentFor(p); !ok {
			t.Errorf("earliest image %d was stubbed", i)
		}
		if plan.StubFor(p) != "" {
			t.Errorf("earliest image %d carries a stub", i)
		}
	}
}

// A file over the single-attachment inline limit becomes a stub naming the
// size, not a silent drop, so the model learns the ceiling exists.
func TestPlanRequestMediaStubsAnOverLimitFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "huge.png")
	if err := os.WriteFile(p, make([]byte, MaxMediaBytes+1024), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := planRequestMedia([]Item{{Kind: "text", Role: RoleTool, Images: []string{p}}}, MaxRequestImageBytes)
	if _, ok := plan.AttachmentFor(p); ok {
		t.Fatalf("an over-limit file stayed inline")
	}
	if stub := plan.StubFor(p); !strings.Contains(stub, "exceeds the inline limit") {
		t.Fatalf("stub = %q", stub)
	}
}

func TestPlanRequestMediaDropsAMissingFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "gone.png")
	plan := planRequestMedia([]Item{{Kind: "text", Role: RoleTool, Images: []string{p}}}, MaxRequestImageBytes)
	if plan == nil || len(plan) != 1 {
		t.Fatalf("plan = %v", plan)
	}
	if _, ok := plan.AttachmentFor(p); ok || plan.StubFor(p) != "" {
		t.Errorf("a missing file became something other than a drop")
	}
}

func tinyPNG(t *testing.T) []byte { return tinyPNGBytes(t) }

func tinyPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 3, 3))
	for y := 0; y < 3; y++ {
		for x := 0; x < 3; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 80), uint8(y * 80), 0, 255})
		}
	}
	var buf strings.Builder
	if err := png.Encode(&writerShim{&buf}, img); err != nil {
		t.Fatal(err)
	}
	return []byte(buf.String())
}

type writerShim struct{ b *strings.Builder }

func (w *writerShim) Write(p []byte) (int, error) { return w.b.Write(p) }
