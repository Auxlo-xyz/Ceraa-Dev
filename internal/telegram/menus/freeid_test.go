package menus

import "testing"

// The tier split has to read the shapes the gateways actually mark free with:
// a ":free" suffix (Hermes, OpenCode, the shared catalog), a "-free" suffix
// (Cline gateway ids) and a whole namespace marked free ("cline-free/...").
func TestFreeModelIDShapes(t *testing.T) {
	free := []string{
		"tencent/hy4-flash:free",
		"upstage/solar-pro4:free",
		"space-bunny-free",
		"cline-free/minimax-m3.1-flash",
		"some-free/model",
		"MODEL:FREE",
	}
	for _, id := range free {
		if !freeModelID(id) {
			t.Errorf("%q should be free", id)
		}
	}
	premium := []string{
		"gpt-5.6-luna",
		"grok-4.7",
		"MiniMax-M3",
		"freedom/model",
		"deepseek-v4.1-flash",
		"",
	}
	for _, id := range premium {
		if freeModelID(id) {
			t.Errorf("%q should be premium", id)
		}
	}
}
