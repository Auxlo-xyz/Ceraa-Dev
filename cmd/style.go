package cmd

// style.go decides whether the CLI may colour its output.
//
// Colour is a courtesy, never a contract: every message keeps its exact
// wording without ANSI codes, so a pipe, a log file, or NO_COLOR gets the
// same text as a terminal. The mode is one global decision - --no-color,
// --color=always|never, or NO_COLOR - applied through paint.

import (
	"ceraa/internal/envs"
	"fmt"
	"io"
	"os"

	"github.com/mattn/go-isatty"
)

var (
	noColorFlag bool
	colorFlag   string
)

const (
	ansiRed    = "31"
	ansiGreen  = "32"
	ansiYellow = "33"
	ansiDim    = "2"
)

// useColor reports whether w may receive ANSI colour.
func useColor(w io.Writer) bool {
	if noColorFlag || colorFlag == "never" || envs.Raw("NO_COLOR") != "" {
		return false
	}
	if colorFlag == "always" {
		return true
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isatty.IsTerminal(f.Fd())
}

// paint wraps s in an ANSI code when colour is allowed for w.
func paint(w io.Writer, code, s string) string {
	if !useColor(w) {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// colorizeError styles the two parts of a formatted failure: the error in
// red, the usage hint dim.
func colorizeError(w io.Writer, message string) string {
	if !useColor(w) {
		return message
	}
	return paint(w, ansiRed, "Error:") + message[len("Error:"):]
}

// successf prints a green confirmation line.
func successf(w io.Writer, format string, args ...any) {
	fmt.Fprintln(w, paint(w, ansiGreen, fmt.Sprintf(format, args...)))
}

// warnf prints a yellow warning line.
func warnf(w io.Writer, format string, args ...any) {
	fmt.Fprintln(w, paint(w, ansiYellow, fmt.Sprintf(format, args...)))
}
