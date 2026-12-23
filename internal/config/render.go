package config

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Plain-language rendering shared by the old stores and the Memrie
// engine paths. The audit finding behind these strings is that memory
// arrived as database records: selected payloads, claim ids, matched
// terms, and status labels. The blocks keep their tags, because
// harness code strips and detects them, but what the model reads
// inside the tags is background in plain sentences. Handles the model
// may need (a note path, a session id, a file to resend) ride after
// the content they belong to, never in front of it.
const (
	// BondHeader introduces the standing background about the person.
	BondHeader = "What you know about this person over time. Treat it as background knowledge. Use it when it helps, do not quote it or mention where it came from, and let what they say now win over anything older here."
	// HotDeltaHeader introduces recent changes on both memory paths,
	// so precedence does not disappear when the engine serves.
	HotDeltaHeader = "Things that changed recently and matter here. If they conflict with older background, follow these."
	// RelatedMemoryHeader introduces background matched to one message.
	RelatedMemoryHeader = "Background that may help with this message:"
)

var (
	claimCitationRenderRe = regexp.MustCompile(`\s*\[clm_[0-9a-f]+\]`)
	conflictIDPrefixRe    = regexp.MustCompile(`^clm_[0-9a-f]+:\s*`)
	bondTopicPathRe       = regexp.MustCompile(`\s*\((?:topics|people|groups)/[^)]*\.md\)\s*$`)
)

// PlainSentence renders stored text as one plain sentence: whitespace
// collapsed, terminal punctuation ensured. Stored facts are often
// fragments ("Prefers blue"); shown as sentences they read as
// knowledge instead of rows.
func PlainSentence(text string) string {
	return ensureSentence(strings.TrimSpace(text))
}

// UnsettledSentence renders conflicting versions as sentences. The
// old form was a status label in capitals with pipe separators; the
// meaning (do not treat either version as settled) is kept, the
// record shape is not. Conflict entries carry their claim id as a
// prefix in the store; that provenance stays out of the render.
func UnsettledSentence(text string, conflicts []string) string {
	var b strings.Builder
	b.WriteString("This is not settled yet, so do not treat either version as settled. One version says: ")
	b.WriteString(PlainSentence(text))
	for _, conflict := range conflicts {
		conflict = conflictIDPrefixRe.ReplaceAllString(strings.TrimSpace(conflict), "")
		if conflict == "" {
			continue
		}
		b.WriteString(" Another version says: ")
		b.WriteString(PlainSentence(conflict))
	}
	return b.String()
}

// EllipsisLine shortens a line to at most max bytes, ending in an
// ellipsis at a word boundary, so a capped item reads as shortened
// rather than ending mid-word or mid-rune. Empty when nothing useful
// fits.
func EllipsisLine(line string, max int) string {
	if len(line) <= max {
		return line
	}
	if max <= len("...") {
		return ""
	}
	cut := line[:max-len("...")]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	cut = strings.TrimRight(cut, " ,;:")
	if cut == "" || cut == "-" {
		return ""
	}
	return cut + "..."
}

// CleanBondBodyForRender strips the machinery from a bond body before
// it reaches the model: generated markers, the "# bond" heading,
// claim citations, dossier headings, capitalised unsettled labels,
// and topic note paths. The file on disk keeps markers and citations,
// because consolidation and prose validation need them; only the
// render is cleaned. Manual text outside the generated markers is
// the operator's own words and is left alone apart from a leading
// "# bond" heading, which is scaffolding wherever it sits.
func CleanBondBodyForRender(body string) string {
	body = strings.TrimSpace(body)
	if i := strings.Index(body, bondGeneratedOpen); i >= 0 {
		rest := body[i+len(bondGeneratedOpen):]
		generated, manual := rest, ""
		if j := strings.Index(rest, bondGeneratedClose); j >= 0 {
			generated = rest[:j]
			manual = rest[j+len(bondGeneratedClose):]
		}
		parts := []string{stripBondHeading(body[:i]), cleanGeneratedBond(generated), stripBondHeading(manual)}
		var kept []string
		for _, part := range parts {
			if strings.TrimSpace(part) != "" {
				kept = append(kept, strings.TrimSpace(part))
			}
		}
		return strings.Join(kept, "\n\n")
	}
	return cleanGeneratedBond(body)
}

func stripBondHeading(body string) string {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	var kept []string
	for _, line := range lines {
		if strings.TrimSpace(line) == "# bond" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// cleanGeneratedBond cleans one generated bond section. It also maps
// the pre-audit headings and unsettled label, so a bond file written
// before this change renders plainly without waiting for the next
// consolidation to rewrite it.
func cleanGeneratedBond(body string) string {
	body = stripBondHeading(body)
	body = claimCitationRenderRe.ReplaceAllString(body, "")
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case "## User":
			line = "## About them"
		case "## Preferences":
			line = "## What they prefer"
		case "## Rules":
			line = "## Things to always respect"
		case "## Active topics":
			line = "## What has been coming up"
		}
		if strings.HasPrefix(trimmed, "- ") {
			line = bondTopicPathRe.ReplaceAllString(line, "")
		}
		line = cleanUnsettledLabel(line)
		lines = append(lines, line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// cleanUnsettledLabel rewrites the old capitalised unsettled form
// ("UNDETERMINED, conflicting versions, do not treat as settled: X |
// also: Y") as sentences, wherever it sits in a line.
func cleanUnsettledLabel(line string) string {
	const label = "UNDETERMINED, conflicting versions, do not treat as settled: "
	i := strings.Index(line, label)
	if i < 0 {
		return line
	}
	rest := line[i+len(label):]
	versions := strings.Split(rest, " | also: ")
	return line[:i] + UnsettledSentence(versions[0], versions[1:])
}
