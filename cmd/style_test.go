package cmd

import (
	"bytes"
	"strings"
	"testing"
)

// Colour is opt-in and never changes the wording: a buffer (a pipe, a log)
// gets the plain text, and --no-color/NO_COLOR/--color=never force it off
// even on a terminal.
func TestColorIsOffForPipesAndHonorsTheSwitches(t *testing.T) {
	var buf bytes.Buffer
	defer func() { noColorFlag = false; colorFlag = "" }()
	if useColor(&buf) {
		t.Fatal("a buffer should not get colour")
	}

	noColorFlag = true
	if useColor(&buf) {
		t.Fatal("--no-color did not disable colour")
	}
	noColorFlag = false

	t.Setenv("NO_COLOR", "1")
	if useColor(&buf) {
		t.Fatal("NO_COLOR did not disable colour")
	}
	// NO_COLOR wins over --color=always, so clear it before testing always.
	t.Setenv("NO_COLOR", "")

	colorFlag = "always"
	if !useColor(&buf) {
		t.Fatal("--color=always should colour any writer")
	}
	if got := paint(&buf, ansiRed, "x"); got != "\x1b[31mx\x1b[0m" {
		t.Fatalf("paint = %q", got)
	}
	colorFlag = "never"
	if useColor(&buf) {
		t.Fatal("--color=never did not disable colour")
	}
}

// The error line keeps its text and gains red only when colour is on.
func TestColorizeErrorKeepsTheText(t *testing.T) {
	var buf bytes.Buffer
	message := "I do not know the flag \"--jso\".\nRun 'ceraa --help' to see what works."
	if got := colorizeError(&buf, message); got != message {
		t.Fatalf("plain error changed: %q", got)
	}
	colorFlag = "always"
	defer func() { colorFlag = "" }()
	got := colorizeError(&buf, message)
	if !strings.Contains(got, "\x1b[31mI do not know the flag") {
		t.Fatalf("colored error = %q", got)
	}
	if !strings.HasSuffix(got, "\nRun 'ceraa --help' to see what works.") {
		t.Fatalf("colored error lost its text: %q", got)
	}
}
