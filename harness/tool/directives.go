package tool

import (
	"fmt"
	"strings"

	"ceraa/harness/operation"
	"ceraa/harness/sessionstore"
)

// DirectivesTool reads the session's full standing-directive ledger.
//
// The directive block the prompt carries shows only the newest entries and
// elides earlier ones to a count. When a standing instruction older than
// the block's window matters, guessing at it is how a rule gets paraphrased
// or dropped mid-run: the ledger holds every recorded word, verbatim, and
// this tool reads it whole.
type DirectivesTool struct{}

func (t *DirectivesTool) Name() string { return "directives" }

func (t *DirectivesTool) Description() string {
	return "Read this session's full standing-directive ledger, word for word, " +
		"including earlier entries the directive block elides. Use it when an " +
		"older standing instruction may exist beyond the ones shown in the block."
}

func (t *DirectivesTool) Schema() map[string]any {
	return map[string]any{"type": "object"}
}

func (t *DirectivesTool) Translate(args map[string]any) (operation.Spec, error) {
	return operation.Spec{Type: "get_directives", Args: map[string]any{}}, nil
}

func (t *DirectivesTool) TranslateResult(op operation.Operation) string { return op.Output }

func (t *DirectivesTool) Run(spec operation.Spec) (string, error) {
	return runDirectives(spec)
}

func runDirectives(spec operation.Spec) (string, error) {
	dir, _ := spec.Args["sessionstore_dir"].(string)
	sessionID, _ := spec.Args["session_id"].(string)
	if strings.TrimSpace(sessionID) == "" {
		sessionID = "default"
	}
	store, err := sessionstore.New(dir)
	if err != nil {
		return "", fmt.Errorf("directives: %w", err)
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		return "", fmt.Errorf("directives: %w", err)
	}
	if len(sess.Directives) == 0 {
		return "No standing directives on this session's ledger.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Standing directives on this session's ledger (%d, oldest first):", len(sess.Directives))
	for i, directive := range sess.Directives {
		fmt.Fprintf(&b, "\n[%d] %s", i+1, strings.TrimSpace(directive.Text))
		meta := directive.Source
		if !directive.At.IsZero() {
			if meta != "" {
				meta += " "
			}
			meta += directive.At.UTC().Format("2006-01-02 15:04 UTC")
		}
		if meta != "" {
			fmt.Fprintf(&b, " (%s)", meta)
		}
	}
	return b.String(), nil
}
