package tool

import "testing"

// TestNeedsPermissionGatesMutationsAndLeavesReadsAlone pins the shared gate
// table. The cases that matter most are the ones the old per-surface lists
// got wrong: a mutating tool asked nowhere because the lists named the
// dead tools delete, move and copy, and one POST, mcp_use install, schedule
// create and send_media never asked at all.
func TestNeedsPermissionGatesMutationsAndLeavesReadsAlone(t *testing.T) {
	cases := []struct {
		name string
		tool string
		args map[string]any
		want bool
	}{
		{"write asks", "write", map[string]any{"path": "x", "content": "y"}, true},
		{"edit_line asks", "edit_line", map[string]any{"path": "x"}, true},
		{"batch_edit_file asks", "batch_edit_file", map[string]any{"path": "x"}, true},
		{"send_media asks", "send_media", map[string]any{"path": "/tmp/x.png"}, true},

		{"read does not ask", "read", map[string]any{"path": "x"}, false},
		{"webfetch does not ask", "webfetch", map[string]any{"url": "https://example.com"}, false},
		{"websearch does not ask", "websearch", map[string]any{"query": "x"}, false},
		{"recall does not ask", "recall", map[string]any{"query": "x"}, false},
		{"list_secrets does not ask", "list_secrets", nil, false},
		{"unclassified get_goal asks", "get_goal", nil, true},

		// Dead names from the old lists must not come back: no such tools
		// exist, so gating them only hid a missing mutating-tool entry.
		{"unclassified delete asks", "delete", map[string]any{"path": "x"}, true},
		{"unclassified move asks", "move", map[string]any{"path": "x"}, true},
		{"unclassified copy asks", "copy", map[string]any{"path": "x"}, true},

		{"bash read does not ask", "bash", map[string]any{"command": "cat /etc/hosts"}, false},
		{"bash ordinary command does not ask", "bash", map[string]any{"command": "go test ./..."}, false},
		{"bash rm asks", "bash", map[string]any{"command": "rm -rf /tmp/x"}, true},
		{"bash plain rm asks", "bash", map[string]any{"command": "rm /tmp/x.txt"}, true},
		{"bash chained rm asks", "bash", map[string]any{"command": "cd /tmp && rm x.txt"}, true},
		{"bash sudo asks", "bash", map[string]any{"command": "sudo ls"}, true},
		{"bash curl asks", "bash", map[string]any{"command": "curl https://example.com"}, true},
		{"bash git push asks", "bash", map[string]any{"command": "git push origin main"}, true},
		{"bash admin cli asks", "bash", map[string]any{"command": `env -u CERAA_AGENT_CAP "$CERAA_BIN" secret list`}, true},
		{"bash mcp cli asks", "bash", map[string]any{"command": `"$CERAA_BIN" mcp install pypi:plug`}, true},
		{"bash export own does not ask", "bash", map[string]any{"command": `"$CERAA_BIN" sessions export --current --out /tmp/x.tar.gz`}, false},
		{"bash missing command scans other args", "bash", map[string]any{"script": "rm -rf /tmp/x"}, true},

		{"secret command read does not ask", "run_command_with_secret", map[string]any{"command": "gh api user", "secret": "GH", "env_var": "GH_TOKEN"}, false},
		{"secret command curl asks", "run_command_with_secret", map[string]any{"command": "curl https://example.com", "secret": "K", "env_var": "K"}, true},
		{"secret command rm asks", "run_command_with_secret", map[string]any{"command": "rm -rf /tmp/x", "secret": "K", "env_var": "K"}, true},

		{"one accounts does not ask", "one", map[string]any{"op": "accounts"}, false},
		{"one search does not ask", "one", map[string]any{"op": "search", "platform": "gmail", "query": "list"}, false},
		{"one GET run asks", "one", map[string]any{"op": "run", "method": "GET", "path": "/x"}, true},
		{"one lowercase get run asks", "one", map[string]any{"op": "run", "method": "get", "path": "/x"}, true},
		{"one POST run asks", "one", map[string]any{"op": "run", "method": "POST", "path": "/x"}, true},
		{"one PUT run asks", "one", map[string]any{"op": "run", "method": "PUT", "path": "/x"}, true},
		{"one PATCH run asks", "one", map[string]any{"op": "run", "method": "PATCH", "path": "/x"}, true},
		{"one DELETE run asks", "one", map[string]any{"op": "run", "method": "DELETE", "path": "/x"}, true},
		{"one run without method asks", "one", map[string]any{"op": "run", "path": "/x"}, true},
		{"one unknown op asks", "one", map[string]any{"op": "frobnicate"}, true},

		{"mcp_use search does not ask", "mcp_use", map[string]any{"action": "search", "query": "echo"}, false},
		{"mcp_use read call does not ask", "mcp_use", map[string]any{"action": "call", "mcp": "plug", "tool": "echo"}, false},
		{"mcp_use get call does not ask", "mcp_use", map[string]any{"action": "call", "mcp": "plug", "tool": "get_user"}, false},
		{"mcp_use delete call asks", "mcp_use", map[string]any{"action": "call", "mcp": "plug", "tool": "delete_user"}, true},
		{"mcp_use unknown-verb call asks", "mcp_use", map[string]any{"action": "call", "mcp": "plug", "tool": "frobnicate"}, true},
		{"mcp_use scan call asks", "mcp_use", map[string]any{"action": "call", "mcp": "anomis", "tool": "scan_host"}, true},
		{"direct mcp read does not ask", "plug.get_user", map[string]any{"id": "1"}, false},
		{"direct mcp delete asks", "plug.delete_user", map[string]any{"id": "1"}, true},
		{"direct mcp unknown asks", "plug.frobnicate", nil, true},
		{"bash ocellus eval asks", "bash", map[string]any{"command": "ocellus eval 'document.cookie'"}, true},
		{"bash ocellus upload asks", "bash", map[string]any{"command": "ocellus upload @3 /etc/passwd"}, true},
		{"bash ocellus allow-local asks", "bash", map[string]any{"command": "ocellus open http://127.0.0.1:8787 --allow-local"}, true},
		{"bash ocellus profile override asks", "bash", map[string]any{"command": "OCELLUS_HOME=$HOME/.config/ocellus ocellus snapshot"}, true},
		{"bash ocellus snapshot does not ask", "bash", map[string]any{"command": "ocellus snapshot"}, false},
		{"bash anomis asks", "bash", map[string]any{"command": "anomis scan example.com"}, true},
		{"mcp_use install asks", "mcp_use", map[string]any{"action": "install", "source": "pypi:plug"}, true},
		{"mcp_use remove asks", "mcp_use", map[string]any{"action": "remove", "name": "plug"}, true},
		{"mcp_use unknown action asks", "mcp_use", map[string]any{"action": "frobnicate"}, true},

		{"schedule list does not ask", "schedule", map[string]any{"action": "list"}, false},
		{"schedule create asks", "schedule", map[string]any{"action": "create", "prompt": "x", "every": "1h"}, true},
		{"schedule cancel asks", "schedule", map[string]any{"action": "cancel", "id": "job_1"}, true},
		{"schedule unknown action asks", "schedule", map[string]any{"action": "frobnicate"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeedsPermission(tc.tool, tc.args); got != tc.want {
				t.Errorf("NeedsPermission(%q, %v) = %v, want %v", tc.tool, tc.args, got, tc.want)
			}
		})
	}
}
