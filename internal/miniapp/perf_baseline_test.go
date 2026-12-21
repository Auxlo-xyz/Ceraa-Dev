package miniapp

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Scroll performance baseline, pinned 2026-12-21 after the owner confirmed
// smooth scrolling on a 60Hz phone with battery saver on. Each pin names
// the mechanism that bought the smoothness, so removing one fails here
// with the reason instead of silently returning as phone lag. These are
// structural pins over the dashboard source, in the same spirit as the
// tool simplicity baseline: shrinking work passes, regrowing it fails
// until the change is deliberate.

func perfPage(t *testing.T) string {
	t.Helper()
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	return string(page)
}

func perfCollapsed(page string) string {
	return strings.Join(strings.Fields(page), " ")
}

func perfRequire(t *testing.T, page, what string, markers ...string) {
	t.Helper()
	flat := perfCollapsed(page)
	for _, marker := range markers {
		if !strings.Contains(flat, perfCollapsed(marker)) {
			t.Errorf("%s regressed: dashboard no longer contains %q", what, marker)
		}
	}
}

// The aurora SMIL loops and the nav beam repaint the viewport and the
// fixed dock under scrolling content. Both freeze from touch or pointer
// down, before the first fling frame, and resume on scrollend or 300ms
// of quiet. A hidden page stays frozen and low-end signals keep the
// aurora static outright.
func TestMiniAppScrollFreezeBaseline(t *testing.T) {
	page := perfPage(t)
	perfRequire(t, page, "aurora scroll freeze",
		`document.querySelectorAll(".app-bg svg")`,
		`svg.pauseAnimations()`,
		`svg.unpauseAnimations()`,
		`classList.add("is-scrolling")`,
		`classList.remove("is-scrolling")`,
		`addEventListener("touchstart"`,
		`addEventListener("pointerdown"`,
		`addEventListener("scroll"`,
		`addEventListener("scrollend", resume`,
		`addEventListener("visibilitychange"`,
		`{ passive: true, capture: true }`,
		`timer = setTimeout(resume, 300)`,
		`if (lowEnd || document.hidden) { pause(); return; }`,
		`matchMedia("(prefers-reduced-motion: reduce)")`,
		`navigator.connection.saveData`,
		`navigator.hardwareConcurrency <= 2`,
		`navigator.deviceMemory <= 2`,
		`if (paused) return;`,
	)
	// The beam half of the freeze is CSS keyed on the same class: spin,
	// hue shift and bloom all pause while is-scrolling is set.
	perfRequire(t, page, "nav beam scroll freeze",
		`html.is-scrolling [data-beam="navbeam"][data-active]`,
		`html.is-scrolling [data-beam="navbeam"][data-active]::after`,
		`html.is-scrolling [data-beam="navbeam"][data-active]::before`,
		`html.is-scrolling [data-beam="navbeam"][data-active] [data-beam-bloom]`,
		`animation-play-state: paused !important;`,
	)
}

// Render scope: unchanged sections must not re-render on every poll.
// The 485-path logo renders once, the heatmap grid is memoized on the
// activity identity, heavy sections are React.memo, unchanged poll
// results keep object identity, and animated numbers share one rAF.
func TestMiniAppRenderScopeBaseline(t *testing.T) {
	page := perfPage(t)
	perfRequire(t, page, "render scope",
		`const BrandLogo = React.memo(function BrandLogo()`,
		`DailyUsageChart = React.memo(DailyUsageChart);`,
		`SystemCards = React.memo(SystemCards);`,
		`HealthSection = React.memo(HealthSection);`,
		`const activityWeekGrid = useMemo(() => activityWeeks(activity), [activity]);`,
		`const numberTicker = { subs: new Set(), raf: 0 };`,
	)
	if got := strings.Count(page, "React.memo"); got < 4 {
		t.Errorf("render scope regressed: %d React.memo sites, baseline is 4 (logo, chart, system, health)", got)
	}
	if got := strings.Count(page, "JSON.stringify(prev) === JSON.stringify(next) ? prev : next"); got < 2 {
		t.Errorf("render scope regressed: %d identity-preserving poll setters, baseline is 2 (status, health)", got)
	}
	// One shared ticker plus the two editor caret restores. A new
	// per-component rAF loop is the regression this catches.
	if got := strings.Count(page, "requestAnimationFrame"); got > 4 {
		t.Errorf("render scope regressed: %d requestAnimationFrame sites, baseline is 4 (shared ticker plus editor carets)", got)
	}
}

// Polling: no timer may fetch or render while the page is hidden, the
// fast polls carry in-flight guards, and the slow nine-request refresh
// stays staggered instead of landing as one burst of full renders.
func TestMiniAppPollingBaseline(t *testing.T) {
	page := perfPage(t)
	intervals := strings.Count(page, "setInterval")
	hiddenGates := strings.Count(page, "document.hidden")
	if hiddenGates < intervals {
		t.Errorf("polling regressed: %d setInterval sites but only %d document.hidden gates; every poll must skip hidden pages", intervals, hiddenGates)
	}
	perfRequire(t, page, "polling discipline",
		`if (inFlight || document.hidden) return;`,
		`const timer = setInterval(pollSystem, 2500);`,
		`const timer = setInterval(pollHealth, 30000);`,
		`if (!document.hidden) refreshStatus().catch(() => {});`,
		`setTimeout(() => { if (!document.hidden) fn().catch(() => {}); }, i * 700);`,
	)
	if got := strings.Count(page, "if (inFlight || document.hidden) return;"); got < 2 {
		t.Errorf("polling regressed: %d in-flight guarded polls, baseline is 2 (system, health)", got)
	}
}

// Containment and paint: off-screen boards skip layout and paint, the
// dock is opaque so scrolling content never blends through it, and the
// paint-expensive properties the audit removed stay removed.
func TestMiniAppPaintBaseline(t *testing.T) {
	page := perfPage(t)
	rule := cssSelector(t, page, ".sys-board, .usage-chart-card")
	if got := cssValue(rule, "content-visibility"); got != "auto" {
		t.Errorf("containment regressed: .sys-board/.usage-chart-card content-visibility = %q, want auto", got)
	}
	dock := cssRule(t, page, "capsule-dock")
	if bg := cssValue(dock, "background"); !regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`).MatchString(bg) {
		t.Errorf("opaque dock regressed: .capsule-dock background = %q, want an opaque hex colour", bg)
	}
	// No dock rule in any theme may go translucent again.
	dockRule := regexp.MustCompile(`(?s)\.capsule-dock[^{]*\{([^}]*)\}`)
	for _, m := range dockRule.FindAllStringSubmatch(page, -1) {
		if bg := cssValue(m[1], "background"); strings.Contains(bg, "rgba") || bg == "transparent" {
			t.Errorf("opaque dock regressed: a .capsule-dock rule sets background %q", bg)
		}
	}
	for _, banned := range []string{"backdrop-filter", "will-change"} {
		if strings.Contains(page, banned) {
			t.Errorf("paint baseline regressed: %s is back in the dashboard", banned)
		}
	}
	halo := regexp.MustCompile(`(?s)@keyframes pulseHalo \{(.*?)\n    \}`).FindStringSubmatch(page)
	if halo == nil {
		t.Fatal("paint baseline: pulseHalo keyframes not found")
	}
	if strings.Contains(halo[1], "box-shadow") {
		t.Error("paint baseline regressed: pulseHalo animates box-shadow again instead of transform and opacity")
	}
}

// Fonts are self-hosted subsets: first paint makes no external fetch.
// Every @font-face source is a relative fonts/*.woff2 path, every such
// file is embedded and served, and no markup loads a remote script,
// stylesheet or font.
func TestMiniAppSelfHostedFontsBaseline(t *testing.T) {
	page := perfPage(t)
	for _, banned := range []string{"fonts.googleapis.com", "fonts.gstatic.com", "unpkg.com", "cdn.jsdelivr.net"} {
		if strings.Contains(page, banned) {
			t.Errorf("self-hosted fonts regressed: dashboard references %s", banned)
		}
	}
	if m := regexp.MustCompile(`(?i)(?:src|href)\s*=\s*"https?://`).FindString(page); m != "" {
		t.Errorf("no-external-fetch regressed: markup loads a remote resource via %s", m)
	}
	sources := regexp.MustCompile(`src: url\("([^"]+)"\) format\("woff2"\)`).FindAllStringSubmatch(page, -1)
	if len(sources) == 0 {
		t.Fatal("self-hosted fonts: no @font-face woff2 sources found")
	}
	seen := map[string]bool{}
	for _, m := range sources {
		if !strings.HasPrefix(m[1], "fonts/") || !strings.HasSuffix(m[1], ".woff2") {
			t.Errorf("self-hosted fonts regressed: @font-face source %q is not a relative fonts/*.woff2 path", m[1])
		}
		seen[m[1]] = true
	}
	for _, name := range fontAssets {
		if !seen[name] {
			t.Errorf("self-hosted fonts regressed: embedded font %s is not referenced by any @font-face", name)
		}
		if _, _, ok := embeddedAsset(name); !ok {
			t.Errorf("self-hosted fonts regressed: embeddedAsset(%q) not served", name)
		}
	}
	if _, err := os.Stat(filepath.Join("assets", "fonts", "LICENSES.txt")); err != nil {
		t.Errorf("self-hosted fonts regressed: OFL licences missing beside the subsets: %v", err)
	}
}

// Load weight: the served page and the font subsets stay near their
// measured sizes. Growth past the cap is a deliberate decision, made
// by raising the cap in the same commit that explains the weight.
func TestMiniAppLoadWeightBaseline(t *testing.T) {
	info, err := os.Stat(filepath.Join("assets", "index.html.gz"))
	if err != nil {
		t.Fatalf("stat served dashboard: %v", err)
	}
	if info.Size() > 155_000 {
		t.Errorf("load weight regressed: assets/index.html.gz is %d bytes, baseline cap is 155000 (measured 140882 on 2026-12-21)", info.Size())
	}
	var fonts int64
	for _, name := range fontAssets {
		fi, err := os.Stat(filepath.Join("assets", name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		fonts += fi.Size()
	}
	if fonts > 200_000 {
		t.Errorf("load weight regressed: font subsets total %d bytes, baseline cap is 200000 (measured 176152 on 2026-12-21)", fonts)
	}
}
