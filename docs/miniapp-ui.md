# Mini App UI: element reference

Everything visual in the Telegram Mini App lives in one file,
[`miniapp/index.html`](../miniapp/index.html): markup, stylesheet and script,
with no framework and no component library. An edit is a text edit.

This document and its machine-readable companion
[`miniapp-elements.json`](miniapp-elements.json) are a map of that file so an
edit can be made precisely without running it. The JSON is generated; this prose
is the part you read first.

- Line numbers are 1-based against the file **as of the last regeneration** and
  are correct to the byte. If you edit the page, re-run
  `python3 scripts/extract-miniapp.py` before trusting them again.
- The JSON carries four things the prose does not: every CSS declaration with its
  line, the runtime elements the script builds, the two state machines, and a
  `rendered` block of measured computed styles from a real browser.

## How to regenerate

```
python3 scripts/extract-miniapp.py
```

That rewrites `docs/miniapp-elements.json` from the current
`miniapp/index.html`: the DOM tree, every CSS rule with its line and
declarations, both token blocks, and the elements and functions the script
creates at runtime. It needs only Python 3 and the file.

The `rendered` section is captured separately, from a running surface in
headless Chrome, and folded in when `MINIAPP_COMPUTED` points at that capture.

## The rules that decide any new edit

These are the constraints the current design is built on. Breaking one is a
decision, not a slip.

1. **Tokens, not literals.** Colour, spacing, radius, and motion come from the
   `:root` custom properties (lines 12-35) and their light-scheme overrides
   (38-53). A new rule that hard-codes `#1f1f1f` is wrong even when it matches
   today, because the light scheme would not follow it.
2. **The transcript is flat.** Only the user's own message has a fill
   (`.msg.user .body`, `--fill`). Assistant text, tool cards, and results have no
   background and no box. Stacked grey panels are what this design removed; do not
   reintroduce one per message.
3. **Hairlines for structure.** `--line` (a 1px rule) draws rails, node outlines,
   and top borders. Fills are reserved for the one user bubble.
4. **Accent is scarce.** `--accent` marks the live/running/active state only:
   the run node, the send icon, the focus ring. It is not decoration.
5. **Both schemes are real.** Every colour is a token so
   `prefers-color-scheme: light` needs no branch below line 53.
6. **Reduced motion is honoured.** There are two `@media (prefers-reduced-motion:
   reduce)` blocks: 425-437 for the shimmer and the running glyph, and 710-718 for everything else. A universal `*` rule does not reliably reach a `::after` pseudo-element's animation, so a pulse drawn through one has to be named explicitly. A new
   animation has to be neutralized in both or in the global one.
7. **Focus and disabled are explicit.** `:focus-visible` (58) and
   `button:disabled` (61) are global so no control misses them.
8. **The status pill and the mascot are one thing.** `state()` (1384) writes one
   `data-state` to both `#state` and `#face` from the `PHASE` map (993). Do not set
   either independently.
9. **Declaration order matters at the top of the script.** The element lookups
   (`stateEl`, `faceEl`, `promptEl`, `sendEl`, `stopEl`) and the `PHASE` map sit
   near `TOOL_WORD` because `renderShowcase()` runs during the session-list fetch,
   long before the turn machinery. A `var` read before its assignment is
   `undefined`, and `state()` would throw.

## Elements by region

Selectors are exact.

### Chrome / top bar

| Element | Selector | Line | Notes |
|---|---|---|---|
| Bar | `.bar` | 80 | Flex row of controls; no title. |
| Icon button | `.icon` | 86 | 44px (`--tap`) hit area, `aria-label` on each. |
| Mascot (run state) | `#face` | 136 | 26px rounded box, `overflow:hidden`, holds `/mascot.svg`. |
| Status pill | `#state` | 110 | `role="status"`, `aria-live="polite"`. `::before` is the dot. `:empty` hides it. |
| Connection dot | `.live` | 149 | Text `connecting` / `live` / `reconnecting`; `.on` fills the dot. |

### Session list and scrim

| Element | Selector | Line | Notes |
|---|---|---|---|
| Drawer | `#list` | 156 | `data-open="true|false"`; slides in. |
| Scrim | `#scrim` | 174 | Shown only with the drawer open. |
| Session button | `#list button` | 180 | `[aria-current="true"]` is the open session. |
| Title / meta | `#list .title` / `.meta` | 188/189 | |

### Transcript

| Element | Selector | Line | Notes |
|---|---|---|---|
| Scroll container | `#open` | 192 | Direct children rise in (`#open > *`, 666). |
| Empty state | `.empty-center` | 210 | Hidden once a `.msg` or `h2` exists (`:has`, 201). |
| Idle dashes | `.idle-mark i` | 217 | Three `<i>`; the 2nd is offset. |
| Assistant message | `.msg` / `.msg .body` | 230 | No fill. Markdown-rendered. |
| **User message** | `.msg.user .body` | 238 | The only fill (`--fill`); radius `min(50%, calc(var(--s) * 12))`. |
| Session heading | `#open h2` | — | Fades in. |
| Stats row | `#stats` | 221 | `.k` label / `.v` value. |

The spacing rules between a step and the text that follows it are 253-275
(`.tool + .msg`, `.tool + .ask`, `.msg .body + .tool` and friends). They are
margin-only; no element is introduced by them.

### Tool call (a "step") — collapsible

Built by `toolCard()` (1110) so replay and live events are identical. Output is
collapsed by default and opened by `toggleTool()` (1025).

| Part | Selector | Line | Notes |
|---|---|---|---|
| Card | `.tool` | 249 | `data-s="running|done|error"`, `data-open="true|false"`. |
| Node | `.tool-node` | 277 | 15px circle; masks the rail behind it. |
| Running node | `.tool[data-s="running"] .tool-node` | 286 | Becomes a `>_` glyph, `breathe` pulse. |
| Running glyph colour | `.tool[data-s="running"] .tool-node::after` | 292 | `color: var(--text)`, not a literal — the node has no fill, so white-on-white hid it in light. |
| Rail | `.tool:has(+ .tool)::after` | 306 | 1px connector to the next step. |
| Head / name / state | `.tool-head` / `.tool-name` / `.tool-state` | 347 | `::before` is the state dot. |
| Running name shimmer | `.tool[data-s="running"] .tool-name` | 322 | `background-clip: text` sweep. |
| Chevron | `.tool-chevron` | 357 | `display:block` only with `.has-out`; rotates 180° when open. |
| Output | `.tool-out` | 364 | `pre`, `textContent` only, top hairline, `max-height: 22em`. |
| Collapsing / expanding | `.tool-out.collapsing` / `.expanding` | 365 | Holds `display:block !important` during the height animation. |
| Inline error | `.tool-line` | 380 | |

`.tool.has-out .tool-head` (306-309) makes the head a real control: `role`,
`tabindex`, `aria-expanded` and a `title` are set in `setToolOut()` (1159), and
`toolCard()` wires click plus Enter/Space.

### Thinking

| Element | Selector | Line | Notes |
|---|---|---|---|
| Indicator | `.thinking` | 384 | |
| Shimmer text | `.thinking-text` / `.thinking span` | 390 | Sweep across the label. Built by `thinkingShow()` (1534). |

The three `<i>` dots are still styled but `.thinking i { display: none }` (376) —
the indicator is the shimmer text, not dots.

### Ask / permission card

| Element | Selector | Line | Notes |
|---|---|---|---|
| Card | `.ask` | 643 | Amber left edge only. |
| Row / buttons | `.ask-row` / `.ask-btn` | 650 | Buttons render runtime choices. |

### Markdown bodies

`.msg .body` is filled by `md()`. Its element classes: headings `.mh1`-`.mh4`,
quote `.mq`, rule `.mhr`, plus `a`, `code`, `pre`, `ul/ol/li`,
`table/th/td` (411-449). These are produced as HTML strings and injected via
`innerHTML`; tool results are never parsed, always `textContent`.

### Composer and scroll-to-bottom

| Element | Selector | Line | Notes |
|---|---|---|---|
| Wrapper | `#composer-wrap` | 472 | Positions the scroll button above the bar. |
| Scroll button | `#scroll-bottom` | 477 | `data-visible="true|false"`; 32px pill, eases the scroll in `scrollToLatest()` (1446). |
| Bar | `#composer` | 516 | Hairline border, pill radius. |
| Input | `#prompt` | 524 | `textarea rows=1`, auto-grows. |
| Send | `#send` | 530 | Disabled when empty or a run is in flight (`syncSend()`, 1372). |
| Stop | `#stop` | 539 | Shown only while running. |

`updateScrollBtn()` (1439) decides visibility: it shows only when the transcript
is scrollable by more than 40px **and** the reader is not already at the bottom,
so it never appears over a conversation that fits.

### Settings panel

| Element | Selector | Line | Notes |
|---|---|---|---|
| Panel | `#panel` | 552 | Takes the screen rather than floating. |
| Head | `.panel-head` | 561 | Holds the title and the top close button. |
| Top close | `#panel-close-top` | 732 (markup) | Also closes on Escape. |
| Primary button | `.ask-btn.primary` | 611 | Accent-filled Save. |
| Field row | `.field` | 570 | `input[type=text]` and `[type=password]` at 550. |
| Toggle | `.switch` / `.switch-track` | 594 | `auto_compaction`; the checkbox is visually hidden. |
| Status message | `#panel-msg` | 615 | Auto-clears after 3.5s. |
| Secret list | `#secret-list` | 624 | Delete button rules at 612-617. |

## The two state machines

Both are attribute-driven so CSS owns the appearance.

**Run state.** `state(text)` (1362) looks `text` up in `PHASE` (993) and writes
the result to both `#state` and `#face` as `data-state`. Any unmapped non-empty
string is a failure (`error`) — so a label that is not a `PHASE` key paints the
error mascot. Vocabulary: `idle`, `thinking`, `working`, `asking`, `done`,
`error`. Mascot poses per state are at 143-147; pill colours at 122-126.

**Tool state.** `setToolState(card, status)` (1125) folds the server status into
one of three `data-s` values — `running`, `done`, `error` — and writes a human
word from `TOOL_WORD` (978: `pending→waiting`, `running→running`,
`completed→done`, `canceled→cancelled`, `cancel_requested→stopping`). Node and
label colours are at 286-303 and 337-340.

The server's own `OperationStatus` vocabulary is broader than what CSS renders;
`setToolState` is the single place that folds it, so it is the only thing to
change if a new status appears.

## The showcase fallback

`renderShowcase()` (1250) builds a hardcoded transcript and is called when there
are no sessions, when `/api/sessions` fails, and when the page is opened without
`initData`. It exists so the surface can be exercised without a server.

**It is also a masking risk.** Any of those three conditions renders a
fabricated conversation — fake tool output, fake permission buttons — instead of
an error, so a broken or unauthorised surface looks like data. If that trade is
not wanted, the three `renderShowcase()` call sites (1304, 1313, 1316, 1319) are
the only places to change.

## Motion

| Keyframe | Line | Used by |
|---|---|---|
| `textShimmer` | 417 | Running tool name, thinking text. |
| `rise` | 674 | Entrance for `#open > *` and the panel body. |
| `fadeIn` | 678 | Headings, stats, the panel. |
| `breathe` | 679 | Status dot, live dot, idle dash, `>_` glyph. |
| `bob` | 683 | Mascot. |

Transitions are declared inline on the elements that need them (e.g. `.icon` at
86, `.tool-out` at 353, `#scroll-bottom` at 455).

Two reduced-motion blocks: 425-437 stops the shimmer and the `>_` glyph and
restores `-webkit-text-fill-color`, and 710-718 kills every transition and
animation. The glyph is named explicitly rather than left to the universal
selector in the second block, because that selector does not reach a
`::after` pseudo-element's animation — measured, not assumed.

### Feature-query guard

Both shimmer gradients (`@supports (color: color-mix(...))`) are opt-in. They
also set `-webkit-text-fill-color: transparent`, which hides text outright if
the gradient is dropped as invalid, so a client without `color-mix` gets plain
`var(--text)` instead of no text at all.

## Precise edit recipes

Exact anchors for the edits most likely to be wanted.

**Change the user's bubble shape or fill.** Only `.msg.user .body` (238).
`background` is `--fill`; `border-radius` is `min(50%, calc(var(--s) * 12))`.
Raising the `* 12` raises the ceiling; the `50%` keeps one-line bubbles pill.

**Change a colour anywhere.** Edit the token in `:root` (12-35) and, if it should
differ in light, in the light block (38-53). Never a raw value in a rule.

**Change the mascot size or corner.** `#face` (136): `width/height`,
`border-radius` (currently 7px), `overflow:hidden`.

**Change the status pill or its dot.** `#state` (110) and `#state::before` (118);
per-state colours 122-126.

**Change the thinking indicator.** `.thinking-text` (390) and `@keyframes
textShimmer` (399). Both are neutralized again at 407-414.

**Change the tool rail.** `.tool:has(+ .tool)::after` (302); the node that masks
it is `.tool-node` (277). The running node is a different shape at 286, so the
rail and the `>_` glyph do not share a centre — check both if you move either.

**Change the collapse animation.** `toggleTool()` (1025) drives it; the timing
constants are the `270` values and `.tool-out`'s transition at 353.

**Add a new message role.** Add a class in `renderSession()` (1206) and give it a
rule. Keep the no-fill rule unless it is the user's own message.

**Change send/stop enable logic.** `syncSend()` (1394) and `streaming(on)` (1376).

## What this file does not cover

- The Go side that serves these assets: `internal/miniapp/server.go`
  (`resolveAsset`, 501; `handleAsset`, 468).
- The TUI mascot state machine the header mirrors: `internal/tui/mascot.go`.
- The runtime message/status vocabulary: `internal/telegram/agent-bridge.go` and
  `harness/sessionstore/store.go`.