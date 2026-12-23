package telegram

import "testing"

// The table faults below were transcribed from live transcripts: the
// delimiter row above the header is exactly what the model wrote for the two
// tables visible in chat on the day the healing was built.

// Transcribed from the live transcript of Oct 21 12:11: the model wrote a
// three-cell delimiter under a two-column header. The swap alone was not
// enough: any width disagreement between delimiter and header breaks the
// parse.
func TestFixTablesResizesTheDelimiterToTheHeaderCount(t *testing.T) {
	dirty := "|---|---|---|\n| Where | Change |\n| Prompt | An evidence rules block |"
	want := "| Where | Change |\n|---|---|\n| Prompt | An evidence rules block |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesTrimsAWideDelimiter(t *testing.T) {
	dirty := "| A | B |\n|---|---|---|\n| one | two |"
	want := "| A | B |\n|---|---|\n| one | two |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesGrowsANarrowDelimiter(t *testing.T) {
	dirty := "| A | B | C |\n|---|---|\n| one | two | three |"
	want := "| A | B | C |\n|---|---|---|\n| one | two | three |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesKeepsDelimiterSpacingThroughAResize(t *testing.T) {
	dirty := "| A | B |\n| :--- | :---: | --- |\n| one | two |"
	want := "| A | B |\n| :--- | :---: |\n| one | two |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesMovesTheDelimiterUnderTheHeader(t *testing.T) {
	dirty := "|---|---|---|\n| Surface | File | The label |\n| Channel audit header | `features/` | A note strip |"
	want := "| Surface | File | The label |\n|---|---|---|\n| Channel audit header | `features/` | A note strip |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesInsertsAMissingDelimiter(t *testing.T) {
	dirty := "| File | Change | Why |\n| `package.json:26` | New script | The chain |"
	want := "| File | Change | Why |\n|---|---|---|\n| `package.json:26` | New script | The chain |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

// Transcribed from the live transcript of Nov 2 16:15: the novel-writer
// summary opened its command table straight under the "**Commands**:" label,
// the parser folded label and table into one paragraph, and every row came
// out scattered. The blank line above the header is what the dialect needs.
func TestFixTablesSpreadsAFlushTableOntoItsOwnLine(t *testing.T) {
	dirty := "**Commands**:\n| Command | What it does |\n|---|---|\n| `/novel-setup` | Scaffold a new novel |"
	want := "**Commands**:\n\n| Command | What it does |\n|---|---|\n| `/novel-setup` | Scaffold a new novel |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

// Same fault under a heading, as the scoreboards in the same transcript were
// written: the table opens on the line after the heading with no blank
// between.
func TestFixTablesGivesAHeadingBackedTableItsOwnLine(t *testing.T) {
	dirty := "### Updated Scoreboard\n| File | Score | Mode | Status |\n|---|---|---|---|\n| POLLY | 99% | Easy | \u2705 |"
	want := "### Updated Scoreboard\n\n| File | Score | Mode | Status |\n|---|---|---|---|\n| POLLY | 99% | Easy | \u2705 |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

// A delimiter emitted above the header AND flush against the label must get
// both repairs in one pass: the blank above, then the swap.
func TestFixTablesHealsAFlushDelimiterAboveHeader(t *testing.T) {
	dirty := "Results:\n|---|---|\n| Mode | RMS |\n| Easy | -21.0 |"
	want := "Results:\n\n| Mode | RMS |\n|---|---|\n| Easy | -21.0 |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

// A table at the very top of the message has no line above it and must not
// grow a leading blank.
func TestFixTablesLeavesALeadingTableAlone(t *testing.T) {
	dirty := "| A | B |\n|---|---|\n| one | two |"
	if got := fixTables(dirty); got != dirty {
		t.Fatalf("fixTables changed a leading table:\n%q", got)
	}
}

// A table that already has its blank line above stays untouched; the blank
// must never be inserted twice.
func TestFixTablesNeverStacksBlankLinesAboveATable(t *testing.T) {
	dirty := "Label:\n\n| A | B |\n|---|---|\n| one | two |"
	if got := fixTables(dirty); got != dirty {
		t.Fatalf("fixTables stacked a blank line:\n%q", got)
	}
}

func TestFixTablesPadsRaggedRowsInPlace(t *testing.T) {
	dirty := "| A | B | C |\n| one | two |\n| x | y | z |"
	want := "| A | B | C |\n|---|---|---|\n| one | two | |\n| x | y | z |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesKeepsAlignmentColons(t *testing.T) {
	dirty := "|:---|:---:|\n| Left | Center |"
	want := "| Left | Center |\n|:---|:---:|"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesSpawnsNothingAroundWellFormedTables(t *testing.T) {
	well := "Intro\n\n| Metric | Value |\n|:-------|------:|\n| Speed | **42** ms |\n| Status | ready |\n\ntail"
	if got := fixTables(well); got != well {
		t.Fatalf("fixTables changed a well-formed table:\n%q", got)
	}
}

func TestFixTablesLeavesProsePipesAlone(t *testing.T) {
	prose := "an operator pipe like `a | b` on one line,\nand a second line that starts with a quote, not a pipe"
	if got := fixTables(prose); got != prose {
		t.Fatalf("fixTables changed prose: %q", got)
	}
}

func TestFixTablesSkipsCodeFences(t *testing.T) {
	block := "```\n|---|---|\n| A | B |\n```"
	if got := fixTables(block); got != block {
		t.Fatalf("fixTables healed inside a fence: %q", got)
	}
}

func TestFixTablesHealsAroundAFence(t *testing.T) {
	dirty := "before\n\n|---|---|\n| A | B |\n\n```\n| keep | raw |\n```\n\nafter"
	want := "before\n\n| A | B |\n|---|---|\n\n```\n| keep | raw |\n```\n\nafter"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesRebuildsRowsByteForByte(t *testing.T) {
	// An escaped pipe inside a cell must survive a pad: the row is split on
	// raw pipes and rebuilt with the same delimiter.
	dirty := "| A | B |\n| data `x \\| y` more |"
	want := "| A | B |\n|---|---|\n| data `x \\| y` more |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

// Transcribed from the live transcript of Dec 23: the whole table arrived
// collapsed into the paragraph, row newlines missing, prose before and
// after it on the same line. The delimiter row anchors the repair: header
// before it, body cells chunked by its width, the resumed paragraph back
// below the table. No status is invented for the short final row.
func TestFixTablesExpandsACollapsedInlineTable(t *testing.T) {
	dirty := "The rewrite is complete: all seven files compile. Final status of the port: | File | Status | |---|---| | auth.rime | ported, compiles | | post_tweet.rime | ported, compiles | | like_tweet.rime | delete_tweet.rime | reply_tweet.rime | list_tweets.rime | refresh_cookies.rime | reply-tweet-browser.mjs | skipped by design (browser automation) | Honest caveats: compilation is verified for every file, but the actual network calls and the browser flow could not be exercised here, so nothing claims runtime success. The recurring gaps are documented in the file headers. Still open from your side: the rename. Say the word and it happens."
	want := "The rewrite is complete: all seven files compile. Final status of the port:\n\n" +
		"| File | Status |\n" +
		"| --- | --- |\n" +
		"| auth.rime | ported, compiles |\n" +
		"| post_tweet.rime | ported, compiles |\n" +
		"| like_tweet.rime | delete_tweet.rime |\n" +
		"| reply_tweet.rime | list_tweets.rime |\n" +
		"| refresh_cookies.rime | reply-tweet-browser.mjs |\n" +
		"| skipped by design (browser automation) |  |\n\n" +
		"Honest caveats: compilation is verified for every file, but the actual network calls and the browser flow could not be exercised here, so nothing claims runtime success. The recurring gaps are documented in the file headers. Still open from your side: the rename. Say the word and it happens."
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
	if again := fixTables(want); again != want {
		t.Fatalf("fixTables is not idempotent:\n%q", again)
	}
}

func TestFixTablesExpandsAnInlineTableWithoutProse(t *testing.T) {
	dirty := "| A | B | |---|---| | one | two | | three | four |"
	want := "| A | B |\n| --- | --- |\n| one | two |\n| three | four |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesExpandsAnInlineTableWithNoLeadingPipe(t *testing.T) {
	dirty := "Status: File | State | --- | --- | auth.rime | ported | post.rime | ported |"
	want := "Status:\n\n| File | State |\n| --- | --- |\n| auth.rime | ported |\n| post.rime | ported |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesSplitsCollapsedRowsWithNoDelimiter(t *testing.T) {
	dirty := "| A | B | | one | two | | three | four |"
	want := "| A | B |\n|---|---|\n| one | two |\n| three | four |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesSplitsAWideBodyRowAtTheHeaderWidth(t *testing.T) {
	dirty := "| A | B |\n|---|---|\n| one | two | three | four |"
	want := "| A | B |\n|---|---|\n| one | two |\n| three | four |"
	if got := fixTables(dirty); got != want {
		t.Fatalf("fixTables:\n%q\nwant:\n%q", got, want)
	}
}

func TestFixTablesLeavesAnEmptyCellInABlockAlone(t *testing.T) {
	well := "| A | B | C |\n|---|---|---|\n| one |  | three |"
	if got := fixTables(well); got != well {
		t.Fatalf("fixTables changed a row with an empty cell:\n%q", got)
	}
}

func TestFixTablesSkipsACollapsedTableInsideAFence(t *testing.T) {
	block := "```\n| A | B | |---|---| | one | two |\n```"
	if got := fixTables(block); got != block {
		t.Fatalf("fixTables healed inside a fence: %q", got)
	}
}

func TestFixTablesLeavesProseDelimiterMentionsAlone(t *testing.T) {
	prose := "the separator looks like | --- | --- | in the source"
	if got := fixTables(prose); got != prose {
		t.Fatalf("fixTables changed prose: %q", got)
	}
}

func TestFixTablesLeavesAShortMessageAlone(t *testing.T) {
	for _, md := range []string{"", "no pipes at all", "| one lonely line |"} {
		if got := fixTables(md); got != md {
			t.Fatalf("fixTables changed %q into %q", md, got)
		}
	}
}
