package menus

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"ceraa/harness/llm"
)

func pagerEntries(ids ...string) []llm.ModelMetadata {
	out := make([]llm.ModelMetadata, 0, len(ids))
	for _, id := range ids {
		out = append(out, llm.ModelMetadata{ID: id})
	}
	return out
}

func keyboardOf(menu map[string]any) [][]map[string]string {
	rows, _ := menu["inline_keyboard"].([][]map[string]string)
	return rows
}

func callbacksOf(rows [][]map[string]string) []string {
	out := make([]string, 0, 8)
	for _, row := range rows {
		for _, button := range row {
			out = append(out, button["callback_data"])
		}
	}
	return out
}

func callbackOf(rows [][]map[string]string, text string) string {
	for _, row := range rows {
		for _, button := range row {
			if button["text"] == text {
				return button["callback_data"]
			}
		}
	}
	return ""
}

func countModelButtons(rows [][]map[string]string) int {
	n := 0
	for _, row := range rows {
		if strings.HasPrefix(row[0]["callback_data"], "model:") {
			n += len(row)
		}
	}
	return n
}

// Eight models at a time, with Previous and Next around the page counter on
// every page, silent at the ends.
func TestModelCatalogPagerSlicesEight(t *testing.T) {
	ids := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		ids = append(ids, fmt.Sprintf("prov/model-%02d", i))
	}
	menu := modelCatalogKeyboard(pagerEntries(ids...), "all", 0)
	rows := keyboardOf(menu)
	if shown := countModelButtons(rows); shown != modelPageSize {
		t.Fatalf("page 0 shows %d models, want %d", shown, modelPageSize)
	}
	if next := callbackOf(rows, "Next"); next != "menu:model_catalog:all:1" {
		t.Errorf("Next on page 0 goes to %q", next)
	}
	if prev := callbackOf(rows, "Prev"); prev != "noop" {
		t.Errorf("Prev on page 0 should be a no-op, got %q", prev)
	}
	if !strings.Contains(fmt.Sprint(rows), "Page 1/3") {
		t.Errorf("missing the page counter on page 0: %v", rows)
	}
	menu = modelCatalogKeyboard(pagerEntries(ids...), "all", 2)
	rows = keyboardOf(menu)
	if shown := countModelButtons(rows); shown != 4 {
		t.Errorf("last page shows %d models, want 4", shown)
	}
	if prev := callbackOf(rows, "Prev"); prev != "menu:model_catalog:all:1" {
		t.Errorf("Prev on the last page goes to %q", prev)
	}
	if next := callbackOf(rows, "Next"); next != "noop" {
		t.Errorf("Next on the last page should be a no-op, got %q", next)
	}
}

// The tier split is the ":free" suffix: free ids land on the free page,
// everything else on the premium page.
func TestModelCatalogPagerSplitsFreeAndPremium(t *testing.T) {
	entries := pagerEntries(
		"upstage/solar-pro4:free",
		"upstage/solar-pro4",
		"openai/gpt-6.2-astra-pro",
		"qwen/qwen3-coder:free",
	)
	for _, tc := range []struct{ tier string }{
		{"free"},
		{"premium"},
	} {
		menu := modelCatalogKeyboard(entries, tc.tier, 0)
		shown := 0
		for _, data := range callbacksOf(keyboardOf(menu)) {
			if !strings.HasPrefix(data, "model:") {
				continue
			}
			shown++
			idx, err := strconv.Atoi(strings.TrimPrefix(data, "model:"))
			if err != nil {
				t.Fatalf("bad callback %q", data)
			}
			free := freeModelID(entries[idx].ID)
			if tc.tier == "free" && !free {
				t.Errorf("free page shows premium id %s", entries[idx].ID)
			}
			if tc.tier == "premium" && free {
				t.Errorf("premium page shows free id %s", entries[idx].ID)
			}
		}
		if shown != 2 {
			t.Errorf("%s page shows %d models, want 2", tc.tier, shown)
		}
	}
}

// A tier with no members still renders a usable screen rather than an empty
// keyboard.
func TestModelCatalogPagerEmptyTier(t *testing.T) {
	menu := modelCatalogKeyboard(pagerEntries("paid/model"), "free", 0)
	rows := keyboardOf(menu)
	if got := callbackOf(rows, "🔍 Search models"); got != "model_catalog_search" {
		t.Errorf("empty tier lost the search entry: %v", rows)
	}
}

// tierFilter keeps only the tier's ids and passes any other key through.
func TestTierFilterSplitsOnFreeSuffix(t *testing.T) {
	models := []string{"upstage/solar-pro4:free", "upstage/solar-pro4", "openai/gpt-6.2-astra-pro"}
	if got := tierFilter(models, "free"); len(got) != 1 || got[0] != "upstage/solar-pro4:free" {
		t.Errorf("free filter = %v", got)
	}
	if got := tierFilter(models, "premium"); len(got) != 2 {
		t.Errorf("premium filter = %v", got)
	}
	if got := tierFilter(models, "all"); len(got) != 3 {
		t.Errorf("all filter = %v", got)
	}
}
