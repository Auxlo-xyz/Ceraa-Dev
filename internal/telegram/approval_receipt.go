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
	if actor.userID == 0 {
		return role + " (unknown id)"
	}
	return role + " " + strconv.FormatInt(actor.userID, 10)
}

// permissionPromptText renders one approval prompt with its receipt.
func permissionPromptText(prefix, tool string, args any, receiptID, requester string) string {
	text := prefix + "🔒 Permission required for `" + tool + "`\n" + summariseToolRequest(tool, args)
	if receiptID != "" {
		text += "\nReceipt `" + auditlog.ShortCodeFor(receiptID) + "`"
		if strings.TrimSpace(requester) != "" {
			text += " · requested by " + requester
		}
	}
	return text
}

// permissionDecisionText is the edited prompt after a tap. Plain
// outcome only, with the same non-emoji tick and cross the permission
// buttons themselves carry; the receipt code stays on the prompt and
// in the audit log, not in the result line.
func permissionDecisionText(decision string) string {
	switch decision {
	case "allowOnce", "allowAlways":
		return "✓ Permission granted."
	default:
		return "✕ Granting permission failed."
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
