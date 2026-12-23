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
// prefix, so a state change costs only the tail. Identical state
// dedupes within a run and re-rides every eighth refresh, so the
// model is not taught to narrate it back. Owner scope only, like the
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
	unchanged := rendered == r.stateTailSent
	if unchanged {
		r.stateTailSkips++
	} else {
		r.stateTailSent = rendered
		r.stateTailSkips = 0
	}
	skip := unchanged && r.stateTailSkips%8 != 0
	r.promptMu.Unlock()
	if skip {
		r.setStateTail()
		return
	}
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
	last := ""
	if n := len(sess.Operations); n > 0 {
		op := sess.Operations[n-1]
		last = op.ID + "|" + string(op.Status)
	}
	return fmt.Sprintf("%d|%s|%d", len(sess.Operations), last, sess.PrefixRewrites)
}

// renderStateBlock builds the block, or "" when there is nothing
// recorded worth grounding: no git tree and no file, check, error, or
// running operation in the log.
func renderStateBlock(workDir string, sess *sessionstore.Session) string {
	var lines []string
	if git := gitStateLine(workDir); git != "" {
		lines = append(lines, git)
	}
	edited, read := recentFileOps(sess.Operations)
	if len(edited) > 0 {
		lines = append(lines, "edited: "+strings.Join(edited, ", "))
	}
	if len(read) > 0 {
		lines = append(lines, "read: "+strings.Join(read, ", "))
	}
	if check := lastCheckLine(sess.Operations); check != "" {
		lines = append(lines, check)
	}
	if errs := recentErrorLines(sess.Operations); len(errs) > 0 {
		lines = append(lines, "recent errors: "+strings.Join(errs, "; "))
	}
	if running := runningOpsLine(sess.Operations); running != "" {
		lines = append(lines, running)
	}
	if len(lines) == 0 {
		return ""
	}
	block := "<state>\nHarness-recorded work state, not recollection:\n" +
		strings.Join(lines, "\n") + "\n</state>"
	if len(block) > stateBlockCap {
		block = block[:stateBlockCap]
		if cut := strings.LastIndex(block, "\n"); cut > 0 {
			block = block[:cut] + "\n</state>"
		}
	}
	return block
}

// gitStateLine is one line: branch, short head, dirty count, diff
// shortstat, and ahead/behind against upstream when one exists, which
// is the commit/push state stated as fact. Empty outside a git tree;
// a git failure degrades to no line, never to a guess.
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
	if branch == "" || branch == "HEAD" {
		branch = "detached"
	}
	line := fmt.Sprintf("git: %s @ %s", branch, head)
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
		line += ", clean"
	} else {
		line += fmt.Sprintf(", %d dirty", dirty)
		if untracked > 0 {
			line += fmt.Sprintf(" (%d untracked)", untracked)
		}
		if stat := git("diff", "--shortstat", "HEAD"); stat != "" {
			line += "; diff: " + stat
		}
	}
	if counts := git("rev-list", "--left-right", "--count", "@{upstream}...HEAD"); counts != "" {
		fields := strings.Fields(counts)
		if len(fields) == 2 {
			behind, ahead := fields[0], fields[1]
			switch {
			case ahead != "0" && behind != "0":
				line += fmt.Sprintf("; %s ahead, %s behind upstream", ahead, behind)
			case ahead != "0":
				line += fmt.Sprintf("; %s unpushed", ahead)
			case behind != "0":
				line += fmt.Sprintf("; %s behind upstream", behind)
			default:
				line += "; in sync with upstream"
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
		if strings.TrimSpace(label) == "" {
			label = "last check"
		}
		line := fmt.Sprintf("check: %s: %s", truncateState(label, 80), op.Status)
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
		running = append(running[:5], fmt.Sprintf("+%d more", len(running)-5))
	}
	return "running: " + strings.Join(running, ", ")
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
