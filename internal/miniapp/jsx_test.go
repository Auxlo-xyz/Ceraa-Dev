package miniapp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The dashboard is JSX in an HTML file, compiled in the browser by Babel. Most
// Go tests in this package read that file as text, so none of them can tell a
// syntax error from a valid file: a duplicate const declaration, a stray brace
// from a bad splice, a component used before its declaration. Those all ship.
//
// Test categories in this file, so a reader knows what each pin can prove:
// pure helpers are executed (runDashboardHelpers), structural nesting is
// asserted whitespace-collapsed, CSS rules are read through cssRule/cssValue
// as rendered-style facts, and exact colour or copy pins are design pins,
// labelled where they appear. A raw substring over markup is the weakest
// form and is kept only for absence checks (removed copy, dead state), where
// the text itself is the subject.
//
// esbuild parses JSX, and one is vendored on this host. When it is not present
// the test reports that it skipped rather than failing, because a release
// machine without esbuild is not a broken build.
// The regex cannot express "not a src script" the way Go's engine can, so it
// matches every block and the src ones are dropped by hand below. Go's RE2 has
// no lookahead, which is why this is not written the obvious way.
var anyScriptBlock = regexp.MustCompile(`(?s)<script[^>]*>(.*?)</script>`)

func TestTheDashboardCompiles(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	matches := anyScriptBlock.FindAllSubmatch(page, -1)
	if len(matches) == 0 {
		t.Fatal("no script block found in the dashboard")
	}
	longest := ""
	for _, m := range matches {
		// The tag attributes are not captured, so a block whose body is empty
		// is a src reference. The app script is by far the longest body, and
		// requiring a real length keeps a stray empty block from winning.
		if len(m[1]) > len(longest) {
			longest = string(m[1])
		}
	}
	if strings.TrimSpace(longest) == "" {
		t.Fatal("the dashboard has no inline script to check")
	}
	esbuild := findEsbuild()
	if esbuild == "" {
		t.Skip("esbuild not on PATH; skipping the dashboard compile check")
	}
	tmp := filepath.Join(t.TempDir(), "dashboard.js")
	if err := os.WriteFile(tmp, []byte(longest), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(esbuild, "--loader:.js=jsx", "--outfile="+filepath.Join(t.TempDir(), "out.js"), tmp)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the dashboard does not compile: %s\n%s", err, out)
	}
}

// findEsbuild looks for an esbuild binary near this package, then on PATH.
//
// It deliberately searches upwards rather than only checking PATH: the one
// esbuild on a Ceraa host belongs to an unrelated vendored project, so a
// PATH-only lookup skips the check in exactly the environment where the
// dashboard is being edited. A skip is still possible on a bare machine, which
// is why the skip says so rather than passing quietly.
func findEsbuild() string {
	var candidates []string
	if root, err := os.Getwd(); err == nil {
		for i := 0; i < 6; i++ {
			candidates = append(candidates,
				filepath.Join(root, "node_modules", ".bin", "esbuild"),
				filepath.Join(root, "node_modules", "esbuild", "bin", "esbuild"),
				filepath.Join(root, "node_modules", "@esbuild", "linux-x64", "bin", "esbuild"),
			)
			root = filepath.Dir(root)
		}
	}
	if p, err := exec.LookPath("esbuild"); err == nil {
		candidates = append(candidates, p)
	}
	// Sibling trees. An esbuild installed for another project on the same host
	// is still an esbuild, and searching only this tree's ancestors finds
	// nothing on a machine that has one - which is how this check skipped
	// silently on the box that needed it.
	for _, sibling := range []string{
		"/workspace/hermes-agent/node_modules/.bin/esbuild",
		"/workspace/hermes-agent/node_modules/@esbuild/linux-x64/bin/esbuild",
	} {
		candidates = append(candidates, sibling)
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

// The provider dialog regressed twice in ways only a screenshot caught: the
// panel was anchored to the bottom, and the floating nav drew over it because
// the backdrop sat below the nav's z-index. Both are CSS facts, so they are
// asserted here rather than left to be re-found by eye.
func TestTheProviderDialogIsCentredAndAboveTheNav(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	css := pageCSS(t, page)

	backdrop := cssRule(t, css, "pick-backdrop")
	if !strings.Contains(backdrop, "align-items: center") {
		t.Error("the provider dialog is not vertically centred")
	}
	backdropZ := atoi(cssValue(backdrop, "z-index"))
	// Highest, not first: the nav's z-index is declared in a media query, so the
	// base rule does not carry it and reading only that compares against nothing.
	navZ := maxZIndex(css, "mobile-capsule-wrapper", "capsule-dock")
	if backdropZ == 0 || navZ == 0 {
		t.Fatalf("cannot compare z-index: backdrop %d, nav %d", backdropZ, navZ)
	}
	if backdropZ <= navZ {
		t.Errorf("the dialog is z-index %d, not above the nav's %d, so the nav draws over it", backdropZ, navZ)
	}
}

// The model and the endpoint ran together as one line because both are spans
// inside a button, so they are inline unless display:block is stated. The
// element type does not imply it, which is why this has to be asserted.
func TestTheProviderRowDetailsStack(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	css := pageCSS(t, page)
	for _, sel := range []string{"pick-model", "pick-meta"} {
		rule := cssRule(t, css, sel)
		if !strings.Contains(rule, "display: block") {
			t.Errorf(".%s is not display:block, so it sits inline and collides with its neighbours", sel)
		}
	}
}

// pageCSS returns the dashboard's first stylesheet.
func pageCSS(t *testing.T, page []byte) string {
	t.Helper()
	block := regexp.MustCompile(`(?s)<style[^>]*>(.*?)</style>`).FindSubmatch(page)
	if block == nil {
		t.Fatal("the dashboard has no stylesheet")
	}
	return string(block[1])
}

// cssSelector returns the declaration body for a literal selector, so a
// compound one like .hero-band.flush is matched as written rather than escaped
// into something that cannot occur.
func cssSelector(t *testing.T, css, selector string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)` + regexp.QuoteMeta(selector) + `\s*\{(.*?)\}`)
	m := re.FindStringSubmatch(css)
	if m == nil {
		t.Fatalf("no rule for %s", selector)
	}
	return m[1]
}

// cssRule returns the declaration body for one class selector, following the
// base rule rather than any responsive override, because the alignment and the
// stacking are set on the base.
func cssRule(t *testing.T, css, class string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)\.` + regexp.QuoteMeta(class) + `\s*\{(.*?)\}`)
	m := re.FindStringSubmatch(css)
	if m == nil {
		t.Fatalf("no rule for .%s", class)
	}
	return m[1]
}

func cssValue(rule, property string) string {
	re := regexp.MustCompile(property + `\s*:\s*([^;]+)`)
	m := re.FindStringSubmatch(rule)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return n
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// maxZIndex is the largest z-index declared for any rule naming the class, so a
// value set inside a media query is compared rather than missed.
func maxZIndex(css string, classes ...string) int {
	highest := 0
	for _, class := range classes {
		re := regexp.MustCompile(`(?s)\.(?:` + regexp.QuoteMeta(class) + `)\s*\{([^}]*)\}`)
		for _, m := range re.FindAllStringSubmatch(css, -1) {
			if z := atoi(cssValue(m[1], "z-index")); z > highest {
				highest = z
			}
		}
	}
	return highest
}

// Every native select was the platform's own control in the middle of a page
// that is otherwise entirely custom, and each one opened a dark OS list over
// cream paper. The fix is the shared chooser, so the thing to hold is that no
// <select> comes back.
func TestTheDashboardHasNoNativeSelects(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	// The prose that explains the replacement still contains the word, so
	// comments are stripped first. Without that the test matches its own
	// explanation and reports a select that does not exist.
	markup := stripComments(string(page))
	element := regexp.MustCompile(`<select[\s>]`)
	if loc := element.FindStringIndex(markup); loc != nil {
		snippet := markup[loc[0]:]
		if len(snippet) > 90 {
			snippet = snippet[:90]
		}
		t.Errorf("a native select is back: %s", snippet)
	}
}

// stripComments removes HTML and CSS/JS block comments, so a search for an
// element cannot match the prose describing it.
func stripComments(s string) string {
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`(?s)/\*.*?\*/`),
		regexp.MustCompile(`(?s)<!--.*?-->`),
	} {
		s = re.ReplaceAllString(s, "")
	}
	return s
}

// Every layout card hands its heading to a section head, the way Status always
// did: a .sec-head above the card carries the t-sec title and its right-hand
// meta, while the card itself holds only its body. Before the split, the band
// inside the card drew its own small t-mono kicker, so the cards read as titled
// boxes wearing a second, smaller title inside. The kicker is the regression:
// if it comes back, or a band loses its heading, the cards have slipped again.
// The MCPs card is held to the same shape through its h2: it has no
// band, its icon row stays, and only its title span moved out.
func TestEveryLayoutCardHandsItsHeadingToASectionHead(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	if got := strings.Count(markup, `t-mono" style={{ marginBottom: 8 }}`); got != 0 {
		t.Errorf("%d t-mono kickers are back inside the bands", got)
	}
	if !strings.Contains(markup, `<h2 className="t-sec">MCPs</h2>`) {
		t.Error("the MCPs card lost its section-head heading")
	}

	total := strings.Count(markup, `className="hero-band"`)
	flush := strings.Count(markup, `className="hero-band flush"`) + strings.Count(markup, `className="hero-band flush centered"`)
	// 11 since the Always-Allow List hero card was removed; the Tools
	// toggles below it stay, they are the actual control.
	if flush != 11 {
		t.Errorf("%d bands are flush, want the 11 that hold a whole card", flush)
	}
	if total+flush != 11 {
		t.Errorf("found %d bands total (%d plain, %d flush), want 11; a card was added or lost", total+flush, total, flush)
	}

	lines := strings.Split(markup, "\n")
	for i, line := range lines {
		if !strings.Contains(line, `className="hero-band flush"`) && !strings.Contains(line, `className="hero-band flush centered"`) {
			continue
		}
		if !opensACardAbove(lines, i) {
			t.Errorf("line %d flushes the band but no card opens above it", i+1)
		}
	}
	for i, line := range lines {
		if !strings.Contains(line, `className="hero-band`) {
			continue
		}
		found := false
		seen := 0
		for j := i - 1; j >= 0 && seen < 10; j-- {
			l := strings.TrimSpace(lines[j])
			if l == "" {
				continue
			}
			seen++
			if strings.Contains(l, `className="sec-head"`) {
				found = true
				break
			}
			if strings.HasPrefix(l, "<section") || strings.HasPrefix(l, "</section") {
				break
			}
		}
		if !found {
			t.Errorf("line %d: no section-head heading above the band", i+1)
		}
	}
}

// opensACardAbove reports whether line index sits inside a card, which is the
// band being the card's first child. It looks back a few non-blank lines for the
// card's opening div and stops at any closing div in between, so it survives
// reindentation without being fooled by a sibling card that has already closed.
func opensACardAbove(lines []string, index int) bool {
	seen := 0
	for i := index - 1; i >= 0 && seen < 3; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		seen++
		if strings.Contains(line, `className="card"`) && strings.HasPrefix(line, "<div") {
			return true
		}
		if strings.HasPrefix(line, "</") {
			return false
		}
	}
	return false
}

// No separator line survives the dashboard: not on the layout cards, not
// between the columns, not under headings, not in the lists. The direction was
// blunt, both on the layout cards and off them, because a card already
// outlined by its own border reads twice-ruled with a hairline crossing it.
// What stays is what is not a separator: the cards' own outlines, the editor
// and diff chrome (a header bar over code, a gutter beside it), dial and chart
// strokes, and the notice bar's accent edge.
func TestNoSeparatorLineSurvives(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	css := pageCSS(t, page)
	for _, pair := range [][2]string{
		{"hero-band", "border-bottom"},
		{"h-row", "border-bottom"},
		{"hairline-list", "border-top"},
		{"filter-bar", "border-bottom"},
		{"pick-head", "border-bottom"},
		{"drawer-form", "border-bottom"},
		{"telem-grid", "border"},
	} {
		if strings.Contains(cssRule(t, css, pair[0]), pair[1]) {
			t.Errorf(".%s still draws %s", pair[0], pair[1])
		}
	}
	for _, sel := range []string{
		".hairline-list.bare",
		".hairline-list.bare > .h-row:last-child",
	} {
		if strings.Contains(css, sel) {
			t.Errorf("%s is back", sel)
		}
	}
	for _, class := range []string{"col-left", "col-center"} {
		re := regexp.MustCompile(`(?s)\.` + class + `\s*\{([^}]*)\}`)
		for _, m := range re.FindAllStringSubmatch(css, -1) {
			if strings.Contains(m[1], "border-right") || strings.Contains(m[1], "border-bottom") {
				t.Errorf(".%s draws a rule again", class)
			}
		}
	}
	m := regexp.MustCompile(`(?s)\.col, \.col-left, \.col-center, \.col-right \{(.*?)\}`)
	if mm := m.FindStringSubmatch(css); mm != nil && strings.Contains(mm[1], "border") {
		t.Error("the stacked mobile columns draw a border again")
	}
}

// White mode gets its own aurora. The dark svg (black base, saturated blues)
// shows in dark mode; a light sibling (white base, pastel washes) shows in
// light mode. If the theme switch breaks, white mode falls back on the dark
// gradient with light cards floating on it.
func TestWhiteModeGetsItsOwnAurora(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{`class="light-bg"`, `class="dark-bg"`} {
		if got := strings.Count(markup, want); got != 1 {
			t.Errorf("%q appears %d times, want exactly 1", want, got)
		}
	}
	css := pageCSS(t, page)
	for _, want := range []string{
		".app-bg svg.dark-bg { display: none; }",
		"html.dark .app-bg svg.dark-bg { display: block; }",
		"html.dark .app-bg svg.light-bg { display: none; }",
		// The section head's right-hand meta flips with its heading, or a
		// count stays dark ink on the blue band beside a white heading.
		"html:not(.dark) .sec-head .t-mono",
		"animation-name: ink2-over-aurora;",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("the theme switch is missing %q", want)
		}
	}
	start := strings.Index(markup, `class="light-bg"`)
	end := strings.Index(markup[start:], "</svg>")
	lightSVG := markup[start : start+end]
	if strings.Contains(lightSVG, `fill="#000000"`) {
		t.Error("the light aurora carries black fills the recolor rule would repaint")
	}
	if !strings.Contains(lightSVG, `fill="#FFFFFF"`) {
		t.Error("the light aurora lost its white base")
	}
	// The white aurora is Trey's mira_bg_v2_white verbatim. Any watering
	// down of his palette is a regression, so pin the exact stops.
	for _, want := range []string{
		`stop-color="#0062FF"`, `stop-color="#046CFF"`, `stop-color="#128AFF"`,
		`stop-color="#1E9CFF"`, `stop-color="#22BCFF"`, `stop-color="#22CFFF"`,
		`stop-color="#5FDEFF"`, `stop-color="#9CF1FF"`, `stop-color="#CBF8FF"`,
		`stop-color="#EAFCFF"`, `stop-color="#FAFEFF"`,
		`<stop offset="0"    stop-color="#22DBFF" stop-opacity="1"/>`,
		`<stop offset="0.35" stop-color="#1FA8FF" stop-opacity="0.8"/>`,
		`<stop offset="0" stop-color="#2A9CFF" stop-opacity="0.7"/>`,
		`<stop offset="0"   stop-color="#22DBFF" stop-opacity="0.6"/>`,
		`<stop offset="0"   stop-color="#22C8FF" stop-opacity="0.3"/>`,
		`<rect width="720" height="1612" fill="#FFFFFF"/>`,
		`<rect width="720" height="1150" fill="url(#bgVW)"/>`,
		`id="bgVW"`, `id="bgGlowW"`, `id="bgTopW"`, `id="bgCyanW"`,
		`id="bgSkyW"`, `id="bgAquaW"`,
	} {
		if !strings.Contains(lightSVG, want) {
			t.Errorf("Trey's white aurora lost %q", want)
		}
	}
	// The old watered-down pastel palette must stay gone.
	for _, banned := range []string{"#5FC8FF", "#D6F4FF", "#35C8FF", "#3FD2FF", "#45B5FF", "#4CC2FF"} {
		if strings.Contains(lightSVG, banned) {
			t.Errorf("the light aurora carries the old pastel token %q", banned)
		}
	}
	// svg url(#id) is document-wide: the white svg must reference only its
	// W-suffixed ids so the dark svg's same-named gradients cannot paint it.
	if strings.Contains(lightSVG, `url(#bgV)`) || strings.Contains(lightSVG, `url(#bgGlow)`) ||
		strings.Contains(lightSVG, `url(#bgTop)`) || strings.Contains(lightSVG, `url(#bgCyan)`) ||
		strings.Contains(lightSVG, `url(#bgSky)`) || strings.Contains(lightSVG, `url(#bgAqua)`) {
		t.Error("the light aurora references the dark svg's gradient ids")
	}
	darkSVG := markup[strings.Index(markup, `class="dark-bg"`):strings.Index(markup, `class="light-bg"`)]
	if !strings.Contains(darkSVG, `id="bgV"`) {
		t.Error("the dark aurora's own gradient ids changed")
	}
}

// The context window is deliberately left unset in config so the runner asks the
// model catalog, and the dashboard divided that unset value by a thousand and
// printed "0k tok". Nothing was broken except the claim: the agent's real budget
// was the resolved one. So the display must read the resolved value rather than
// implying the configured zero is the window.
func TestTheContextWindowIsNotReadRawFromConfig(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	markup := stripComments(string(page))

	if strings.Contains(markup, "runParams.contextLimit / 1000") {
		t.Error("the context window is divided by the raw configured value, which is zero by default and printed as 0k tok")
	}
	if !strings.Contains(markup, "runParams.contextLimitEffective") {
		t.Error("the context window is not read from the resolved limit the runner actually applies")
	}
	// The reasoning dial card carries no provenance note under the value: the
	// resolved number alone stands there, so the helper that worded it is gone
	// rather than left defined-but-unused.
	// The Reasoning Effort card shows the effort and dial only: no
	// CONTEXT LIMIT row under it. The Context card hero keeps the number.
	if strings.Contains(markup, "CONTEXT LIMIT") || strings.Contains(markup, `suffix="k tok"`) {
		t.Error("the Reasoning Effort card carries the CONTEXT LIMIT row again")
	}
	if strings.Contains(markup, "contextLimitNote") {
		t.Error("the dead context-limit note helper is back; nothing calls it")
	}
	// The configured value stays reported, because it is the row the operator
	// edits. Losing it would make the limit read-only while looking editable.
	if !strings.Contains(markup, "contextLimit: p.context_limit") {
		t.Error("the raw configured context_limit is no longer read, so the editable row lost its value")
	}
}

// The editor is a fixed inset-0 overlay, so body's --tg-top padding never
// reaches it: without the same padding on the overlay, Telegram's floating
// Close/menu controls cover the Files/Save head row and their taps land on
// the header instead of the buttons.
func TestTheEditorOverlayClearsTheTelegramTopInset(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	markup := stripComments(string(page))
	i := strings.Index(markup, ".editor-overlay { position: fixed; inset: 0;")
	if i < 0 {
		t.Fatal("the editor overlay rule is gone")
	}
	rule := markup[i:]
	if j := strings.Index(rule, "}"); j >= 0 {
		rule = rule[:j]
	}
	if !strings.Contains(rule, "padding-top: var(--tg-top, 0px)") {
		t.Error("the editor overlay does not clear Telegram's top inset, so its head row sits under the floating header controls")
	}
}

// While the editor overlay is open the mobile capsule dock (z-index 260,
// over the editor's 220) fades down out of the way instead of covering the
// code lines being edited, and returns when the editor closes.
func TestTheNavDockFadesOutWhileTheEditorIsOpen(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{
		".mobile-capsule-wrapper.dock-hidden",
		"transform: translateY(28px)",
		"mobile-capsule-wrapper${editorPath ? \" dock-hidden\"",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("the nav dock fade-out is missing %q, so it still covers editor lines", want)
		}
	}
}

// The idle Status row printed the same sentence twice: "No active run in flight"
// as the row's own label and again as the placeholder step, so the card said one
// thing in two voices with the extra half of the phrase filling the space. Both
// are pinned because they are two strings in two places, and a copy edit that
// fixes one and not the other is exactly the failure.
func TestTheIdleRunRowSaysItOnceAndShortly(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	markup := stripComments(string(page))

	if got := strings.Count(markup, `"No active run in flight"`); got != 0 {
		t.Errorf("%d copies of the long idle wording remain; the row is meant to read \"No active run\"", got)
	}
	if strings.Contains(markup, "Idle. Runs start from Telegram.") {
		t.Error("Live Runs idle card still carries the old Telegram tagline")
	}
	if !strings.Contains(markup, ">No active run</div>") {
		t.Error("Live Runs idle card does not read No active run")
	}
	// One copy: the idle step placeholder. The Status row that used to
	// repeat it now shows context usage instead.
	if got := strings.Count(markup, `"No active run"`); got != 1 {
		t.Errorf("%d copies of \"No active run\", want 1: the idle step placeholder", got)
	}
}

// A token readout said "25637k", which is 25.6 million. The unit was hardcoded as
// a "k" suffix, so a large total rendered as five digits the reader has to divide
// before they can judge the bar beside it.
//
// fmtK holds raw tokens and scales them through scaleTokens, so a large
// count renders with an M or B suffix instead of an unreadable k number.
func TestTokenCountsScaleToMillionsAndBillions(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	// Behaviour, not source text: the shipped helpers are extracted and
	// executed, so a correct refactor passes and a broken threshold fails
	// even if the old text survives somewhere in the file.
	got := runDashboardHelpers(t, string(page),
		[]string{"scaleTokens", "formatScaled", "fmtK"},
		`[0, 999, 1000, 1500, 25637000, 1000000, 1000000000, 2500000000, -1500].map((n) => fmtK(n))`)
	want := []string{"0", "999", "1k", "1.5k", "25.6M", "1M", "1B", "2.5B", "1.5k"}
	if len(got) != len(want) {
		t.Fatalf("fmtK outputs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("fmtK output %d = %q, want %q (all: %v)", i, got[i], want[i], got)
		}
	}
}

// Byte counts get the same executed treatment: the readout beside a file
// size is behaviour a source substring cannot verify.
func TestByteCountsScaleByExecution(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	got := runDashboardHelpers(t, string(page),
		[]string{"fmtBytes"},
		`[0, 512, 1024, 1536, 1048576, 2621440].map((n) => fmtBytes(n))`)
	want := []string{"0 B", "512 B", "1.0 KB", "1.5 KB", "1.0 MB", "2.5 MB"}
	if len(got) != len(want) {
		t.Fatalf("fmtBytes outputs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("fmtBytes output %d = %q, want %q (all: %v)", i, got[i], want[i], got)
		}
	}
}

// runDashboardHelpers extracts named pure function declarations from the
// dashboard and executes them plus one expression under a JS runtime,
// returning the expression's JSON array of strings. A missing helper is a
// failure, never a skip: the subject being gone is the regression. Only a
// missing runtime skips, loudly, matching the esbuild compile check.
func runDashboardHelpers(t *testing.T, page string, names []string, expr string) []string {
	t.Helper()
	var script strings.Builder
	for _, name := range names {
		fn := extractJSFunction(page, name)
		if fn == "" {
			t.Fatalf("dashboard helper %s is gone, so its behaviour went unchecked", name)
		}
		script.WriteString(fn)
		script.WriteString("\n")
	}
	script.WriteString("console.log(JSON.stringify(" + expr + "));\n")
	runtime := ""
	for _, candidate := range []string{"node", "nodejs", "bun"} {
		if path, err := exec.LookPath(candidate); err == nil {
			runtime = path
			break
		}
	}
	if runtime == "" {
		t.Skip("no JS runtime (node/bun) on PATH; skipping dashboard helper execution")
	}
	cmd := exec.Command(runtime, "-e", script.String())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dashboard helpers failed under %s: %v\n%s", runtime, err, out)
	}
	var got []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &got); err != nil {
		t.Fatalf("helper output %q is not a JSON string array: %v", out, err)
	}
	return got
}

// extractJSFunction returns the source of one top-level-style function
// declaration, brace-matched with string literals skipped. It is only used
// for the dashboard's pure formatting helpers, which carry no regex or
// template literals.
func extractJSFunction(page, name string) string {
	start := strings.Index(page, "function "+name+"(")
	if start < 0 {
		return ""
	}
	depth := 0
	var quote byte
	for i := start; i < len(page); i++ {
		c := page[i]
		if quote != 0 {
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return page[start : i+1]
			}
		}
	}
	return ""
}

// collapseWS folds every whitespace run to one space, so a structural JSX
// assertion survives reindentation. Exact indentation is not behaviour.
func collapseWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestStatusCopyIsLean(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %s", err)
	}
	markup := string(page)
	// The corrections pass of Dec 2: no QUEUE counter beside Live Runs, no
	// CACHE REPORT tag, no polling label at all on the Status row, and the
	// tunnel row is gone from Status entirely.
	if strings.Contains(markup, "CACHE REPORT") {
		t.Error("CACHE REPORT tag survived")
	}
	if strings.Contains(markup, `>QUEUE `) {
		t.Error("the QUEUE counter survived")
	}
	if strings.Contains(markup, "Long-polling") {
		t.Error("the polling label survived")
	}
	if strings.Contains(markup, "pollingState") {
		t.Error("the dead pollingState state survived")
	}
	if strings.Contains(markup, "Connecting…") {
		t.Error("the dead Connecting… state survived")
	}
	for _, gone := range []string{"Mini App Tunnel URL", "TUNNEL UP", "miniAppEndpoint", "tunnelState", "displayTunnelURL"} {
		if strings.Contains(markup, gone) {
			t.Errorf("the removed tunnel row left %q behind", gone)
		}
	}
	if strings.Contains(markup, "promptQueueDepth") {
		t.Error("the dead promptQueueDepth state survived")
	}
	// White mode: layout cards lighten to #F6F6F6 and the Dashboard wordmark
	// renders white on the aurora; dark mode keeps its own ink.
	css := pageCSS(t, page)
	if got := cssValue(cssRule(t, css, "card"), "background"); got != "#F6F6F6" {
		t.Errorf(".card background = %q, want #F6F6F6", got)
	}
	if got := cssValue(cssSelector(t, css, ".brand-title .brand-sans"), "color"); got != "#FFFFFF" {
		t.Errorf(".brand-sans color = %q, want #FFFFFF", got)
	}
	if got := cssValue(cssSelector(t, css, "html.dark .brand-title .brand-sans"), "color"); got != "var(--ink)" {
		t.Errorf("dark .brand-sans color = %q, want var(--ink)", got)
	}
	// The endpoint dials sit inside their own layout card instead of
	// floating on the aurora. Structural, whitespace-collapsed: the nesting
	// is the behaviour, the indentation is not.
	if !strings.Contains(collapseWS(markup), collapseWS(`<div className="card" style={{ marginTop: 12 }}>
		<div className="hairline-list">
		{cachePager.items.map((ep) => {`)) {
		t.Error("the endpoint dials lost their layout card")
	}
	// No endpoint cache data means no Cache Hit Rate section at all: the
	// heading and its card hide together instead of leaving an empty
	// crunched layout card under Token Spend.
	if !strings.Contains(collapseWS(markup), collapseWS(`{endpointCacheStats.length > 0 && (
		<>
		<div className="sec-head">
		<h2 className="t-sec">Cache Hit Rate</h2>
		</div>`)) {
		t.Error("the Cache Hit Rate section renders without cache data")
	}
	// Follow-through is a backend and chat feature only: no card,
	// heading, or fetch for it on the dashboard.
	for _, banned := range []string{
		"FollowThroughSection", "Follow-through", "/api/followthrough",
		"ft-decision", "ft-rec", "ft-refs",
	} {
		if strings.Contains(markup, banned) {
			t.Errorf("the Follow-through dashboard card is back: %q", banned)
		}
	}
	// The inspector tab labels ride the Sessions heading font, sizing kept.
	item := cssRule(t, markup, "filter-item")
	if !strings.Contains(item, "font-family: var(--sf)") {
		t.Error(".filter-item lost the Sessions heading font")
	}
	if strings.Contains(item, "font-family: var(--mono)") {
		t.Error(".filter-item still carries the mono font")
	}
	// The Token Spend card: no INCLUDES EST. tag, the USD and cache hit read
	// centered and big, and the cache-hit line follows the ink (white on the
	// dark skin, black on the light one).
	if strings.Contains(markup, "INCLUDES EST.") {
		t.Error("the INCLUDES EST. tag survived")
	}
	if strings.Contains(markup, "hasEstimate") {
		t.Error("the dead hasEstimate state survived")
	}
	if !strings.Contains(collapseWS(markup), `suffix="% CACHE HIT" /> </div> </div> </div> </div>`) {
		t.Error("the spend band lost its shape")
	}
	if !strings.Contains(markup, `<div className="hero-band flush" style={{ justifyContent: "center" }}>`) {
		t.Error("the spend band is not centered")
	}
	if !strings.Contains(markup, `{ marginTop: 8, color: "var(--ink)", fontSize: 15 }`) {
		t.Error("the cache-hit line no longer follows the ink")
	}
	if !strings.Contains(markup, `color: "var(--accent)", fontSize: 32, fontWeight: 700`) {
		t.Error("the USD readout is not enlarged")
	}
}

// The session ledger is Goals only: the old Todos/Snapshots/Run History tab
// bar is gone, Goals carries the same section-head heading structure as
// Active Sessions, Snapshots sit below Scheduled Jobs as their own layout
// card, and run history is not displayed anywhere.
func TestGoalsSnapshotsAndNoRunHistory(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, banned := range []string{
		"RUN HISTORY", "sessionInspectorTab", "activeSession.history",
		"TODOS (", "SNAPSHOTS (",
	} {
		if strings.Contains(markup, banned) {
			t.Errorf("the old inspector is back: %q", banned)
		}
	}
	goalsHead := `<div className="sec-head">
                  <h2 className="t-sec">Goals</h2>`
	if !strings.Contains(markup, goalsHead) {
		t.Error("Goals lost its section-head heading, the Active Sessions structure")
	}
	snapHead := `<div className="sec-head">
                  <h2 className="t-sec">Snapshots</h2>`
	if !strings.Contains(markup, snapHead) {
		t.Error("Snapshots lost its section-head heading")
	}
	jobs := strings.Index(markup, `<h2 className="t-sec">Scheduled Jobs</h2>`)
	snaps := strings.Index(markup, snapHead)
	if jobs < 0 || snaps < 0 || snaps < jobs {
		t.Errorf("Snapshots (at %d) do not sit below Scheduled Jobs (at %d)", snaps, jobs)
	}
	// Goal rows carry SVG marks, not status dots: a tick inside a filled
	// circle once done, the empty circle outline while open.
	for _, want := range []string{
		`className="goal-mark done"`, `aria-label="Done"`,
		`className="goal-mark"`, `aria-label="Open"`,
		`d="M16.5 8.5L10.5 14.5L7.5 11.5"`,
		"<GoalMark done={td.done} />",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("goal rows lost their SVG mark: %q", want)
		}
	}
	if strings.Contains(markup, `dot ${td.done`) {
		t.Error("goal rows are back to a plain status dot")
	}
	// A card list stacked under a card keeps a stacking gap matching the
	// gap between the list's own cards (list gap plus sibling margin): the
	// column has no flex gap, so without this rule the Scheduled Jobs hero
	// card touches the first job card below it.
	if !strings.Contains(markup, ".card + .card-list {\n      margin-top: 24px;") {
		t.Error("a card list after a card lost its stacking gap")
	}
	// Legacy goal rows keep their status word, and snapshot revert stays wired.
	for _, want := range []string{`td.done ? "DONE" : "OPEN"`, "/api/snapshots/revert", "No snapshots recorded yet.", "activeSession.goal.objective", "activeSession.goal.plan", "activeSession.goal.status", "!activeSession.goal && activeSession.todos.length === 0"} {
		if !strings.Contains(markup, want) {
			t.Errorf("missing %q after the ledger split", want)
		}
	}
	if strings.Contains(markup, `String(activeSession.goal.status || "active").toUpperCase()`) {
		t.Error("simplified goal regained its side status text")
	}
}

// Every added-data card pages with the File Browser's prev/next sectioning:
// one shared usePager hook (clamping page, slice) and one shared Pager
// control (seg-item circle-arrow buttons, mono page indicator, hidden at
// one page). Row lists page at eight like the File Browser; tall-row cards
// page at six like Sessions. Subagents nested in a session row cap at
// five with a "+N more" line instead of a pager inside a row.
func TestEveryAddedDataCardPagesLikeTheFileBrowser(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{
		"function usePager(items, perPage, resetKey)",
		"const maxPage = Math.max(0, Math.ceil(items.length / perPage) - 1);",
		"const shownPage = Math.min(page, maxPage);",
		"function Pager({ pager })",
		"if (pager.total <= pager.perPage) return null;",
		`disabled={pager.page === 0}`,
		`disabled={pager.page >= pager.maxPage}`,
		`<span className="t-mono tnum">{pager.page + 1} / {pager.maxPage + 1}</span>`,
		"Math.ceil(fileEntries.length / 8)",
		"fileEntries.slice(shownFilePage * 8, shownFilePage * 8 + 8)",
		"{fileEntries.length > 8 && (",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("the shared pager lost %q", want)
		}
	}
	cards := map[string]string{
		"goalsPager":         "usePager(activeSession.todos, 8, activeSession.id)",
		"cachePager":         "usePager(endpointCacheStats, 6)",
		"worktreesPager":     "usePager(worktrees, 8)",
		"skillsPager":        "usePager(skills, 6)",
		"mcpsPager":          "usePager(mcps, 8)",
		"toolsPager":         "usePager(toolInventory, 8)",
		"jobsPager":          "usePager(scheduledJobs, 6)",
		"snapshotsPager":     "usePager(snapshots, 8)",
		"profilesPager":      "usePager(providerProfiles, 6)",
		"subscriptionsPager": "usePager(subscriptions, 6)",
		"secretsPager":       "usePager(secrets, 8)",
		"groupsPager":        "usePager(groups, 8)",
	}
	for name, decl := range cards {
		if !strings.Contains(markup, decl) {
			t.Errorf("%s lost its pager declaration %q", name, decl)
		}
		if !strings.Contains(markup, name+".items.map(") {
			t.Errorf("%s renders the full list again, not its page", name)
		}
		if !strings.Contains(markup, "<Pager pager={"+name+"} />") {
			t.Errorf("%s lost its prev/next controls", name)
		}
	}
	for _, banned := range []string{
		"activeSession.todos.map(", "endpointCacheStats.map(",
		"projectRoots.map(", "worktrees.map(", "skills.map(",
		"mcps.map(", "toolInventory.map(", "scheduledJobs.map(",
		"snapshots.map(", "providerProfiles.map(",
		"subscriptions.map(", "secrets.map(", "groups.map(", "sess.subagents.map(",
	} {
		if strings.Contains(markup, banned) {
			t.Errorf("an added-data list renders unbounded again: %q", banned)
		}
	}
	if !strings.Contains(markup, "sess.subagents.slice(0, 5).map(") ||
		!strings.Contains(markup, "+{sess.subagents.length - 5} more") {
		t.Error("nested subagents lost their cap and +N more line")
	}
	// Four pagers (Saved Skills, Scheduled Jobs, Configured Profiles,
	// Subscription Auth States) render directly after a card list, not
	// inside a card. Their row takes the card frame as a footer card, so
	// it sits on the card surface at the inside-card 26px control inset
	// instead of floating on the page background at 8px. Dark mode mirrors
	// the card surface in both override blocks. The Pager returns null at
	// one page, so the footer card never renders empty.
	for _, want := range []string{
		".card-list + .h-row {\n      background: #F6F6F6;\n      border: 1px solid var(--rule);\n      border-radius: 16px;\n      margin-top: 24px;\n      padding: 13px 26px;\n    }",
		".card-list + .h-row { background: #1B1B20; }",
		"html.dark .card-list + .h-row { background: #1B1B20; }",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("the card-list footer pager lost its card frame: %q", want)
		}
	}
}

// The Telegram Groups card follows the layout-card design: a section-head
// heading with the count, rows inside a card, SVG marks instead of dots,
// one enabled switch per row, answer-all and the cap stepper behind a
// per-row expand, and the shared pager at eight. Group ids travel as strings, so the write must not coerce them.
func TestTelegramGroupsCard(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	head := "<div className=\"sec-head\">\n                  <h2 className=\"t-sec\">Telegram Groups</h2>"
	if !strings.Contains(markup, head) {
		t.Error("Telegram Groups lost its section-head heading")
	}
	for _, want := range []string{
		`Api.call("/api/groups")`,
		`Api.call("/api/groups", "POST", { chat_id: chatId, ...patch })`,
		"refreshGroups, loadChatSession",
		`updateGroup(g.chat_id, { enabled: !g.enabled })`,
		`updateGroup(g.chat_id, { answer_all: !g.answer_all })`,
		"stepGroupCap(g, -1)",
		"stepGroupCap(g, 1)",
		"const groupCapSteps = [10, 25, 50, 100, 250, -1];",
		`"Pending approval"`,
		`"Removed · history kept"`,
		"const [expandedGroup, setExpandedGroup] = useState(null);",
		"setExpandedGroup(open ? null : g.chat_id)",
		"aria-expanded={open}",
		"No groups yet. Add Ceraa to a Telegram group",
		`aria-label={"Enabled in " + g.title}`,
		`aria-label={"Answer all in " + g.title}`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("groups card lost %q", want)
		}
	}
	// The card sits with the sessions it controls: after Goals, in the same
	// column, before the stats column opens.
	goals := strings.Index(markup, `<h2 className="t-sec">Goals</h2>`)
	groups := strings.Index(markup, `<h2 className="t-sec">Telegram Groups</h2>`)
	stats := strings.Index(markup, `<h2 className="t-sec">Token Spend</h2>`)
	if goals < 0 || groups < goals || stats < groups {
		t.Errorf("groups card order: goals=%d groups=%d stats=%d", goals, groups, stats)
	}
}

// No animation library rides the page: GSAP was tried and removed after
// live testing found it slower with no visible gain. Group expand is a
// plain CSS transition that respects prefers-reduced-motion, and the
// vendored GSAP files stay gone.
func TestNoAnimationLibraryRidesThePage(t *testing.T) {
	for _, f := range []string{"gsap.min.js", "Flip.min.js", "MorphSVGPlugin.min.js", "gsap-LICENSE.txt"} {
		if _, err := os.Stat(filepath.Join("assets", "vendor", f)); !os.IsNotExist(err) {
			t.Errorf("vendored GSAP file is back: %s", f)
		}
	}
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := string(page)
	for _, banned := range []string{
		"window.gsap", "MorphSVG", "data-flip", "flipList",
		`src="vendor/gsap.min.js"`, `src="vendor/Flip.min.js"`,
	} {
		if strings.Contains(markup, banned) {
			t.Errorf("GSAP wiring is back: %q", banned)
		}
	}
	for _, want := range []string{
		".group-detail {",
		"@keyframes group-detail-in",
		"prefers-reduced-motion: reduce",
		"data-chevron={open ? \"open\" : \"closed\"}",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("group expand lost its CSS transition: %q", want)
		}
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "miniapp-assets.sh"))
	if err != nil {
		t.Fatalf("read asset script: %v", err)
	}
	if strings.Contains(strings.ToLower(string(script)), "gsap") {
		t.Error("asset script inlines GSAP again")
	}
}

// Stored Secrets rows carry the File Browser icon pair (pencil edit, red
// trash), editing opens the centred dialog, and typed names normalize live
// to SCREAMING_SNAKE_CASE so underscores are never typed by hand.
func TestStoredSecretsIconsEditAndNormalization(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{
		"function normalizeSecretName(raw)",
		`.replace(/[^A-Z0-9]+/g, "_")`,
		"setSecretNameInput(normalizeSecretName(e.target.value))",
		"setEditSecretName(normalizeSecretName(e.target.value))",
		"Saved as ",
		"spaces become underscores for you",
		`aria-label={"Edit " + sec.name}`,
		`aria-label={"Delete " + sec.name}`,
		"openEditSecret(sec)",
		`Api.call("/api/secrets/" + encodeURIComponent(editingSecret.name), "PATCH", body)`,
		"Leave blank to keep current",
		"secret-edit",
		".secret-edit .input-clean",
		"secret-sheet-backdrop",
		"sheet-handle",
		"sheet-save",
		"sheet-down",
		"closeEditSecret",
		"editingSecretClosing",
		"font-family: var(--sf); font-size: 15px",
		`aria-label={"Edit secret " + editingSecret.name}`,
		// The sheet is fixed to the viewport, flush with its edges and
		// above the nav dock (z-index 260): backdrop 320, no padding,
		// anchored to the bottom edge.
		"z-index: 320",
		".secret-sheet-backdrop {\n      align-items: flex-end; padding: 0;",
		// Length already carries its unit ("51 chars") from the API.
		"{editingSecret.name} · {editingSecret.length} · value never shown",
		// Zero secrets hides the whole Stored Secrets section, heading,
		// empty card, and pager; the AES hero with Add secret stays.
		"{secrets.length > 0 && (",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("stored secrets card lost %q", want)
		}
	}
	// A retained animation fill on .board keeps a transform alive and
	// traps fixed sheets inside the padded shell instead of the viewport.
	if strings.Contains(markup, "animation: fadeSlideUp 0.36s cubic-bezier(0.22, 1, 0.36, 1) both") {
		t.Error("board animation fill both traps fixed sheets inside the shell padding")
	}
	// The sheet opens calm: no autofocus on the Name input, so the
	// keyboard only rises when the user taps a field.
	if i := strings.Index(markup, "value={editSecretName}"); i < 0 || strings.Contains(markup[i:i+300], "autoFocus") {
		t.Error("secret edit sheet autofocuses Name and pops the keyboard on open")
	}
	if strings.Contains(markup, "{editingSecret.length} chars") {
		t.Error("sheet subtitle duplicates the chars unit the API already sends")
	}
	if strings.Contains(markup, "OAUTH / KEY") {
		t.Error("Subscription Auth States heading carries the dead OAUTH / KEY meta again")
	}
	// The pencil and trash paths appear for both File Browser rows and
	// secret rows, same 14px stroke icons.
	for _, path := range []string{
		"M17 3a2.8 2.8 0 1 1 4 4L7.5 20.5 2 22l1.5-5.5z",
		"M3 6h18M8 6V4h8v2m-9 0 1 14h8l1-14",
	} {
		if strings.Count(markup, path) < 2 {
			t.Errorf("icon path %q is not shared by file and secret rows", path)
		}
	}
	if strings.Contains(markup, "setConfirmDeleteSecret(sec.name)}\n                          >\n                            Delete") {
		t.Error("stored secrets rows carry the Delete text button again")
	}
}

// Empty orphans hide like Stored Secrets: Configured Profiles and
// Subscription Auth States drop heading, list, and pager at zero.
func TestEmptyOrphanSectionsHide(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{
		"{providerProfiles.length > 0 && (",
		"{subscriptions.length > 0 && (",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("empty orphan guard lost %q", want)
		}
	}
}

// The Activity board leads with usage stat cards and a daily Cost/Tokens
// bar chart bucketed from the per-run points, requests included.
func TestDailyUsageBoard(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{
		"function DailyUsageChart",
		"Daily Cost",
		"Daily Tokens",
		"usage-stat-label\">Cost",
		"usage-stat-label\">Requests",
		"usage-stat-label\">Tokens",
		"d.requests += p.req || 0",
		"No usage recorded in this range yet.",
		// Polish pins: opaque card surface over the aurora, accent bars,
		// readout defaults to the latest nonzero day.
		".usage-stat { background: #FFFFFF;",
		"usage-readout",
		"days[i].tokens > 0 || days[i].cost > 0",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("daily usage board lost %q", want)
		}
	}
}

// The first board no longer carries the legacy Token Consumption chart;
// the Activity usage board replaced it. Token Spend and Cache Hit Rate
// stay, and the usage board carries no priced-runs note or plus marker.
func TestLegacyTokenConsumptionRemoved(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{
		"Token Consumption",
		"TokenConsumptionChart",
		"token-chart-card",
		"tokenTimeframe",
		"Cost covers priced runs only",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("legacy token consumption left %q behind", gone)
		}
	}
	for _, want := range []string{
		"Token Spend",
		"Cache Hit Rate",
		"tokenSpend.spend",
		"tokenSpend.hitRate",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("stats column lost %q", want)
		}
	}
}

// System metrics cards on the Activity board: CPU sparkline, memory bar,
// battery only when hardware exists, network rates with uptime. The whole
// section hides when the host exposes nothing, and polling runs only
// while the board is open.
func TestSystemMetricsCards(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{
		"function SystemCards",
		"CPU Load",
		"sys-spark",
		"Memory",
		"free</div>",
		"{batt && (",
		"Plugged In",
		`system.scope === "cgroup"`,
		"sys-pill scope",
		"Network & Uptime",
		"↓ Down",
		"↑ Up",
		"Storage",
		"sys-card wide",
		"if (!system || !system.available) return null;",
		`Api.call("/api/system")`,
		"setInterval(pollSystem, 2500)",
		"<SystemCards system={systemMetrics} cpuHistory={cpuHistory} />",
		".sys-card { background: #FFFFFF;",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("system metrics cards lost %q", want)
		}
	}
	for _, banned := range []string{"data volume", "io capped", "store.source", "store.io_limited"} {
		if strings.Contains(markup, banned) {
			t.Errorf("storage subline tag %q should not render", banned)
		}
	}
}

// Provider and subscription configuration lives in bottom sheets with the
// stored-secret design, and neither sheet autofocuses: the keyboard rises
// only when the user taps a field.
func TestProviderAndSubscriptionSheets(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{
		"openProfileSheet(null)",
		"openProfileSheet(prof)",
		"openSubSheet(sub)",
		`aria-label={profileSheet.mode === "edit" ? "Edit provider profile" : "Add provider profile"}`,
		"Moving to a new endpoint host requires re-entering the key.",
		"Confirm remove",
		"/api/subscriptions/",
		"Open sign-in page",
		"sheet-code",
		"Sign out",
		"Use free tier",
		// The subscription sheet carries its own model picker: a
		// signed-in provider with no configured model picks one there
		// and switches in the same tap.
		"subModelOpen",
		"body.flow.needs_model",
		"subFlow.needs_model",
		`subAction("model", m)`,
		"subFlow.models",
		"Live models from this provider. Picking one switches to it.",
		"No live list from this provider. Type a model name to use it.",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("config sheets lost %q", want)
		}
	}
	for _, gone := range []string{"addingProfile", "Manage from Telegram", "Connect from Telegram", "Pick a model in the Mini App"} {
		if strings.Contains(markup, gone) {
			t.Errorf("old provider surface %q is back", gone)
		}
	}
	// No autofocus inside either sheet block.
	for _, marker := range []string{"{profileSheet && (", "{subSheet && ("} {
		i := strings.Index(markup, marker)
		if i < 0 {
			t.Fatalf("sheet block %q missing", marker)
		}
		end := i + 9000
		if end > len(markup) {
			end = len(markup)
		}
		if strings.Contains(markup[i:end], "autoFocus") {
			t.Errorf("sheet %q autofocuses and pops the keyboard on open", marker)
		}
	}
}

// The Metrics & rhythm card was removed from the dashboard at the
// owner's direction: no heading, no orphan box, no UI calls to the
// metrics or rhythm APIs. The backend APIs stay; only the card goes.
func TestSpeedAndDevModeSwapped(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	// Speed lives in the Status card where the Dev Mode row used to
	// be: after the Status heading, before Reasoning Effort. It is a
	// plain status row aligned with context above and Version below:
	// icon, title, subline in h-left, value right in h-right where
	// the toggles sit. No centered hero number inside the row list.
	status := strings.Index(markup, `<h2 className="t-sec">Status</h2>`)
	speed := strings.Index(markup, `className="h-row speed-row"`)
	version := strings.Index(markup, `<div className="t-row">Version {botStatus.version}</div>`)
	reasoning := strings.Index(markup, `<h2 className="t-sec">Reasoning Effort</h2>`)
	if status < 0 || speed < status || version < speed || reasoning < version {
		t.Error("Status order is not context, Speed, Version")
	}
	// Version row is text only: no toggle, no update-check control.
	if strings.Contains(markup, "toggleUpdateCheck") || strings.Contains(markup, "Toggle update check") {
		t.Error("Version row still carries the update check toggle")
	}
	row := markup[speed:]
	if end := strings.Index(row, "</div>\n                </div>"); end > 0 {
		row = row[:end]
	}
	for _, want := range []string{
		`<div className="h-left">`,
		`className="status-icon done"`,
		`<div className="t-row">Speed</div>`,
		`<div className="t-body">{fmtRate(activityTps.rate)} tokens per second</div>`,
	} {
		if !strings.Contains(row, want) {
			t.Errorf("speed row lost aligned piece %q", want)
		}
	}
	for _, gone := range []string{"speed-centered", "t-hero", "hero-unit", "TOKENS/S", "speed-value", "speed-unit", "h-right", "tok/s"} {
		if strings.Contains(row, gone) {
			t.Errorf("speed row still carries hero piece %q", gone)
		}
	}
	// No right-side value: the rate lives in the subheading.
	for _, gone := range []string{".speed-value", ".speed-unit", "11.25px"} {
		if strings.Contains(markup, gone) {
			t.Errorf("speed right-value CSS survived %q", gone)
		}
	}
	if strings.Contains(markup, ".speed-centered") || strings.Contains(markup, ".speed-row { justify-content: center; }") {
		t.Error("centered speed CSS survived the alignment fix")
	}
	// Dev Mode took the standalone card on Activity, between Agent
	// Split and Top Models, toggle behavior intact.
	split := strings.Index(markup, `<h2 className="t-sec">Agent Split</h2>`)
	dev := strings.Index(markup, `<h2 className="t-sec">Dev Mode</h2>`)
	models := strings.Index(markup, `<h2 className="t-sec">Top Models</h2>`)
	if split < 0 || dev < split || models < dev {
		t.Error("dev mode card is not in the old Speed position")
	}
	if strings.Count(markup, "onClick={toggleDevMode}") != 1 ||
		!strings.Contains(markup, "Show raw tool calls and thoughts in Telegram") {
		t.Error("dev mode toggle behavior changed in the move")
	}
	for _, gone := range []string{"Throughput", "Output tokens", "Decode time", "Timed runs", `<h2 className="t-sec">Speed</h2>`} {
		if strings.Contains(markup, gone) {
			t.Errorf("swap still renders %q", gone)
		}
	}
}

func TestStatusRowShowsContextPercentUsed(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	// Context usage lives in the Status card first row: percent as the
	// title, exact numbers as the subline, never mashed together.
	for _, want := range []string{
		`Math.round((used / total) * 100) + "% used"`,
		"context_used_tokens", "contextUsedTok",
		"fmtInt(used) + \" of \" + fmtInt(total) + \" tokens\"",
		"No context usage reported yet",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("status context row lost %q", want)
		}
	}
	// The standalone Context card is gone, heading and all.
	for _, gone := range []string{
		`<h2 className="t-sec">Context</h2>`, "% USED",
		"Compact Now", "Not compacted from here yet", "triggerManualCompaction",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("standalone context card still renders %q", gone)
		}
	}
	// Neighbours survive the removal.
	for _, want := range []string{"Saved Skills", "Reasoning Effort"} {
		if !strings.Contains(markup, want) {
			t.Errorf("neighbour %q lost with the context card", want)
		}
	}
}

func TestNamedAgentsCardRemoved(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{
		"AgentsSection",
		"No named agents yet",
		"/api/agents",
		"+ New agent",
		"agent-handoff",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("removed named Agents card left %q behind", gone)
		}
	}
	if !strings.Contains(markup, "Live Runs") {
		t.Error("Live Runs neighbour lost with the Agents card")
	}
}

func TestMetricsRhythmCardRemoved(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{
		"MetricsSection",
		"Metrics &amp; rhythm",
		"/api/metrics",
		"/api/rhythm",
		"Confirm rhythm",
		"No sourced metrics yet",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("removed Metrics & rhythm card left %q behind", gone)
		}
	}
	// Neighbour survives: Live Runs below.
	for _, want := range []string{"Live Runs"} {
		if !strings.Contains(markup, want) {
			t.Errorf("dashboard lost %q beside the removed card", want)
		}
	}
}

func TestProjectRootsCardRemoved(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{
		`<h2 className="t-sec">Project Roots</h2>`,
		"+ Add project root",
		"handleAddProjectRoot",
		"rootsPager",
		"addingRoot",
		"newRootInput",
		"projectCurrent",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("removed Project Roots card left %q behind", gone)
		}
	}
	// Neighbours survive: the mounted count hero and workspace root above,
	// Git Worktrees below.
	for _, want := range []string{"Mounted Project Roots", "Workspace Root (Env-Pinned)", "Git Worktrees"} {
		if !strings.Contains(markup, want) {
			t.Errorf("dashboard lost %q beside the removed card", want)
		}
	}
}

func TestAlwaysAllowListCardRemoved(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{
		`<h2 className="t-sec">Always-Allow List</h2>`,
		"config.AlwaysAllow",
		"Tools off this list prompt for approval",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("removed Always-Allow List card left %q behind", gone)
		}
	}
	// The Tools toggles are the control itself and survive; only the
	// hero count card above them went.
	for _, want := range []string{`<h2 className="t-sec">Tools</h2>`, "toggleAlwaysAllow"} {
		if !strings.Contains(markup, want) {
			t.Errorf("dashboard lost %q beside the removed card", want)
		}
	}
}

func TestScheduledJobCardPlainTrashNoTarget(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{"Target: {job.session}", `className="card-btn danger"`} {
		if strings.Contains(markup, gone) {
			t.Errorf("scheduled job card left %q behind", gone)
		}
	}
	for _, want := range []string{"Delete scheduled job ${job.task}", "deleteSchedule(job.id)"} {
		if !strings.Contains(markup, want) {
			t.Errorf("scheduled job card lost %q", want)
		}
	}
}

func TestChatSessionCardNoIDRunsSubline(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	if strings.Contains(markup, "{s.id} · {s.runs} runs") {
		t.Errorf("chat session card still renders the id/runs subline")
	}
	for _, want := range []string{"<h2 className=\"t-sec\">Chat session</h2>", "{s.title}", ">ACTIVE</span>", "\"SWITCH\""} {
		if !strings.Contains(markup, want) {
			t.Errorf("chat session card lost %q", want)
		}
	}
}

func TestSessionCardsPlainIconsNoDownload(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{"exportSessionBundle", "Api.download", "Export ${sess.title}"} {
		if strings.Contains(markup, gone) {
			t.Errorf("removed session download left %q behind", gone)
		}
	}
	for _, want := range []string{
		"Rename ${sess.title}",
		"Delete ${sess.title}",
		"background: transparent;",
		"border: none;",
		"width: 40px;",
		"height: 40px;",
		// Tight pair aligned under the chat icon: touching 32px boxes
		// halve the visible gap, negative margin cancels the centering
		// inset so the pencil lines up with the chat icon column.
		`className="session-icon-actions"`,
		".session-icon-actions {",
		"gap: 0;",
		"margin-left: -8.5px;",
		".session-icon-actions .icon-btn {",
		"width: 32px;",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("plain session icons lost %q", want)
		}
	}
}

func TestAddCircleButtonsReplacePlusText(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{"+ Add", "+ New schedule"} {
		if strings.Contains(markup, gone) {
			t.Errorf("miniapp still renders the %q text button", gone)
		}
	}
	for _, want := range []string{
		`className="add-circle-btn"`,
		`aria-label="Add profile"`,
		`aria-label="Add secret"`,
		"onClick={openAddSecret}",
		`"Cancel new schedule" : "New schedule"`,
		"aria-expanded={addingJob}",
		".add-circle-btn.is-open svg {",
		"onClick={() => openProfileSheet(null)}",
		".add-circle-btn {",
		"border-radius: 50%;",
		"background: var(--well);",
		"place-items: center;",
		`d="M12 5v14M5 12h14"`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("add circle buttons lost %q", want)
		}
	}
}

// The Provider Profiles and Secret Store heroes balance like Scheduled
// Jobs: number and add circle only, no subline under the circle.
func TestHeroCardsHaveNoSublineUnderAddCircle(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{
		"Active: {activeProfile.name}",
		"Names & byte lengths only",
		"provider-hero-side",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("miniapp still renders hero subline piece %q", gone)
		}
	}
}

// No input anywhere autofocuses, and a tab switch blurs whatever was
// focused: forms left open (rename, add secret, add schedule) remount
// when their tab returns, and autofocus there raised the phone
// keyboard on arrival at Home. The keyboard rises only on an
// explicit tap into a field.
func TestNoAutofocusAnywhereAndTabSwitchBlurs(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	if strings.Contains(markup, "autoFocus") {
		t.Error("miniapp autofocuses an input and pops the keyboard without a tap")
	}
	if !strings.Contains(markup, "document.activeElement.blur()") {
		t.Error("tab switch does not blur the previously focused element")
	}
	if !strings.Contains(markup, `target.tagName !== "INPUT"`) {
		t.Error("dialog close can restore focus into a text field and raise the keyboard")
	}
}

// Run Config keeps only the controls the owner uses there. The three
// numeric caps stay in backend config, untouched by the page: no
// field, no state, and no save payload key that could rewrite them.
func TestRunConfigOmitsNumericCapFields(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, gone := range []string{
		"Max Output Tokens",
		"Max Tool Result Chars",
		"Max Concurrent Tools",
		"maxOutputTokens",
		"maxToolResultChars",
		"maxConcurrentTools",
		"max_output_tokens",
		"max_tool_result_chars",
		"max_concurrent_tools",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("miniapp still carries removed Run Config piece %q", gone)
		}
	}
	for _, want := range []string{
		"Reasoning Effort",
		"Context Limit (Tokens)",
		"Agent Selector",
		"Persist Run Parameters",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("Run Config lost %q", want)
		}
	}
}

// Provider profile cards stay one line of identity plus actions:
// no model/API URL subline, Edit is the plain pencil icon, and only
// the selected provider shows a plain tick with no circle. The title
// area is the accessible activation button; pencil and model controls
// are separate. Selected pencil sits left of the tick; non-selected
// cards render no tick slot, so their pencil moves right into the
// tick's slot, vertically aligned with it. No ACTIVE pill or
// Set active button remains on the card.
func TestProviderCardPlainPencilNoModelEndpointLine(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	if strings.Contains(markup, "{prof.model} · {prof.endpoint}") {
		t.Error("provider card still renders the model and API URL line")
	}
	if strings.Index(markup, `className="icon-btn provider-edit-btn"`) > strings.Index(markup, `className="provider-selected-tick"`) {
		t.Error("provider pencil should sit left of the tick")
	}
	for _, gone := range []string{
		`className="icon-btn provider-active-tick"`,
		".provider-active-tick",
	} {
		if strings.Contains(markup, gone) {
			t.Errorf("provider card still carries removed tick control %q", gone)
		}
	}
	for _, want := range []string{
		"aria-label={`Edit ${prof.name}`}",
		`title="Edit"`,
		`className="provider-title-btn"`,
		".provider-title-btn {",
		`className="provider-selected-tick"`,
		"{isAct && (\n                            <span className=\"provider-selected-tick\" aria-hidden=\"true\">",
		`className="provider-plain-tick"`,
		".provider-plain-tick { display: block; color: var(--ink-3); }",
		"aria-pressed={isAct}",
		"`Set ${prof.name} as active provider`",
		"`${prof.name} is the active provider`",
		"pickProvider(prof.id)",
		`className="icon-btn provider-edit-btn"`,
		`className="provider-card-actions"`,
		"{!prof.subscription && (",
		"subscription: !!p.subscription",
		".provider-card-actions {",
		"align-items: center;",
		".provider-selected-tick {",
		"display: inline-flex;",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("provider card lost %q", want)
		}
	}
}

// Provider cards carry a small plain model text button (Fredoka via
// var(--sf), matching the Status sublines, no edges) opening a bottom-sheet model picker in the
// stored-secret sheet style, with search/manual entry and a model-only save.
func TestProviderCardModelTextButtonOpensPickerSheet(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	if strings.Contains(markup, "SF Pro Display") {
		t.Error("model switcher still uses SF Pro Display instead of the Status subline face")
	}
	for _, want := range []string{
		`className="model-text-btn"`,
		"Choose model for ${prof.name}",
		"{prof.model || \"Choose model\"}",
		`.model-text-btn {`,
		`font-family: var(--sf);`,
		"border: none;",
		"openModelSheet(prof)",
		`aria-label={"Choose model for " + modelSheet.name}`,
		"Search or type a model id",
		"Loading live models...",
		"Live models from this provider.",
		`Api.call("/api/providers/" + encodeURIComponent(prof.id) + "/models")`,
		"No live list from this provider. Type any model id to use it.",
		`Api.call("/api/providers/" + encodeURIComponent(modelSheet.id), "POST", { model: next })`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("model picker lost %q", want)
		}
	}
}

// Adding a secret uses the same bottom sheet as editing one; the legacy
// inline drawer form is gone.
func TestAddSecretUsesBottomSheet(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("assets", "index.html"))
	if err != nil {
		t.Fatalf("read the dashboard: %v", err)
	}
	markup := stripComments(string(page))
	for _, want := range []string{
		`aria-label="Add secret"`,
		"<div className=\"sheet-title\">Add secret</div>",
		"Sealed at rest · value never shown",
		"onSubmit={handleSaveSecret}",
		"closeAddSecret",
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("add secret sheet lost %q", want)
		}
	}
	if strings.Contains(markup, `className="drawer-form" onSubmit={handleSaveSecret}`) {
		t.Error("add secret still renders the inline drawer form")
	}
}
