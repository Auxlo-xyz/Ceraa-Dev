package onboarding

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/scheduler"
)

func testService(t *testing.T, sig Signals) *Service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(dir, "audit.jsonl"))
	return &Service{
		Dir:           filepath.Join(dir, "data"),
		SchedulerFile: filepath.Join(dir, "scheduler.json"),
		SkillsDir:     filepath.Join(dir, "skills"),
		OwnerID:       42,
		SignalsFn:     func() Signals { return sig },
	}
}

func countFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func TestDetectionFreshEstablishedAndResume(t *testing.T) {
	fresh := testService(t, Signals{})
	v, err := fresh.View()
	if err != nil || !v.ShouldPrompt {
		t.Fatalf("fresh install should prompt: %+v err=%v", v, err)
	}

	established := testService(t, Signals{ProviderConfigured: true, HasSessions: true})
	v, err = established.View()
	if err != nil || v.ShouldPrompt || v.State.Status != StatusEstablished {
		t.Fatalf("existing install must not be nagged: %+v err=%v", v, err)
	}

	// Started, then a new Service over the same dir (restart) resumes.
	if _, err := fresh.SaveProgress(42, "agency", "Reports eat Fridays", "agency-reporting", "preview"); err != nil {
		t.Fatal(err)
	}
	restarted := &Service{Dir: fresh.Dir, SchedulerFile: fresh.SchedulerFile, SkillsDir: fresh.SkillsDir, OwnerID: 42,
		SignalsFn: func() Signals { return Signals{ProviderConfigured: true, HasSessions: true} }}
	v, err = restarted.View()
	if err != nil || !v.ShouldPrompt || v.State.Step != "preview" || v.State.TemplateID != "agency-reporting" || v.State.BusinessType != "agency" {
		t.Fatalf("resume state lost: %+v err=%v", v, err)
	}

	if _, err := restarted.Skip(42); err != nil {
		t.Fatal(err)
	}
	v, _ = restarted.View()
	if v.ShouldPrompt || v.State.Status != StatusSkipped {
		t.Fatalf("skipped setup must stop prompting: %+v", v)
	}
}

func TestPreviewWritesNothing(t *testing.T) {
	s := testService(t, Signals{})
	root := filepath.Dir(s.Dir)
	before := countFiles(t, root)
	plan, err := s.Preview("lead-follow-up")
	if err != nil {
		t.Fatal(err)
	}
	if plan.ExternalSends || len(plan.Items) != 4 {
		t.Fatalf("plan shape wrong: %+v", plan)
	}
	for _, item := range plan.Items {
		if item.Action != "create" {
			t.Fatalf("fresh preview item should be create: %+v", item)
		}
	}
	if after := countFiles(t, root); after != before {
		t.Fatalf("preview wrote files: before=%d after=%d", before, after)
	}
	if _, err := s.Preview("nope"); !errors.Is(err, ErrNoTemplate) {
		t.Fatalf("unknown template err = %v", err)
	}
}

func TestApplyIdempotentAndPreservesEdits(t *testing.T) {
	s := testService(t, Signals{ProviderConfigured: true})
	if _, err := s.SaveProgress(42, "agency", "Reports", "agency-reporting", "preview"); err != nil {
		t.Fatal(err)
	}
	plan, err := s.Apply(42, "agency-reporting", true)
	if err != nil || !plan.Applied {
		t.Fatalf("apply: %+v err=%v", plan, err)
	}
	store, err := scheduler.New(s.SchedulerFile)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.List()
	if err != nil || len(jobs) != 2 {
		t.Fatalf("jobs = %d err=%v", len(jobs), err)
	}
	for _, j := range jobs {
		if j.ChatID != 42 || j.CreatorID != 42 || j.CreatorRole != "owner" || j.Scope != "owner" {
			t.Fatalf("job not owner scoped: %+v", j)
		}
		if !strings.Contains(j.Prompt, "Do not send") || !strings.Contains(j.Prompt, "context-packs") {
			t.Fatalf("job prompt missing safety contract or pack path: %q", j.Prompt)
		}
	}
	pack, err := os.ReadFile(s.packPath("agency-reporting"))
	if err != nil || !strings.Contains(string(pack), `"scope": "owner"`) || !strings.Contains(string(pack), "TODO:") {
		t.Fatalf("pack seed wrong: %v %s", err, pack)
	}
	// Owner edits the pack; a second apply must keep the edit and add
	// no duplicate jobs.
	edited := strings.Replace(string(pack), "TODO: your agency name", "Acme Studio", 1)
	if err := os.WriteFile(s.packPath("agency-reporting"), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err = s.Apply(42, "agency-reporting", true)
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ = store.List()
	if len(jobs) != 2 {
		t.Fatalf("second apply duplicated jobs: %d", len(jobs))
	}
	pack, _ = os.ReadFile(s.packPath("agency-reporting"))
	if !strings.Contains(string(pack), "Acme Studio") {
		t.Fatal("second apply overwrote owner edit")
	}
	kept := false
	for _, item := range plan.Items {
		if item.Kind == "context_pack" && item.Action == "kept" {
			kept = true
		}
		if item.Kind == "schedule" && item.Action != "exists" {
			t.Fatalf("second apply schedule action = %q", item.Action)
		}
	}
	if !kept {
		t.Fatalf("edited pack should report kept: %+v", plan.Items)
	}
	v, _ := s.View()
	if v.ShouldPrompt || v.State.Status != StatusCompleted || len(v.State.Applied) != 1 {
		t.Fatalf("completed state wrong: %+v", v)
	}
}

func TestApplyRequiresOwnerAndConfirmation(t *testing.T) {
	s := testService(t, Signals{})
	if _, err := s.Apply(7, "dev-ops", true); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner apply err = %v", err)
	}
	if _, err := s.Apply(42, "dev-ops", false); !errors.Is(err, ErrNotConfirmed) {
		t.Fatalf("unconfirmed apply err = %v", err)
	}
	if _, err := s.SaveProgress(7, "smb", "x", "", "problem"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner progress err = %v", err)
	}
	if _, err := s.Skip(7); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner skip err = %v", err)
	}
	if n := countFiles(t, filepath.Dir(s.Dir)); n != 0 {
		t.Fatalf("refused writes left %d files", n)
	}
}

func TestTemplateCatalogue(t *testing.T) {
	want := []string{"agency-reporting", "lead-follow-up", "support-triage", "dev-ops", "security-conscious"}
	got := Templates()
	if len(got) != len(want) {
		t.Fatalf("templates = %d", len(got))
	}
	for i, id := range want {
		tmpl := got[i]
		if tmpl.ID != id || len(tmpl.Jobs) == 0 || len(tmpl.PackFields) == 0 || len(tmpl.ApprovalGates) == 0 {
			t.Fatalf("template %d incomplete: %+v", i, tmpl)
		}
		for _, j := range tmpl.Jobs {
			if !strings.Contains(j.Prompt, "Do not send") {
				t.Fatalf("job %s missing no-send rule", j.Key)
			}
		}
		if strings.Contains(tmpl.Summary+tmpl.Problem+tmpl.SkillBody, "—") {
			t.Fatalf("template %s contains an em dash", id)
		}
	}
}
