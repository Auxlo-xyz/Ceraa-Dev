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

If you are here to make one specific change: read "The rules that decide any new
edit" (what you must not break), find the element in "Elements by region", then
use "Precise edit recipes". "Failure modes already paid for" is the list of
things that shipped broken here, and "Verifying a change" is how each was caught.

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

## Runtime contract

What the page talks to, and what arrives. None of this is visible in the markup,
and guessing at it is how a UI change ends up wired to an event that never fires.

Authentication: Telegram puts the credential in the URL fragment, which a browser
never sends, so the shell (`GET /{$}`) is the one route reachable without one.
Every other call carries `Authorization: tma <initData>`. `/events` is the
exception — an `EventSource` cannot set a header, so it takes `?initData=`.

Routes (`internal/miniapp/server.go`):

| Route | Used for |
|---|---|
| `GET /{$}` | The shell. Unauthenticated by necessity. |
| `GET /api/sessions` | The session list; empty result falls back to the showcase. |
| `GET /api/sessions/{id}` | One session's transcript and stats. |
| `POST /prompt` | Start a run. `409` means one is already going. |
| `POST /api/sessions/{id}/cancel` | Stop. `409` means it already finished, which is the outcome the button wanted. |
| `POST /api/permission`, `POST /api/answer` | Answer a card. |
| `GET`/`POST /api/settings` | Settings read and write. |
| `GET /api/secrets`, `PUT`/`DELETE /api/secrets/{name}` | Stored secrets. |
| `GET /events` | Server-sent events. Falls back to `/api/events?wait=20000` polling if no `hello` arrives in 2.5s. |

Event payloads, as published in `internal/telegram/agent-bridge.go`:

| Event | Data |
|---|---|
| `permission` | `tool`, `args`, `request_id` |
| `question` | `request_id`, `header`, `question`, `options`, `free_form` |
| `content` | `delta` |
| `thinking` | `delta` — the reasoning, streamed separately from content |
| `tool_start` | `call_id`, `tool`, `args` |
| `tool_end` | `call_id`, `tool`, `label`, `status`, `outcome` |
| `complete` | `text` |
| `error` | `message` |
| `stale` | — (the buffer aged out; re-read the session) |

Two contract details that constrain the UI:

- `tool_start`/`tool_end` are paired by **`call_id`, never by tool name**. Two
  consecutive calls of the same tool would otherwise both land on one card.
- `args` is in the payload and is **deliberately not rendered**. Arguments arrive
  as a `map`, so default formatting emits `map[...]` and a `content` field would
  dump a whole file into the chat. This is a project-wide rule, not a UI one.

Tool status is folded to exactly three values by `setToolState()`. The store's
full vocabulary (`harness/sessionstore/store.go`) is `pending`, `running`,
`completed`, `failed`, `canceled`, `unknown`, `cancel_requested`,
`canceled_unknown`; anything matching `/pend|run/` becomes `running`,
`/fail|error|cancel/` becomes `error`, everything else `done`. That fold is the
only place to change if a new status appears.

## Verifying a change

**A fix you cannot observe is not a fix.** Every bug in this file's history was
invisible to reading the code and obvious the moment it was rendered. Three
techniques did the finding; all of them are cheap.

1. **Computed style is not what is drawn.** `getComputedStyle` reports the
   *specified* background colour even when the element is mid-animation and the
   composited pixel is a blend of it. Measure `getBoundingClientRect()` *after*
   the animation settles, or the reading is a lie.
2. **Sample the pixels.** For anything about colour, contrast or visibility,
   screenshot and count the pixels that differ from the background. The `>_`
   glyph was `color: #fff` on a white page; the computed style read
   `rgb(255,255,255)` as designed and the rendered region was 400/400 pure white
   — nothing drawn at all. Only the pixel count showed it.
3. **Emulate both schemes and reduced motion, then look.** `Emulation
   .setEmulatedMedia` over CDP takes `prefers-color-scheme` and
   `prefers-reduced-motion`. Reading a state transition needs a wait of one
   transition length (~450ms here); reading sooner returns the *previous* value,
   which is how three states can look identical.

Checks worth running before committing a UI change:

```
python3 scripts/extract-miniapp.py            # regenerate the map
PATH=/usr/local/go/bin:$PATH ./scripts/build.sh   # ships index.html + mascot.svg
PATH=/usr/local/go/bin:$PATH go test ./...
```

Two tests fail on a machine where the bot is already running, because they want
port 8787: `TestStartTunnelReportsWhyThereIsNoClient` and
`TestStartTunnelRefusesAfterTheSurfaceIsClosed`. They are not yours.

`index.html` is served from disk, so a markup or CSS edit is live with no
restart. A Go edit needs the build *and* a restart.

## Failure modes already paid for

Each of these shipped once and was caught by rendering rather than reading.

- **A value read before it is assigned.** `var` hoists the name, not the
  assignment. `renderShowcase()` runs from the session-list fetch, far above
  where `stateEl` and `PHASE` were declared, so `state()` threw on every load
  that took the showcase path. Anything the top-level bootstrap can reach has to
  be declared with the other lookups, near the top.
- **A raw colour where a token belongs.** `color: #fff` on a node with no fill is
  white-on-white in the light scheme. The rule is rule 1 above and it is not
  stylistic: a literal is invisible in one scheme.
- **`-webkit-text-fill-color: transparent` outside a feature query.** Paired with
  a gradient that older clients drop as invalid, this is not a degraded effect —
  it is no text at all. The shimmer gradients are inside
  `@supports (color: color-mix(...))` for exactly this reason.
- **A universal selector does not reach a pseudo-element's animation.** The
  `* { animation: none !important }` in the reduced-motion block left the `>_`
  glyph pulsing, because the pulse is drawn through `::after`. It is named
  explicitly instead.
- **Reading a transition without waiting.** Six samples of the rendered glyph
  showed a spread of 13 with reduced motion on, and 0 after the fix. If a value
  looks identical across states, suspect you read it too early.
- **Copying a file by hand.** The hamburger icon's path acquired a duplicated
  segment in transcription (`M4 12h16` twice). Diff before shipping a paste.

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
8. **The status pill and the mascot are one thing.** `state()` (1458) writes one
   `data-state` to both `#state` and `#face` from the `PHASE` map (993). Do not set
   either independently.
9. **Declaration order matters at the top of the script.** The element lookups
   (`stateEl`, `faceEl`, `promptEl`, `sendEl`, `stopEl`) and the `PHASE` map sit
   near `TOOL_WORD` because `renderShowcase()` runs during the session-list fetch,
   long before the turn machinery. A `var` read before its assignment is
   `undefined`, and `state()` would throw.

## Design intent

The look came out of a deliberate removal, and an edit that puts any of it back
is fighting the original decision rather than improving on it.

The transcript used to read as **grey panels stacked on grey**: every message
and every tool result carried its own fill and border. That is what a run looks
like when every block is emphasised equally, which is to say not emphasised at
all. The rules here follow from removing it:

- **The assistant's reply is the thing the screen is for**, so it gets nothing —
  no fill, no frame, no caption. Only your own message is marked, because "you
  said this" is the one distinction a reader has to be able to make at a glance.
- **Structure is a hairline, not a surface.** A tool call is a *step*: one dot,
  one 1px rail to the next step, one rule above its output. The rail is drawn by
  the step that is followed by another, so it stops where the sequence stops
  instead of trailing into the reply.
- **Accent is scarce on purpose.** `--accent` means "this is live or running".
  Spending it on decoration spends the reader's ability to detect a run.
- **The mascot is the run state, not an ornament.** It is a pure function of the
  same phase the pill reports, written from one assignment, so the two cannot
  disagree. This mirrors `internal/tui/mascot.go`, where a run is a state machine
  and the mascot is a function of it.
- **The mascot's own black square is deliberate.** It equals `--bg` in dark and
  reads as a logo badge in light, so one file serves both themes with no second
  copy.
- **Motion is a confirmation, not a performance.** Everything is under a second,
  the breathing is used where it marks a state change, and the parts that carried
  no information were deleted rather than given an effect. The `bob` keyframe is
  shared by the mascot and the waiting indicator precisely so a reader learns to
  read that shape as "working" instead of as decoration.

## What is built, and what is deliberately not

State as of this writing, so the next reader does not mistake a decision for an
oversight.

- **Collapsible tool steps.** Collapsed by default; chevron, `role="button"`,
  `tabindex`, `aria-expanded`, click and Enter/Space, animated height.
- **Collapsible thought block.** Reasoning streamed as its own event, shown above
  the reply, same anatomy as a tool step. Streaming only — see below.
- **Running state.** `>_` glyph while a step runs, shimmer across the running
  name and the waiting label, both neutralized under reduced motion and behind a
  feature query.
- **Scroll-to-bottom button** in `#composer-wrap`, shown only when the transcript
  scrolls and the reader is not already at the bottom.
- **Settings**: top close button, accent-filled Save, a switch for
  `auto_compaction`, password inputs for secret values, delete on stored secrets.
- **Markdown** for assistant messages: headings, lists, quotes, rules, tables,
  code fences, inline emphasis, links restricted to `http(s)`.

Deliberately not done:

- **Reasoning is not persisted.** `sessionstore.Message` keeps `Reasoning` and
  `detailOf` counts it in the token estimate, but `sessionMsg` omits it, so a
  re-opened session shows the reply without its thought block. Adding
  `Reasoning string \`json:"reasoning,omitempty"\`` to that struct and rendering
  it in `renderSession` would close this; it is a Go change and it grows every
  transcript payload.
- **`renderShowcase()` masks failures.** It is the fallback for a *failed* session
  fetch as well as for an empty list, so an unreachable surface shows a
  fabricated conversation rather than an error. The four call sites are named in
  the section above if that trade should change.
- **Tool arguments are never rendered**, by project rule.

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

Built by `toolCard()` (1174) so replay and live events are identical. Output is
collapsed by default and opened by `toggleTool()` (1059).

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
| Collapsing / expanding | `.tool-out.collapsing` / `.expanding` | 376 | Holds `display:block !important` during the height animation. |
| Inline error | `.tool-line` | 380 | |

`.tool.has-out .tool-head` (311-315) makes the head a real control: `role`,
`tabindex`, `aria-expanded` and a `title` are set in `setToolOut()` (1224), and
`toolCard()` wires click plus Enter/Space.

### Thought block — the reasoning above a streamed reply

A tool card in everything but meaning: same node, same chevron, same collapsible
body, so a reader who has learned to open a step already knows how to open the
thinking. It is built once per turn by `thoughtCard()` (1195) and sits above the
`.body` it belongs to.

| Part | Selector | Line | Notes |
|---|---|---|---|
| Block | `.thought` | 386 | `data-open`, `has-out`; same padding-left as a step. |
| Head | `.thought-head` | 399 | Click + Enter/Space, via `wireHead()` (1161). |
| Name | `.thought-name` | 400 | Reads "thought"; muted mono, like a step name. |
| State | `.thought-state` | 405 | Right-hand label. |
| Body | `.thought .tool-out` | 410 | Body font rather than mono: reasoning is prose. |

`thoughtShow(delta)` (1624) accumulates each reasoning delta and, on the first
one, replaces the shimmer label with the block. `setToolOut()` (1224) carries
the reader's open/closed choice across updates and keeps the ARIA correct.

The reasoning arrives as its own `thinking` event carrying `{"delta": ...}`
(`internal/telegram/agent-bridge.go:231`, fed by `runner.go:653`). If the provider
sends no reasoning the block never appears and the shimmer label stands — which
is the point of gating on a non-empty delta.

**A thought block is not persisted.** The store keeps `Reasoning` on each
message and the server already counts it toward token estimates
(`server.go:639`), but `sessionMsg` (`server.go:598`) deliberately omits it, so
re-opening a session shows the reply without its reasoning. Streaming only. See
the note under "What this file does not cover".

### Thinking

| Element | Selector | Line | Notes |
|---|---|---|---|
| Indicator | `.thinking` | 418 | |
| Shimmer text | `.thinking-text` / `.thinking span` | 424 | Sweep across the label. Built by `thinkingShow()` (1608). |

The three `<i>` dots are still styled but `.thinking i { display: none }` (376) —
the indicator is the shimmer text, not dots.

### Ask / permission card

| Element | Selector | Line | Notes |
|---|---|---|---|
| Card | `.ask` | 677 | Amber left edge only. |
| Row / buttons | `.ask-row` / `.ask-btn` | 684 | Buttons render runtime choices. |

### Markdown bodies

`.msg .body` is filled by `md()`. Its element classes: headings `.mh1`-`.mh4`,
quote `.mq`, rule `.mhr`, plus `a`, `code`, `pre`, `ul/ol/li`,
`table/th/td` (411-449). These are produced as HTML strings and injected via
`innerHTML`; tool results are never parsed, always `textContent`.

### Composer and scroll-to-bottom

| Element | Selector | Line | Notes |
|---|---|---|---|
| Wrapper | `#composer-wrap` | 506 | Positions the scroll button above the bar. |
| Scroll button | `#scroll-bottom` | 511 | `data-visible="true|false"`; 32px pill, eases the scroll in `scrollToLatest()` (1520). |
| Bar | `#composer` | 550 | Hairline border, pill radius. |
| Input | `#prompt` | 558 | `textarea rows=1`, auto-grows. |
| Send | `#send` | 564 | Disabled when empty or a run is in flight (`syncSend()`, 1372). |
| Stop | `#stop` | 573 | Shown only while running. |

`updateScrollBtn()` (1513) decides visibility: it shows only when the transcript
is scrollable by more than 40px **and** the reader is not already at the bottom,
so it never appears over a conversation that fits.

### Settings panel

| Element | Selector | Line | Notes |
|---|---|---|---|
| Panel | `#panel` | 586 | Takes the screen rather than floating. |
| Head | `.panel-head` | 595 | Holds the title and the top close button. |
| Top close | `#panel-close-top` | 732 (markup) | Also closes on Escape. |
| Primary button | `.ask-btn.primary` | 645 | Accent-filled Save. |
| Field row | `.field` | 604 | `input[type=text]` and `[type=password]` at 550. |
| Toggle | `.switch` / `.switch-track` | 628 | `auto_compaction`; the checkbox is visually hidden. |
| Status message | `#panel-msg` | 649 | Auto-clears after 3.5s. |
| Secret list | `#secret-list` | 658 | Delete button rules at 612-617. |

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

`renderShowcase()` (1318) builds a hardcoded transcript and is called when there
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
| `textShimmer` | 451 | Running tool name, thinking text. |
| `rise` | 708 | Entrance for `#open > *` and the panel body. |
| `fadeIn` | 712 | Headings, stats, the panel. |
| `breathe` | 713 | Status dot, live dot, idle dash, `>_` glyph. |
| `bob` | 717 | Mascot. |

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

**Change the thinking indicator.** `.thinking-text` (424) and `@keyframes
textShimmer` (399). Both are neutralized again at 407-414.

**Change the tool rail.** `.tool:has(+ .tool)::after` (302); the node that masks
it is `.tool-node` (277). The running node is a different shape at 286, so the
rail and the `>_` glyph do not share a centre — check both if you move either.

**Change the collapse animation.** `toggleTool()` (1059) drives it; the timing
constants are the `270` values and `.tool-out`'s transition at 353.

**Add a new message role.** Add a class in `renderSession()` (1274) and give it a
rule. Keep the no-fill rule unless it is the user's own message.

**Change send/stop enable logic.** `syncSend()` (1468) and `streaming(on)` (1376).

## What this file does not cover

- The Go side that serves these assets: `internal/miniapp/server.go`
  (`resolveAsset`, 501; `handleAsset`, 468).
- The TUI mascot state machine the header mirrors: `internal/tui/mascot.go`.
- The runtime message/status vocabulary: `internal/telegram/agent-bridge.go` and
  `harness/sessionstore/store.go` — summarised under "Runtime contract" above,
  but those files are the authority if the two ever disagree.
- The reason reasoning is not persisted is written up under "What is built, and
  what is deliberately not"; the field to add is named there.