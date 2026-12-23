package coordinator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// Deterministic work-state block, riding the request tail beside the
// goal and follow-through blocks.
//
// The audit behind it: goal (objective, plan) and follow-through (open
// commitments, blockers, pending decisions) already ride the tail,
// bond and environment sit pinned in the stable prefix, and recorded
// files enter only inside a compaction memory. Nothing told the model
// the ground truth it most often re-derives or misremembers mid-run:
// which branch and head it is on, what is dirty, which files it has
// edited or read, whether the last test or build passed, what failed
// recently, and what is still running. The summary carries that as
// recollection; this block carries it as record.
//
// Placement is the cache contract the goal block already uses: after
// the newest message, past the cache seam, never in the stable
// prefix, so a state change costs only the tail. It rides every
// request: the tail is ephemeral, so omitting an identical render
// would leave the model without the state on that step. Owner scope only, like the
// environment block: a group run never sees the operator's tree.
//
// Everything here is derived, never model-written: git facts from git,
// file and error facts from the operation log. The block is capped
// hard; past the cap the oldest lines drop, because grounding that
// grows into a second transcript defeats its purpose.

const stateBlockCap = 1600

// refreshStateTail re-renders the work-state block when the operation
// log has moved since the last render. Git is only consulted on that
// move: a step that dispatched nothing changed nothing the block
// reports, and shelling out per request would tax every step for a
// fact that only tools change.
func (r *Runner) refreshStateTail(sess *sessionstore.Session) {
	if sess == nil || privacyScopeOrNone(r.resolveScope(sess)) != "owner" {
		r.setStateTail()
		return
	}
	sig := stateSignature(sess)
	r.promptMu.Lock()
	cached := sig == r.stateSig
	rendered := r.stateRendered
	r.promptMu.Unlock()
	if !cached {
		rendered = renderStateBlock(r.cfg.WorkDir, sess)
		r.promptMu.Lock()
		r.stateSig = sig
		r.stateRendered = rendered
		r.promptMu.Unlock()
	}
	if rendered == "" {
		r.promptMu.Lock()
		r.stateTailSent = ""
		r.stateTailSkips = 0
		r.promptMu.Unlock()
		r.setStateTail()
		return
	}
	r.promptMu.Lock()
	r.stateTailSent = rendered
	r.stateTailSkips = 0
	r.promptMu.Unlock()
	r.setStateTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: rendered})
}

func (r *Runner) setStateTail(items ...llm.Item) {
	r.promptMu.Lock()
	defer r.promptMu.Unlock()
	r.stateTail = items
}

// stateSignature moves exactly when the block's inputs move: an
// operation appended or reaching a terminal state, or a fold
// rewriting the transcript under it.
func stateSignature(sess *sessionstore.Session) string {
	// Every operation's identity, tool, status, and error feeds the
	// block (files, check, recent errors, running), so the signature
	// covers all of them, not only the last: a non-last operation
	// reaching a terminal state must re-render.
	var b strings.Builder
	fmt.Fprintf(&b, "%d|%d", len(sess.Operations), sess.PrefixRewrites)
	for _, op := range sess.Operations {
		b.WriteByte(0)
		b.WriteString(op.ID)
		b.WriteByte('|')
		b.WriteString(op.Tool)
		b.WriteByte('|')
		b.WriteString(string(op.Status))
		b.WriteByte('|')
		b.WriteString(op.Error)
	}
	return b.String()
}

// renderStateBlock builds the block, or "" when there is nothing
// recorded worth grounding: no git tree and no file, check, error, or
// running operation in the log.
func renderStateBlock(workDir string, sess *sessionstore.Session) string {
	var gitLine, editedLine, readLine, checkLine, errorLine, runningLine string
	gitLine = gitStateLine(workDir)
	edited, read := recentFileOps(sess.Operations)
	if len(edited) > 0 {
		editedLine = "Files changed recently: " + strings.Join(edited, ", ")
	}
	if len(read) > 0 {
		readLine = "Files read recently: " + strings.Join(read, ", ")
	}
	checkLine = lastCheckLine(sess.Operations)
	if errs := recentErrorLines(sess.Operations); len(errs) > 0 {
		errorLine = "Recent failures: " + strings.Join(errs, "; ")
	}
	runningLine = runningOpsLine(sess.Operations)
	lines := []string{gitLine, editedLine, readLine, checkLine, errorLine, runningLine}
	nonEmpty := lines[:0]
	for _, line := range lines {
		if line != "" {
			nonEmpty = append(nonEmpty, line)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	build := func(ls []string) string {
		return "Where things stand right now:\n" + strings.Join(ls, "\n")
	}
	block := build(nonEmpty)
	if len(block) <= stateBlockCap {
		return block
	}
	// Past the cap, file lists drop first (read, then edited): check,
	// recent errors, and running work are the grounding a degrading
	// run needs most, and tail truncation used to cut exactly those.
	for _, drop := range []string{readLine, editedLine} {
		if drop == "" {
			continue
		}
		kept := nonEmpty[:0]
		for _, line := range nonEmpty {
			if line != drop {
				kept = append(kept, line)
			}
		}
		nonEmpty = kept
		block = build(nonEmpty)
		if len(block) <= stateBlockCap {
			return block
		}
	}
	// Still over: shorten the longest line on a rune boundary, keeping
	// every line present.
	for len(block) > stateBlockCap {
		longest := -1
		for i, line := range nonEmpty {
			if longest < 0 || len(line) > len(nonEmpty[longest]) {
				longest = i
			}
		}
		if longest < 0 || len(nonEmpty[longest]) <= 40 {
			break
		}
		runes := []rune(nonEmpty[longest])
		nonEmpty[longest] = string(runes[:len(runes)*3/4]) + "..."
		block = build(nonEmpty)
	}
	return block
}

// gitStateLine is one plain sentence: branch, current commit, how many
// files have uncommitted changes, and how the branch stands against its
// upstream when one exists, which is the commit/push state stated as
// fact. Empty outside a git tree; a git failure degrades to no line,
// never to a guess.
func gitStateLine(workDir string) string {
	if strings.TrimSpace(workDir) == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(workDir, ".git")); err != nil {
		return ""
	}
	git := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", workDir}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	branch := git("rev-parse", "--abbrev-ref", "HEAD")
	head := git("rev-parse", "--short", "HEAD")
	if head == "" {
		return ""
	}
	line := fmt.Sprintf("On branch %s at commit %s", branch, head)
	if branch == "" || branch == "HEAD" {
		line = "Not on any branch; the current commit is " + head
	}
	status := git("status", "--porcelain")
	dirty, untracked := 0, 0
	if status != "" {
		for _, entry := range strings.Split(status, "\n") {
			dirty++
			if strings.HasPrefix(entry, "??") {
				untracked++
			}
		}
	}
	if dirty == 0 {
		line += ", with no uncommitted changes"
	} else {
		line += fmt.Sprintf(", with %s changed", countNoun(dirty, "file", "files"))
		if untracked > 0 {
			line += fmt.Sprintf(" (%s new)", countNoun(untracked, "of them is", "of them are"))
		}
		if stat := git("diff", "--shortstat", "HEAD"); stat != "" {
			stat = strings.ReplaceAll(stat, "(+)", "")
			stat = strings.ReplaceAll(stat, "(-)", "")
			line += "; the changes so far: " + strings.TrimSpace(stat)
		}
	}
	if counts := git("rev-list", "--left-right", "--count", "@{upstream}...HEAD"); counts != "" {
		fields := strings.Fields(counts)
		if len(fields) == 2 {
			behind, ahead := fields[0], fields[1]
			switch {
			case ahead != "0" && behind != "0":
				line += fmt.Sprintf("; %s not pushed yet and %s behind the remote branch",
					countNounStr(ahead, "commit", "commits"), countNounStr(behind, "commit", "commits"))
			case ahead != "0":
				line += "; " + countNounStr(ahead, "commit", "commits") + " not pushed yet"
			case behind != "0":
				line += "; " + countNounStr(behind, "commit", "commits") + " behind the remote branch"
			default:
				line += "; up to date with the remote branch"
			}
		}
	}
	return line
}

// recentFileOps returns the newest edited and read paths from the
// operation log, most recent first, each capped. Only completed
// operations count: a failed edit touched nothing. A path both read
// and edited shows under edited only, the stronger fact.
func recentFileOps(ops []sessionstore.Operation) (edited, read []string) {
	seenEdited, seenRead := map[string]bool{}, map[string]bool{}
	for i := len(ops) - 1; i >= 0 && (len(edited) < 8 || len(read) < 8); i-- {
		op := ops[i]
		if op.Status != sessionstore.StatusCompleted {
			continue
		}
		path, _ := op.Args["path"].(string)
		if strings.TrimSpace(path) == "" {
			continue
		}
		switch op.Tool {
		case "write", "edit", "edit_line", "batch_edit_file":
			if !seenEdited[path] && len(edited) < 8 {
				seenEdited[path] = true
				edited = append(edited, path)
			}
		case "read":
			if !seenRead[path] && !seenEdited[path] && len(read) < 8 {
				seenRead[path] = true
				read = append(read, path)
			}
		}
	}
	return edited, read
}

// checkMarkers classify a bash command as a test or build check. The
// command itself never renders, only the model-written summary label
// and the outcome: a command line can carry anything, a summary is
// already the user-facing label.
var checkMarkers = []string{
	"go test", "go vet", "go build", "cargo test", "cargo build",
	"cargo check", "npm test", "npm run build", "yarn test",
	"pnpm test", "pytest", "make test", "make build", "bun test",
	"tsc", "vitest", "jest",
}

func lastCheckLine(ops []sessionstore.Operation) string {
	for i := len(ops) - 1; i >= 0; i-- {
		op := ops[i]
		if op.Tool != "bash" || !op.Status.IsTerminal() {
			continue
		}
		cmd, _ := op.SpecArgs["command"].(string)
		if cmd == "" {
			cmd, _ = op.Args["command"].(string)
		}
		lower := strings.ToLower(cmd)
		isCheck := false
		for _, marker := range checkMarkers {
			if strings.Contains(lower, marker) {
				isCheck = true
				break
			}
		}
		if !isCheck {
			continue
		}
		label, _ := op.Args["summary"].(string)
		subject := "The last check"
		if strings.TrimSpace(label) != "" {
			subject += " (" + truncateState(label, 80) + ")"
		}
		var outcome string
		switch op.Status {
		case sessionstore.StatusCompleted:
			outcome = "passed"
		case sessionstore.StatusFailed:
			outcome = "failed"
		case sessionstore.StatusCanceled:
			outcome = "was cancelled"
		default:
			outcome = "ended without a clear result"
		}
		line := subject + " " + outcome
		if op.Status != sessionstore.StatusCompleted {
			if first := firstLine(op.Error); first != "" {
				line += ": " + truncateState(first, 120)
			}
		}
		return line
	}
	return ""
}

// recentErrorLines is the newest few failed operations, tool plus
// first error line, so a fix is not re-attempted blind after a fold.
func recentErrorLines(ops []sessionstore.Operation) []string {
	var errs []string
	for i := len(ops) - 1; i >= 0 && len(errs) < 3; i-- {
		op := ops[i]
		if op.Status != sessionstore.StatusFailed {
			continue
		}
		first := firstLine(op.Error)
		if first == "" {
			first = "failed"
		}
		errs = append(errs, op.Tool+": "+truncateState(first, 100))
	}
	return errs
}

func runningOpsLine(ops []sessionstore.Operation) string {
	var running []string
	for _, op := range ops {
		if op.Status == sessionstore.StatusRunning || op.Status == sessionstore.StatusPending {
			running = append(running, op.Tool)
		}
	}
	if len(running) == 0 {
		return ""
	}
	if len(running) > 5 {
		return "Still running: " + strings.Join(running[:5], ", ") +
			fmt.Sprintf(", and %d more", len(running)-5)
	}
	return "Still running: " + strings.Join(running, ", ")
}

// countNoun renders "1 file" / "3 files" so counts read as words, not
// shorthand.
func countNoun(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func countNounStr(n, one, many string) string {
	if n == "1" {
		return n + " " + one
	}
	return n + " " + many
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

func truncateState(s string, cap int) string {
	s = strings.TrimSpace(s)
	if len(s) <= cap {
		return s
	}
	return s[:cap] + "…"
}
