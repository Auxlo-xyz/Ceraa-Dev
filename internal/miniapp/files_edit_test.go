package miniapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The file editor is the dashboard's write path into the box, so its handler
// plumbing gets the same per-route coverage as the rest of the control
// surface: nil wiring answers 503, a refused path answers 400 with the
// wiring's reason, and a happy path round-trips the content untouched.
func TestFileReadHandler(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/api/files/read?path=files/a.txt", nil)
	rec := httptest.NewRecorder()
	srv.handleFileRead(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("read without wiring = %d, want 503", rec.Code)
	}

	srv.cfg.ReadFile = func(rel string) (string, error) {
		if rel != "files/a.txt" {
			t.Errorf("read relayed path %q", rel)
		}
		return "hello", nil
	}
	rec = httptest.NewRecorder()
	srv.handleFileRead(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("read = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("read returned non-JSON: %s", rec.Body.String())
	}
	if body["content"] != "hello" || body["path"] != "files/a.txt" {
		t.Fatalf("read body = %v", body)
	}

	srv.cfg.ReadFile = func(rel string) (string, error) { return "", errors.New("not a file") }
	rec = httptest.NewRecorder()
	srv.handleFileRead(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not a file") {
		t.Fatalf("read refusal = (%d, %q)", rec.Code, rec.Body.String())
	}
}

func TestFileWriteHandler(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/api/files/write", strings.NewReader(`{"path":"files/a.txt","content":"hi"}`))
	rec := httptest.NewRecorder()
	srv.handleFileWrite(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("write without wiring = %d, want 503", rec.Code)
	}

	var gotPath, gotContent string
	srv.cfg.WriteFile = func(rel, content string) error {
		gotPath, gotContent = rel, content
		return nil
	}
	rec = httptest.NewRecorder()
	srv.handleFileWrite(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("write = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if gotPath != "files/a.txt" || gotContent != "hi" {
		t.Fatalf("write relayed (%q, %q)", gotPath, gotContent)
	}

	cases := []struct{ name, body string }{
		{"bad json", `{"path"`},
		{"empty path", `{"path":"","content":"hi"}`},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/files/write", strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		srv.handleFileWrite(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("write %s = %d, want 400", tc.name, rec.Code)
		}
	}

	srv.cfg.WriteFile = func(rel, content string) error { return errors.New("path escapes the file roots") }
	req = httptest.NewRequest(http.MethodPost, "/api/files/write", strings.NewReader(`{"path":"../x","content":"hi"}`))
	rec = httptest.NewRecorder()
	srv.handleFileWrite(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "escapes") {
		t.Fatalf("write refusal = (%d, %q)", rec.Code, rec.Body.String())
	}
}

// fileDiff is the review panel's brain, so its grouping and its merge
// contract with the page get direct coverage: identical text yields nothing,
// add, delete and modify each yield the one hunk they should, changes more
// than hunkGapLines apart split, and a tight cluster stays one hunk.
func TestFileDiffHunks(t *testing.T) {
	cases := []struct {
		name     string
		base     string
		work     string
		wantHunk *DiffHunk
		wantMany int
	}{
		{"identical", "a\nb\n", "a\nb\n", nil, 0},
		{"empty base", "", "x\n", &DiffHunk{OldStart: 1, OldCount: 0, NewStart: 1, NewCount: 1, NewLines: []string{"x"}}, 1},
		{"pure add", "one\n", "one\ntwo\n", &DiffHunk{OldStart: 2, OldCount: 0, NewStart: 2, NewCount: 1, NewLines: []string{"two"}}, 1},
		{"pure delete", "one\ntwo\n", "one\n", &DiffHunk{OldStart: 2, OldCount: 1, NewStart: 2, NewCount: 0, OldLines: []string{"two"}}, 1},
		{"modify", "a\nb\nc\n", "a\nX\nc\n", &DiffHunk{OldStart: 2, OldCount: 1, NewStart: 2, NewCount: 1, OldLines: []string{"b"}, NewLines: []string{"X"}}, 1},
	}
	for _, tc := range cases {
		hunks := fileDiff(tc.base, tc.work)
		if len(hunks) != tc.wantMany {
			t.Errorf("%s: %d hunks, want %d", tc.name, len(hunks), tc.wantMany)
			continue
		}
		if tc.wantHunk == nil {
			continue
		}
		got := hunks[0]
		if got.OldStart != tc.wantHunk.OldStart || got.NewStart != tc.wantHunk.NewStart ||
			got.OldCount != tc.wantHunk.OldCount || got.NewCount != tc.wantHunk.NewCount ||
			strings.Join(got.OldLines, "\x00") != strings.Join(tc.wantHunk.OldLines, "\x00") ||
			strings.Join(got.NewLines, "\x00") != strings.Join(tc.wantHunk.NewLines, "\x00") {
			t.Errorf("%s: hunk = %+v, want %+v", tc.name, got, *tc.wantHunk)
		}
	}
}

func TestFileDiffSplitsFarChangesAndJoinsNearOnes(t *testing.T) {
	far := fileDiff("a\nb\nc\nd\ne\nf\ng\nh\n", "A\nb\nc\nd\ne\nf\ng\nH\n")
	if len(far) != 2 {
		t.Fatalf("far changes: %d hunks, want 2", len(far))
	}
	if far[0].OldLines[0] != "a" || far[1].OldLines[0] != "h" {
		t.Fatalf("far changes hunks = %+v", far)
	}
	near := fileDiff("a\nb\nc\nd\n", "A\nB\nc\nD\n")
	if len(near) != 1 {
		t.Fatalf("near changes: %d hunks, want 1", len(near))
	}
	if strings.Join(near[0].OldLines, "|") != "a|b|c|d" || strings.Join(near[0].NewLines, "|") != "A|B|c|D" {
		t.Fatalf("near hunk = %+v", near[0])
	}
}

// The client rebuilds the merged text from the base plus the hunks it kept,
// so the server's line indices must survive a full merge round trip: keeping
// every hunk reproduces the buffer, rejecting every hunk reproduces the base.
func TestFileDiffMergeRoundTrip(t *testing.T) {
	base := "one\ntwo\nthree\nfour\nfive\nsix\n"
	work := "one\nTWO\nthree\nfour\nfive\nSIX\n"
	hunks := fileDiff(base, work)
	// Three shared lines between the two changes sit at hunkGapLines, so the
	// changes stay one hunk.
	if len(hunks) != 1 {
		t.Fatalf("%d hunks, want 1", len(hunks))
	}
	merge := func(keep []bool) string {
		baseLines := strings.Split(base, "\n")
		out := []string{}
		i := 0
		for idx, h := range hunks {
			start := h.OldStart - 1
			for i < start && i < len(baseLines) {
				out = append(out, baseLines[i])
				i++
			}
			if keep[idx] {
				out = append(out, h.NewLines...)
			} else {
				out = append(out, h.OldLines...)
			}
			i += h.OldCount
		}
		for i < len(baseLines) {
			out = append(out, baseLines[i])
			i++
		}
		return strings.Join(out, "\n")
	}
	if got := merge([]bool{true}); got != work {
		t.Fatalf("kept = %q, want %q", got, work)
	}
	if got := merge([]bool{false}); got != base {
		t.Fatalf("rejected = %q, want %q", got, base)
	}
	split := fileDiff("a\nb\nc\nd\ne\nf\ng\n", "A\nb\nc\nd\ne\nf\nG\n")
	if len(split) != 2 {
		t.Fatalf("hunks split at a 5-line gap, want 2: %+v", split)
	}
}

func TestFileDiffHandler(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/api/files/diff", strings.NewReader(`{"path":"files/a.txt","content":"hi"}`))
	rec := httptest.NewRecorder()
	srv.handleFileDiff(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("diff without wiring = %d, want 503", rec.Code)
	}

	srv.cfg.ReadFile = func(rel string) (string, error) {
		if rel != "files/a.txt" {
			t.Errorf("diff relayed path %q", rel)
		}
		return "one\n", nil
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/files/diff", strings.NewReader(`{"path":"files/a.txt","content":"one\ntwo\n"}`))
	srv.handleFileDiff(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("diff = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Path  string     `json:"path"`
		Base  string     `json:"base"`
		Hunks []DiffHunk `json:"hunks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("diff returned non-JSON: %s", rec.Body.String())
	}
	if body.Path != "files/a.txt" || body.Base != "one\n" || len(body.Hunks) != 1 || body.Hunks[0].NewLines[0] != "two" {
		t.Fatalf("diff body = %+v", body)
	}

	// Unchanged content short-circuits to no hunks rather than an empty diff.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/files/diff", strings.NewReader(`{"path":"files/a.txt","content":"one\n"}`))
	srv.handleFileDiff(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unchanged diff = %d, want 200", rec.Code)
	}
	body = struct {
		Path  string     `json:"path"`
		Base  string     `json:"base"`
		Hunks []DiffHunk `json:"hunks"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unchanged diff non-JSON: %s", rec.Body.String())
	}
	if len(body.Hunks) != 0 {
		t.Fatalf("unchanged diff hunks = %+v", body.Hunks)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/files/diff", strings.NewReader(`{"path":"../x","content":"hi"}`))
	srv.cfg.ReadFile = func(rel string) (string, error) { return "", errors.New("path escapes the file roots") }
	srv.handleFileDiff(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "escapes") {
		t.Fatalf("diff refusal = (%d, %q)", rec.Code, rec.Body.String())
	}
}

func TestFileSuggestHandler(t *testing.T) {
	srv := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/api/files/suggest", strings.NewReader(`{"path":"files/a.txt","before":"func m","after":"()"}`))
	rec := httptest.NewRecorder()
	srv.handleFileSuggest(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("suggest without wiring = %d, want 503", rec.Code)
	}

	var gotPath, gotBefore, gotAfter string
	srv.cfg.Suggest = func(path, before, after string) (string, error) {
		gotPath, gotBefore, gotAfter = path, before, after
		return "main() {", nil
	}
	rec = httptest.NewRecorder()
	srv.handleFileSuggest(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("suggest = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if gotPath != "files/a.txt" || gotBefore != "func m" || gotAfter != "()" {
		t.Fatalf("suggest relayed (%q, %q, %q)", gotPath, gotBefore, gotAfter)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("suggest returned non-JSON: %s", rec.Body.String())
	}
	if body["suggestion"] != "main() {" {
		t.Fatalf("suggest body = %v", body)
	}

	srv.cfg.Suggest = func(path, before, after string) (string, error) {
		return "", errors.New("no provider is configured for completions")
	}
	// A fresh request: the first body was read to EOF by the happy path.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/files/suggest", strings.NewReader(`{"path":"files/a.txt","before":"func m","after":"()"}`))
	srv.handleFileSuggest(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "no provider") {
		t.Fatalf("suggest refusal = (%d, %q)", rec.Code, rec.Body.String())
	}
}
