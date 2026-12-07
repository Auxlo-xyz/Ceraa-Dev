package textutil

import (
	"regexp"
	"strings"
)

// Goal narration is the boilerplate a continued goal makes the model say
// out loud ("Continuing the active goal", "I will continue autonomously").
// It carries no information the user does not already have, so streamed
// previews strip those sentences before display. The persisted record is
// untouched: this is a presentation filter only.

// goalNarrationSentenceRE4 splits cumulative streamed text into
// sentence-sized chunks. A final chunk without a terminator still matches,
// so a narration sentence is dropped as soon as its head lands, not only
// once its period does.
var goalNarrationSentenceRE = regexp.MustCompile(`[^.!?\n]+(?:[.!?]+|\n|$)`)

// goalNarrationPatterns match a sentence (already split, terminator
// included) that only announces continued goal work. Patterns are anchored
// at the sentence head, so a legitimate mid-sentence mention ("the team is
// continuing the goal of...") never matches.
var goalNarrationPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^continuing\s+(?:with\s+|working\s+on\s+|on\s+)?(?:the\s+)?(?:active\s+)?goal\b`),
	regexp.MustCompile(`(?i)^continuing\s+autonomously\b`),
	regexp.MustCompile(`(?i)^continue\s+(?:working\s+)?(?:autonomously\s*)?(?:on\s+)?(?:the\s+)?(?:active\s+)?goal\b`),
	regexp.MustCompile(`(?i)^resuming\s+(?:the\s+)?(?:active\s+)?goal\b`),
	regexp.MustCompile(`(?i)^back\s+to\s+(?:the\s+)?(?:active\s+)?goal\b`),
	regexp.MustCompile(`(?i)^picking\s+back\s+up\s+(?:the\s+)?(?:active\s+)?goal\b`),
	regexp.MustCompile(`(?i)^keep\s+(?:working|going)\s+(?:toward|towards|on)\s+(?:the\s+|this\s+)?(?:active\s+)?goal\b`),
	regexp.MustCompile(`(?i)^let\s+me\s+continue\s+(?:working\s+)?(?:autonomously\s*)?(?:on\s+)?(?:the\s+)?(?:active\s+)?goal\b`),
	regexp.MustCompile(`(?i)^i(?:\s+will|'ll)\s+(?:continue|keep\s+(?:working|going))\b[^.!?\n]*\b(?:goal|autonomously)\b`),
	regexp.MustCompile(`(?i)^(?:still|now)\s+continuing\b[^.!?\n]*\bgoal\b`),
}

// StripGoalNarration removes goal-announcement sentences from text,
// preserving every other byte (including the gaps between sentences).
func StripGoalNarration(text string) string {
	if text == "" {
		return text
	}
	var b strings.Builder
	last := 0
	for _, loc := range goalNarrationSentenceRE.FindAllStringIndex(text, -1) {
		b.WriteString(text[last:loc[0]])
		if !isGoalNarration(text[loc[0]:loc[1]]) {
			b.WriteString(text[loc[0]:loc[1]])
		}
		last = loc[1]
	}
	b.WriteString(text[last:])
	return b.String()
}

func isGoalNarration(chunk string) bool {
	t := strings.TrimSpace(chunk)
	t = strings.TrimLeft(t, "-•*")
	t = strings.TrimSpace(t)
	if t == "" {
		return false
	}
	for _, re := range goalNarrationPatterns {
		if re.MatchString(t) {
			return true
		}
	}
	return false
}
