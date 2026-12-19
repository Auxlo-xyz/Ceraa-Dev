package operation

import (
	"os"
	"path/filepath"
	"strings"
)

// Snapshot capture for bash rm.
//
// delete_file retired in favour of bash rm, but the tool captured the
// file into the session snapshot store before removing it and bash did
// not, so an approved rm was approval-gated yet not rollback-captured.
// This hook closes that gap: before a shell command runs, it parses rm
// invocations conservatively and captures their existing targets through
// the same captureForRollback path write and edit use, so session
// attribution, journal, retention and rollback all behave identically.
//
// Conservative means anything the parser cannot resolve exactly is
// skipped, never guessed: variable or command-substitution targets,
// ~user paths, sudo/xargs/find -delete shapes, and relative targets
// after an unresolvable cd. Capture is best-effort and non-fatal, like
// every other capture; a miss only narrows what rollback can restore.
// The approval gate is untouched: this runs at dispatch, after the
// permission layer already approved the command.
//
// Bounds: one command captures at most rmCaptureMaxFiles files and
// rmCaptureMaxBytes total, and a single file over rmCaptureMaxFileBytes
// is skipped. Recursive rm walks the tree capturing regular files under
// those caps; symlinks are never captured (the store refuses them) and
// credential material is refused by the store itself. Glob targets are
// expanded against the effective cwd and matching files captured; a
// glob matching nothing captures nothing, matching rm's own failure.
const (
	rmCaptureMaxFiles     = 512
	rmCaptureMaxBytes     = 64 << 20
	rmCaptureMaxFileBytes = 16 << 20
)

// shellWord is one token of a shell command. quoted records that some
// part was quoted (glob and tilde expansion do not apply), expandable
// that an unquoted or double-quoted $ or backtick could change the
// value at runtime, which makes the word unresolvable here.
type shellWord struct {
	text       string
	quoted     bool
	expandable bool
}

// shellSegment is one simple command between operators, with the
// parenthesis depth it sits at so a cd inside a subshell does not move
// the outer cwd.
type shellSegment struct {
	words []shellWord
	depth int
}

// splitShellSegments tokenizes a command into simple-command segments.
// It understands single and double quotes, backslash escapes, comments,
// redirections (dropped with their targets), and the operators
// && || ; | & and newlines. Anything it cannot tokenize cleanly just
// yields words the rm parser will decline to resolve.
func splitShellSegments(cmd string) []shellSegment {
	var segments []shellSegment
	var words []shellWord
	var cur strings.Builder
	curQuoted, curExpandable, inWord := false, false, false
	depth := 0

	flushWord := func() {
		if inWord {
			words = append(words, shellWord{text: cur.String(), quoted: curQuoted, expandable: curExpandable})
		}
		cur.Reset()
		curQuoted, curExpandable, inWord = false, false, false
	}
	flushSegment := func() {
		flushWord()
		if len(words) > 0 {
			segments = append(segments, shellSegment{words: words, depth: depth})
			words = nil
		}
	}

	runes := []rune(cmd)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == '\'':
			inWord, curQuoted = true, true
			for i++; i < len(runes) && runes[i] != '\''; i++ {
				cur.WriteRune(runes[i])
			}
		case c == '"':
			inWord, curQuoted = true, true
			for i++; i < len(runes) && runes[i] != '"'; i++ {
				if runes[i] == '\\' && i+1 < len(runes) && strings.ContainsRune(`"$`+"`"+`\\`+"\n", runes[i+1]) {
					i++
					cur.WriteRune(runes[i])
					continue
				}
				if runes[i] == '$' || runes[i] == '`' {
					curExpandable = true
				}
				cur.WriteRune(runes[i])
			}
		case c == '\\':
			inWord = true
			if i+1 < len(runes) {
				i++
				if runes[i] != '\n' {
					cur.WriteRune(runes[i])
				}
			}
		case c == '$' || c == '`':
			inWord, curExpandable = true, true
			cur.WriteRune(c)
		case c == '#' && !inWord:
			for i < len(runes) && runes[i] != '\n' {
				i++
			}
			i-- // let the newline flush the segment
		case c == '(':
			flushSegment()
			depth++
		case c == ')':
			flushSegment()
			if depth > 0 {
				depth--
			}
		case c == ';' || c == '\n':
			flushSegment()
		case c == '&' || c == '|':
			flushSegment()
			if i+1 < len(runes) && runes[i+1] == c {
				i++
			}
		case c == '>' || c == '<':
			// Redirection: drop the operator and its target word. A
			// leading fd number already accumulated as a word goes too.
			if inWord && isAllDigits(cur.String()) {
				cur.Reset()
				curQuoted, curExpandable, inWord = false, false, false
			} else {
				flushWord()
			}
			for i+1 < len(runes) && (runes[i+1] == '>' || runes[i+1] == '<' || runes[i+1] == '&' || runes[i+1] == '|') {
				i++
			}
			// Skip blanks, then the target word (or &fd).
			j := i + 1
			for j < len(runes) && (runes[j] == ' ' || runes[j] == '\t') {
				j++
			}
			if j < len(runes) && runes[j] == '&' {
				j++
			}
			for j < len(runes) && !strings.ContainsRune(" \t\n;&|<>()", runes[j]) {
				j++
			}
			i = j - 1
		case c == ' ' || c == '\t' || c == '\r':
			flushWord()
		default:
			inWord = true
			cur.WriteRune(c)
		}
	}
	flushSegment()
	return segments
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isEnvAssignment(w shellWord) bool {
	if w.quoted {
		return false
	}
	eq := strings.IndexByte(w.text, '=')
	if eq <= 0 {
		return false
	}
	for i, r := range w.text[:eq] {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

// rmTargets is one parsed rm invocation: resolvable target words and
// whether -r/-R/--recursive was present.
type rmTargets struct {
	words     []shellWord
	recursive bool
}

// parseRmSegment reports whether a segment is a plain rm invocation
// (optionally behind env assignments or `command`) and extracts its
// targets. sudo, xargs and friends return false: their argument shapes
// are not guessed at.
func parseRmSegment(words []shellWord) (rmTargets, bool) {
	i := 0
	for i < len(words) && isEnvAssignment(words[i]) {
		i++
	}
	if i < len(words) && words[i].text == "command" && !words[i].expandable {
		i++
		for i < len(words) && strings.HasPrefix(words[i].text, "-") {
			i++
		}
	}
	if i >= len(words) || words[i].expandable {
		return rmTargets{}, false
	}
	if filepath.Base(words[i].text) != "rm" {
		return rmTargets{}, false
	}
	i++
	var out rmTargets
	flagsDone := false
	for ; i < len(words); i++ {
		w := words[i]
		if !flagsDone && !w.quoted && strings.HasPrefix(w.text, "-") && w.text != "-" {
			if w.text == "--" {
				flagsDone = true
				continue
			}
			if strings.HasPrefix(w.text, "--") {
				if w.text == "--recursive" {
					out.recursive = true
				}
				continue
			}
			if strings.ContainsAny(w.text[1:], "rR") {
				out.recursive = true
			}
			continue
		}
		out.words = append(out.words, w)
	}
	return out, true
}

// resolveRmWord turns a target word into an absolute path or glob
// pattern under cwd. ok=false means unresolvable and skipped.
func resolveRmWord(w shellWord, cwd string, cwdKnown bool) (string, bool) {
	if w.expandable || w.text == "" {
		return "", false
	}
	p := w.text
	if !w.quoted && strings.HasPrefix(p, "~") {
		if p == "~" || strings.HasPrefix(p, "~/") {
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				return "", false
			}
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		} else {
			return "", false // ~user is not resolved here
		}
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), true
	}
	if !cwdKnown {
		return "", false
	}
	return filepath.Join(cwd, p), true
}

func hasGlobChars(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// captureRmTargets captures existing rm targets in cmd before it runs.
// workDir is the command's effective starting cwd (shell-state cwd when
// one survives, else the operation workdir); sessionID stamps captures
// exactly as write/edit captures are stamped.
func captureRmTargets(cmd, workDir, sessionID string) {
	if !strings.Contains(cmd, "rm") {
		return
	}
	cwd := workDir
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if !filepath.IsAbs(cwd) {
		if abs, err := filepath.Abs(cwd); err == nil {
			cwd = abs
		}
	}
	// cwd per parenthesis depth; entering a subshell inherits, leaving
	// discards. cwdKnown=false after an unresolvable cd: absolute
	// targets still capture, relative ones are skipped.
	cwds := map[int]string{0: cwd}
	known := map[int]bool{0: cwd != ""}
	seen := map[string]bool{}
	files, bytes := 0, int64(0)

	captureFile := func(path string, size int64) {
		if seen[path] || files >= rmCaptureMaxFiles {
			return
		}
		if size > rmCaptureMaxFileBytes || bytes+size > rmCaptureMaxBytes {
			return
		}
		seen[path] = true
		files++
		bytes += size
		captureForRollback(path, sessionID)
	}
	var capturePath func(path string, recursive bool)
	capturePath = func(path string, recursive bool) {
		info, err := os.Lstat(path)
		if err != nil {
			return
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return
		}
		if info.IsDir() {
			if !recursive {
				return
			}
			_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
				if err != nil || files >= rmCaptureMaxFiles {
					if files >= rmCaptureMaxFiles {
						return filepath.SkipAll
					}
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 || d.IsDir() {
					return nil
				}
				if fi, ferr := d.Info(); ferr == nil && fi.Mode().IsRegular() {
					captureFile(p, fi.Size())
				}
				return nil
			})
			return
		}
		if info.Mode().IsRegular() {
			captureFile(path, info.Size())
		}
	}

	for _, seg := range splitShellSegments(cmd) {
		segCwd, ok := cwds[seg.depth]
		if !ok {
			// First segment at this depth inherits the shallower cwd.
			for d := seg.depth - 1; d >= 0; d-- {
				if v, exists := cwds[d]; exists {
					segCwd, ok = v, true
					known[seg.depth] = known[d]
					break
				}
			}
			cwds[seg.depth] = segCwd
		}
		words := seg.words
		// Track cd so chained `cd dir && rm file` resolves file under dir.
		plain := words
		for len(plain) > 0 && isEnvAssignment(plain[0]) {
			plain = plain[1:]
		}
		if len(plain) > 0 && plain[0].text == "cd" && !plain[0].expandable {
			args := plain[1:]
			for len(args) > 0 && strings.HasPrefix(args[0].text, "-") && args[0].text != "-" {
				args = args[1:]
			}
			if len(args) == 1 {
				if target, resolved := resolveRmWord(args[0], segCwd, known[seg.depth]); resolved && !hasGlobChars(args[0].text) {
					cwds[seg.depth] = target
					known[seg.depth] = true
					continue
				}
			}
			// cd with no arg, -, or an unresolvable target: cwd unknown.
			known[seg.depth] = false
			continue
		}
		targets, isRm := parseRmSegment(words)
		if !isRm {
			continue
		}
		for _, w := range targets.words {
			resolved, ok := resolveRmWord(w, segCwd, known[seg.depth])
			if !ok {
				continue
			}
			if !w.quoted && hasGlobChars(w.text) {
				matches, err := filepath.Glob(resolved)
				if err != nil {
					continue
				}
				for _, m := range matches {
					capturePath(m, targets.recursive)
				}
				continue
			}
			capturePath(resolved, targets.recursive)
		}
	}
}
