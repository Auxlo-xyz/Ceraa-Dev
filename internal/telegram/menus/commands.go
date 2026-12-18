package menus

type CommandSpec struct {
	Command     string
	Description string
}

func Commands() []CommandSpec {
	return []CommandSpec{
		{"start", "Open Ceraa"},
		{"setup", "Problem-first setup and workflow templates"},
		{"agents", "Named agents and their handoffs"},
		{"rhythm", "Morning plan, evening and mistake review drafts"},
		{"metrics", "Sourced metrics report"},
		{"help", "Show available commands"},
		{"keyboard", "Force the reply keyboard to reappear"},
		{"apilog", "Toggle Telegram API call tracing"},
		{"hub", "Open the control hub"},
		{"purge", "Restart the web tunnel and republish its address"},
		{"new", "Start a fresh session"},
		{"sessions", "List stored sessions"},
		{"session", "Open session controls"},
		{"status", "Show live harness status"},
		{"model", "Choose the model"},
		{"agent", "Choose the agent mode"},
		{"todos", "Show session todos"},
		{"context", "Show context usage"},
		{"snapshots", "List file snapshots"},
		{"revert", "Restore the latest snapshot"},
		{"stop", "Stop the current run"},
		{"restart", "Restart the bot process"},
		{"group", "Group status and settings"},
	}
}
