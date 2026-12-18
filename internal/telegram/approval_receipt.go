package telegram

import (
	"fmt"
	"strconv"
	"strings"

	"ceraa/internal/auditlog"
)

// Approval receipts on Telegram: every permission prompt names its
// receipt short code and who requested the action, and the decision
// message repeats the code, so the owner can later pull the durable
// record with `ceraa approvals show <code>` or the Mini App API.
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

// permissionDecisionText is the edited prompt after a tap, receipt
// included so the chat itself carries the reference.
func permissionDecisionText(decision, receiptID string) string {
	text := "Permission " + decision + " recorded"
	if strings.HasPrefix(decision, "expired") {
		text = "Permission request " + decision
	}
	if receiptID != "" {
		text += " · receipt " + auditlog.ShortCodeFor(receiptID)
	}
	return text
}

// approvalAuditScope is the audit isolation scope for a chat: a group
// receipt exports with its group, never with the owner's.
func approvalAuditScope(chatID int64) string {
	if chatID < 0 {
		return fmt.Sprintf("telegram-group:%d", chatID)
	}
	return "owner"
}
