package config

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/auditlog"
)

func TestConfigSaveAuditsChangedKeysOnly(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	cfg := &Config{Model: "model-a"}
	cfg.LLM.APIKey = "sk-ant-1234567890abcdefghij"
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Model = "model-b"
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	events, err := auditlog.Read(auditlog.Filter{Type: "config.changed"})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("config events = %d, want first save and the model change only: %+v", len(events), events)
	}
	if events[1].Detail["changed_keys"] != "model" {
		t.Fatalf("changed keys = %q", events[1].Detail["changed_keys"])
	}
	for _, e := range events {
		if strings.Contains(e.Summary+e.Detail["changed_keys"], "sk-ant-") {
			t.Fatalf("config audit leaked a credential: %+v", e)
		}
	}
}
