package contextpack

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testService(t *testing.T) *Service {
	t.Helper()
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	return &Service{Dir: filepath.Join(t.TempDir(), "context-packs"), OwnerID: 42}
}

func seedPack(t *testing.T, s *Service) Pack {
	t.Helper()
	pack, err := s.Create(42, Input{
		ID: "acme", Name: "Acme Studio", Scope: "owner",
		Sections: []Section{
			{Kind: KindCompany, Title: "Company", Body: "Acme Studio is a brand agency in Toronto.", Entities: []string{"Acme Studio"}},
			{Kind: KindClients, Title: "Clients", Body: "Clients: Northwind Traders, Helios Health. Northwind reports monthly."},
			{Kind: KindTone, Title: "Tone", Body: "TODO: plain, formal, or your own wording rules"},
			{Kind: KindProducts, Title: "Products", Body: "Brand identity sprints and monthly reporting retainers."},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return pack
}

func TestPackCRUDOwnerOnlyAndProvenance(t *testing.T) {
	s := testService(t)
	if _, err := s.Create(7, Input{ID: "acme"}); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner create err = %v", err)
	}
	pack := seedPack(t, s)
	if pack.CreatedBy != "42" || len(pack.History) != 1 || pack.History[0].Action != "created" {
		t.Fatalf("provenance missing: %+v", pack)
	}
	if _, err := s.Create(42, Input{ID: "acme"}); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate create err = %v", err)
	}
	if _, err := s.List(7); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner list err = %v", err)
	}
	// Fill the TODO tone section in place; other sections stay.
	pack, err := s.SetSection(42, "acme", Section{Kind: KindTone, Title: "Tone", Body: "Plain and warm. Short sentences."})
	if err != nil {
		t.Fatal(err)
	}
	if len(pack.Missing()) != 0 || len(pack.History) != 2 {
		t.Fatalf("after fill: missing=%v history=%+v", pack.Missing(), pack.History)
	}
	if _, err := s.Update(7, "acme", Input{Name: "x"}); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner update err = %v", err)
	}
	if err := s.Delete(7, "acme"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner delete err = %v", err)
	}
	if err := s.Delete(42, "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(42, "acme"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted pack still readable: %v", err)
	}
}

// Matched loading: only relevant sections, placeholder text excluded,
// missing reported by name, and the block respects the cap.
func TestPackMatchCapAndPlaceholderExclusion(t *testing.T) {
	s := testService(t)
	seedPack(t, s)

	result := s.Match("draft the Northwind Traders monthly report", "owner", DefaultMatchCap)
	if result.Block == "" {
		t.Fatal("clients section did not match")
	}
	if strings.Contains(result.Block, "TODO") {
		t.Fatalf("placeholder text injected: %q", result.Block)
	}
	if !strings.Contains(result.Block, "Northwind") {
		t.Fatalf("matched section body missing: %q", result.Block)
	}
	if strings.Contains(result.Block, "Brand identity sprints") {
		t.Fatalf("unmatched products section loaded: %q", result.Block)
	}
	if len(result.Missing) != 1 || !strings.Contains(result.Missing[0], "tone") {
		t.Fatalf("missing placeholder not reported: %v", result.Missing)
	}

	// A tone query must not load the placeholder tone section at all.
	result = s.Match("what tone should this use", "owner", DefaultMatchCap)
	if strings.Contains(result.Block, "wording rules") {
		t.Fatalf("placeholder tone injected: %q", result.Block)
	}

	// Cap: a long pack matched broadly still fits the budget.
	long := strings.Repeat("reporting cadence details for every client account. ", 60)
	if _, err := s.SetSection(42, "acme", Section{Kind: KindOperations, Title: "Reporting cadence", Body: long}); err != nil {
		t.Fatal(err)
	}
	result = s.Match("reporting cadence client account details", "owner", 400)
	if len(result.Block) > 400 {
		t.Fatalf("block over cap: %d chars", len(result.Block))
	}
	if result.Block == "" {
		t.Fatal("capped match returned nothing")
	}
}

// Scope isolation: owner packs never load in a group, group packs load
// only in their group, shared packs load everywhere, and an unresolved
// scope sees shared only.
func TestPackMatchScopeIsolation(t *testing.T) {
	s := testService(t)
	seedPack(t, s)
	if _, err := s.Create(42, Input{
		ID: "shared-facts", Name: "Shared", Scope: "shared",
		Sections: []Section{{Kind: KindCompany, Title: "Company", Body: "Acme Studio public profile and services."}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(42, Input{
		ID: "group-facts", Name: "Group", Scope: "telegram-group:-9",
		Sections: []Section{{Kind: KindClients, Title: "Clients", Body: "Group client Northwind Traders weekly sync."}},
	}); err != nil {
		t.Fatal(err)
	}

	group := s.Match("Northwind Traders client report", "telegram-group:-9", DefaultMatchCap)
	if strings.Contains(group.Block, "[acme/") {
		t.Fatalf("owner pack leaked into group: %q", group.Block)
	}
	if !strings.Contains(group.Block, "[group-facts/") {
		t.Fatalf("group pack did not load in its group: %q", group.Block)
	}
	owner := s.Match("Northwind Traders client report", "owner", DefaultMatchCap)
	if strings.Contains(owner.Block, "[group-facts/") {
		t.Fatalf("group pack leaked to owner surface: %q", owner.Block)
	}
	none := s.Match("Acme Studio services profile", "none", DefaultMatchCap)
	if !strings.Contains(none.Block, "[shared-facts/") || strings.Contains(none.Block, "[acme/") {
		t.Fatalf("unresolved scope must see shared only: %q", none.Block)
	}
}

// Onboarding seeds and legacy seed files load as structured packs:
// placeholders are missing, filled sections match.
func TestPackSeedAndLegacyLoad(t *testing.T) {
	s := testService(t)
	seed := SeedJSON("agency-reporting", "Agency client reporting", "agency-reporting",
		"agency", "reports", []SeedField{
			{Key: "business_name", Label: "Business name", Placeholder: "TODO: your agency name"},
			{Key: "clients", Label: "Clients", Placeholder: "TODO: client names, one per line"},
			{Key: "tone", Label: "Tone", Placeholder: "TODO: plain or formal"},
		}, nil, nil)
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "agency-reporting.json"), seed, 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`{"version":1,"scope":"owner","template_id":"dev-ops","fields":{"repos":"TODO: repo paths","deploy_rules":"Deploys need owner approval and green checks."}}`)
	if err := os.WriteFile(filepath.Join(s.Dir, "dev-ops.json"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}

	pack, err := s.Get(42, "agency-reporting")
	if err != nil || len(pack.Sections) != 3 || len(pack.Missing()) != 3 {
		t.Fatalf("seed pack: %+v err=%v", pack, err)
	}
	if pack.Sections[0].Kind != KindCompany || pack.Sections[2].Kind != KindTone {
		t.Fatalf("seed kinds wrong: %+v", pack.Sections)
	}
	result := s.Match("deploy approval green checks", "owner", DefaultMatchCap)
	if !strings.Contains(result.Block, "Deploys need owner approval") || strings.Contains(result.Block, "TODO") {
		t.Fatalf("legacy pack match wrong: %q", result.Block)
	}
	// Filling a seed section makes it matchable.
	if _, err := s.SetSection(42, "agency-reporting", Section{
		Kind: KindClients, Title: "Clients", Body: "Clients: Northwind Traders.",
	}); err != nil {
		t.Fatal(err)
	}
	result = s.Match("Northwind Traders client", "owner", DefaultMatchCap)
	if !strings.Contains(result.Block, "Northwind Traders") {
		t.Fatalf("filled seed section did not match: %q", result.Block)
	}
}
