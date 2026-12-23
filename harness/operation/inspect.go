package operation

import (
	"ceraa/internal/textutil"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Caps and skips for the inspect executor.
//
// The tool exists to cut round trips, so the failure mode to avoid is an
// output big enough to cost more context than the calls it saved. Every cap
// here trades a little recall for a bounded result.
const (
	inspectDefaultMaxResults = 50
	inspectMaxResults        = 200
	inspectMaxContext        = 3
	inspectDefaultReadLines  = 400
	inspectMaxFileBytes      = 2 << 20
	inspectMaxFilesScanned   = 20000
	inspectMaxReads          = 8
	inspectMaxOutputChars    = 50000
	inspectMaxLineChars      = 240
)

// runInspect executes one inspect spec: a regex search over a tree and a
// batch of file reads, reported in one output so a single call can replace
// the bash rg -> read -> read -> read drill.
//
// Failures are reported per part, never as a whole-call failure: one bad
// read path next to a good search is still information the agent can act
// on, and failing the call would throw the search away with it.
func runInspect(args map[string]any, workDir string) string {
	var b strings.Builder
	if search, ok := inspectSearchArgs(args["search"]); ok {
		runInspectSearch(&b, search, workDir)
	}
	raw := inspectReadArgs(args["reads"])
	if len(raw) > 0 {
		if len(raw) > inspectMaxReads {
			raw = raw[:inspectMaxReads]
			fmt.Fprintf(&b, "Files read: showing the first %d, the rest ignored\n", inspectMaxReads)
		}
		runInspectReads(&b, raw, workDir)
	}
	if b.Len() == 0 {
		return "Nothing to show."
	}
	out := b.String()
	if len(out) > inspectMaxOutputChars {
		out = out[:inspectMaxOutputChars] + "\n... (truncated; narrow the search or read smaller ranges)"
	}
	return out
}

// inspectReadArgs accepts the reads batch in both shapes it can arrive in.
// Arguments translated by the tool layer carry []map[string]any, while the
// same batch decoded straight from JSON carries []any; Go converts between
// the two never, and an assertion that only knew []any silently dropped the
// whole batch, leaving "Nothing to show." on a reads-only call.
func inspectReadArgs(raw any) []any {
	switch v := raw.(type) {
	case []any:
		return v
	case []map[string]any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			out = append(out, item)
		}
		return out
	}
	return nil
}

// inspectSearch is the normalized search half of an inspect call.
type inspectSearch struct {
	Pattern    string
	Path       string
	Glob       string
	IgnoreCase bool
	MaxResults int
	Context    int
}

func inspectSearchArgs(raw any) (inspectSearch, bool) {
	m, ok := raw.(map[string]any)
	if !ok {
		return inspectSearch{}, false
	}
	pattern, _ := m["pattern"].(string)
	if pattern == "" {
		return inspectSearch{}, false
	}
	s := inspectSearch{Pattern: pattern, Path: ".", IgnoreCase: true, MaxResults: inspectDefaultMaxResults}
	if p, ok := m["path"].(string); ok && p != "" {
		s.Path = p
	}
	if g, ok := m["glob"].(string); ok {
		s.Glob = g
	}
	if ic, ok := m["ignore_case"].(bool); ok {
		s.IgnoreCase = ic
	}
	if n, ok := inspectIntArg(m["max_results"]); ok {
		s.MaxResults = n
		if s.MaxResults > inspectMaxResults {
			s.MaxResults = inspectMaxResults
		}
	}
	if n, ok := inspectIntArg(m["context"]); ok {
		s.Context = n
		if s.Context > inspectMaxContext {
			s.Context = inspectMaxContext
		}
	}
	return s, true
}

// inspectIntArg narrows a JSON-decoded number to a positive int, treating
// anything else as absent. Spec args are Go ints after Translate, but a
// replayed older spec can still carry float64, so both are accepted.
func inspectIntArg(value any) (int, bool) {
	switch n := value.(type) {
	case int:
		if n > 0 {
			return n, true
		}
	case float64:
		if n > 0 && float64(int(n)) == n {
			return int(n), true
		}
	}
	return 0, false
}

func runInspectSearch(b *strings.Builder, s inspectSearch, workDir string) {
	expr := s.Pattern
	if _, err := regexp.Compile(expr); err != nil {
		// An invalid expression is treated as literal text rather than a
		// failed call: the agent asked for a string, not a regex lesson.
		expr = regexp.QuoteMeta(expr)
	}
	if s.IgnoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		fmt.Fprintf(b, "I could not search for %q. Try plainer text.\n", s.Pattern)
		return
	}
	root, guardErr := guardedPath(s.Path, workDir)
	if guardErr != nil {
		fmt.Fprintf(b, "I could not search for %q there: %v\n", s.Pattern, guardErr)
		return
	}
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(b, "There is nothing at %s to search. Check the path and try again.\n", root)
		} else {
			fmt.Fprintf(b, "I could not look in %s. Check the path and try again.\n", root)
		}
		return
	}

	type fileMatches struct {
		path string
		rows []string
	}
	var found []fileMatches
	filesScanned, filesHit, matches := 0, 0, 0
	stoppedAtCap := false
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (name == ".git" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if filesScanned >= inspectMaxFilesScanned {
			return errInspectWalkDone
		}
		if s.Glob != "" {
			if ok, _ := filepath.Match(s.Glob, d.Name()); !ok {
				return nil
			}
		}
		fo, err := os.Stat(path)
		if err != nil || !fo.Mode().IsRegular() || fo.Size() > inspectMaxFileBytes {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		if len(data) > 8192 {
			data = data[:8192]
		}
		if strings.ContainsRune(string(data), 0) {
			return nil // a NUL in the first 8 KiB is a binary; matching it is noise
		}
		full, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		filesScanned++
		lines := splitLines(string(full))
		var rows []string
		shown := map[int]bool{}
		for i, line := range lines {
			if !re.MatchString(line) {
				continue
			}
			matches++
			lo := i - s.Context
			if lo < 0 {
				lo = 0
			}
			hi := i + s.Context
			if hi >= len(lines) {
				hi = len(lines) - 1
			}
			for j := lo; j <= hi; j++ {
				if shown[j] {
					continue
				}
				shown[j] = true
				marker := "  "
				if j == i {
					marker = "> "
				}
				rows = append(rows, fmt.Sprintf("%6d%s%s", j+1, marker, truncateInspectLine(lines[j])))
			}
			if matches >= s.MaxResults {
				stoppedAtCap = matches >= s.MaxResults
				break
			}
		}
		if len(rows) == 0 {
			return nil
		}
		filesHit++
		rel := path
		if r, err := filepath.Rel(root, path); err == nil && r != "." {
			rel = r
		}
		found = append(found, fileMatches{path: rel, rows: rows})
		if matches >= s.MaxResults {
			stoppedAtCap = true
			return errInspectWalkDone
		}
		return nil
	})
	if walkErr != nil && walkErr != errInspectWalkDone {
		// A walk that died partway still reports what it saw.
		fmt.Fprintf(b, "The search stopped early, so some files were not checked.\n")
	}

	fmt.Fprintf(b, "Search for %s in %s: %d matching lines in %d of %d files", s.Pattern, root, matches, filesHit, filesScanned)
	if s.Glob != "" {
		fmt.Fprintf(b, " (glob %s)", s.Glob)
	}
	if stoppedAtCap {
		fmt.Fprintf(b, " (stopped at the %d-result cap)", s.MaxResults)
	}
	if filesScanned >= inspectMaxFilesScanned {
		fmt.Fprintf(b, " (stopped after %d files)", inspectMaxFilesScanned)
	}
	b.WriteString("\n")
	sort.Slice(found, func(i, j int) bool { return found[i].path < found[j].path })
	for _, f := range found {
		b.WriteString(f.path + "\n")
		for _, row := range f.rows {
			b.WriteString("  " + row + "\n")
		}
	}
}

// errInspectWalkDone stops the walk when a cap is hit; it is not an error the
// caller sees.
var errInspectWalkDone = fmt.Errorf("inspect walk done")

func runInspectReads(b *strings.Builder, raw []any, workDir string) {
	b.WriteString("Files read\n")
	for i, item := range raw {
		entry, isMap := item.(map[string]any)
		if !isMap {
			fmt.Fprintf(b, "File %d did not come through as an object. Send it again with a path.\n", i+1)
			continue
		}
		p, _ := entry["path"].(string)
		if p == "" {
			fmt.Fprintf(b, "File %d has no path. Name a file and try again.\n", i+1)
			continue
		}
		path, guardErr := guardedPath(p, workDir)
		if guardErr != nil {
			fmt.Fprintf(b, "I could not read %s: %v\n", p, guardErr)
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				fmt.Fprintf(b, "There is no file at %s. Check the path and try again.\n", path)
			} else {
				fmt.Fprintf(b, "I could not look at %s. Check the path and try again.\n", path)
			}
			continue
		}
		if info.IsDir() {
			tree, listErr := listDirectory(path)
			if listErr != nil {
				tree = "I could not list " + path + ". Check the path and try again."
			} else {
				tree = "Directory " + path + "\n" + tree
			}
			b.WriteString(tree + "\n")
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(b, "I could not read %s. Check the path and try again.\n", path)
			continue
		}
		lines := splitLines(string(data))
		total := len(lines)
		offset, limit, ranged := inspectReadRange(entry)
		if !ranged {
			offset, limit = 1, inspectDefaultReadLines
		}
		if offset > total {
			fmt.Fprintf(b, "File %s has %d lines, so line %d is past the end\n", path, total, offset)
			continue
		}
		end := total
		if limit > 0 && offset+limit-1 < total {
			end = offset + limit - 1
		}
		fmt.Fprintf(b, "File %s, lines %d to %d of %d", path, offset, end, total)
		if end < total {
			if !ranged {
				fmt.Fprintf(b, " (first %d lines shown)", limit)
			}
			fmt.Fprintf(b, " (more below: ask for offset %d)", end+1)
		}
		if offset > 1 {
			fmt.Fprintf(b, " (lines 1-%d above)", offset-1)
		}
		b.WriteString("\n")
		for j := offset - 1; j < end; j++ {
			b.WriteString(truncateInspectLine(lines[j]) + "\n")
		}
	}
}

// inspectReadRange is the requested line window of one read entry, and
// whether one was asked for at all. Absent is not the same as zero: a read
// with no range takes the default line budget, the way read takes the whole
// file.
func inspectReadRange(entry map[string]any) (offset, limit int, ranged bool) {
	offset, hasOffset := inspectIntArg(entry["offset"])
	limit, hasLimit := inspectIntArg(entry["limit"])
	if !hasOffset && !hasLimit {
		return 0, 0, false
	}
	if offset <= 0 {
		offset = 1
	}
	return offset, limit, true
}

func truncateInspectLine(line string) string {
	line = strings.TrimRight(line, "\r")
	return textutil.TruncateBytes(line, inspectMaxLineChars, "...")
}
