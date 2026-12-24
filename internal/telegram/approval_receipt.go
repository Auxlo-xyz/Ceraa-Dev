package telegram

import (
	"fmt"
	"strconv"
	"strings"

	"ceraa/internal/auditlog"
)

// Approval receipts on Telegram: every permission prompt names its
// receipt short code and who requested the action, so the owner can
// later pull the durable record with `ceraa approvals show <code>`
// or the Mini App API. The decision message is just the outcome.
// Member-requested approvals already route to the owner's DM
// (promptDestination); the requester line is what tells the owner whose
// run is asking, since the prompt itself no longer sits in the group.

// approvalRequesterLabel names the requesting actor for a prompt.
func approvalRequesterLabel(actor runActor) string {
	role := actorRoleName(actor)
	if role == "owner" {
		return ""
	}
	if actor.userID == 0 {
		return role
	}
	return role + " " + strconv.FormatInt(actor.userID, 10)
}

// plainToolAction names what a gated call would do, in words the
// person tapping Allow or Deny would use. Unknown tools keep their
// name, spaced out, rather than inventing a description.
func plainToolAction(tool string) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "bash":
		return "run this command"
	case "run_command_with_secret":
		return "run this command with stored secrets"
	case "write":
		return "write this file"
	case "edit", "edit_line", "batch_edit_file":
		return "change this file"
	case "read":
		return "read this file"
	case "webfetch":
		return "fetch this page"
	case "one", "mcp_use":
		return "use this connected tool"
	}
	return "use " + strings.ReplaceAll(tool, "_", " ")
}

// permissionPromptText renders one approval prompt with its receipt.
func permissionPromptText(prefix, tool string, args any, receiptID, requester string) string {
	text := prefix + "🔒 Can I " + plainToolAction(tool) + "?\n" + summariseToolRequest(tool, args)
	if strings.TrimSpace(requester) != "" {
		text += "\nAsked by " + requester
	}
	if receiptID != "" {
		text += "\nReceipt `" + auditlog.ShortCodeFor(receiptID) + "`"
	}
	return text
}

// permissionDecisionText is the edited prompt after a tap. It says
// what the person chose, plainly: a deliberate deny or a timeout is
// not a failure to grant. The receipt code stays in the audit log,
// not in the result line.
func permissionDecisionText(decision string) string {
	switch decision {
	case "allowOnce":
		return "✓ Allowed."
	case "allowAlways":
		return "✓ Allowed from now on."
	case "deny":
		return "✕ Denied. I will not do that."
	default:
		return "✕ That request timed out, so nothing ran."
	}
}

// approvalAuditScope is the audit isolation scope for a chat: a group
// receipt exports with its group, never with the owner's.
func approvalAuditScope(chatID int64) string {
	if chatID < 0 {
		return fmt.Sprintf("telegram-group:%d", chatID)
	}
	return "owner"
}
