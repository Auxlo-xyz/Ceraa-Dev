package telegram

import (
	"strings"
	"testing"
)

func questionRows(t *testing.T, kb map[string]any) [][]map[string]string {
	t.Helper()
	rows, ok := kb["inline_keyboard"].([][]map[string]string)
	if !ok {
		t.Fatal("keyboard is not an inline_keyboard")
	}
	return rows
}

// Short options pair up, long ones take the row, Type an answer closes
// the card, and no Close button hides a still-pending question.
func TestQuestionWidgetLayout(t *testing.T) {
	kb := questionKeyboard(pendingCallback{SessionID: "s", RequestID: "r", ChatID: 7, Question: "Which route?"},
		[]string{"Fast", "Careful", "Rebuild the whole pipeline from scratch first", "Fast", " "}, false)
	rows := questionRows(t, kb)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3: %v", len(rows), rows)
	}
	if len(rows[0]) != 2 || rows[0][0]["text"] != "Fast" || rows[0][1]["text"] != "Careful" {
		t.Errorf("first row = %v, want Fast and Careful paired", rows[0])
	}
	if len(rows[1]) != 1 || !strings.HasPrefix(rows[1][0]["text"], "Rebuild") {
		t.Errorf("second row = %v, want the long option alone", rows[1])
	}
	last := rows[len(rows)-1]
	if len(last) != 1 || last[0]["text"] != "✎ Type an answer" {
		t.Errorf("last row = %v, want Type an answer alone", last)
	}
	for _, row := range rows {
		for _, b := range row {
			if b["callback_data"] == "close" || strings.Contains(b["text"], "Close") {
				t.Errorf("close button survived: %v", b)
			}
			if len(b["callback_data"]) > 64 {
				t.Errorf("callback_data over Telegram limit: %q", b["callback_data"])
			}
		}
	}
}

// The card: header bold, question under it, model text escaped so a
// question carrying markup cannot break its own rendering.
func TestQuestionWidgetCardText(t *testing.T) {
	got := questionPromptText("From group Ops:\n", "Route <b>choice</b>", "Ship <now> & pray?")
	want := "<i>From group Ops:</i>\n<b>Route &lt;b&gt;choice&lt;/b&gt;</b>\nShip &lt;now&gt; &amp; pray?"
	if got != want {
		t.Errorf("card = %q, want %q", got, want)
	}
	if got := questionPromptText("", "", "Just this?"); got != "<b>Just this?</b>" {
		t.Errorf("headerless card = %q, want the question bold alone", got)
	}
}

// Answered and typing states keep the question on the card.
func TestQuestionWidgetStatesKeepTheQuestion(t *testing.T) {
	p := pendingCallback{Header: "Route", Question: "Which route?", Answer: "Careful"}
	if got := questionAnsweredText(p); !strings.Contains(got, "Which route?") || !strings.HasSuffix(got, "✓ Careful") {
		t.Errorf("answered card = %q", got)
	}
	if got := questionTypingText(p); !strings.Contains(got, "Which route?") || !strings.HasSuffix(got, "✎ Reply with your answer.") {
		t.Errorf("typing card = %q", got)
	}
}

// A long option label caps on the button, the answer behind the token
// stays whole.
func TestQuestionButtonLabelCaps(t *testing.T) {
	long := strings.Repeat("word ", 30)
	if label := questionButtonLabel(long); len([]rune(label)) != 48 || !strings.HasSuffix(label, "…") {
		t.Errorf("label = %q (%d runes)", label, len([]rune(label)))
	}
	if label := questionButtonLabel("Short"); label != "Short" {
		t.Errorf("label = %q", label)
	}
}
