# awarexone/Agentic-Bug-Hunter: what is actually in it

Distillation of `https://github.com/awarexone/Agentic-Bug-Hunter`, MIT, ~5.3k
stars, Python, last pushed 2026-10-05. Formerly `shuvonsec/claude-bug-bounty`.

Read from a clone at `/workspace/research/Agentic-Bug-Hunter` (9.3 MB). 173
Python files, 147 markdown files, 26 shell scripts. The largest are
`brain.py` (132 KB), `agent.py` (98 KB), `skills/web2-vuln-classes/SKILL.md`
(98 KB) and `skills/bug-bounty/SKILL.md` (79 KB).

This is the most valuable single repository in the field for one reason: it is
the only one where the *rejection* logic is code rather than prose.

## 1. Two verification spines, not one

The first thing worth knowing is that there are two independent, overlapping
verification systems, and they use different state vocabularies. Most readers
only find one.

**Spine A: `bughunter/tools/verifier.py`** - a re-derivation gate over an
evidence bundle, plus `tools/bench.py` which measures the gate's own
false-accept rate. Four states:

```
PROVEN         evidence bundle AND the marker is in both the original recorded
               response and a fresh re-fetch -> reportable
REFUTED        re-derivation ran, marker gone -> suppress
UNPROVEN       no bundle, or no confirmable marker -> suppress
INCONCLUSIVE   could not re-derive (unreachable, missing secret, mutating
               method did not re-fire) -> hold, don't ship
```

Its own docstring states the policy plainly:

> "Only PROVEN is reportable. 'Can't confirm' is deliberately NOT 'probably
> fine' - the burden of proof is on the finding, which is what keeps false
> accepts near zero."

**Spine B: `bughunter/tools/verifiers/`** - a package of seven per-class live
request oracles (`idor`, `auth_bypass`, `sqli`, `xss`, `oob`, `redirect`,
`sensitive_file`) over a shared `base.py`. Three states: `confirmed`,
`rejected`, `skipped`.

They are not wired to each other. `validate_core.py` uses Spine B; the report
gate in `brain.py` uses `is_report_ready` from `validate_core`. Spine A is
reachable via its own CLI and its own tests but is not in the `verifiers/`
dispatch path. Treat them as two generations of the same idea, and note that
the older one has the sharper control.

## 2. The single best artifact: `decide()`

`tools/verifier.py:114`. This is the highest-value forty lines in the entire
survey, and it is worth copying almost verbatim.

```python
def decide(has_bundle: bool, rd: Rederivation) -> Verdict:
    """Map (do we have proof?) + (what did re-derivation show?) to a reportability
    decision. Pure and total — every path returns a verdict. This is the whole
    trust policy in one readable function."""
    if not has_bundle:
        return Verdict(UNPROVEN, False, "no evidence bundle — nothing to verify")
    if not rd.attempted:
        return Verdict(INCONCLUSIVE, False, rd.detail or "re-derivation not attempted")
    if not rd.reachable:
        return Verdict(INCONCLUSIVE, False, rd.detail or "endpoint unreachable")
    if not rd.marker_available:
        return Verdict(UNPROVEN, False,
                       "no confirmation marker — cannot independently prove; add --marker")
    if not rd.marker_in_baseline:
        # The marker isn't in the ORIGINAL captured response, so its presence now
        # doesn't prove THIS bug — it could be a server banner, or attacker input
        # reflected on an error page. Refuse to mint PROVEN from an uncorroborated
        # marker. (This is the false-PROVEN guard.)
        return Verdict(UNPROVEN, False,
                       "marker not found in the original recorded response — "
                       "can't treat its presence now as proof of this finding")
    if rd.marker_present:
        return Verdict(PROVEN, True,
                       f"marker present in both the original and the fresh response ({rd.status})")
    return Verdict(REFUTED, False, f"marker absent on re-derivation ({rd.status})")
```

Three properties make this better than everything adjacent to it:

**It is pure and total.** No I/O, no globals, no clock. Every input maps to a
verdict. That is why it has twenty-odd unit tests and why it can be trusted as
the definition of the policy rather than as an implementation of it.

**`marker_in_baseline` is the false-PROVEN guard, and it is the deepest idea
here.** A naive validator fetches a fresh response, finds its canary string in
it, and declares confirmation. That proves the *server* echoes input, which is
almost always true and almost never a vulnerability. Requiring the marker to
have been present in the **original recorded response too** is what separates
"my payload executed" from "my payload was reflected".

The test names state the whole taxonomy:

```
test_marker_present_in_both_is_proven_and_reportable
test_marker_absent_from_fresh_is_refuted
test_marker_only_in_fresh_not_baseline_is_unproven_not_proven
test_marker_not_in_baseline_is_unproven_not_proven
test_no_marker_available_is_unproven_not_a_pass
test_only_proven_is_ever_reportable
test_verify_inconclusive_missing_secret
test_verify_inconclusive_unsafe_method
test_no_secret_leaks_into_record
test_record_binds_to_refetched_response
```

**`INCONCLUSIVE` is a real state, not a synonym for failure.** An endpoint that
is unreachable, a missing credential, or a mutating method that does not
re-fire all land there. That matters because it is the state a validator is most
tempted to collapse into "refuted", and collapsing it is how a validator starts
eating real findings silently.

## 3. The control-request taxonomy

The per-class verifiers in `bughunter/tools/verifiers/` each do one thing:
construct a case where the **naive** check would be fooled, and refuse to
confirm without it. This is the part that generalises to any bug class.

| Class | Naive check that fools you | The control it requires |
|---|---|---|
| `idor` | attacker got a 200 with the victim's data | **two identities AND an anonymous request for the same object must be denied** |
| `auth_bypass` | anonymous request returned 200 | a caller-supplied `success_marker` must be present AND the body must not look like a login page |
| `redirect` | `?next=` was reflected in a 3xx | the `Location` header must actually resolve to the attacker host |
| `sensitive_file` | a path returned 200 | the body must match a secret-content regex (`AKIA…`, DB URI with creds, `BEGIN PRIVATE KEY`, JWT) |
| `sqli` | a quote produced a 500 | the DB error signature must appear on the payload **and be absent on a benign value** |
| `sqli` (timing) | one slow response | `min(sleep) > max(baseline)` over repeated trials, **and** median delta over threshold |
| `xss` | the payload was reflected | a uniquely-tagged canary must **execute** in headless Chromium through dialog / hooked sink / console |
| `oob` | the payload was injected | a callback to a planted collaborator host must be **received and correlated to the marker** |

The docstrings are unusually good at naming the false positive they exist to
kill:

- `idor`: "The #1 reason 'confirmed IDOR' comes back N/A is the tester only read
  their own data."
- `auth_bypass`: "Without a `success_marker` we cannot deterministically
  distinguish 'bypass' from 'public page', so we skip rather than risk a false
  positive - **a 200 alone is never a confirmation**."
- `redirect`: "A reflected `?next=` value that never turns into a redirect is NOT
  confirmed (that is the single most common open-redirect false positive)."
- `sensitive_file`: "A 200 that returns an HTML app shell or a generic page is
  NOT confirmed - a reachable path alone is not a disclosure."
- `xss`: "Reflection is not execution."
- `sqli`: "The XBOW teardown flagged naive timing as the one real false-positive
  source (apps that naturally sleep / jittery latency). Requiring fully
  separated distributions over repeated trials is what makes this an oracle
  rather than a guess."

Note what they do **not** do: there is no LLM anywhere in this path. The
oracles are string containment, header comparison, regex over a body,
statistics over timings, and a headless browser. That is the whole point, and
`base.py` states it:

> "The verifier library is the false-positive killer: a candidate finding is
> only a *lead* until an independent, **non-AI** verifier reproduces it against
> the live target and a deterministic oracle fires. Verifiers never emit a
> confidence score - they return a boolean plus a reproducible
> request/response trace. This mirrors XBOW's discovery/validation split: **the
> agent that surfaces a bug is never the system that confirms it.**"

Two supporting pieces in `base.py` are worth stealing regardless:

- **Single-hop fetch, redirects never followed.** `_NoRedirect` returns `None`
  from `redirect_request`, so a 3xx is inspected raw rather than chased. The
  comment is explicit: "Redirects are never followed, so a target cannot 302 us
  into cloud metadata or an RFC1918 host."
- **Scope check before any socket opens.** If a `scope_checker` is supplied and
  the URL is out of scope, it returns a synthetic exchange with
  `status: None` and never dials.

And `tools/safe_http.py` is the SSRF guard that missing check depends on:
`_METADATA_HOSTS = {"169.254.169.254", "metadata.google.internal"}`, plus
`is_private or is_loopback or is_link_local or is_reserved or is_multicast`
after resolving through `socket.gethostbyname`. Its docstring names the attack
precisely - "a hostile target can 302 a scanner into cloud metadata, localhost,
or an RFC1918 address, **turning the tool into an SSRF proxy against the
operator's own network**".

That is the exact gap Ceraa has today, and this is a working implementation of
the fix.

## 4. The hard gate

`bughunter/tools/validate_core.py` runs five gates in order and is
non-interactive so a coordinator, a report gate, or CI can call it.

- **Gate A - kill signals.** Static predicates on fields the finding supplies.
  Three are implemented: `_kill_cors_no_creds` (no
  `Access-Control-Allow-Credentials: true` and no `pii_exfiltrated`),
  `_kill_nuclei_info` (version detection, not exploitation),
  `_kill_ssrf_dns_only` (DNS callback with no `internal_data`).
- **Gate B - chain required.** Seven classes are not killed when they lack a
  chain, they are **downgraded and held**.
- **Gate C - identity check.** Static backstop for auth classes when the
  verifier's own live request could not run.
- **Gate D - the deterministic verifier.**
- **Gate E - evidence must link.** Without a linked evidence record the status
  cannot be `validated_finding`, even when the oracle fired.

Two behaviours in here are correct and easy to get wrong:

**A hard kill short-circuits the verifier; a chain downgrade does not.**

```python
if gate_verdict == "kill":
    verifier_dict = {"confirmed": False, "skipped": True, ...}
else:
    verifier = verify_finding(finding, scope_checker=scope_checker)
```

and then:

```python
confirmed = technically_confirmed and not chain_block
```

So the technical confirmation is still recorded and still logged, but the
report is held. You keep the evidence and you lose the claim.

**Evidence and journal failures never crash the gate.**

```python
except Exception as exc:  # noqa: BLE001 - evidence must never crash the gate
    rejection_reasons.append(f"evidence linking failed: {exc}")
```

and separately `except Exception: pass` around the research-journal mirror,
with the comment "learning must never break validation". This is the right
shape: a broken auxiliary system degrades the record, it does not manufacture a
pass or crash the run.

The single predicate everything consults:

```python
def is_report_ready(validation: dict) -> bool:
    if not isinstance(validation, dict):
        return False
    if validation.get("status") != "validated_finding":
        return False
    v = validation.get("verifier") or {}
    return bool(v.get("confirmed"))
```

And the escape hatch, which is the correct sign of a default:

```bash
BBHUNT_ALLOW_UNVALIDATED_REPORT=1
```

`brain.py:1706` documents why it exists - "bypass when no validations exist yet
(legacy flows / manual review)" - and the blocked message names the exact
command to run instead. Fail-closed by default, with a deliberate override that
has to be typed.

## 5. The chain table: park, don't kill

The most conceptually interesting idea in the repository, and it appears in both
the code and the prose.

Seven classes are invalid alone and valid in combination:

```python
_CHAIN_REQUIRED = {
    "open-redirect":  "OAuth redirect_uri -> auth-code/token theft (ATO)",
    "cors":            "credentialed request that exfiltrates user PII",
    "csrf":            "sensitive action (funds transfer, email/password change, delete)",
    "host-header":     "password-reset email that uses the injected host",
    "self-xss":        "CSRF that triggers it on a victim",
    "subdomain-takeover": "OAuth redirect_uri or cookie scope on the taken-over host",
    "graphql-introspection": "auth-bypass mutation or IDOR reachable via the schema",
}
```

The insight is that a low-severity primitive is not garbage - it is an
**unfinished finding**. The verdict is `downgrade`, not `kill`, and the run
keeps the technical evidence so that when a chain does appear later, the
primitive is already half-proven.

Most triage pipelines only have "report" and "discard". This one has a third
state that is where most real bugs actually live.

## 6. Memory that records failures

`bughunter/memory/` is about 2,100 lines across nine modules. Three designs
carry their weight.

**`hunt_journal.jsonl`** - append-only, `fcntl.flock` exclusive lock,
schema-validated *before* write, corrupt lines skipped on read.

**`patterns.jsonl`** - the cross-session learning store. `match()` does partial
tech-stack overlap and sorts by `(payout, ts)` descending:

```python
patterns.sort(key=lambda p: (p.get("payout", 0), p.get("ts", "")), reverse=True)
```

so the next hunt is biased toward what actually paid on a similar stack. Dedup
key is `(target, vuln_class, technique)`.

**The research event vocabulary** in `memory/schemas.py`, which is where the
learning loop closes:

```
candidate_created, finding_validating, finding_validated, finding_rejected,
false_positive_identified, report_generated, report_outcome,
technique_succeeded, technique_failed, user_corrected_agent,
contribution_opportunity
```

with `gate_verdict ∈ {pass, kill, downgrade, n/a}`,
`validation_status ∈ {validated_finding, scanner_hit}`, and
`report_outcome ∈ {accepted, duplicate, informative, not_applicable,
out_of_scope, rejected, pending}`.

`report_outcome` is the one no other project in this space has. It records what
the *market* said, which is the only external ground truth available to an agent
that will never otherwise learn whether it was right.

There is also a `memory/redaction.py` and `test_no_secret_leaks_into_record`,
which is the correct instinct: the memory store is the one place a finding's raw
evidence accumulates, so it is where a credential would end up persisted.

## 7. The prompt layer

The prose side is large and mostly conventional, but three parts are worth
lifting.

**The 7-Question Gate** (`skills/bug-bounty/SKILL.md:1384`) ends in a
three-way verdict, not pass/fail:

```
Q1: Can I exploit this RIGHT NOW with a real PoC?
    Write the exact HTTP request. If you cannot produce a working request -> KILL IT.
Q2: Does it affect a REAL user who took NO unusual actions?
Q3: Is the impact concrete (money, PII, ATO, RCE)?
    "Technically possible" is not impact.
Q4: Is this in scope per the program policy?
Q5: Did I check Hacktivity/changelog for duplicates?
Q6: Is this NOT on the "always rejected" list?
Q7: Would a triager reading this say "yes, that's a real bug"?
    Read your report as if you're a tired triager at 5pm on a Friday.
```

**The Q8 identity check** (`skills/triage-validation/SKILL.md:98`) - five
questions about which session found the finding and whether it survives, with
the distinction most tools get wrong spelled out:

> "**IDOR / BOLA**: must work with session A reading session B's data - if it
> only works with no auth, that's 'missing auth' not IDOR (different bug,
> different severity)."

**The NEVER SUBMIT list** - 26 concrete entries: missing CSP/HSTS, missing
SPF/DKIM/GMARC, GraphQL introspection alone, version disclosure without a
working CVE, tabnabbing, CSV injection with no code execution shown, CORS
wildcard without credentialed exfil, logout CSRF, self-XSS, OAuth
`client_secret` in a mobile app, SSRF DNS-callback only.

## 8. Where the repo is weaker than its own claims

Four things, because the gap between the documented method and the enforced
method is the part most likely to be inherited by accident.

**The prose gate and the code gate are not the same gate.** The markdown NEVER
SUBMIT list has **26 entries**. `validate_core.py` implements **3** kill
predicates. `_CHAIN_REQUIRED` covers 7 classes. So the "machine-enforced"
framing is accurate for the classes it covers and absent for the other twenty
odd rules, which remain advisory text the model is asked to remember. Anyone
porting this should assume the prose list is aspirational and port the three
predicates plus whatever else they actually need.

**The report gate is coarse.** `_report_gate` returns ready if **at least one**
finding under the directory is report-ready, then `write_report` is allowed to
proceed. It blocks the all-unvalidated case but does not filter the report down
to only the validated findings. The stricter promise in
`communitytools` - "only `VALID`/`REPAIRED` reach the report, there is no gaps
section and no half-confirmed findings in the deliverable" - is not implemented
here.

**It fails open when the gate cannot load.** `brain.py:1716`:

```python
try:
    from tools.validate_core import is_report_ready
except Exception:  # noqa: BLE001 - if the gate can't load, fail open loudly
    return True, ""
```

A missing import disables the gate entirely. The comment says "loudly" and the
code is silent. For a policy whose entire value is fail-closed, this is the
wrong default, and it is exactly the shape of bug that a `go vet` equivalent
would catch.

**The two spines will drift.** `tools/verifier.py` and
`tools/verifiers/` implement overlapping policy with different state
vocabularies and no shared test. The sharper control (`marker_in_baseline`)
exists only in the older one.

## 9. What to take into Ceraa, in order

1. **`decide()` almost verbatim.** A pure, total function mapping evidence plus
   re-derivation to a verdict, with `marker_in_baseline` as the false-PROVEN
   guard and `INCONCLUSIVE` as a state that must not collapse into "refuted".
   This is the whole design. Ceraa's current state is that the model both
   proposes and confirms, so this is the piece that changes the character of
   the output.

2. **The control-request taxonomy**, as a table. For every check Ceraa makes
   about "is this a real bug", write down what naive evidence would be
   indistinguishable from it, and refuse to confirm without the control. The
   four live examples - anonymous-denied for IDOR, marker-absent-from-baseline
   for XSS, error-signature-absent-on-benign-value for SQLi,
   `Location`-resolves-to-attacker for redirect - are directly portable, and
   Ceraa already has `browser_eval` and `go-rod` for the XSS one.

3. **`safe_http.py`'s SSRF guard, applied to Ceraa's own egress.** Ceraa has no
   private-range blocklist on `webfetch` or the browser at all. This is 40
   lines of `ipaddress` and `net` code, and it is the prerequisite for anything
   in this document being safe to run.

4. **The chain table's third verdict.** Ceraa currently has report and discard.
   Low-severity primitives with an unproven chain should be held, not dropped,
   because that is where real findings live.

5. **Gate ordering with a kill that short-circuits and a downgrade that does
   not.** Cheap to implement, and it preserves evidence that a naive design
   throws away.

6. **The `report_outcome` vocabulary.** Ceraa's memory store is already durable
   and already has typed provenance. Recording a terminal verdict per finding
   closes a loop it currently cannot close.

## 10. What not to take

- **The tool inventory.** 71 tool scripts wrapping `subfinder`, `httpx`,
  `nuclei`, `katana`, `ffuf`, `dalfox`. Ceraa has no binary scanner installed and
  adding one changes the dependency and trust surface of the whole product.
- **The multi-provider gateway sprawl.** Thirteen gateways including
  "fluxion" and "orcarouter". Not a method.
- **`web3/` and `netflix-privacy-analysis/`.** Roughly 110 KB of Solidity audit
  material and an unrelated PDF job, which tells you what the repo is actually
  for at the margin.
- **The 26-item NEVER SUBMIT list as written.** It is bug-bounty-program
  shaped. Its *shape* is right and the contents are program-specific.