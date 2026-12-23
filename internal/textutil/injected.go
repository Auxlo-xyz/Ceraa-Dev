package textutil

import "strings"

// StripInjectedBlocks removes harness-injected wrapper blocks (related
// memories, checkpoints, user/system notes) from a message, leaving what the
// operator actually typed.
func StripInjectedBlocks(text string) string {
	for _, pair := range [][2]string{
		{"<related-memory>", "</related-memory>"},
		{"<context-pack>", "</context-pack>"},
		{"<recent-sessions>", "</recent-sessions>"},
		{"<conversation-checkpoint>", "</conversation-checkpoint>"},
		{"<memory>", "</memory>"},
		{"<user>", "</user>"},
		{"<system note>", "</system note>"},
	} {
		for {
			i := strings.Index(text, pair[0])
			if i < 0 {
				break
			}
			j := strings.Index(text[i:], pair[1])
			if j < 0 {
				break
			}
			text = text[:i] + text[i+j+len(pair[1]):]
		}
	}
	return text
}
