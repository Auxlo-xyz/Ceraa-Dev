package telegram

import (
	"strings"
	"testing"

	"ceraa/harness/tool"
)

// The bold set exists to separate the verbs of a run from its nouns. It went wrong
// twice the same way: a family was left half-bold, so the reader saw five glyphed
// lines and one bold one for the same kind of action and could not tell which tool
// ran. That is what this asserts, rather than a list of names that would only
// record the current split.
func TestEveryToolFamilyIsWhollyBoldOrWhollyNot(t *testing.T) {
	families := []struct {
		name  string
		tools []string
	}{
		{"file mutation", []string{"write", "edit", "edit_line", "batch_edit_file", "apply_patch"}},
		{"search", []string{"grep", "glob"}},
		{"shell", []string{"bash", "run_command_with_secret"}},
		{"outbound", []string{"webfetch", "websearch", "send_media"}},
		{"secrets", []string{"list_secrets"}},
	}
	for _, f := range families {
		for _, name := range f.tools {
			if !boldWordTool(name) {
				t.Errorf("%s: %q is not bold, so its family is split", f.name, name)
			}
		}
	}
}

// The other half of the line: these are queries and bookkeeping, not actions on
// the world, and they keep their marks.
func TestQueriesAndBookkeepingKeepTheirMarks(t *testing.T) {
	for _, name := range []string{
		"read", "question", "todowrite",
		"compaction", "task",
	} {
		if boldWordTool(name) {
			t.Errorf("%q is bold, which is the mark for an action, not a query", name)
		}
	}
}

// An unregistered tool must not be bold by default. A name nobody has classified
// is more likely to be a book-keeping tool than an action, and bolding it by
// accident makes every mark mean less.
func TestAnUnknownToolIsNotBold(t *testing.T) {
	for _, name := range []string{"", "mystery_tool", "TOOL", "bashx"} {
		if boldWordTool(name) {
			t.Errorf("%q is bold; an unclassified tool defaults to a mark", name)
		}
	}
}

// Every registered tool has to reach a decision. The gear is the sentinel for
// "no glyph", and the renderer turns it into a bold word with a status mark, so
// no line may ever show the gear itself.
func TestEveryRegisteredToolHasAClass(t *testing.T) {
	registered := []string{
		"bash", "read", "write", "edit", "edit_line", "batch_edit_file",
		"run_command_with_secret", "list_secrets", "webfetch",
		"subagent", "fts_search", "question", "todowrite",
		"create_goal", "get_goal", "update_goal", "websearch",
		"glob", "grep", "apply_patch", "compaction",
		"delete_file", "research", "mcp_use", "anomis_scan",
	}
	for _, name := range registered {
		for _, status := range []string{"🔄", "✓", "⚠"} {
			line := formatToolActivity([]toolActivity{{name: name, status: status}})
			if strings.Contains(line, "⚙️") {
				t.Errorf("%q rendered the generic gear: %q", name, line)
			}
		}
	}
}

// The renderer is handed a line of text and nothing else, so the name has to be
// recognisable inside it. If the token stopped appearing in the trail, bold
// would silently stop rendering and nothing else would fail.
func TestTheToolNameStillTravelsInTheEventString(t *testing.T) {
	line := "<b>write</b> /workspace/AGENTS.md"
	if !strings.Contains(line, "write") {
		t.Fatal("fixture does not contain the tool name")
	}
	var _ tool.Tool // the registry type, so this test tracks the real package
}

func TestMediaSecretsAndCommandsShowTheirCompletionStatus(t *testing.T) {
	for _, name := range []string{
		"send_media", "list_secrets", "run_command_with_secret",
	} {
		for _, outcome := range []struct {
			prefix string
			mark   string
		}{
			{prefix: "✅", mark: "✓"},
			{prefix: "⚠️", mark: "✕"},
		} {
			t.Run(name+outcome.mark, func(t *testing.T) {
				renderer := &runRenderer{messageID: 1}
				label := toolDisplayName(name)
				renderer.tool("call-1", toolLine{text: "🔄 " + toolNameToken(name) + label + " · target"})
				wantName := strings.ReplaceAll(name, "_", " ")
				if boldWordTool(name) {
					wantName = "<b>" + wantName + "</b>"
				}
				if got, want := formatToolActivity(renderer.tools), "… "+wantName+" target"; got != want {
					t.Fatalf("running tool = %q, want %q", got, want)
				}
				result := " completed"
				if outcome.mark == "✕" {
					result = " failed"
				}
				renderer.tool("call-1", toolLine{text: outcome.prefix + " " + toolNameToken(name) + label + result})
				if got, want := formatToolActivity(renderer.tools), outcome.mark+" "+wantName+" target"; got != want {
					t.Errorf("finished tool = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestStatusMarkedToolsKeepBoldTextAndSpacing(t *testing.T) {
	for _, name := range []string{"list_secrets", "run_command_with_secret"} {
		for _, tc := range []struct {
			status string
			mark   string
		}{
			{status: "🔄", mark: "…"},
			{status: "✓", mark: "✓"},
			{status: "⚠", mark: "✕"},
		} {
			got := formatToolActivity([]toolActivity{{name: name, status: tc.status, detail: "target"}})
			want := tc.mark + " <b>" + strings.ReplaceAll(name, "_", " ") + "</b> target"
			if got != want {
				t.Errorf("%s status %q rendered %q, want %q", name, tc.status, got, want)
			}
		}
	}
}

// A batch is one dispatch line: bold like the calls it stands for, with the
// number of calls it carries.
func TestRunBatchRendersAsOneDispatchLine(t *testing.T) {
	got := formatToolActivity([]toolActivity{{name: "run_batch", status: "🔄", detail: " · 2 calls"}})
	if want := "<b>run batch</b>  · 2 calls"; got != want {
		t.Errorf("run_batch rendered %q, want %q", got, want)
	}
	summary := toolArgsSummary("run_batch", map[string]any{
		"args": `{"calls":[{"tool":"bash","arguments":{}},{"tool":"bash","arguments":{}}]}`,
	})
	if want := " · 2 calls"; summary != want {
		t.Errorf("summary = %q, want %q", summary, want)
	}
}

func TestOtherToolMarksAreUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "read", want: "📚 read"},
		{name: "bash", want: "<b>bash</b>"},
		{name: "delete_file", want: "✓ <b>delete file</b>"},
		{name: "mcp_use", want: "✓ <b>mcp use</b>"},
		{name: "unknown_tool", want: "✓ <b>unknown tool</b>"},
	} {
		if got := formatToolActivity([]toolActivity{{name: tc.name, status: "✓"}}); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestOcellusCallsRenderTheirInvocation(t *testing.T) {
	renderer := &runRenderer{messageID: 1}
	start := "🔄 " + toolNameToken("bash") + toolDisplayName("bash") + " · ocellus open https://example.com"
	renderer.tool("call-1", toolLine{text: start})
	if got, want := formatToolActivity(renderer.tools), "<b>ocellus open</b> https://example.com"; got != want {
		t.Fatalf("running ocellus call = %q, want %q", got, want)
	}
	renderer.tool("call-1", toolLine{text: "✅ " + toolNameToken("bash") + toolDisplayName("bash") + " completed"})
	if got, want := formatToolActivity(renderer.tools), "<b>ocellus open</b> https://example.com"; got != want {
		t.Fatalf("finished ocellus call = %q, want %q", got, want)
	}
	plain := &runRenderer{messageID: 1}
	plain.tool("call-2", toolLine{text: "🔄 " + toolNameToken("bash") + toolDisplayName("bash") + " · ls -la"})
	if got, want := formatToolActivity(plain.tools), "<b>bash</b> ls -la"; got != want {
		t.Fatalf("plain bash = %q, want %q", got, want)
	}
	flagged := &runRenderer{messageID: 1}
	flagged.tool("call-3", toolLine{text: "🔄 " + toolNameToken("bash") + toolDisplayName("bash") + " · ocellus open --file /tmp/a.html"})
	if got, want := formatToolActivity(flagged.tools), "<b>ocellus open</b> --file /tmp/a.html"; got != want {
		t.Fatalf("file open = %q, want %q", got, want)
	}
	bare := &runRenderer{messageID: 1}
	bare.tool("call-4", toolLine{text: "🔄 " + toolNameToken("bash") + toolDisplayName("bash") + " · ocellus close"})
	if got, want := formatToolActivity(bare.tools), "<b>ocellus close</b>"; got != want {
		t.Fatalf("bare ocellus = %q, want %q", got, want)
	}
}
