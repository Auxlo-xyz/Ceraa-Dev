package sessionstore

import (
	"testing"

	"ceraa/internal/agentcap"
)

func TestAuthorizeSockDescendant(t *testing.T) {
	member := agentcap.Mint("group-session", "telegram-group:123")
	owner := agentcap.Mint("owner-session", "owner")

	denied := []sockRequest{
		{Op: "list"},
		{Op: "delete", ID: "owner-session"},
		{Op: "cascade-delete", ID: "group-session", Cap: member},
		{Op: "cascade-delete", ID: "owner-session", Cap: owner},
		{Op: "load", ID: "owner-session"},
		{Op: "load", ID: "owner-session", Cap: member},
		{Op: "secret-snapshot"},
		{Op: "secret-put", Name: "X", Cap: owner},
		{Op: "secret-delete", Name: "X", Cap: owner},
		{Op: "doc-put", Name: "mcps/trust", Cap: owner},
		{Op: "doc-get", Name: "mcps/trust", Cap: owner},
		{Op: "doc-delete", Name: "goal/x/group-session", Cap: owner},
		{Op: "save", ID: "x", Cap: member},
		{Op: "doc-get", Name: "goal/x/owner-session", Cap: member},
	}
	for _, req := range denied {
		if authorizeSock(&req, true) {
			t.Fatalf("descendant allowed %+v", req)
		}
	}
	allowed := []sockRequest{
		{Op: "ping"},
		{Op: "load", ID: "group-session", Cap: member},
		{Op: "exists", ID: "anything", Cap: member},
		{Op: "doc-get", Name: "goal/x/group-session", Cap: member},
		{Op: "save", ID: "imported", Cap: owner},
		{Op: "doc-put", Name: "goal/x/imported", Cap: owner},
	}
	for _, req := range allowed {
		if !authorizeSock(&req, true) {
			t.Fatalf("descendant refused %+v", req)
		}
	}
	// Operator CLI outside the daemon tree keeps full access.
	for _, req := range denied {
		if !authorizeSock(&req, false) {
			t.Fatalf("operator refused %+v", req)
		}
	}
}
