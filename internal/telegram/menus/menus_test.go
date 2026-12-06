package menus

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRootMenuHasPrimaryControls(t *testing.T) {
	markup := Root()
	rows, ok := markup["inline_keyboard"].([][]map[string]string)
	// Six lines since provider and model became separate entries, which is the
	// point of the split: the compact menu has to offer both.
	if !ok || len(rows) != 6 {
		t.Fatalf("expected six-line root keyboard, got %T with %d rows", markup["inline_keyboard"], len(rows))
	}
	found := map[string]bool{}
	for _, row := range rows {
		for _, button := range row {
			found[button["callback_data"]] = true
		}
	}
	for _, callback := range []string{"menu:status", "menu:session", "menu:provider", "menu:model", "menu:agent", "menu:thinking", "menu:project", "menu:tools", "menu:todos", "close"} {
		if !found[callback] {
			t.Errorf("missing root callback %q", callback)
		}
	}
}

// TestThinkingMenuOffersLevelsAndDefault pins that a reasoning level can be
// chosen and that the provider default remains reachable.
func TestThinkingMenuOffersLevelsAndDefault(t *testing.T) {
	markup := thinkingMenu()
	rows, ok := markup["inline_keyboard"].([][]map[string]string)
	if !ok {
		t.Fatalf("thinking menu = %#v", markup)
	}
	found := map[string]bool{}
	for _, row := range rows {
		for _, button := range row {
			found[button["callback_data"]] = true
		}
	}
	for _, level := range []string{"off", "minimal", "low", "medium", "high", "max", "default"} {
		if !found["select_reasoning:"+level] {
			t.Errorf("missing thinking level %q", level)
		}
	}
}

func TestTitleSettingsMenuUsesInlineControls(t *testing.T) {
	markup := titleSettingsMenu()
	rows, ok := markup["inline_keyboard"].([][]map[string]string)
	if !ok {
		t.Fatal("expected inline keyboard")
	}
	want := map[string]bool{
		"title_model:default": false,
		"title_model:custom":  false,
		"title_key:set":       false,
		"title_test":          false,
	}
	for _, row := range rows {
		for _, button := range row {
			if _, exists := want[button["callback_data"]]; exists {
				want[button["callback_data"]] = true
			}
		}
	}
	for callback, found := range want {
		if !found {
			t.Errorf("missing callback %s", callback)
		}
	}
}

// The hub is a person's menu, and the tool registry is the agent's. Two
// identical buttons both labelled "Tools" and both opening toolsMenu() read as a
// mistake rather than as a feature.
func TestTheHubDoesNotShowTheToolRegistry(t *testing.T) {
	raw, _ := json.Marshal(Hub())
	rows := Hub()["inline_keyboard"].([][]map[string]string)
	for _, row := range rows {
		for _, button := range row {
			switch button["callback_data"] {
			case "menu:tools":
				t.Errorf("the hub offers the tool registry: %s in %s", button["text"], raw)
			}
		}
	}
	// Every other entry is still there, so hiding did not empty the hub.
	shown := 0
	for _, row := range rows {
		shown += len(row)
	}
	if shown < len(All)-len(hubHidden) {
		t.Errorf("the hub shows %d buttons for %d entries; hiding %d removed more", shown, len(All), len(hubHidden))
	}
}

// Hidden from the hub is not removed: a keyboard sent before this change still
// resolves, rather than arriving as a dead button.
func TestTheHiddenToolMenusStillDispatch(t *testing.T) {
	for _, name := range []string{"tools"} {
		keyboard := InlineForChat(name, 0, 1, "")
		rows, ok := keyboard["inline_keyboard"].([][]map[string]string)
		if !ok || len(rows) == 0 {
			t.Fatalf("%s no longer resolves to a menu", name)
		}
		dead := true
		for _, row := range rows {
			for _, button := range row {
				if button["callback_data"] != "close" {
					dead = false
				}
			}
		}
		if dead {
			t.Errorf("%s resolves to a bare Close button", name)
		}
	}
}

// Every hub button needs text. Telegram renders a missing label as a blank button,
// which is indistinguishable from a broken one, and a blank button in a row of
// labelled ones is the kind of thing that gets reported as "the button is missing"
// rather than as the label that is.
//
// It shipped that way once: "secrets" was added to All and to the switch, and its
// label edit silently did not apply, so the hub rendered a nameless button. Every
// existing test passed, because they all checked that an entry *resolves* to a menu
// and none checked that it is *legible*.
func TestEveryHubButtonHasText(t *testing.T) {
	rows := Hub()["inline_keyboard"].([][]map[string]string)
	seen := map[string]bool{}
	for _, row := range rows {
		for _, button := range row {
			if strings.TrimSpace(button["text"]) == "" {
				t.Errorf("a hub button has no text: %s", mustJSON(button))
			}
			if button["callback_data"] != "close" {
				seen[button["callback_data"]] = true
			}
		}
	}
	// Every visible entry must be reachable, so hiding two did not quietly orphan
	// something either.
	for _, name := range All {
		if hubHidden[name] {
			continue
		}
		if !seen["menu:"+name] {
			t.Errorf("%s is in All, is not hidden, and is not on the hub", name)
		}
	}
}

// A label that resolves to nothing is the same failure as a missing entry, and the
// two are the same class of mistake: the entry exists in code and not on screen.
func TestEveryHubEntryHasALabel(t *testing.T) {
	for _, name := range All {
		if hubHidden[name] {
			continue
		}
		found := false
		for _, row := range Hub()["inline_keyboard"].([][]map[string]string) {
			for _, button := range row {
				if button["callback_data"] == "menu:"+name && strings.TrimSpace(button["text"]) != "" {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("%s renders with no label", name)
		}
	}
}

// Thinking, Mode, Context and Skills were removed from the hub on request. They
// are hidden, not deleted: the callbacks must still resolve for keyboards sent
// before the change, so this pins both halves.
func TestHubHidesRemovedEntries(t *testing.T) {
	raw, err := json.Marshal(Hub())
	if err != nil {
		t.Fatal(err)
	}
	for _, callback := range []string{"menu:thinking", "menu:agent", "menu:context", "menu:skill"} {
		if strings.Contains(string(raw), callback) {
			t.Errorf("the hub still offers %s: %s", callback, raw)
		}
	}
	for _, name := range []string{"thinking", "agent", "context", "skill"} {
		found := false
		for _, entry := range All {
			if entry == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s was deleted from All instead of hidden; old keyboards would hit a dead button", name)
		}
		if !hubHidden[name] {
			t.Errorf("%s is no longer hidden from the hub", name)
		}
	}
}
