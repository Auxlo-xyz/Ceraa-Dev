package telegram

// The retired reply keyboard is purged silently: ReplyKeyboardRemove rides
// existing plain private sends at the send choke point. No dedicated
// carrier message is ever sent for it, so nothing pops up in the chat
// just to take the keyboard down.

// removeKeyboardMarkup is ReplyKeyboardRemove, which takes the keyboard down.
func removeKeyboardMarkup() map[string]any {
	return map[string]any{"remove_keyboard": true}
}
