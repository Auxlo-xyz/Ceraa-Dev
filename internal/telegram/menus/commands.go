package menus

type CommandSpec struct {
	Command     string
	Description string
}

func Commands() []CommandSpec {
	return []CommandSpec{
		{"start", "Open Ceraa"},
		{"setup", "Set up around your biggest problem"},
		{"agents", "Named agents and their handoffs"},
		{"rhythm", "Morning plan and evening reviews"},
		{"metrics", "Sourced metrics report"},
		{"help", "Show available commands"},
		{"keyboard", "Remove the old reply keyboard"},
		{"apilog", "Turn Telegram call logging on or off"},
		{"hub", "Open the main menu"},
		{"purge", "Refresh the Mini App link"},
		{"new", "Start a fresh chat"},
		{"sessions", "List your chats"},
		{"session", "Open chat controls"},
		{"status", "Show how things stand"},
		{"model", "Pick the model"},
		{"agent", "Pick how I should work"},
		{"todos", "Show the to-do list"},
		{"context", "Show how full my memory of this chat is"},
		{"snapshots", "List saved file copies"},
		{"revert", "Undo the latest file change"},
		{"stop", "Stop what I am doing"},
		{"restart", "Restart Ceraa"},
		{"group", "Group status and settings"},
	}
}
