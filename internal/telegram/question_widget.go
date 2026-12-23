package telegram

import (
	"html"
	"strings"
)

// The question widget: one clean card, nothing else.
//
// Header (when the model sent one) bold on its own line, question under
// it; without a header the question itself is bold. No icon, no label,
// no filler: the buttons under the card already say what this is.
// Everything model-written is escaped, the card renders as Telegram HTML,
// and sendHTML falls back to plain text if Telegram rejects the markup,
// so a hostile question can never break its own card.
func questionPromptText(prefix, header, question string) string {
	var b strings.Builder
	if p := strings.TrimSpace(prefix); p != "" {
		b.WriteString("<i>" + html.EscapeString(p) + "</i>\n")
	}
	header = strings.TrimSpace(header)
	question = strings.TrimSpace(question)
	if header != "" {
		b.WriteString("<b>" + html.EscapeString(header) + "</b>\n")
		b.WriteString(html.EscapeString(question))
	} else {
		b.WriteString("<b>" + html.EscapeString(question) + "</b>")
	}
	return b.String()
}

// questionAnsweredText is the card after a tap: same card, buttons gone,
// the chosen answer as the last line. The question stays visible so the
// chat still reads as a decision that was made, not an orphan answer.
func questionAnsweredText(p pendingCallback) string {
	return questionPromptText(p.Prefix, p.Header, p.Question) +
		"\n\n✓ " + html.EscapeString(strings.TrimSpace(p.Answer))
}

// questionTypingText is the card after "Type an answer": same card, one
// instruction line, buttons gone. The next plain message is the answer.
func questionTypingText(p pendingCallback) string {
	return questionPromptText(p.Prefix, p.Header, p.Question) +
		"\n\n✎ Reply with your answer."
}
