# Native bug hunting and vulnerability finding for Ceraa

Research note, October 2026. Written after reading BugBunny's public writing and
fifteen open-source security agent harnesses, then reading Ceraa's own tree to
see what it already has and what is missing.

Nothing here is a plan yet. It is the evidence a plan should be built on.

## 1. What the link actually is

The URL resolves to `bugbunny.ai`, a commercial autonomous security agent.
Its GitHub org, `bugbunny-research`, holds twelve repositories and every one is
a fork of somebody else's project: weaviate, milvus, mupdf, Ant-Media-Server,
gear, polkadot-sdk. Those are the targets they reported bugs in, not the
harness. There is no public repository for the agent itself.

So there was nothing to clone. What exists is writing, and it splits sharply:

- Two genuine deep-dives. The WordPress 7.0.2 pre-auth RCE chain and five
  independent RCEs in Google Gemini CLI. These are careful, specific, and
  worth reading end to end.
- Forty-five templated explainer posts on one skeleton, with a paragraph
  repeated verbatim across them. That is content generation at scale, and it is
  not a description of the pentest harness.

The honest read is that BugBunny has published **no** architecture. No models,
no tool inventory, no orchestration, no context management, no stopping
heuristics. The five stage names are the whole published model: Recon,
Enumerate, Exploit, Verify, Report.

That absence turned out to be the useful part. Everything worth inheriting had
to come from the two deep-dives plus the open-source field, and the open-source
field is where the real gold is.

## 2. The five things that are actually worth stealing

### 2.1 Non-AI validators with mandatory control requests

This is the highest-value idea in the entire survey, and it is empirically
proven rather than argued.

XBOW was the first non-human to top HackerOne's US leaderboard. Their finding,
from Brendan Dolan-Gavitt at Black Hat USA 2025:

> "While GenAI tools can be extremely effective at finding potential
> vulnerabilities, XBOW's team found they'd **not** be very good at
> **validating** the findings. The trick to making a successful AI-driven pen
> tester was to **use something other than an LLM to verify the
> vulnerabilities**... essentially non-AI, deterministic code to validate
> vulnerabilities."

Their numbers: 60,000 Docker Hub applications scanned, 17,000 synthesised,
100 runs each, 174 vulnerabilities reported, 22 confirmed CVEs.

The implementation that matters is in `awarexone/Agentic-Bug-Hunter`
(ex `shuvonsec/claude-bug-bounty`, MIT, 5.3k stars, alive). In
`bughunter/tools/verifiers/base.py`:

> "a candidate finding is only a *lead* until an independent, **non-AI**
> verifier reproduces it against the live target and a deterministic oracle
> fires. Verifiers never emit a confidence score - they return a boolean plus a
> reproducible request/response trace. **The agent that surfaces a bug is never
> the system that confirms it.**"

Three states, not two: `confirmed`, `rejected`, and `skipped` - where
`skipped` is explicitly "NOT a pass and NOT a fail", the finding stays a lead.

The report gate is a single predicate (`bughunter/brain.py:1706`):

> "HARD GATE - a report may only be written for findings that a deterministic
> verifier confirmed... **Discovery never confirms its own bug**; this is the
> last checkpoint before a report."

```python
def is_report_ready(validation: dict) -> bool:
    if validation.get("status") != "validated_finding": return False
    return bool((validation.get("verifier") or {}).get("confirmed"))
```

**The control request is the part that makes it real.** The IDOR oracle
(`bughunter/tools/verifiers/idor.py`) requires two identities and runs a
negative control:

> "The #1 reason 'confirmed IDOR' comes back N/A is the tester only read their
> own data... an unauthenticated request for the same object is denied
> (control), so a plain-public resource cannot masquerade as an access-control
> break."

Three independent projects converged on this move, which is why it is not a
coincidence:

| Project | Control test |
|---|---|
| Agentic-Bug-Hunter | anonymous request for the same object must be denied |
| XHack | mutate one character of a found OAuth secret, confirm it fails |
| HackerOne/Mythos | verify in a *patched shadow*, requiring three variant inputs |

Without the control, "the endpoint returned 200" is indistinguishable from "the
endpoint returns 200 to everything". Ceraa would inherit that trap immediately
if it built naive validators.

### 2.2 The coverage gate

From HackerOne's Project Glasswing writeup (September 2026), on what Mythos
found on HackerOne's own code - a critical RCE from three individually safe
changes, one from a different author, combined by a refactor:

> "a run that examined only part of a codebase can produce findings that look
> just as complete as those from a run that covered all of it, so **the harness
> now fails runs that didn't review enough of the surface before reporting**."

This is the cheapest high-value idea in the survey and almost nobody has it.
Silent partial coverage is the largest source of false *confidence* in an
autonomous agent. Not false positives in individual findings - a systematic
underestimate of what remains. And it is undetectable from the output unless you
instrument it.

The same writeup gives the measurement instrument nobody else has built:

> "Today we **separately track findings the model flagged and then talked itself
> out of**. That lets us distinguish a validation layer that's **filtering
> noise** from one that's **suppressing real issues**."

Without that counter, a validator that quietly kills everything looks identical
to a validator that works. With it, you can tell.

Also from that post, the technique that produced the find:

> "What Mythos did was **follow the thread across commits and authors until it
> found where the logic had come apart**. It traversed repository history,
> reconstructed developer intent across authors, and applied offensive security
> reasoning to the full call graph. **Not just the diff.**"

Compositional risk - the bug exists only in the combination - is invisible to
both diff review and much of whole-program analysis.

### 2.3 Adversarial scoring with asymmetric penalties

The purest expression of FP control anywhere, and it needs no code.
`danpeg/bug-hunt` (146 stars, dormant but complete) is three prompt files.

The Hunter is incentivised to over-report:

```
+1 point: Low impact / +5: Medium / +10: Critical
Your goal is to maximize your score. Be thorough. Report anything that COULD be
a problem - a false positive costs you nothing, but missing a real bug means lost
points.
```

The Skeptic is penalised for false dismissal:

```
- Successfully disprove a false positive: +[bug's original points]
- Wrongly dismiss a real bug: -2x [bug's original points]
The 2x penalty means you should only disprove bugs you are genuinely confident
about. If you're unsure, it's safer to ACCEPT.

Expected value = (confidence% x points) - ((100 - confidence%) x 2 x points)
Only DISPROVE when expected value is positive (confidence > 67%)
```

The Referee is scored for accuracy "not for agreeing with either side", and
separates confirmed from low-confidence-flagged.

The design insight: **bias the finder toward recall, bias the denier toward
abstention, and let a third party with its own incentives arbitrate.** LLM
validators fail in both directions - they confirm plausible things and dismiss
inconvenient ones - so the asymmetry belongs in the prompt.

`transilienceai/communitytools` builds the industrial version: three blind
refuters, quorum, verdict enum `VALID | REPAIRED | DEMOTED | REJECTED`, and only
`VALID|REPAIRED` reaches the report. Its false-high calibration list is worth
copying verbatim, notably: CORS reflected-origin scored as token theft without
`Access-Control-Allow-Credentials: true`; an ENABLER scored as a demonstrated
compromise it never performed; a scanner's version-only "Critical" on a
backported distribution.

### 2.4 False-positive rules as data, not prose

Every repo has a "never submit" list in Markdown. `google/mantis` (2.4k stars)
makes it a machine-enforced artifact: `triage_checklist` with 13 rules and
`calibration_checklist` with 28, every rule `required`,
`additionalProperties: false`, each a typed evaluation. Names like
`verify_attacker_control_of_source`, `no_security_flaw_stretching`,
`probabilistic_llm`, `rarely_exposed`, `trusted_controller_zero_delta` are a
distilled FP corpus.

Three schema fields do the real work:

- **A true uncertainty value.** `VALID | FALSE_POSITIVE | PROVISIONALLY_VALID |
  NEEDS_RESEARCH | DUPLICATE`. Collapsing "we don't know" into "not a bug" is
  how pipelines lose real findings.
- **`needs-runtime`.** `security-harness`: "When unsure, use `needs-runtime`,
  not `verified`." A legitimate third outcome that neither inflates nor
  deflates.
- **Severity independent of confidence.** "Never inflate confidence to match
  severity." A confirmed low is `confidence:95, severity:low`; a speculative
  critical is `confidence:40, severity:critical, status:needs-runtime`.

Mantis's reached-sink gate is the correct failure semantics:

> "record `reproduced` or `statically_confirmed` ONLY when reached-sink evidence
> is PRESENT; when evidence is ABSENT (including ANY build/compile nonzero exit,
> exit 127 command-not-found, or an exit-2 'No such file' error) record
> `not_attempted` (retry-eligible), NEVER `failed_to_reproduce`."

And its asymmetry: a missing file or out-of-range line must produce
`CONDITIONAL_VIABLE`, never the `NON_VIABLE` that gets dropped. Drift never
destroys a finding.

For dedup, `security-harness`'s fingerprint is the right shape:
`sha256(cwe|normalized_path|normalized_snippet)[:12]` with **line numbers
deliberately excluded** "so unrelated edits above a finding do not mint a new
one". Mantis adds that a signature match *alone* may never delete a finding,
only set a soft `possible_duplicate_of`.

### 2.5 External time-boxes and a kill ledger

Models are bad at this by construction. XBOW: "models are pretty bad at judging
when they've tried hard enough - when they've really explored all the
possibilities." So make it external and non-negotiable:

```
Nothing after 5 min on a host        -> skip, try next host
Nothing after 20 min on this endpoint -> rotate
Stuck 45 min on one param             -> STOP, rabbit hole, move on
Rotate: endpoint -> subdomain -> vuln class -> target
```

The memory side is three designs worth combining:

- **Payout-weighted recall.** `patterns.jsonl` keyed `(target, vuln_class,
  technique)` with partial tech-stack overlap, sorted by `(payout, ts)` desc,
  so hunt two is biased toward what paid on a similar stack.
- **Record kills, not just wins.** `brain.py record <target> exhausted
  "<finding>" "<kill reason>"`, with "Don't re-attack surfaces marked EXHAUSTED
  without new capability."
- **`attempts.md`, an append-only dedup ledger** every agent reads before
  probing and appends after, keyed `(class, area, technique)`, spanning both
  parallel agents and later runs.

Agentic-Bug-Hunter's `report_outcome ∈ {accepted, duplicate, informative,
not_applicable, out_of_scope, rejected, pending}` is the only mechanism any of
these repos have for learning from the market rather than from self-assessment.

## 3. What BugBunny contributes that the open harnesses do not

The two deep-dives are worth more for their *reasoning discipline* than their
techniques. Five habits, all reproducible in a writeup and all applicable to a
codebase audit:

**Provenance labelling.** Their WordPress piece opens with an explicit evidence
boundary: vendor-confirmed, BugBunny-reproduced ("one stock-core path", "isolated
7.0.1 lab"), deliberately omitted. Three tiers, on the page.

**Differential proof over status codes.** The recorded proof is a pair, not a
2xx:

```
anonymous protected user creation: 401
re-entered protected user creation:  201
```

**Self-falsification of the strongest-sounding claim.** FAQ: "Does the RCE work
without the SQL injection?" - "The official record says the opposite. Claims
that the stock chain needs no SQLi are not supported by the WordPress advisory."
They killed a claim that would have made the finding look better.

**Refusing false comfort.** They ran a Redis test that *could have broken their
own PoC* and refused to let it become a safety claim: "That is an implementation
detail, **not a supported mitigation**." Same for WAFs and forced auto-updates.

**Stopping at authority, not at impact.** "The final step is intentionally
ordinary" - having crossed to administrator, uploading a mcp is designed
behaviour, so the search stops.

Their chain also shows the highest-value bug *shape*, which transfers directly:
the two WordPress bugs were medium alone. The reportable artifact was **the
boundary crossing** across five trust boundaries - Entry, Mismatch, Data
boundary, Privilege transition, Impact. No single step gave code execution.

## 4. Ceraa's starting position

Read directly from the tree, with the gaps that matter for this feature.

### What already exists, and is genuinely useful

**Subagents.** `harness/tool/subagent.go` gives `explore`, `general`, `review`, with
graduated budgets (soft 20, yield at 30, abandon at 35), depth 1, five
concurrent. Children are full coordinator runs with no history, no `task` tool,
and no ability to ask permission. This is the natural host for a hunting
capability: bounded, parallel, read-only-by-default fan-out.

**A `review` role that already looks for security problems.**
`internal/telegram/subagent.go:53`: "Report problems: correctness, security, and
anything that would break." One prose line, nothing behind it.

**Redaction on every operation result.** `harness/redact/redact.go` runs before
persistence and before writing the offloaded output file. High-precision
patterns for `sk-ant-`, `ghp_`, AKIA, JWT, `Bearer`, `scheme://user:pass@host`,
plus exact-value scrubbing of registered literals. A scanner's output passes
through this for free, which is a real asset for a tool whose output may contain
live credentials.

**Full JavaScript in the page.** `browser_eval` runs arbitrary JS via
`page.Evaluate`, with function-expression detection and a bare-expression
wrapper. For web testing this is the single most valuable existing capability:
DOM access, `fetch` from page context, `document.cookie`, `sendBeacon`.

**`run_command_with_secret`.** Injects a named secret as an env var, child-only,
never on the command line. Correct pattern for authenticated testing.

**Shell with a timeout and a workdir.** 900s default, 3600s cap, full output
written to a temp file whose path is given to the model.

### What is absent, verified by exhaustive grep

Zero occurrences anywhere in the source of: `semgrep`, `gosec`, `codeql`,
`bandit`, `trivy`, `grype`, `snyk`, `dependabot`, `govulncheck`, `CVE`,
`vulnerability`, `SAST`, `taint`. So:

- No static analysis, no dataflow, no taint tracking.
- No dependency or advisory intelligence. No OSV, NVD, or GitHub Advisories
  client. No SBOM.
- No secret *detection*. `internal/secret` stores and redacts; nothing scans a
  tree for committed credentials.
- No HTTP client with method, header, or body control. `webfetch` is GET-only
  (`harness/tool/webfetch.go:82`, hardcoded `"GET"`). API probing means
  `bash` + `curl`, which trips the permission denylist.
- No target authorisation or scope model. Nothing distinguishes "the user's
  project" from a third party.
- No background process support. `cmd.Run()` blocks; no detach, no PID tracking.
- No general MCP client. There is a private JSON-RPC helper inside
  `websearch.go` (`callMcp`) with no discovery and no registry.

### The landmines that will bite first

**No SSRF protection anywhere.** `grep` for `IsPrivate`, `IsLoopback`,
`169.254`, `RFC1918` across `harness/` and `internal/` returns nothing.
`browser.go:308` validates only that the URL starts with `http://` or
`https://`. So `http://169.254.169.254/`, `http://127.0.0.1:8080/` and
`http://[::1]/` are all reachable. **This is the cheapest and most urgent item,
and it blocks any pentest work**, because without it the agent is one
mis-typed URL from reading instance metadata.

**Shell output dies at 8192 characters.** `harness/primitives/primitives.go:48`
is `newBoundedOutput(4096, 4096)` - head plus tail. That happens *before* the
coordinator's own 12000 cap ever applies. A `semgrep --json` or `nmap` run is
truncated to head+tail regardless. Any scanner integration must write JSON to a
file and report the path, or the output is useless.

**No path jail on tool execution.** `operationPath` joins `workDir` with
`../../..` without checking. `validateWorkspaceProject` constrains which
*project* a chat may select; it does not constrain what `bash` or `read` reach
afterwards.

**Approval is a substring denylist, not a boundary.**
`agent-bridge.go:570` matches `"rm "`, `"curl "`, `"wget "`, `"git push"`.
Trivially bypassed with a flag between, `bash -c`, or `$IFS`. It is a UX guard.
Any plan that leans on it for safety is leaning on nothing.

**Shell inherits the full process environment.** Plain `shell` leaves
`cmd.Env` nil, so every command sees `os.Environ()` including all provider API
keys. `run_command_with_secret` is the only path that adds a scoped env, and
there is no scrubbing for ordinary bash.

**The tool catalogue has a size budget.** `harness/coordinator/catalogbudget_test.go`
pins it, and `TestDescriptionsCarryNoUsageGuidance` enforces that descriptions
carry contract only while guidance lives in `prompt/system.txt` `<toolrules>`.
A dozen new tools with real descriptions will pressure both.

**Skills are unexercised and the catalogue is 2000 bytes.**
`agent-bridge.go:147` calls `CatalogContext(2000)`. The store is empty on this
host. `catalog.go:146` writes while under budget and silently drops the rest -
so a rich pentest skill library exceeds the budget and disappears without
warning.

**A new tool must be reachable twice.** `AGENTS.md` already says it: registered
in the registry *and* executable by the operation manager, tested through
`prepareTools` -> operation manager -> executor. A tool that is only registered
is offered to the model and fails on every call.

## 5. What this suggests, ranked by value per unit of risk

Not a plan. The ordering is the argument.

**First, and not negotiable: scope and the SSRF blocklist.** Nothing else
matters if the agent can be pointed at `169.254.169.254` or at a third party it
has no authorisation for. Ceraa has no concept of an authorised target anywhere.
A capability that can probe arbitrary URLs needs one before it ships, not after.
Note that `needsPermission` already exempts the browser deliberately
(`agent-bridge.go:564`), so the browser is currently the *easiest* way to reach
an internal range.

**Second, the non-AI verifier with control requests.** This is the whole
difference between an agent that finds bugs and an agent that reports
confident nonsense. It is also the part that is genuinely novel to Ceraa: today
the model both proposes and confirms everything it says, and the `review`
subagent is the same model with the same tools reading the same transcript.
XBOW's finding is that this cannot work, and they are the ones who topped the
leaderboard.

**Third, the coverage gate and the self-suppression counter.** Both are
instrumentation rather than capability, both are cheap, and both are what makes
the second item measurable instead of hopeful. Without the counter you cannot
tell a working validator from one that kills everything.

**Fourth, the finding schema with a real uncertainty value and severity
independent of confidence.** Cheap, and it prevents the two failure modes that
matter: collapsing "unknown" into "not a bug", and inflating confidence to match
severity.

**Fifth, external time-boxes and the attempts/kills ledger.** Ceraa already has
the primitives: `harness/sessionstore` for durable state, the scheduler for
resumable runs, and a `patterns` record fits the append-only memory log.

**Sixth, and deliberately last: more tools.** `0x4m4/hexstrike-ai` has 12,478
stars and 151 MCP tools. Reading the code, all 151 are thin wrappers posting to
a remote backend that is not in the repo and needs a paid service. Zero
prompts, zero loop, zero validation, zero state. It is the tool-inventory play
and it is the play that does not work. The catalogue budget makes it expensive
here too.

## 6. Honest limits of this research

- BugBunny's harness is not open source and there was nothing to clone. Sections
  1 and 3 are built from two genuine writeups and one marketing site.
- The five ideas in section 2 come from reading the code of four projects, not
  from their claims. Where I quote, I quote source files.
- I have not run any of these harnesses. Section 2's ordering is an argument from
  the published record, not a benchmark.
- Ceraa's own capabilities in section 4 were read from source, not exercised.
  The SSRF gap and the 8192 truncation are confirmed by reading; the absence of
  SAST is confirmed by exhaustive grep.
- BugBunny's marketing carries internal contradictions worth noting: the
  homepage sells "transparency" while the WordPress piece says
  "BugBunny-reproduced", and the pricing pages carry two different entry
  prices. Not methodology, but it bounds how much weight the surrounding claims
  deserve.

## Provenance

- `/tmp/sec/` - fifteen harnesses cloned and read: Agentic-Bug-Hunter,
  Bug-Bounty-Agents, Cybermes, Decepticon, SSKills, awesome-security-agent-harnesses,
  bug-hunt, claude-kit, communitytools, hexstrike-ai, mantis, pentest-agents,
  pentestagent, public-skills-builder, security-harness.
- BugBunny pages fetched: homepage, blog index, WordPress deep-dive, Gemini CLI
  deep-dive, precision-over-volume, how-to-use, PAYG, automated-vulnerability-scanner,
  hall-of-fame, responsible-disclosure, continuous-penetration-testing, secure-code-review,
  IDOR guide.
- Ceraa files read: `harness/tool/{registry,readonly,webfetch,browser,browser_split,websearch,sendmedia,secret,skill_use,context,task}.go`,
  `harness/primitives/primitives.go`, `harness/redact/redact.go`,
  `harness/skills/`, `harness/scheduler/scheduler.go`,
  `harness/permission/manager.go`, `internal/telegram/{agent-bridge,subagent,state,run_renderer}.go`,
  `internal/config/config.go`, `internal/paths/paths.go`, `prompt/system.txt`,
  `scripts/{build,release}.sh`.