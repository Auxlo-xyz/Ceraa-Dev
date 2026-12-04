package menus

import (
	"os"
	"path/filepath"
	"testing"
)

func callbackDataValues(t *testing.T, menu map[string]any) []string {
	t.Helper()
	rows, ok := menu["inline_keyboard"].([][]map[string]string)
	if !ok {
		t.Fatalf("menu has no inline_keyboard rows: %#v", menu)
	}
	var out []string
	for _, row := range rows {
		for _, button := range row {
			out = append(out, button["callback_data"])
		}
	}
	return out
}

func assertCallbackDataFits(t *testing.T, menu map[string]any) {
	t.Helper()
	for _, data := range callbackDataValues(t, menu) {
		if len(data) > tgCallbackLimit {
			t.Errorf("callback_data %q is %d bytes, limit %d", data, len(data), tgCallbackLimit)
		}
	}
}

// A deep path pushes "browse:"+path past Telegram's 64-byte callback_data cap,
// which rejects the whole message with BUTTON_DATA_INVALID. The menu was then
// silently never sent, so every button must fit regardless of path depth.
func TestFileBrowserCallbackDataFitsOnDeepPath(t *testing.T) {
	deep := filepath.Join(t.TempDir(),
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if err := os.MkdirAll(filepath.Join(deep, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "child", "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	menu := fileBrowserMenu(deep)
	assertCallbackDataFits(t, menu)
	// The child cannot be addressed within the cap, so it is hidden with a
	// visible note rather than emitted as an invalid button.
	hidden := false
	for _, row := range menu["inline_keyboard"].([][]map[string]string) {
		for _, button := range row {
			if button["callback_data"] == "noop" && button["text"] != "" {
				hidden = true
			}
		}
	}
	if !hidden {
		t.Errorf("expected a visible note for entries that cannot fit: %#v", menu)
	}
}

// A shallow path still yields working browse buttons, so the cap guard does
// not quietly disable browsing.
func TestFileBrowserKeepsShortPathsBrowsable(t *testing.T) {
	// A short, stable root: t.TempDir embeds the test name and would push the
	// child's callback_data over the cap on its own.
	dir, err := os.MkdirTemp("", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Join(dir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	menu := fileBrowserMenu(dir)
	assertCallbackDataFits(t, menu)
	want := "browse:" + filepath.Join(dir, "child")
	found := false
	for _, data := range callbackDataValues(t, menu) {
		if data == want {
			found = true
		}
	}
	if !found {
		t.Errorf("short path menu lost its browse button %q: %#v", want, menu)
	}
}
