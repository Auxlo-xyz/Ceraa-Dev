package telegram

import "strings"

// Table healing for rich markdown.
//
// The model's tables reach Telegram's server-side parser in the shape the
// model actually wrote, and the parser follows the rich-markdown dialect:
// the table opens on a fresh line, header row first, a delimiter row under
// it, then body rows. Habits from live transcripts break that shape: the
// delimiter row emitted ABOVE the header, the delimiter row missing
// entirely, the table opening flush against the line above it, and the
// whole table collapsed into one paragraph line with the row newlines
// missing, which folds every row into that paragraph's text. Nothing here
// asks the agent to write better tables, and nothing regenerates the
// answer: fixTables rewrites the message deterministically at the send
// choke into the shape the dialect expects, and passes anything else
// through untouched.

// fixTables rewrites malformed pipe tables in md into the shape Telegram's
// rich markdown parses, leaving every other byte of the message alone.
// Code fences are skipped so a table quoted inside one is never touched.
func fixTables(md string) string {
	if !strings.Contains(md, "|") {
		return md
	}
	// A table collapsed into one line never reaches the line-based healing
	// below: no line in it starts with a pipe at a row boundary, so the
	// whole thing reads as prose. Expand inline tables onto their own
	// lines first, then heal the resulting block like any other.
	md = expandInlineTables(md)
	lines := strings.Split(md, "\n")
	var out []string
	inFence := false
	healed := false
	i := 0
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			out = append(out, line)
			i++
			continue
		}
		if inFence || !isTableLine(line) {
			out = append(out, line)
			i++
			continue
		}
		// Fault four: the table opens flush against the line above it. The
		// parser reads that line and the header row as one paragraph, so the
		// table scatters into the paragraph's text instead of rendering. A
		// blank line goes in above the header, the same fresh-line shape the
		// system prompt asks the agent for. Live fault of Nov 2: the
		// novel-writer summary opened its command table straight under
		// "**Commands**:" and every row came out scattered.
		if len(out) > 0 {
			prev := out[len(out)-1]
			if strings.TrimSpace(prev) != "" && !isTableLine(prev) {
				out = append(out, "")
				healed = true
			}
		}
		end := i
		for end < len(lines) && isTableLine(lines[end]) {
			end++
		}
		rows := append([]string(nil), lines[i:end]...)
		if fixed := healTable(rows); len(fixed) != len(rows) || !equalRows(rows, fixed) {
			healed = true
			out = append(out, fixed...)
		} else {
			out = append(out, rows...)
		}
		i = end
	}
	if !healed {
		return md
	}
	return strings.Join(out, "\n")
}

// pipeSegment is one run of text between two unescaped pipes outside code
// spans. pipeBefore is the byte index of the pipe that opens the segment,
// or -1 for the text before the first pipe.
type pipeSegment struct {
	text       string
	pipeBefore int
}

// splitPipeSegments splits a line on the pipes that can act as table
// delimiters: escaped pipes and pipes inside backtick code spans stay part
// of their cell text.
func splitPipeSegments(line string) []pipeSegment {
	var segs []pipeSegment
	start := 0
	pipeBefore := -1
	codeTicks := 0
	for i := 0; i < len(line); {
		switch line[i] {
		case '\\':
			i += 2
			continue
		case '`':
			j := i
			for j < len(line) && line[j] == '`' {
				j++
			}
			if codeTicks == 0 {
				codeTicks = j - i
			} else if j-i == codeTicks {
				codeTicks = 0
			}
			i = j
			continue
		case '|':
			if codeTicks == 0 {
				segs = append(segs, pipeSegment{text: line[start:i], pipeBefore: pipeBefore})
				pipeBefore = i
				start = i + 1
			}
		}
		i++
	}
	return append(segs, pipeSegment{text: line[start:], pipeBefore: pipeBefore})
}

// isInlineDelimiterCell reports whether a segment is one cell of a delimiter
// row collapsed inline. Two dashes minimum: a lone dash between pipes is
// prose punctuation often enough that it cannot anchor a table.
func isInlineDelimiterCell(text string) bool {
	t := strings.TrimSpace(text)
	t = strings.TrimPrefix(t, ":")
	t = strings.TrimSuffix(t, ":")
	return len(t) >= 2 && strings.Trim(t, "-") == ""
}

// expandInlineTables expands tables collapsed into a single line onto
// separate lines. Code fences are skipped, as in fixTables.
func expandInlineTables(md string) string {
	lines := strings.Split(md, "\n")
	var out []string
	inFence := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			out = append(out, line)
			continue
		}
		if inFence || !strings.Contains(line, "|") {
			out = append(out, line)
			continue
		}
		isolated := (i == 0 || !isTableLine(lines[i-1])) &&
			(i == len(lines)-1 || !isTableLine(lines[i+1]))
		out = append(out, expandInlineLine(line, isolated)...)
	}
	return strings.Join(out, "\n")
}

// expandInlineLine expands one line holding a collapsed table, or returns
// the line untouched when no collapsed table is provably present.
func expandInlineLine(line string, isolated bool) []string {
	if expanded, ok := expandDelimiterAnchoredTable(line); ok {
		return expanded
	}
	if isolated {
		if rows, ok := splitCollapsedRows(line); ok {
			return rows
		}
	}
	return []string{line}
}

// expandDelimiterAnchoredTable repairs the collapsed shape anchored by its
// delimiter row: prose, then header cells, delimiter cells, and body cells
// all on one line, row newlines missing. The delimiter run fixes the column
// count; the header is the run of cells immediately before it, and the body
// cells after it chunk into rows of that width. Empty segments are dropped:
// concatenating rows that each carry leading and trailing pipes leaves an
// empty segment at every row boundary, and that artifact is exactly what
// the missing newlines look like. A long prose segment after the final
// pipe is the paragraph resuming, not a cell, and goes back below the
// table. Nothing is invented: a short final row pads empty, as healTable
// pads ragged rows.
func expandDelimiterAnchoredTable(line string) ([]string, bool) {
	var segs []pipeSegment
	for _, seg := range splitPipeSegments(line) {
		if strings.TrimSpace(seg.text) != "" {
			segs = append(segs, seg)
		}
	}
	for i := 0; i < len(segs); i++ {
		if !isInlineDelimiterCell(segs[i].text) {
			continue
		}
		end := i
		for end < len(segs) && isInlineDelimiterCell(segs[end].text) {
			end++
		}
		width := end - i
		if width < 2 || i < width {
			continue
		}
		header := segs[i-width : i]
		headerCells := make([]string, width)
		plausible := true
		for k, seg := range header {
			headerCells[k] = strings.TrimSpace(seg.text)
			if len(headerCells[k]) > 80 || isInlineDelimiterCell(headerCells[k]) {
				plausible = false
			}
		}
		if !plausible {
			continue
		}
		prefix := ""
		if header[0].pipeBefore >= 0 {
			prefix = strings.TrimSpace(line[:header[0].pipeBefore])
		} else {
			// No leading pipe: the first segment may carry the prose and
			// the first header cell together, as in "Status: File | ...".
			var first string
			prefix, first = splitProseHeaderCell(header[0].text)
			if first == "" {
				continue
			}
			headerCells[0] = first
		}
		delimiterCells := make([]string, width)
		for k := range delimiterCells {
			delimiterCells[k] = strings.TrimSpace(segs[i+k].text)
		}
		var bodyCells []string
		for _, seg := range segs[end:] {
			bodyCells = append(bodyCells, strings.TrimSpace(seg.text))
		}
		suffix := ""
		if len(bodyCells) > 0 && !endsWithPipe(line) {
			last := bodyCells[len(bodyCells)-1]
			if isProseSuffix(last) && ((len(bodyCells)-1)%width == 0 || len(last) > 240) {
				suffix = last
				bodyCells = bodyCells[:len(bodyCells)-1]
			}
		}
		var out []string
		if prefix != "" {
			out = append(out, expandInlineLine(prefix, true)...)
			out = append(out, "")
		}
		out = append(out, spacedRow(headerCells), spacedRow(delimiterCells))
		for len(bodyCells) > 0 {
			n := min(width, len(bodyCells))
			row := append([]string(nil), bodyCells[:n]...)
			for len(row) < width {
				row = append(row, "")
			}
			out = append(out, spacedRow(row))
			bodyCells = bodyCells[n:]
		}
		if suffix != "" {
			out = append(out, "")
			out = append(out, expandInlineLine(suffix, true)...)
		}
		return out, true
	}
	return nil, false
}

// splitProseHeaderCell separates leading prose from the first header cell
// when the table has no leading pipe. The split is only taken at a colon or
// sentence boundary with a short cell after it; a short segment whole is
// the cell itself.
func splitProseHeaderCell(text string) (prefix, cell string) {
	t := strings.TrimSpace(text)
	for _, sep := range []string{": ", ". "} {
		if idx := strings.LastIndex(t, sep); idx >= 0 {
			rest := strings.TrimSpace(t[idx+len(sep):])
			if rest != "" && len(rest) <= 40 {
				return strings.TrimSpace(t[:idx+1]), rest
			}
		}
	}
	if len(t) <= 80 {
		return "", t
	}
	return "", ""
}

// isProseSuffix reports whether the segment after the final pipe reads as
// the paragraph resuming rather than a table cell: long, with sentence or
// clause punctuation inside it.
func isProseSuffix(text string) bool {
	if len(text) > 240 {
		return strings.Count(text, ". ") >= 2 || strings.Contains(text, ": ")
	}
	return len(text) >= 100 && (strings.Contains(text, ". ") || strings.Contains(text, ": "))
}

func endsWithPipe(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasSuffix(t, "|") && !strings.HasSuffix(t, `\|`)
}

func spacedRow(cells []string) string {
	return "| " + strings.Join(cells, " | ") + " |"
}

// splitCollapsedRows repairs an isolated line of rows concatenated with
// their leading and trailing pipes intact and no delimiter row: the empty
// segment at each row boundary splits the line into chunks, and equal
// chunk widths of at least two cells confirm the shape. healTable inserts
// the missing delimiter afterwards. Only isolated lines qualify: inside a
// multi-line table block an empty segment can be a genuinely empty cell.
func splitCollapsedRows(line string) ([]string, bool) {
	if !isTableLine(line) {
		return nil, false
	}
	segs := splitPipeSegments(line)
	var chunks [][]string
	var chunk []string
	for _, seg := range segs {
		cell := strings.TrimSpace(seg.text)
		if cell == "" {
			if len(chunk) > 0 {
				chunks = append(chunks, chunk)
				chunk = nil
			}
			continue
		}
		chunk = append(chunk, cell)
	}
	if len(chunk) > 0 {
		chunks = append(chunks, chunk)
	}
	if len(chunks) < 2 || len(chunks[0]) < 2 {
		return nil, false
	}
	rows := make([]string, len(chunks))
	for i, c := range chunks {
		if len(c) != len(chunks[0]) {
			return nil, false
		}
		rows[i] = spacedRow(c)
	}
	return rows, true
}

func equalRows(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// isTableLine reports whether a line opens or continues a pipe table. A
// line that merely mentions a pipe mid-sentence does not qualify: the mark is
// the line being led by a pipe, which is how every table row on the wire
// begins.
func isTableLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "|")
}

// isDelimiterRow reports whether the row is a GFM delimiter row: every cell
// is dashes with optional alignment colons. A single-cell row is not a
// delimiter of anything, and at least two cells are required so a shorthand
// bullet like `| ---` inside prose never counts.
func isDelimiterRow(line string) bool {
	cells := rowCells(line)
	if len(cells) < 2 {
		return false
	}
	for _, cell := range cells {
		t := strings.TrimSpace(cell)
		t = strings.TrimPrefix(t, ":")
		t = strings.TrimSuffix(t, ":")
		if t == "" || strings.Trim(t, "-") != "" {
			return false
		}
	}
	return true
}

// rowCells splits a table row into its cells. The split is raw: escaped pipes
// inside cell text come back as separate cells on the way in, and rows are
// always rebuilt with the same delimiter, so a rebuild round-trips the row
// byte for byte.
func rowCells(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	if strings.TrimSpace(trimmed) == "" {
		return nil
	}
	return strings.Split(trimmed, "|")
}

// delimiterRow returns a delimiter row with n cells.
func delimiterRow(n int) string {
	cells := make([]string, n)
	for i := range cells {
		cells[i] = "---"
	}
	return rebuildRow(cells)
}

// delimiterOfCells resizes an existing delimiter row to the header's column
// count. Cells beyond the header's width are dropped; missing ones are filled
// with plain dashes. Every kept cell keeps its own alignment markers, so a
// live `|:---|:---:|` survives a resize byte for byte.
func delimiterOfCells(cells []string, want int) string {
	for len(cells) < want {
		cells = append(cells, "---")
	}
	return rebuildRow(cells[:want])
}

// rebuildRow assembles a table row from raw cell fragments. The fragments are
// kept exactly as they were split off the row, so nothing inside a cell is
// reformatted and only the pipes that join them are re-laid.
func rebuildRow(cells []string) string {
	return "|" + strings.Join(cells, "|") + "|"
}

// healTable returns a healed copy of one table block: the header-delimiter
// order corrected, a delimiter inserted when the block has none, and short
// body rows padded under the header's column count. Content is preserved:
// rows are rebuilt with the same raw delimiter they were split on.
func healTable(rows []string) []string {
	out := append([]string(nil), rows...)
	// Fault one: the delimiter row above the header. A block that opens with
	// a delimiter row followed by a normal row has the two in the wrong
	// order: the parser reads the dashes as header text and then shifts every
	// column by one.
	if len(out) >= 2 && isDelimiterRow(out[0]) && !isDelimiterRow(out[1]) {
		out[0], out[1] = out[1], out[0]
	}
	// Fault two: no delimiter row at all. The header is row zero and the
	// following rows read as literal pipe text, so a delimiter matching the
	// header's column count is inserted under it.
	wantsTable := len(out) >= 2
	if wantsTable && !anyDelimiterRow(out) {
		cells := rowCells(out[0])
		fixed := make([]string, 0, len(out)+1)
		fixed = append(fixed, out[0], delimiterRow(len(cells)))
		fixed = append(fixed, out[1:]...)
		out = fixed
	}
	// Fault three: a delimiter whose column count disagrees with the header.
	// A wider delimiter opens phantom columns and shifts every row off its
	// header; a narrower one loses the last columns. The delimiter is trimmed
	// or grown in place to the header's width, keeping each remaining cell's
	// own alignment markers. This is the live transcript fault of Oct 21: a
	// three-cell delimiter under a two-column header.
	if len(out) >= 2 && isDelimiterRow(out[1]) {
		if cells := rowCells(out[1]); len(cells) != len(rowCells(out[0])) {
			out[1] = delimiterOfCells(cells, len(rowCells(out[0])))
		}
	}
	// Fault three: ragged body rows. A row shorter than the header decouples
	// the parser's column model, so short rows are padded with empty cells in
	// place. A row wider than the header by an exact multiple is rows whose
	// separating newline went missing, so it splits back into rows of the
	// header's width; a wide row that is not an exact multiple is left
	// alone, since joining spill cells risks eating content. The repair runs
	// only once the block is confirmed to be a table, and body rows start
	// after the header and its delimiter.
	if wantsTable && len(out) >= 2 && isDelimiterRow(out[1]) {
		want := len(rowCells(out[0]))
		rebuilt := append([]string(nil), out[:2]...)
		for i := 2; i < len(out); i++ {
			if isDelimiterRow(out[i]) {
				rebuilt = append(rebuilt, out[i])
				continue
			}
			cells := rowCells(out[i])
			switch {
			case want > 0 && len(cells) > want && len(cells)%want == 0:
				for len(cells) > 0 {
					rebuilt = append(rebuilt, rebuildRow(cells[:want]))
					cells = cells[want:]
				}
			case len(cells) < want:
				rebuilt = append(rebuilt, padRow(out[i], want-len(cells)))
			default:
				rebuilt = append(rebuilt, out[i])
			}
		}
		out = rebuilt
	}
	return out
}

func anyDelimiterRow(rows []string) bool {
	for _, row := range rows {
		if isDelimiterRow(row) {
			return true
		}
	}
	return false
}

// padRow appends n empty cells to a row, keeping whatever trailing pipe and
// spacing it already had.
func padRow(line string, n int) string {
	row := strings.TrimSpace(line)
	if !strings.HasSuffix(row, "|") {
		row += " |"
	}
	for range n {
		row += " |"
	}
	return row
}
