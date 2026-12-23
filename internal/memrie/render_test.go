package memrie

import (
	"strings"
	"testing"

	"ceraa/internal/config"
)

// Engine renders match the old paths: same bond and hot-delta
// headers, plain related sentences with no kind or id labels, and
// the engine's pre-rendered hot-delta body normalised to bullets.
func TestEngineRendersPlainBackground(t *testing.T) {
	bond := RenderBond("<!-- ceraa:generated-bond -->\n# bond\n\n## User\n\nName is Emperor M.K. [clm_abc123]\n<!-- /ceraa:generated-bond -->", 2600)
	if !strings.Contains(bond, "<bond>\n"+config.BondHeader) || !strings.Contains(bond, "## About them") {
		t.Fatalf("engine bond header/headings wrong:\n%s", bond)
	}
	for _, banned := range []string{"ceraa:generated-bond", "# bond", "[clm_abc123]", "Standing core"} {
		if strings.Contains(bond, banned) {
			t.Fatalf("engine bond leaked %q:\n%s", banned, bond)
		}
	}

	hot := RenderHotDelta("## Recent hard claims\n- [rule] fresh rule\n- [constraint] Never push without asking.")
	if !strings.Contains(hot, "<hot-delta>\n"+config.HotDeltaHeader+"\n- fresh rule.\n- Never push without asking.") {
		t.Fatalf("engine hot delta wrong:\n%s", hot)
	}
	if strings.Contains(hot, "Recent hard claims") || strings.Contains(hot, "[rule]") {
		t.Fatalf("engine hot delta leaked record shape:\n%s", hot)
	}
	if RenderHotDelta("  ") != "" {
		t.Fatal("empty engine hot delta must render empty")
	}

	related := RenderRelated([]Hit{
		{ID: "clm_1", Kind: "preference", Text: "Prefers blue", Status: "active"},
		{ID: "clm_2", Kind: "profile", Text: "The legal name is Acme Limited.", Status: "undetermined"},
	}, 1800)
	if !strings.Contains(related, config.RelatedMemoryHeader) || !strings.Contains(related, "- Prefers blue.") {
		t.Fatalf("engine related wrong:\n%s", related)
	}
	if !strings.Contains(related, "This is not settled yet, so do not treat it as settled: The legal name is Acme Limited.") {
		t.Fatalf("engine related unsettled wrong:\n%s", related)
	}
	for _, banned := range []string{"clm_", "preference", "UNDETERMINED", "selected for this message"} {
		if strings.Contains(related, banned) {
			t.Fatalf("engine related leaked %q:\n%s", banned, related)
		}
	}
}
