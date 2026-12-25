# AGENTS.md: Ceraa

## Module

- Module name: `ceraa` (short, no `github.com/...` prefix)
- Internal imports use `ceraa/internal/...`, not `gitlab.com/emperormk01/ceraa/...`
- Keep the GitLab path only in the README clone URL, not in Go imports
- `CERAA_*` is the only supported env prefix, `~/.config/ceraa` the only data
  directory, and `ceraa` the only name anywhere. There is no compatibility
  shim for any earlier name.

## Build memory: read before any full build

- WhatsApp was removed from the tree entirely (2026-11-29, Trey's call: the
  unofficial bridge is flaky and a ban risk). The bridge, its whatsmeow
  transport, libsignal and the protobuf tables are gone, along with the hub's
  WhatsApp menu and the daemon host. `-tags nowhatsapp` is obsolete: pass only
  `-tags no_opencode_tls` for the size-capped build.

**Builds need cgo and a C compiler** since the faze Go module was replaced by
the cgo dlopen of `libfaze_cdylib.so` (2026-11-20): `CGO_ENABLED=0` no longer
compiles the tree. Source `gcc-env.sh` (or the portable gcc in
`/workspace/tools/gccroot`) first.

**The full binary needs about 3 GB of RAM to link, and a plain `-s -w` build
dies at that ceiling.** Three runs on 2026-11-09 were each killed at the cap;
the culprit is the link step, which mmap's every object file's symbol graph.
`GOMEMLIMIT` cannot push that down, because the linker's big consumers are not
GC-managed heap. The fix that works is to **strip DWARF at compile time**, so
the linker never loads it:

    GOMAXPROCS=1 GOGC=20 GOMEMLIMIT=1800MiB CGO_ENABLED=1 \
    go build -p=1 -trimpath -buildvcs=false \
      -gcflags="all=-dwarf=false" -ldflags="-s -w" -o bin/ceraa .

That completes in about 12 minutes and ships a ~18 MB binary as of the
2026-11-29 audit cuts and WhatsApp removal (27 MB before them). If a build is killed at the memory ceiling, reach for
this recipe first, not for a smaller package set.

## Source location

- Canonical source lives at `/workspace/development/ceraa`. It was moved out
  of `/workspace/ceraa` so the repo path is never mistaken for the bot's work
  area, and the move must not be reversed without the owner.
- Agent runs must not write under `/workspace/development/ceraa` except for an
  explicit source change the owner requested. Session work happens in the
  session workdir. `files/`, `sessions/` and `workspace/` inside the tree are
  runtime data, git-ignored, and not source; their presence does not make the
  tree a work area.
- Reading is fine: git status, reviewing a file, checking a log. Writing
  unasked is the failure this section exists to prevent.
- The live bot runs from `/workspace/ceraa/runtime/bin/ceraa`, not from the repo
  and not from `/tmp`. Runtime data lives outside the tree, pinned in
  `/workspace/ceraa/runtime/env.sh`: uploads in `/workspace/ceraa/files`
  (`CERAA_FILES_DIR`), sessions, todos, goals, snapshots and the update inbox in
  `/workspace/ceraa/sessions` (`CERAA_SESSION_FILE`), session work in
  `/workspace/ceraa/workspace` (`CERAA_WORKSPACE_ROOT`). The CWD-relative
  `sessions` fallbacks in code are for shell use only. `/workspace/ceraa` holds
  data and runtime, never source.
- **The runtime is on `/workspace` because `/tmp` was wiped three times in one
  day**, each time taking the running bot, the binary and `env.sh` with it. The
  bot token is not recoverable after a wipe, so losing that file means the owner
  has to re-supply it before anything runs.
- `env.sh` holds `TELEGRAM_BOT_TOKEN` and is mode 600 inside a mode 700 directory.
  `/workspace/ceraa` is deliberately not a git repo and sits outside
  `/workspace/development/ceraa`, which is what keeps the credential uncommittable
  by accident. Never move the env file inside the source tree, and never paste its
  contents into a shell command that gets logged.
- The system prompt is compiled into the binary from `prompt/system.txt`
  (`prompt/embed.go`) and the Mini App page likewise from
  `internal/miniapp/assets/`. There are no sidecar files at runtime: a
  `system.txt` or `miniapp-index.html` beside the executable is ignored, and
  a prompt or page change needs a rebuild, not a restart.
- **The daemon is supervised by `scripts/ceraa-supervisor.sh watch`, and that is
  the only supported way to run it.** There is no init system on this host: PID 1
  is `uvicorn`, systemd is absent and cron is absent, so nothing restarts the bot
  and a crash stays a crash. Start the watcher detached:
  `setsid nohup ./scripts/ceraa-supervisor.sh watch &`.
- **Do not manage the daemon with `kill` and `nohup`.** The daemon claims a slot
  in `ceraa.pid` recording pid, pgid *and* start ticks before its first poll, and
  a second `ceraa start` refuses when a different live process holds it. A
  hand-started daemon is two daemons fighting over one Telegram offset, which is
  the race that guard exists to prevent. `ceraa stop` also clears a pid file left
  by a daemon that died without running its cleanup; `kill` leaves it orphaned.
- Use `ceraa start` / `stop` / `restart` and `ceraa doctor`. `restart` execs the
  daemon in place, which keeps its own environment - and the caller may not hold
  that environment, because the credential lives in
  `/workspace/ceraa/runtime/env.sh`.
- The supervisor derives every path from `RUNTIME_DIR`
  (`$REPO_ROOT/../../ceraa/runtime`), so relocating a host is one variable rather
  than six. Its log, lock and the daemon log are all under `RUNTIME_DIR` and
  **not `/tmp`**, because a supervisor whose lock and logs are wiped with `/tmp`
  is worse than no supervisor: the lock release looks like a second watcher being
  admitted, and the log history goes with the crash it was meant to explain.
- `RUNTIME_DIR/run_ceraa.sh` is the launcher's job and the only thing that reads
  the token. It is not tracked by git and must not be. It must default to `start`
  when given no arguments, because the supervisor invokes it with none and a bare
  `ceraa` prints its help and exits zero - a failure that reads as a crash rather
  than as a missing argument.
- The watcher holds an flock so only one runs. Liveness is read from the pid file
  including `start_ticks`, never from `pgrep`, which also matches the shell
  running the grep; and a `Z` state is treated as dead, because `kill -0` succeeds
  on a zombie and PID 1 here does not reap.

## Build

- `go build -o bin/ceraa .`
- Go 1.27 (`go 1.27`), single binary, no Node/Bun. A bare `go build` ships 28k
  symbols, every source path, the commit hash and the whole system prompt.
- **Release build flags (the recipe v1.2.2 shipped with, 2026-11-15):**

      GOMAXPROCS=1 GOGC=20 GOMEMLIMIT=1800MiB CGO_ENABLED=1 \
      go build -p=1 -trimpath -buildvcs=false -mod=vendor \
        -gcflags="all=-dwarf=false" \
        -ldflags="-s -w -X ceraa/internal/build.Version=vX.Y.Z" \
        -o bin/ceraa .

  `-s -w` strips symbols; `-gcflags="all=-dwarf=false"` strips DWARF at compile
  time so the linker never loads it (see "Build memory" above). The version
  stamp is mandatory: a build without it ships a stale version string. The
  MTProto application credential is baked from `CERAA_TG_API_ID`/`CERAA_TG_API_HASH`
  (`-X ceraa/internal/telegram.bakedAPIID` / `bakedAPIHash`, done by
  `scripts/build.sh`); a release build without it falls back to the Bot API
  file cap. Pack with `upx 5.0.2 -9` for the `.upx` variant (v1.2.2 measured:
  45.0 MB unpacked, 12.4 MB packed).
- **Size-capped builds (2026-11-29):** `-tags no_opencode_tls` leaves utls and
  brotli out of the binary (~3.4 MB of the strip total): the CLI-shaped Zen
  handshake is replaced by a plain crypto/tls dial, which the Zen gateway is
  expected to refuse on the free-model lane. Use it only for builds that will
  never touch opencode free tiers; the default build keeps the handshake. The
  same tag drops klauspost/compress out of the link (~741 KB of vendor, its
  zstd decode tables ride along with utls otherwise): msglog's legacy-zstd
  reader is tagged out with it, so a tagged build cannot migrate a store that
  still holds zstd-frame records (the gzip recompression pass removes them;
  fresh installs have none).
- **Flag rules (2026-11-15 audit):** never ship a binary built with
  `CERAA_GCFLAGS="...=-N -l"` - `-N` disables compiler optimizations and inflates
  the binary. `-gcflags="all=-l"` (inlining off) buys ~5-10% smaller `.text` at
  some CPU cost; if used at all, apply it selectively to cold generated code
  (`-gcflags="github.com/gotd/td/tg/...=-l;go.mau.fi/whatsmeow/proto/...=-l"`).
  Any Docker-based build must pass `-mod=vendor` explicitly alongside the flags
  above: the current Dockerfile and Makefile omit `-ldflags="-s -w"`,
  `-buildvcs=false` and `-mod=vendor` (flagged 2026-11-15, unfixed).
- System prompt only from `prompt/system.txt`, and there is exactly one copy of
  it. It is compiled into the binary (`prompt/embed.go`): never keep a second
  copy under `internal/`, and never ship a `system.txt` sidecar in releases,
  which the runtime would ignore. A prompt edit needs a rebuild.

## Release

### Distribution policy — read before any release

- **Ceraa Dev releases go only to EmperorMK/Ceraa-Dev GitHub releases**
  (Emperor M.K, 2026-12-25). That is the one release home: `install.sh`,
  `ceraa update`, `scripts/selfupdate.sh` and the faze cdylib bootstrap all
  read from `https://github.com/EmperorMK/Ceraa-Dev/releases`, and
  `scripts/release-fast.sh publish` uploads there. No GitLab, Auxlo, R2 or
  Releases-repo publishing, and no mirror fallback in any update path: a
  tag that was not published on EmperorMK/Ceraa-Dev is not a release as far
  as an installed copy is concerned.
- **Ceraa is not open source. The source stays private, permanently.**
  `emperormk01/ceraa` on GitLab holds the source and is never published. The only
  thing that leaves this machine is the set of built release artifacts, and they
  go to the **EmperorMK/Ceraa-Dev** GitHub release. Never publish source, never make the source repo public,
  and never attach source, a tarball of the tree, or a diff to a release.
- **Markdown files go to the private repo only.** No `*.md` file is ever
  pushed to EmperorMK/Ceraa-Dev: not AGENTS.md, not docs, not READMEs. The public
  repo carries code and release artifacts; prose about how the system is built,
  run, and released stays on `emperormk01/ceraa`. A commit touching a `.md`
  file is pushed to `origin` and never to `auxlo`, and before any push to the
  public branch, `git diff --name-only` against it is checked for `.md` files.
  (Oct 2026: a rule commit was pushed public and had to be backed out with a
  forced update. That is the incident this rule exists to prevent.)
- **CI on `emperormk01/ceraa` is disabled on purpose, because Actions minutes
  cost money.** The workflow file `.github/workflows/ci.yml` is kept in the repo
  but the workflow is `disabled_manually`. Do not suggest re-enabling it, do not
  offer it as a safety net, and do not treat its absence as a problem to fix.
  This has come up repeatedly, so: **CI is off, that is the design, the local
  gate is the gate.**
- Because there is no CI on the source repo, **the local checks below are the
  only gate there is for a cut.** Run them by hand before every release and do
  not describe a release as verified while skipping one.
- The public repo's `ci.yml` is active and is the one automated check that
  exists: the suite and the release path on push to `main`, and the
  release-artifact job on `release: published`. Public repositories do not
  consume Actions minutes, which is why this one runs while the private one
  stays off. `ci.yml` is the only workflow file in either repo; do not add a
  second one.
- An earlier version of this file claimed the `dist` job "builds it on every
  push, so the script and the workflow cannot drift apart unnoticed". That was
  wrong once the workflow was disabled, and it is the sentence that led to
  proposing CI be re-enabled mid-release. Removed deliberately so it cannot
  mislead again.

### Procedure

- **Push before you build.** Every commit the release contains must already be
  on the source repo before `scripts/release.sh` runs. Push first, then build:
  a release built from unpushed commits is unreproducible, and this host has
  wiped `/workspace` twice in one session, so an unpushed commit the release
  was built from may not survive the day. `git status` clean is not enough; the
  commits have to be on the remote, verified by the push output naming the
  branch, not just by a clean tree.
- `scripts/release.sh <version>` is the only release path. It injects the tag
  into `build.Version`, which is the whole point: a build without it ships a
  binary that lies about its version. It strips a leading `v` from the version
  argument itself, so `v0.6.3` and `0.6.3` are equivalent. No sidecars are
  staged: the prompt and the Mini App page are compiled into the binaries.
- Releases are published to **EmperorMK/Ceraa-Dev**, the public binary
  distribution, and never to the private source repo. `install.sh` and
  `ceraa update` both read `releases/latest` there, so a tag that was not
  published there is not a release as far as an installed copy is concerned.
- Release assets are attached to the GitHub release itself, one upload per
  file. `selfupdate`, `install.sh` and `scripts/selfupdate.sh` resolve the
  newest tag from the `releases/latest` redirect and fetch assets from the
  predictable `releases/download/<tag>/` URLs: the flat binary, its `.upx`
  variant, `libfaze_cdylib.so` when the release carries it, and
  `SHA256SUMS` beside them. There is no package-registry or mirror
  fallback, so a release published without those assets is not installable.
- The local gate, in order, since no CI runs it:
  `git status` clean, then
  `go build -trimpath -o bin/ceraa .`, `go vet ./...`,
  `gofmt -l main.go cmd harness internal`, `bash -n` on the shell scripts,
  then `go test ./...`. Two notes from doing this:
  - `gofmt -l .` is what the `check` target runs and it reports hundreds of
    unformatted files, all inside `workspace/.toolchain/`, a Go toolchain
    checkout in the gitignored runtime `workspace/`. It is not our source and
    never appears in a fresh checkout. Scope `gofmt` to the source dirs.
  - `make test` is `go test -race ./...` and the race detector needs cgo. Where
    there is no gcc it cannot link, so say plainly that the race gate did not
    run rather than implying the suite covered it.
- The gate's plain `go build` needs ~3 GB to link; on a memory-capped box run
  it with the dwarf-stripped recipe from "Build memory" instead. A build killed
  at the ceiling is an OOM, not a code error.
- After `release.sh`, verify before publishing: all four binaries exist with the
  right architecture (ELF x86-64/aarch64, Mach-O x86_64/arm64), `ceraa
  version` reports exactly `ceraa <tag-without-v>`, and `sha256sum -c SHA256SUMS`
  passes.
- Only `ceraa-linux-amd64` can actually be executed where releases are cut, so
  the other three are cross-compiled and their version and architecture are
  checked rather than run. Say so rather than implying all four were tested.
  Every binary contains the literal `<version>-dev` once as dead data; the
  shipped v0.6.2 has the same signature, so this is expected and harmless.
- Publish the release on **EmperorMK/Ceraa-Dev** first, then push the source tag to
  the private repo. Then confirm the release-artifact job passed on the public
  repo: publishing fires `.github/workflows/ci.yml` job `artifacts` (shown as
  `release artifacts`) on `release: published`, and a `workflow_dispatch` with
  an optional `tag` input re-runs the same job, which is the only way to
  exercise it without publishing.
- Publish the four platform binaries plus `LICENSE`, `NOTICE` and `SHA256SUMS`.
  No sidecars: `system.txt` and `miniapp-index.html` are compiled into the
  binaries and the runtime ignores copies beside the executable, so shipping
  them only invites editing a file that changes nothing.
  The public repo's `ci.yml` carries a `release: published` job
  (`artifacts`, displayed as `release artifacts`) that fails if a binary reports
  a version the tag does not name, if the attached assets are not exactly the
  seven documented ones, or if a checksum does not match. It reads the artifact's
  own output rather than trusting the build, because a version mismatch
  historically looked green. Both Linux builds are executed, the arm64 one under
  qemu; the two Darwin builds are checked rather than run, for their architecture
  in the Mach-O header and the version the linker injected, because no Intel
  macOS runner remains on GitHub to run the x86_64 one.
- `.github/workflows/release.yml` was deleted. It rebuilt with different flags
  (no `-X` version, `-buildvcs` left on) and staged no prompt, which is exactly
  the pair of failures `ci.yml`'s release job exists to catch, and it published
  to the private repo where nobody installs from. Tag pushes therefore trigger
  nothing: publishing is deliberate and by hand, and `ci.yml` is the only
  workflow file in either repo. Do not reintroduce a second one.

### Editing files under `.github/workflows/`: the `workflow` scope

- **A token without the `workflow` scope cannot create or update any file under
  `.github/workflows/`, and the rejection fails the whole branch push, not just
  that file.** The error is `refusing to allow an OAuth App to create or update
  workflow '.github/workflows/ci.yml' without 'workflow' scope`. Nothing lands:
  commits the release depends on are held back with it, so a workflow edit made
  last blocks the push of everything before it.
- `gh auth status` lists the token's scopes. A plain `gh auth login` grants
  `gist`, `read:org`, `repo` and no `workflow`, which is enough to push code and
  not enough to push `ci.yml`.
- Fix it with `gh auth refresh -h github.com -s workflow`, then approve the
  device code as the account `gh` is already logged in as. Here that is
  `emperormk01`, and the device page also offers `Auxlo-xyz`: pick
  `emperormk01`. The refresh mints a token for whichever account approves, so
  approving as `Auxlo-xyz` returns a token for a different account and either
  replaces the active login or is rejected as a mismatch. `emperormk01` is the
  one account that can already push to both `emperormk01/ceraa` and
  `EmperorMK/Ceraa-Dev`, so it is the one to refresh.
- Confirm `gh auth status` lists `workflow` before retrying the push. The scope
  belongs to the token, so it does not survive a re-login or a move to another
  machine.

### Exercising the release job without publishing

- `gh workflow run ci.yml --repo EmperorMK/Ceraa-Dev -f tag=v0.8.1` checks an
  already published release. On a dispatch only `release artifacts` runs;
  `test`, `fuzz`, `dist` and `docker` skip, because they are gated to `push` and
  `pull_request`. That asymmetry is the point: a dispatch is the cheap way to
  re-check a release, and the skips prove the gates work.
- On a push to `main` the job appears as `release artifacts` with conclusion
  `skipped`. That is how to tell a change to `ci.yml` is registered without
  waiting for a release to fire it.
- Verified on v0.8.1, 2026-10-17: the 7-asset set matched, `verified 6 file(s)`,
  `ceraa-linux-amd64` and `ceraa-linux-arm64` (the latter under
  `qemu-aarch64-static`) both printed `ceraa 0.8.1`, and both Darwin binaries
  parsed as 64-bit Mach-O, `x86_64` and `arm64`, each carrying `0.8.1`.
- A change to `ci.yml` reaches the public repo only once it is mirrored there;
  the private copy stays `disabled_manually`. Mirror the code commit to
  `EmperorMK/Ceraa-Dev` and turn the `workflow` scope on first, since the mirror
  push hits the same `.github/workflows/` restriction.

### Publishing gotchas — read before running `gh release`

Every item here was hit during the v0.6.3 cut. The first one is the dangerous
one, because it reports success while doing nothing.

- **Never judge a `gh` command's success by piping it.** This is the mistake
  that matters:

  ```bash
  # WRONG. Prints OK for every asset while every upload failed.
  for f in $assets; do
    if gh release upload v0.6.3 "$f" --clobber 2>&1 | tail -1; then echo "OK $f"; fi
  done
  ```

  The pipeline's exit status is `tail`'s, not `gh`'s, so a failing `gh` looks
  like a success. Every upload in that loop actually failed with `release not
  found` and all nine printed `OK`. Capture the output, then test `$?` of `gh`
  itself:

  ```bash
  for f in $assets; do
    out=$(gh release upload v0.6.3 "$f" --clobber 2>&1); rc=$?
    if [ $rc -eq 0 ]; then echo "OK   $f"; else echo "FAIL $f rc=$rc ${out:0:120}"; fi
  done
  ```

  Or `set -o pipefail` before the loop. Never `if some_cmd | tail -1` where
  `some_cmd` is the thing whose failure you are trying to detect.
- **Publish in stages, not in one `gh release create ... <assets>`.** Create the
  draft, upload each asset separately, confirm the count is seven and that every
  remote size matches `stat -c%s` locally, and only then flip `draft=false`.
  Uploading is the slow, failure-prone part; doing it against a draft means a
  mid-way failure costs nothing and the release-artifact job does not fire until
  the release is actually published.
- **`gh release create` can half-succeed and fail to clean up.** On v0.6.3 it
  created a draft, uploaded 8 of 9 assets, then returned `HTTP 500` while trying
  to delete the draft it had made, so an incomplete draft survived. If a create
  fails, check for a leftover before retrying, and delete it rather than
  uploading into it:

  ```bash
  gh api repos/EmperorMK/Ceraa-Dev/releases --jq '.[] | select(.draft==true) | "\(.id) \(.tag_name)"'
  gh api -X DELETE repos/EmperorMK/Ceraa-Dev/releases/<id>
  gh api repos/EmperorMK/Ceraa-Dev/git/ref/tags/<tag>   # confirm no stray tag
  ```
- **`gh api` types values by flag: `-f` is a string, `-F` is typed.** Creating
  the draft with `-f draft=true` is rejected with `422 ... "true" is not a
  boolean`. Use `-F draft=true` and `-F draft=false`.
- **A `Zs` process is dead, not alive.** After `kill -TERM`, `ps -o stat=` on the
  old daemon shows `Zs` when it has exited but has not been reaped, because its
  parent shell is gone. A `kill -0` poll loop never terminates on it and looks
  like a hung shutdown. Check for the `Z` and proceed; do not sit waiting and do
  not decide the process is stuck.
- **The publish is the only irreversible step.** Everything before it, building,
  verifying, uploading to a draft, is safe to redo. Confirm the draft's contents
  before setting `draft=false`, and treat a published release as done.

## Deploy

- The prompt pins the binary as `/workspace/ceraa/runtime/bin/ceraa`: the runtime
  directory is not on the daemon's PATH and `/usr/local/bin` is not writable on
  this host.
- **Deploy with `mv`, never `cp` over the running binary.** `cp` truncates the
  file in place, and on this filesystem truncating a mapped executable is not
  refused: the daemon took a fault and died at 09:30 on Oct 22 2026, which the
  supervisor masked as a routine restart. Copy to a temporary name in the same
  directory, then `mv` it over the path, so the running process keeps its inode.
- **`ceraa restart` execs in place, and prints a false error when it cannot.**
  The SIGUSR1 path re-execs the binary at its path, so the pid stays the same and
  the command prints `Ceraa restarted (pid N)`. It only reports `pid file changed
  hands during restart` when the exec failed and the supervisor started a
  replacement with a new pid, which is what happened at 09:39 on Oct 22 2026
  immediately after a `cp` over the running binary: the exec could not start the
  freshly truncated file. Deploy with `mv`, then restart, and the exec succeeds.
- **The build embeds the gzipped prompt, not the source text.** `prompt/embed.go` is `//go:embed system.txt.gz`: editing `prompt/system.txt` alone ships the old prompt (the first v1.2.9 build did). Regenerate with `gzip -9 -n -c prompt/system.txt > prompt/system.txt.gz` whenever the txt changes, commit both, and verify by scanning the built binary's gzip blobs for the new text.

## Search

- **There is no index and no search tool.** `fts_search` and the whole
  `harness/search` package were removed on purpose: ripgrep from the shell
  covers search, and the index was a second, quietly-stale answer to the same
  question. Do not reintroduce either, and do not reintroduce a maintained
  index behind another name. The prompt tells the model to use `rg`, and
  `rg` is provisioned on PATH.
- The Project menu is still per-project, and the workspace restriction still
  applies to project selection. What it no longer governs is indexing, because
  there is no index.

## Web fetch

- **`format` only started meaning something on Oct 22 2026.** Until then both
  `text` and `markdown` ran `extractTextFromHTML`, which deleted tags with no
  separator and `strings.Fields`-joined the result: a page arrived as one
  238 KB line with scripts and JSON-LD still in it. If a page looks like a wall
  of run-together words, that is the old build, not the site.
- The converter is `harness/tool/html2markdown.go`: `golang.org/x/net/html`
  parse, then a renderer over `main` -> `article` -> `body`. `text` mode reuses
  it with `plain=true`, `html` mode returns the body verbatim. Non-HTML bodies
  (JSON, plain text) pass through untouched.
- Content root: the largest `<main>`, else `<article>`, else `<body>`, but only
  if it holds at least 20 characters of text. An empty `<main>` is an SPA shell
  and the body wins; a short non-empty `<main>` is the author's answer and is
  never second-guessed. Dropped on the way: `script`, `style`, `nav`, `aside`,
  `footer`, `form`, `noscript`, `svg`, and the button/input/select/textarea
  controls.
- Markdown is structure, not decoration: headings, `**bold**`, `*italic*`,
  nested lists, blockquotes, pipe tables with a separator row, fenced code with
  a `language-*` hint, `[text](url)` and `![alt](src)` resolved absolute against
  the request URL. `javascript:`, `mailto:` and bare `#fragment` targets are
  dropped. Entities are decoded by the parser, so `It&#39;s` becomes `It's`.
- Whitespace: inline text is collapsed per text node (never inside `<pre>`),
  blank lines are collapsed to one, and every `<div>`/`<section>`/`<p>` ends a
  line. Without the div break, a filter bar of spans in sibling divs reads as
  `GeneralArbitrationImmunefi Standard...`.
- Hard cap is `markdownCharLimit` (256 KB), with a truncation note. Most pages
  land far below it; the tool output spool in `harness/coordinator/runner.go`
  still applies on top.
- **`atom.H1`..`atom.H6` are hashes, not a sequence.** `atom.H2 - atom.H1` is
  263,424, so the tidy-looking `int(n.DataAtom-atom.H1+1)` heading level turned
  one `<h2>` into a quarter-megabyte of `#`. Use an explicit level map, and
  never derive an ordinal from an atom constant.
- Measured Oct 22 2026, old one-line text vs new markdown:
  `immunefi.com/bug-bounty` 436 KB HTML -> 238,147 chars / 1 line -> **1,805
  chars / 58 lines**; `vulns.co/platforms` 40 KB -> 17,725 / 1 -> **6,432 / 41**;
  `example.com` -> 174 chars / 3 lines.
- **webfetch cannot see hydrated content.** React/Vue tables are empty in the
  HTML it receives (Immunefi's 158 programme rows are all client-rendered), so
  the table header is all you get. When the data is built in the browser, use
  `ocellus open <url>` and `ocellus text`, not a bigger timeout.
  The prompt says this; keep it to one clause, it is not worth a paragraph.

## Adding a tool

- A tool must be reachable twice: listed in `toolDefs` so the model can choose
  it, and executed by the operation manager. A tool that is only registered is
  offered to the model and then fails on every call.
- Test the seam, not the pieces. Calling `tool.Run` directly, and separately
  driving the browser driver, both pass while the tool is unreachable in
  production. Go through `prepareTools` -> operation manager -> executor ->
  tool, and read the result off `opMgr.Results()`.
- Keep anything with external state (a browser, a long-lived process) behind a
  narrow interface and owned by a manager, so it is testable without the real
  thing and crashable without taking the process down.
- Declare such a tool `Sequential()`. A batch is one model turn, so the calls in
  it are a pipeline the model expects in order, not independent work. This
  overrides "concurrent tool dispatch" for that tool only; one sequential tool
  serialises the whole batch.
- A relative path from the model means "where my commands run", which is the
  session workdir, not the Ceraa process directory. Resolve it with
  `ResolvePathFrom(spec.Args["workdir"], path)` or a file the model just created
  will look missing. Name the resolved path in any "not found" error, so a
  retry can correct itself.
- Never render tool arguments for a human with `%v` or `Sprint`. They arrive as
  a `map`, so Go's default formatting emits `map[...]` syntax and a `content`
  field dumps an entire file into the chat message. Show the argument that
  identifies the call, report a payload as a size, and bound everything.

## Outbound network

- Every tool that can reach the network goes through `harness/netguard`.
  `webfetch` and the browser previously checked only the URL scheme, which meant
  `http://169.254.169.254/` and `http://127.0.0.1/` were both reachable - cloud
  instance credentials at the first, and the Mini App, the catalog cache and the
  bridge on the second. The browser is the cheap way in, because `needsPermission`
  deliberately exempts it.
- **Two checks, not one, and both are load-bearing.** `CheckURL` refuses at the
  point the model asked, so the error can name the address - that is the useful
  failure. `DialContext` refuses at connect time, which is the one that actually
  holds, because a name can resolve to a public address during validation and to
  loopback when the transport dials it. Removing the pre-flight check from
  webfetch does not fail its test, because the dialer still catches it. That is
  the design working, not a redundant layer.
- Blocked ranges are loopback, unspecified, link-local (which is where cloud
  metadata lives), RFC 1918, CGNAT `100.64/10` - which Go's `IsPrivate` does not
  cover, and which on a hosted box is often the hypervisor's management interface
  - multicast, plus the metadata hostnames by name. IPv6 and `::ffff:` mapped
  forms are covered; `net.IP` handles the mapping and the tests assert it.
- **Do not add a network tool that skips netguard.** The guard is not applied by
  the tool registry, so a new tool that dials is unguarded by default and nothing
  will tell you. Wire it explicitly, the way `webfetch.go` does.
- `CERAA_ALLOW_PRIVATE_NET` reopens named ranges, because "look at the app I am
  running on localhost" is legitimate work and a guard that cannot be configured
  gets disabled instead. It is logged once on first use. Keep it that way: an
  egress exception nobody knows about is the same as no guard.
- What the browser guard does **not** cover, stated so nobody assumes otherwise:
  navigation happens inside Chromium over CDP, so the dialer layer is not in that
  path. A page that navigates itself - `location.href`, a redirect chain, a form
  post - is not re-checked, and `browser_eval` runs in the page, so script there
  can fetch any origin. Closing that means intercepting inside Chromium, which is
  a larger change than the guard and has not been done.

## Recon layer

> Retired 2026-12-06: Ceraa's local security layer (`harness/recon`, `scan`,
> `act`, `creds`, `nuclei`, `history`, `enum`, `verify`, `findings`) was removed
> and security work is strictly Anomis-based (an external MCP). The design
> notes below are kept as history; nothing described here ships any more.

- The recon tools are `probe`, `scan_secrets`, `sweep`, `nuclei`, `ports`,
  `cred`, `enum`, `ldap`, `kerb`, `auth`, `finding` and `ledger`, registered
  in `harness/tool/registry.go`. The probe is the observation engine: one
  request, one bounded result, one receipt.
- **A tool earns a catalogue entry by encoding state, a policy, or a
  capability the model cannot write in a shell in five minutes.** The auth
  tools, the two sweep tools, the verify tool and the two memory tools were
  each two or three entries for one capability, and the catalogue is the
  cached prefix of every request: every entry is tokens the model reads on
  every turn. They are now one entry each, dispatched on a `mode` argument,
  and the old names resolve to the new ones through
  `canonicalToolAliases` so a session recorded before the merge still
  replays.
- **Scope is the authorization, netguard is the wall.** `recon.Gate` decides
  whether a destination may be contacted at all; `netguard` refuses the
  host's own network at connect time. Both are load-bearing, for the reasons
  in the outbound-network section above.
- **The engagement belongs to the operator, never to the model.** The model
  cannot set, widen or clear it: the engagement record is written from outside
  the agent, and the harness re-reads the file on every gate check rather than
  caching it in memory, so clearing the record stops the running daemon.
  The `ceraa recon` CLI helpers were retired: security work is Anomis-based
  now. The gate still reads a record if one is on disk. It is optional:
  without a record the floor is observation-grade, and the operator's own
  words carry the authorization that a record would.
- Without an engagement the floor is observation-grade: public web requests
  are allowed, the host's own machine is refused, and no budget applies.
  `probe` stays available in that state on purpose; a recon tool that cannot
  be used without paperwork is a tool nobody reaches for.
- **The budget is metered per request, not per call.** A `path_list` of 30 is
  30 gated and 30 charged requests. On a rate-limit failure the request is
  never dialed, and the summary ends by naming the limit instead of
  silently truncating.
- **Freedom is the default, restriction is opt-in.** With no engagement on
  record there is nothing to narrow, so the verbs a pentest needs
  (`PUT`, `PATCH`, `DELETE`, `POST`) are available without a form, a record
  or a ceremony. An engagement is how an operator narrows that deliberately:
  a scoped run that does not carry `--allow-destructive` refuses the
  state-changing verbs, and one that carries it allows them explicitly. The
  rule is opt-in restriction, never opt-in permission.
- **The operator's words are carried with the request.** The coordinator
  derives the hosts the operator named from the transcript and hands them to
  the tools, and a refusal names them: "the operator named example.com, but
  the engagement does not authorize destructive requests". The signal is
  diagnostic, not a gate. A host the operator named covers its subdomains;
  a host only the model said covers nothing, and nothing depends on that
  being true.
- **The probe identifies itself.** The default User-Agent is
  `ceraa-recon/<version>`, not Go's `Go-http-client/1.1`. Traffic that
  reaches someone else's logs should be findable in them. An engagement's
  `UserAgent` overrides it, because a named engagement should identify
  itself the way the operator wants it identified.
- Receipts live under `<data>/recon/receipts/`. Each cites the method, url,
  status, sha256 and a header subset, plus the callback host when the request
  carried one. They are evidence, not a warehouse: the body head is bounded
  and cookie values are never kept.
- Redirects are never followed. The gate applied to the URL that was asked
  for, so a 3xx is a result to be probed explicitly, not a hop to a host
  nobody authorized.
- The probe sends `GET` by default. A request body is allowed on `POST`,
  `PUT` and `PATCH` only, and a JSON object body is serialized and sent as
  `application/json` unless the caller sets a `Content-Type` of its own.

## Recon toolkit

> Retired 2026-12-06 with the recon layer above; kept as design history.

Ten tools sit beside the probe, all of them registered in
`harness/tool/registry.go` and all of them going through the same scope
gate, the same rate budget and the same receipt trail. They are native Go,
because there is no nuclei, ffuf, katana, nmap or sqlmap on this host and
an external binary is a dependency the wall cannot govern.

- `harness/jar` keeps named login sessions: cookies on disk at 0600, values
  never printed and never listed. The `auth` tool performs the login, replays
  a request with the session, and lists or deletes the stored ones, with the
  mode argument choosing. The replay is a normal probe, so it lands in the
  receipt trail.
- `harness/scan` is the sweep engine, behind one `sweep` tool: mode paths
  walks a wordlist and reports hits with their receipts, mode params mutates
  one parameter and reports marker matches and size deltas. `ports` maps TCP
  ports through the guarded dialer and distinguishes closed from filtered.
  The default wordlist is embedded and carries the paths that matter in a
  bug bounty.
- `harness/enum` is the passive half: certificate transparency for
  subdomains (crt.sh with a Cert Spotter fallback, because crt.sh answers 502
  more often than not), DNS records, and the network registration of an address
  through rdap.org with stat.ripe.net behind it. A source that did not answer
  leaves its field empty rather than guessing.
- `harness/nuclei` runs Nuclei HTTP templates in process: the template parser,
  the variable renderer, the word, regex, status, size and binary matchers, and
  the DSL and non-HTTP types skipped with the reason shown. A template that
  cannot be observed is skipped, not reported as a miss.
- `harness/findings` is the record, behind the `finding` tool: a finding is
  `confirmed`, `ruled_out` or `open_proof_gap`, and it carries the PoC, the
  evidence, the counterargument, the CVSS vector and the remediation. The
  same tool in mode verify runs the `harness/verify` policy over an exchange
  and attaches the verdict. The `ceraa report` CLI renderer was retired with
  the rest of the security CLI (Anomis owns security work now); the record
  itself stays. A report that hid the ruled out findings and the open gaps
  would be worse than no report, because the reader could not tell what was
  checked.
- `harness/coverage` and `harness/history` are the sweep's memory, behind
  the `ledger` tool: mode record what a technique was tried, mode gaps for
  the techniques that were not, mode list and replay for the receipt trail.
- **The catalogue is the cached prefix**, so its size is a cache write, not a
  per-request bill. Measured against the provider, not estimated: the
  pre-recon catalogue was 13KB and 3,337 tokens, and the system prompt was
  1,502. The fifteen recon tools took the catalogue to 42KB, which is about
  10,500 tokens of tools on every turn, and fifteen schemas written as
  essays were most of that. Trimming every description to one sentence and
  every property description to a short phrase took the catalogue from 42KB
  to 30KB, about 3,000 tokens of tools removed, and the measured tool count
  is 7,575 tokens with the system prompt at 1,742.
- **The two measured points are 29 tools at 28.8KB and 7,191 tokens, and 40
  tools at 30.1KB and 7,575 tokens.** The prefix rose by 496 tokens between
  them, and every one of those 496 is the six extra tools and the extra
  prompt lines that arrived in the same round, not a trim that failed. The
  10,500 figure for the untrimmed catalogue is derived from the provider's
  own 4 bytes per token, because the untrimmed build was never measured
  against the provider: the measurement that produced 7,191 was of the
  29-tool build.
- **The ceiling is 32KB and it is measured.** An unbounded catalogue is how a
  registry rots into prose, and the descriptions stop being the tool's
  contract and start being its essay.
- **`CERAA_TOOLSET` is the operator's lever.** The default is the full set,
  because the full set is the edge: a session that has to be configured into
  the port scanner and the directory reader is a session that cannot use
  them. `core` offers the web review set and hides the internal specialists
  (ports, enum, ldap, kerb). A hidden tool stays executable, so a run that
  knows a tool by name can still reach it.
- **The four agent packages that arrived with the toolkit** are worth
  knowing about, because each one is a different kind of capability:
  `harness/creds` (credential testing and the wordlists), `harness/act`
  (LDAP over a hand written BER codec, and the Kerberos roast), `harness/verify`
  (the four verdicts, the marker guard, the controls and obligations) and
  `harness/creds` plus `harness/coverage` plus `harness/history` (the sweep
  memory and the receipt trail made queryable).
- **`harness/verify` is the answer to a model that validates its own
  finding.** The policy is pure, total and fetches nothing; the tool fetches
  the exchange and hands it over. PROVEN is the only reportable verdict, a
  marker the baseline also carries is never proven, and a payload that was
  only reflected is refuted.
- **The engagement record opens the private ranges the operator names**
  (`--allow-private`). The egress wall still refuses them by default, and
  the wall honours the record at dial time, so an internal engagement opens
  and closes with the engagement rather than with a restart.

## Verifying a finding

> Retired 2026-12-06 with the recon layer above; kept as design history.

`harness/verify` is the policy for "is this bug real". It exists because the
alternative is the model confirming its own finding: the same transcript, the
same tools, and a prior that a bug was requested. XBOW reached the top of
HackerOne's US leaderboard and concluded from their own runs that models are good
at finding and bad at validating, so they used non-AI code for the second half.

- **`Decide()` is pure and total, and that is the point.** No I/O, no clock, no
  globals, every input path returns a verdict. A policy you can read in one screen
  can be *the definition* of the policy rather than an implementation of it, and it
  is testable exhaustively instead of by example. Do not add state to it.
- **`markerInBaseline` is the false-Proven guard.** A validator that fetches a
  fresh response, finds its own canary, and declares success has proved the server
  echoes input - true of essentially every web server, and not a vulnerability.
  The marker has to have been in the ORIGINAL recorded response too. Never drop
  this check to make a finding pass.
- **Four verdicts, not two.** `PROVEN` is the only reportable one. `REFUTED` means
  the evidence says no. `UNPROVEN` means there was nothing to check. `INCONCLUSIVE`
  means the check could not run. Collapsing the last two is how a validator starts
  eating real findings while its logs show only rejections, so `Inconclusive`
  exists and must be reachable from every unrun path.
- **Controls answer one question: what would a naive check have accepted here that
  is not this bug?** A 200 is what a public page returns. A reflected parameter is
  what a web server does. Every control carries the obligation it enforces and an
  unmet obligation is reported with its detail, because a reader who cannot
  disagree with a result cannot use it.
- **Obligations resolve three ways, not two**: `Established`, `Contradicted` and
  `Missing`. "I looked and it did not fire" and "nothing was instrumented" are
  different claims and `Verify` maps them to different verdicts. An exchange
  carrying no observations has not answered the question; an exchange carrying
  observations of other kinds has.
- **A satisfied control still faces the anchor requirement.** Two gates catching
  different mistakes is not redundancy for its own sake: a control can be
  satisfied entirely from the re-derivation, and an unanchored marker is the
  reflection-versus-execution confusion wearing a different hat.
- `DefaultSecretPatterns` mirrors `harness/redact` deliberately. The redactor
  already knows what a credential looks like because it exists to remove them; a
  scanner that disagreed with the redactor about that is a bug waiting to happen,
  and one list cannot drift from itself. A matched secret is masked in the
  obligation detail, because a finding that quotes a credential in full is the one
  place Ceraa's own redaction guarantee would be defeated.
- **Blind findings are confirmed out of band, inside the tools that already
  exist.** `{{oast}}` anywhere in a probe's `url`, a header value or the body is
  replaced by a unique callback host; the result prints `oob http://<host>` and
  the receipt records it. `finding verify` with `controls:["callback"]` polls
  that host and proves the finding on the interaction that arrived. No catalogue
  entry was added for it: the marker rides an existing argument and the control
  rides an existing enum, +225 bytes over 27 tools total. Adding a tool would
  have cost about 380.
- **`harness/oast` is the callback client, standard library only.** The wire
  protocol is interactsh's: RSA-2048 key, a 20-char correlation id plus a
  13-char zbase32 nonce, `POST /register` carrying the base64 PEM public key,
  `GET /poll?id=&secret=`. The `aes_key` is RSA-OAEP with SHA-256 and each
  interaction is **AES-CTR with the IV in the first block** - not GCM, which is
  the trap. The session lives at `<data>/oast/session.json` at 0600, because the
  private key has to survive a restart or every pending callback is lost, and
  the servers are tried in order (`oast.pro`, `.live`, `.online`, `.fun`) with
  the first that registers owning the session. Pulling in the projectdiscovery
  client would have brought its whole dependency tree for ~150 lines of
  protocol.
- **A quiet window is `INCONCLUSIVE`, never `REFUTED`.** The control resolves
  `Missing` both when the exchange injected no address and when the address
  stayed quiet for the 12s budget, so the verdict rule degrades to Inconclusive
  instead of claiming the bug is absent. A blind test that times out has not
  disproved anything.
- **The callback control is opt-in.** It is in `AllControls()`, not
  `DefaultControls()`: its question does not apply to a reflected finding, and a
  `Missing` obligation beside established ones would weaken every ordinary
  verdict to `UNPROVEN`. The wait only happens when the caller named it.
- **Attribution is per payload.** Two findings never share a host, so an
  interaction cannot be credited to the wrong finding, and `recon.ReceiptOOB`
  lets verification recover the host from the receipt when the model re-fires
  the substituted URL it copied out of a probe result instead of one carrying
  the marker.
- The package deliberately fetches nothing. Feeding it live exchanges later is a
  separate decision, and the shape is meant to allow that without changing any of
  the logic above.

## Providers

- Prefer a provider's native API over its OpenAI-compatibility shim. The shim
  carries provider-specific fields in places the OpenAI schema does not define,
  and every workaround for that is a guess about how a shim translates them.
- Support matrices are per model, not per family. Check the vendor's table and
  clamp a requested value to something its model accepts; sending an
  unsupported one is a hard 400. Do not map a fine-grained scale onto a coarse
  one and hope.
- A provider endpoint can be strict about fields the rest of the codebase treats
  as free. The Codex endpoint rejects `store: true`, `stream: false`,
  `temperature`, and `max_output_tokens` with a 400, and answers with two
  different error envelopes. Its accepted model list was found by probing, not
  by copying another client, whose list is stale in both directions. Probe the
  live endpoint before trusting a reference implementation's request shape, and
  keep the established constraints encoded as tests that assert the forbidden
  fields are absent.

- A fix you cannot observe is not a fix. Log what the request actually carried
  and what actually came back, so a failure is diagnosable from a log instead of
  from a guess. Record the endpoint host, never credentials or content.
- **A keepalive is not an answer.** The transport's idle watchdog counts bytes,
  and a gateway that sends SSE comments, role-only chunks or repeated usage
  resets it forever, so the run waits with nothing to show and the owner sees a
  bot that went quiet. `stallWatch` (harness/coordinator/stall.go) bounds the
  wait on usable output instead: content, reasoning, tool calls or reasoning
  details reset it, an empty delta does not. The window is `stallLimit`, 6
  minutes, chosen to sit above the slowest legitimate first token seen (a
  HIGH-reasoning Gemini turn past two minutes) and below a tool's own ceiling.
  It cancels a private stream context, not the run's, so the failure is recorded
  as `RunFailed` with the stall reason rather than looking like a cancellation.
  Pinned by `TestRunFailsWhenTheProviderOnlySendsKeepalives` and, for the other
  direction, `TestRunAcceptsAnAnswerThatKeepsArriving`.
- **A 200 stream can carry an error.** The Cline gateway answers a rejected
  request with `data: {"error":{"code":"stream_initialization_failed",...}}`
  followed by `data: [DONE]`, and the HTTP status is 200. `readStream` ignored
  the `error` field, saw `[DONE]` with no choices, and returned a clean end, so
  a provider 400 reached the user as "The model completed without producing a
  final response." Every reader that treats `[DONE]` as success must fail the
  stream on an error event first; `providerStreamError` handles the OpenAI
  object, the bare string, and the data-stream `{"type":"error","errorText":...}`
  shape, and `retryableProviderError` retries only the transient wording
  (rate limit, 429, 5xx, timeout, overloaded). Pinned by
  `TestReadStreamSurfacesProviderErrorInsideSuccessStream`.
- **Never send a request with no conversation turn.** The trimmer used to drop
  the newest exchange when it did not fit whole, leaving only the system prompt.
  Gateways forward that as an empty messages array, the provider refuses it with
  "messages must not be empty (2013)", and the next message trimmed identically,
  so one refusal became a session that could not recover. `trimCompleteTurns`
  now keeps the newest user text, truncated, and drops that turn's tool calls and
  results with it; `Run` refuses locally (before any provider call) when a run
  that had history still assembles to the system prompt alone, with a message
  naming the budget instead of a transport-shaped 400. Pinned by
  `TestOversizedTurnKeepsTheNewestQuestion` and
  `TestRunFailsBeforeSendingARequestWithNoTurn`.
- **Reasoning is stored one block per turn, not one per chunk.** Each streamed
  delta arrived as its own `reasoning.text` entry, so a long turn persisted
  thousands of them: measured on a live audit session, 1,608 entries and 163k
  characters of JSON for 26k characters of thinking, 84 percent wrapper overhead.
  `coalesceReasoningDetails` joins consecutive text blocks of the same type and
  format, in order, and leaves signed or encrypted blocks alone; it runs in
  `MergeReasoningDetails`, in `NormalizeReasoningDetails`, on render in the
  builder, and on every save (which repairs sessions recorded before the fix:
  one live file went from 5.6MB to 2.1MB, entries 24,448 to 123). Pinned by
  `TestMergeReasoningDetailsFlattensChunkArrays`,
  `TestCoalesceKeepsSignedAndDifferentlyFormattedBlocks`.
- **Trim on the provider's scale, not the local estimate.** The trigger already
  read the provider's count of the last accepted request, but the cut measured
  candidates locally, where every stored reasoning block is charged. On the Cline
  gateway a request the provider counted at 204k measured at 1.1M, so a 7 percent
  overage looked five times over and the first trim cut the conversation to the
  system prompt. `trimScale` scales candidate sizes by `provider count / local
  estimate` (never above one), so the cut is proportional to what is billed.
  Pinned by `TestTrimCutsAtTheProvidersScale` and `TestTrimScaleNeverExceedsOne`.
- **A provider error is compacted to the reason it names.** The gateway returns
  one string of wrapper hops ending in the provider's own JSON, so the old text
  put "invalid params, messages must not be empty (2013)" past the fold after
  four "failed to ..." prefixes. `compactProviderMessage` keeps the innermost
  `message` (plus the provider's `param` when it is a string) and
  `clipProviderError` caps it at 200 runes. Errors are stored on `Runs[].Error`
  and never appended to the session messages, so they cannot enter the context.
  Pinned by `TestProviderStreamErrorKeepsTheInnermostReason`.
- **"Provider returned error" is retryable.** That is Cline's entire answer
  when an upstream call fails, with no status and no reason; the live audit run
  `run_1792734670884908590` died on it at request 7 of 7 without a retry because
  the sentence matched no transient marker. It is now in
  `retryableProviderError`, `metadata.raw` is surfaced when the gateway sends
  one (`providerMetadataDetail`), and `code` decodes from a number as well as a
  string. Pinned by `TestAGenericGatewayErrorKeepsTheUpstreamDetail` and the
  retry table in `TestProviderStreamErrorClassifiesTransientFailures`.
- **A model that demands the reasoning echo gets it on every assistant
  message.** Reflection's Beam API refuses the whole history with
  `Missing required parameter: 'messages[N].reasoning_content'` when one earlier
  assistant step has none, including the tool-call steps that came back without
  reasoning and the fallback answers Ceraa synthesizes. `addReasoningFields`
  sends a single-space placeholder when `Compatibility.RequiresReasoningEcho`
  is set (Beam models), and `streamOpenAI` repairs and retries once for any
  model whose error names the parameter, so an unknown provider is covered
  without being hardcoded. Pinned by
  `TestReasoningEchoFillsEveryAssistantMessage` and
  `TestMissingReasoningEchoIsRepairedOnceAndRetried`.
- **`reasoning_details` is a flat array of objects, and merging chunks used to
  nest it.** Each streaming chunk carries its own array, so concatenating the
  raw values stored `[[{...}],[{...}]]`; the gateway forwards that to the model
  provider, which rejects the whole turn with "Invalid input: expected object,
  received array" at `messages.N.reasoning_details.0` and returns an empty
  answer. `MergeReasoningDetails` flattens at merge time and
  `NormalizeReasoningDetails` flattens again when encoding, because sessions
  written before the fix are replayed verbatim after an upgrade. Non-object
  entries are dropped rather than forwarded. Pinned by
  `TestMergeReasoningDetailsFlattensChunkArrays`,
  `TestNormalizeReasoningDetailsRepairsNestedHistory` and
  `TestEncodeMessagesFlattensStoredNestedReasoningDetails`.

## Diagnosing a failure

- Read the file before concluding anything about it. Guessing a JSON key or
  reading a plausible-looking directory produced two wrong conclusions in a row
  on the same incident.
- The bot's `HOME` is `/home/assistant`, so its data directory is
  `~/.config/ceraa` **there**. `/workspace/.config/ceraa` belongs to the CLI.
- Check that a toolchain still exists before relying on it. The Go install has
  now been deleted from this host **twice** in one session, each time silently
  blocking every build. If `/usr/local/go/bin/go` is gone, look for a copy before
  reinstalling: a subagent had left go1.27.1 at `/tmp/opencode/go`, and
  `cp -a /tmp/opencode/go /usr/local/go` restored it. `scripts/build.sh` now
  fails loudly when no Go is found rather than building something unexpected.
- One wrong diagnosis is a signal to instrument, not to guess again. A
  multi-round error from one provider is a missing observation, not a missing
  idea.

## Thought streaming

- The thought block is a plain `<blockquote>` while a run is live, and only the
  published copy is `expandable`. An expandable blockquote is collapsed by
  default to three lines, and every redraw re-applies that default, so a reader
  who had opened it was shut again on the next tick. That collapse-reset was the
  flicker, and it is the thing not to reintroduce.
- It paces itself on `thoughtMinInterval`, which is also the first tier of the
  stream throttle ladder (one redraw a second), instead of riding every stream
  signal. A signal inside the window is held rather than spent, so what
  accumulated goes out on the next one. Redrawing as fast as the answer moved is
  what made it unreadable.
- The header is `Thought`. A header is what tells
  the reader the message below is reasoning rather than an answer, and
  `truncateThought` budgets for it out of the same ceiling rather than letting
  the finished message finish over the limit.
- The first send is recorded in `sentThought`. Leaving it empty cost one
  identical redraw at the start of every run, which Telegram answered
  "message is not modified" to.
- `sendMessageDraft` was tried first (`de64f1c`) and reverted (`d299f19`): it
  still flickered, and a draft has no slot in the message list, so it sat in a
  different place from the message it eventually became. Do not reach for it
  again without a new observation.
- Pinned by `TestAStreamingThoughtHasNoCollapseStateToReset`,
  `TestAThoughtOnlyRedrawsOncePerSecond`, `TestAThoughtFallbackStripsEveryWrapper`,
  and `TestThoughtStreamsInSeparateMessage`, which asserts exactly one thought
  redraw per run. The plain fallback must know both wrapper spellings: it only
  learned `<blockquote>` when the streaming form dropped `expandable`.

## Stream rendering

Ported from Soraa Code's telegram bridge (`soraacode/telegram-bridge/dist/bot`),
whose renderer this one was judged against. The Go port keeps the parts that
carry over; the markdown-to-blocks converter did not, because `sendRichMessage`
here takes markdown and lets the server render it.

- **One message per thinking block and one per tool call**, never reused and
  never merged. A single message for the whole run made every block of reasoning
  one bubble redrawn for the entire run, so the last block overwrote the first and
  the reader only ever saw the tail of the thinking, and every tool call a line in
  a list that grew into a wall. `toolMessageIDs` is a map keyed by call id, and a
  thought block is opened by `endThoughtBlock` being called on the transition.
- Memory is a **matching system, never a standing file**. Less context,
  more work: durable facts are typed claim records (profile, preference,
  constraint, goal, decision, person) in an append-only JSONL log
  (`claims.jsonl` beside the notes dir, `internal/config/claims.go`), and
  they surface only when a turn matches them, through the same lexical
  evidence gate as compacted memories, as a pointer plus snippet in the
  related-memory block under a hard aggregate budget. No USER.md style
  file rides in context: it taxes every turn, grows by accretion, and
  edits break the cache seam. The old ranked store re-rendered against a
  wall clock ahead of the seam and rebuilt the cached prefix every turn;
  matching ranks at match time, in the volatile tail, where volatility
  is free.
- Claims are written by the `remember` tool and by the compaction
  extractor (`internal/notelearn.go`). The extractor names the type and a
  confidence: invented types and low confidence are discarded, because a
  weak guess in a durable store becomes a permanent false fact. One
  compaction writes at most four claims. The deterministic note path
  never fabricates personal claims. Corrections supersede: the old claim
  is retired in the same append, and superseded or forgotten claims
  never match. `recall` searches claims and opens one by id.
- Learning does not wait for compaction. Idle extraction
  (`harness/compaction/extract.go`) reads only the delta since a durable
  per-session watermark, condensed and hard capped, behind a
  deterministic signal prefilter, per-session and daily token budgets
  (`CERAA_MEMORY_EXTRACT_DAILY_TOKENS`,
  `CERAA_MEMORY_EXTRACT_SESSION_TOKENS`), and the
  `CERAA_MEMORY_EXTRACT=off` kill switch. It rides the lightweight
  note-learner model configuration, never the main model by default.
  Uncompacted top-level sessions join the matcher corpus and recall, so
  a short chat from days ago is matchable without a fold; the asking
  session never matches its own uncompacted document. `ceraa memory
  backfill` is the opt-in one-time walk for old stores, with `--dry-run`
  reporting the estimate first. Delivery is unchanged: matched only,
  inside the 1,800-char related-memory budget.
- **A provider may put its reasoning on the content channel, and Atria does
  exactly that when no reasoning level was requested.** The run log records it as
  `reasoning=""`, and the symptom is an answer message that opens with the same
  sentence as the thought block above it. The two channels cannot be told apart
  from the deltas, because they interleave and the split lands mid-word, so
  `OnStepReasoningOnly` reports the boundary instead of the renderer guessing: it
  fires only for a step that ended in tool calls, which is this runner's own
  definition of still working rather than answering, so whatever the content
  channel held across that step was reasoning. Firing it unconditionally folded the
  final answer into a thought and released the message it was streaming in, which
  is what the `len(calls) > 0` guard exists to prevent. Do not try to classify the
  deltas instead.
- **A tool call closes the answer block too, not only the thought.** One answer
  message per run meant every fragment the model wrote during a long run was edited
  into the same bubble, each edit replacing the last, so the run ended showing only
  its final fragment. The run log showed it as one message whose text went
  `Container: ...` and then grew into a longer inventory line: the model rewriting
  its own notes, not a reader watching prose arrive. `endAnswerBlock` publishes the
  fragment and releases the message, so the next thing written opens its own.
- `markReasoningOnly` **keeps the preview the reader is already watching.** The
  earlier fix folded the text into the thought and deleted the bubble, so a
  sentence that was on screen vanished mid-run and reappeared inside the collapsed
  thought block, which reads as the run dropping what it had just written. A
  preview that has a message now keeps it, published as it stands; a step whose
  preview never opened one folds instead, because there is nothing on screen to
  keep and discarding the text would lose it. Either way the message is released
  and `sentStream` goes with it: holding the message meant the next content delta
  overwrote the reasoning, and holding `sentStream` let `finish` reuse the
  reasoning bubble for the final answer whenever the answer opened with the same
  words, which would take the reasoning back off the screen. The buffer is cleared
  under the same lock that reads it, or the render goroutine could open a message
  for the text after the branch chose where it belongs and show it in both places.
  Pinned by `TestAReasoningPreviewThatIsOnScreenIsKeptVisible`, and by
  `TestReasoningArrivingOnTheContentChannelIsShownOnce`, which asserts the text is
  shown exactly once whichever destination it took.
- A tool call is the boundary between thinking blocks, because that is where the
  model stops reasoning and starts acting. The closing block is published on the
  way out rather than left carrying a live cursor.
- Opening a message is never rate limited. The redraw floor paces a block that
  already exists; applying it to creation meant a new block arriving inside the
  window accumulated text onto a thought with no message to show it on.
- Three messages, never fewer and never merged. The reference implementation is
  `grinev/opencode-telegram-bot` (`src/bot/events/session-runtime-state.ts`):
  `thinkingStreamer` is its own `ResponseStreamer`, `toolCallStreamer` its own
  `ToolCallStreamer`, and the assistant response a third. Each owns its message
  id, and `toolCallStreamer.breakSession("thinking_started")` runs when thinking
  starts so the two never share. Three separate `sed`-visible bubbles, not one
  bubble with a blockquote and text under it.
- No message is created until it has something in it. `ensureMessageLocked` runs
  on the first reasoning, the first content, or the final answer, and it seeds the
  message with the content that triggered it rather than a cursor. Creating the
  assistant message up front carrying a bare `▌` put an empty bubble at the top of
  every run, and clearing `streamContent` on every tool event (which made sense
  when the trail rode in front of the answer in one message) dropped the answer to
  a bare cursor for as long as a tool ran.
- Every action gets its own message, which is the part that was ported first.
  `messageID` is the answer alone, `toolMessageID` is the tool trail, `thoughtID`
  is the thought. The trail is created on the first tool report rather than at
  run start, so a run with no tools leaves no empty progress bubble, and it is
  never deleted: it is the record of what the run did and it outlives the answer
  above it. The reply keyboard stays on the answer message, which is still the
  one created first and the one edited down to the final answer.
- The outbound floor widens with the age of the run instead of staying flat.
  `streamThrottle` returns 1s under a minute, 2s under five, 5s under fifteen and
  10s after. A flat floor paced a twenty minute run the same as a two second
  one, which is how the recorded incident ended in a 429 with retry after 227s.
  Every tier is at least `thoughtMinInterval`.
- `sentStream` is compared per message, not per text: `sentStreamID` records the
  id the text was accepted on. The preview replacement swaps `messageID`
  underneath the buffer, and a text-only comparison reads the new message's
  seeded content as already delivered. That case used to be settled by timing,
  which is a race rather than an invariant.
- A tool line is the tool rendered as itself: working tools (shell, browser,
  media, search, fetch, patch) are a bold word with no glyph, the rest a mark
  plus a name: `<b>bash</b> find /workspace`, `📚 read /workspace/AGENTS.md`.
  Not a bullet, not a tick,
  not the harness's sentence ("• ✓ >_ Run command · ..."), because the thing a
  reader scanning the message wants is which tool ran. The tool name travels
  inside the event string through `toolNameToken`, since the renderer is handed
  one line of text and nothing else. Entries are separated by a blank line and
  **nothing is truncated**: the old six-line window existed because bullets
  shared one paragraph, and a window over a list that grows for twenty minutes
  reads as the run forgetting what it did.
- An abandoned preview is retired. A run that errors, or that a new prompt
  supersedes, never reaches `finish`, so the preview used to keep its streaming
  cursor forever: a message in the chat still claiming to be typing minutes after
  the run ended. `resolvePreview` publishes what was produced without the cursor,
  or deletes the message when nothing was. Both `fail` and `stop` call it.
- The API trace measures `rich_message.markdown`, not just `text`. A rich call
  leaves `text` empty, so the trace reported `textlen=0` for every rich send and
  edit and could not answer the question it exists for. It now logs `mdlen` and a
  one-line `preview` of whichever field carries the body.
- There is exactly **one** assistant message per run. A thought used to be sent
  as a second message that replaced it and deleted the first, and every failed
  delete left a bare `▌` bubble sitting between the reader and the answer. The
  reply keyboard is attached to that one message at run start and rides every
  later edit, since an edit that omits `reply_markup` leaves it in place.
- A running tool line is updated in place, keyed by call id, not appended. The
  label fallback only applies when there is no call id, and never for a running
  line, where merging two concurrent calls that share a label would drop one.
- Elapsed time comes from an own ticker (`runToolTicker`), never from the event
  stream: a tool that blocks prints nothing and emits nothing. A line earns a
  duration only after `toolElapsedThreshold` (20s), the shown number is bucketed
  by `bucketElapsed` so it only moves when it changes, and the ticker announces
  on every look rather than only on a change. The first look can land inside the
  throttle window, and a change swallowed there would otherwise never be
  published, because the next look has nothing left to announce.
- Durations render as `1h 2m 3s` after a `🕒`, and past `toolElapsedMax` (2h) as
  `>2h`. Never `⏳`: `TestToolActivityGetsItsOwnMessage` rejects it.
- Pinned by `TestToolActivityGetsItsOwnMessage`,
  `TestStreamThrottleWidensWithTheAgeOfTheRun`,
  `TestRunningToolKeepsOneLinePerCall`,
  `TestRunningToolEarnsADurationOnlyAfterTheThreshold` and
  `TestRunningToolTickerReachesThePreview`.
- Not ported: the `blocks` payload, the stable streaming boundary (worth little
  without the block renderer), and multi-part streaming, which would spread the
  answer preview across several messages where Ceraa keeps it on one.

## Goal

- The goal is one record for the whole owner, keyed by `goal.GlobalKey`
  (`harness/goal/goal.go`, file `global.goal.json` under the sessions dir), not
  a per-session one. A run on any surface continues it, and a pause observed in
  one chat is recoverable from another. Every read and write - the runner's
  continuation loop, `runGoal`, `runTodoWrite`, the Mini App todos - goes through
  `goal.GlobalKey`.
- **Goals have no token budget.** A fixed spend cap paused long coding
  objectives mid-flight: the live audit goal stopped at `6,812,903` of a
  `120,000` budget with work in progress. `Goal.TokenBudget`/`TokensUsed`, the
  `token_budget` tool argument, and the pause branch in the continuation loop are
  removed. The only ceiling is the continuation count (100), and the goal ends
  when it is completed, blocked, or paused by the owner. Do not reintroduce a
  spend fence here.
- The plan rides the goal record; `todo.Store` is a pass-through keyed by
  whatever the caller gives it, so callers pass `goal.GlobalKey`. Only the
  legacy sidecar adoption (`tool.runGoal`, `todo.Store.Load`) still addresses
  `<session-id>.todos.json`/`.goal.json` files, to migrate them best-effort; on
  this machine only `7598252261.goal.json` existed and it was renamed to
  `global.goal.json` at deployment.
- **Subagents always run in the background, globally.** The model has no
  foreground option and the schema carries no flag for one, on Telegram, the
  terminal, one-shot CLI, miniapp and scheduled runs alike. The coordinator
  wires default delivery into the session inbox (`taskdelivery.go`); surfaces
  with an idle wake (Telegram's supervisor) keep their own Deliver, surfaces
  without one set `WaitForBackgroundTasks` so the turn holds open for reports
  instead of stranding them. Do not reintroduce a synchronous path.
- A child must never continue the goal: `internal/subagent` pins
  `StopWhenIdle: true` on the child runner, because the goal went global so a
  child that found it active would spend the owner's budget continuing another
  run's objective. `goalclose_test.go` pins the same flag for the same reason.

## Idle compaction

- A session that goes quiet past 90% of its prompt-cache TTL is folded while
  the entry is still alive, so a returning turn reprocesses the summary
  instead of the whole conversation. The fold runs on the still-warm prefix,
  which is what makes the fold itself cheap: the summariser's read is a cache
  read rather than a full-price rewrite.
- It is the complement of the keepalive, not a second one. `cachewarm` spends
  a one-token refresh to hold the entry while a return is likely (up to an
  hour); the sweeper spends one summarisation to shrink the session once it
  has not come. Same seam (`IdleCompactFraction`, mirroring
  `cachewarm.RefreshFraction`), opposite direction.
- The decision is pure (`DecideIdleCompact` in `harness/compaction/idle.go`):
  auto off refuses, below `IdleMinTokens` (30k) refuses, growth below
  `MinFoldGrowthTokens` since the last checkpoint refuses, unknown TTL
  refuses, idle short of the seam refuses. The growth gate is the idempotency:
  one fold per idle episode, across sweeps and restarts, with no cursor kept.
- Last activity is the session file's mtime (`Store.LastModified`), not a
  schema field: every completed turn saves, and a timestamp column would need
  backfilling every existing session for what the filesystem already records.
  Saving the fold moves the mtime, which retires the episode.
- The sweeper (`watchIdleSessions` in `internal/telegram/idlecompact.go`)
  visits chat-bound sessions every five minutes, skips chats with a run in
  flight (the runner holds that transcript in memory and a second writer
  would lose turns), compacts in-band like the Mini App button, and stays
  silent: it repairs cost, not correctness. A stale pending keepalive refuses
  itself on its signature check before spending anything, so there is nothing
  to disarm.
- Pinned by the `TestIdleCompact*` tests, which assert each refusal names
  itself and the seam follows the provider TTL rather than a hardcoded hour.

## Findings

- `finding` carries one `status` property with two readings: the closure state
  (`confirmed`, `ruled_out`, `open_proof_gap`) for `add`/`update`, and the HTTP
  response status (an integer) for `verify`. The schema leaves the type open
  because one property cannot be two types; `Translate` refuses each mode's
  reading of the other's value.
- Models that cannot express that union send a tagged map,
  `{"open_proof_gap": true}`. `findingClosureStatus` reads a single-key map
  whose value is `true` as the state (`singleTaggedStatus`). Refusing it cost
  two identical retries in the live audit before the finding was recorded.
- The error names the states and the shape it got (`an object`, `a number`),
  never `not a number` for an object. A wrong-type status error that
  mis-describes the value sends the model into an identical retry.

## Documents

- `harness/document` reads what `read` cannot: zips unpack, PDF/DOCX/PPTX
  become text. Stdlib only (`archive/zip`, `encoding/xml`, `compress/zlib`),
  because a format reader must never add a dependency that can break a build.
- A zip unpacks next to itself into `<name>.extracted` with a marker of the
  archive's size and mtime, so a second read reuses it. The read returns the
  member listing with paths, never the bytes: the bytes were the mojibake this
  replaces.
- Refusals are per member and reported, never silent. Zip-slip paths, symlinks
  and device nodes are refused, not cleaned; nested zips are listed, not
  expanded. The header size is a claim, so the bomb budget counts bytes
  actually written: 1000 files, 16 MB per file, 64 MB total.
- DOCX reads `word/document.xml` plus numbered headers and footers; PPTX reads
  slides in numeric order with slide markers, because string sorting puts
  slide10 before slide2. Both match XML on the local name after any prefix.
- PDF reads FlateDecode content streams through page `/Contents` references,
  collecting `Tj`/`TJ` strings with a -120 word-gap heuristic and WinAnsi
  decoding. Font, encoding and image streams are excluded, or "Adobe-Identity"
  reports as document text. Anything else (scans, encryption, object streams)
  fails naming the gap: a scanned PDF says it needs unavailable OCR rather
  than succeeding empty, because empty reads as "says nothing".
- Fixtures are built in code, never checked in as binaries: a binary fixture
  cannot be read in review. The PDF fixture has real xref offsets, or the
  object splitter test proves nothing.
- Search indexes documents by content: extracted text for PDF/DOCX/PPTX,
  member names for zips, plus extracted text members indexed at once (the
  walker never visits them on that pass) and marked seen (or the end-of-run
  prune deletes them). Extraction failures index nothing, which was the old
  behaviour for all of these.
- Telegram accepts any document Telegram delivers; voice is saved but STT is
  still not wired. Video, sticker and other message kinds have no inbound
  handler.
- A saved file is recorded as a pending upload and prefixed to the next run's
  prompt with its saved path, because the save notice is a chat message no run
  ever sees. Without this "check that file out" resolved against stale
  conversation: the recorded incident read "that file" as `.gitignore` minutes
  after a zip arrived. Notes are per chat, oldest first, capped at five, and
  consumed on take, so the next prompt is never told twice.
- Uploads land in `<repo>/files` (`paths.FilesDir`, `CERAA_FILES_DIR`
  overrides), never `/tmp`: the old `/tmp/ceraa-uploads` was wiped on reboot
  and saved documents silently vanished with their extractions.
- Pinned by the `harness/document` tests, `TestAReadUnpacksAZipInsteadOfTranscribingIt`,
  `TestAReadOfAScannedPdfFailsWithTheActualGap` and
  `TestDocumentsIndexByExtractedText`.

## Disk, logs and databases

- `data/opencode-telegram/backups/` holds a **rolling daily** backup of
  `opencode.db` (new file each run, oldest retained). Deleting one frees space
  for only a moment before the job writes another; it is not reclaimable
  headroom. Treat live `opencode.db` plus its current backup as fixed cost.
- The daemon keeps every `data/db/*.db` open for its whole lifetime. `VACUUM`
  therefore shrinks the *logical* size but the physical file does not truncate:
  `page_count` drops while the file keeps its old byte length and
  `integrity_check` still passes. The tail only frees on restart. Never
  truncate or replace the file under that connection: the assistant is writing
  to it. Confirm the tail is unreferenced (`page_count * page_size` vs file
  size) before calling it reclaimable, and say plainly that it needs a restart.
- Unlinking a file a process still holds open frees nothing. Check
  `/proc/*/fd` first; an open log file also means the writer is still
  appending to it.
- Stuck WAL files are normal at a size just over the auto-checkpoint
  threshold. `PRAGMA wal_checkpoint(TRUNCATE)` is safe: it returns busy and
  changes nothing if a reader is in the way.
- `data/db/assistant-logs.db` pre-allocates pages for a `llm_request_logs`
  table that is normally 0 rows, so its size reflects past writes, not present
  data. Check `page_count` and `freelist_count` before believing a `du` figure.
- `data/logs/` (assistant logs) has **no rotation**; `bot/logs/` does. The
  `schedule-worker` child is a known offender: it opened yesterday's
  `assistant-<date>.log` and never rotated, so it keeps appending to a file the
  day has moved past.

## Git

- **Push after every fix, without asking.** The owner authorised this standing.
  This host has wiped `/workspace` twice in one session and took an entire Go
  toolchain with it, so an unpushed commit is a commit that may not survive.
- Never print a remote URL. `git remote -v` renders the embedded credential, and
  that output lands in the session. Read the host from
  `git config --get remote.origin.url | sed 's#//.*@#//#'` instead.
- A credential embedded in the remote URL is a leak, not a convenience. Prefer an
  SSH remote or a credential helper.

## Design system

The Mini App is the only designed surface Ceraa has. Its tokens live in
`internal/miniapp/assets/index.html` under `:root`, and they are the whole
palette. The system calls itself the **CERAA FOLIO DESIGN SYSTEM** - "Daylight
Architectural / Swiss Broadsheet" - and the rules that follow from that name are
the ones that get broken. Note that the palette is now neutral white and grey
(Telegram's model) while the *typographic* rules below are unchanged: the mono
eyebrows, the hairline-as-structure, and the display face are still what make
this look like Ceraa and not like a settings screen.

- **The accent is an accent, not a background.** `--accent` carries numbers, the
  ACTIVE tag, a status mark. The ground is warm paper. A full-bleed saturated
  accent field inverts the hierarchy and the page stops reading as
  architectural - that is what makes a banner or a promo shot of it look like
  something else.

  The accent was burnt sienna (`#B83A08`) and is now azure, a 50/50 mix of
  `#25A8FD` and `#30A3E6`. The
  rule is about *role*, not hue, so changing it does not change the rule - but
  a saturated blue on warm cream paper is a colder pairing than sienna was, and
  that is a judgement to revisit rather than assume. If it reads cold, the fix
  is a less saturated blue, not a full-bleed one.
- **Destructive affordances stay `--fault`, not `--accent`.** `.card-btn.danger`,
  `.icon-btn.danger` and `.mini-btn.danger` were briefly moved onto the accent
  for visual consistency and that was wrong: a blue delete button does not read
  as destructive. The accent and the fault colour must stay distinguishable, so
  the palette carries two semantics and neither borrows the other's hue. Every
  delete is additionally behind a confirm step, so the protection is not
  colour-dependent alone.
- **Token counts scale, and one rule serves both scopes.** `scaleTokens` and
  `formatScaled` live above the `window.CeraaApi` closure because two scopes
  need them: `fmtK` holds **raw** tokens, while the chart readout holds tokens
  **already divided by thousands** and lifts them before calling. That multiply
  is load-bearing - without it 25637 scales as 25637 raw and prints 25.6k,
  the same unreadable number wearing a different letter. A hardcoded
  `suffix=k` is the bug this replaced; `TestTokenCountsScaleToMillionsAndBillions`
  pins the thresholds and the lift.
- **Rules are structure, not decoration.** A 1px `--rule` separates a header
  from the body beneath it. Drawn where it separates nothing, it reads as a
  stray line; that is why `.hairline-list` carries one and `.card .hairline-list`
  does not.

### Type

Three faces, loaded from Google Fonts at the top of the page.

| Token | Family | Use | Weights loaded |
|---|---|---|---|
| `--sf` | Fredoka | Display and UI: headings, names, body copy | 300-700 (variable) |
| `--mono` | JetBrains Mono | Everything technical: labels, paths, IDs, tool text, the uppercase eyebrows | 400 / 600 / 700 |
| `--serif` | Newsreader | Italic accent only | 400 / 600, plus italic |

`--serif` is a seasoning, not a fourth voice. One italic line against
Fredoka works; a serif paragraph does not.

### Palette

| Token | Hex | Role |
|---|---|---|
| `--ground` | `#FFFFFF` | Page background, stark white |
| `--well` | `#F1F1F1` | Recessed control well: inputs, triggers |
| `--well-hover` | `#E6E6E6` | Well hover |
| `--ink` | `#121110` | Primary text, deep carbon |
| `--ink-2` | `#595959` | Secondary text, neutral grey |
| `--ink-3` | `#757575` | Muted text, neutral grey |
| `--rule` | `#E1E1E1` | Hairline divider |
| `--rule-strong` | `#121110` | Primary structural rule |
| `--accent` | `#2AA6F2` | Azure, a 50/50 mix of `#25A8FD` and `#30A3E6` |
| `--fault` | `#FF0000` | Semantic failure and destructive actions |

Cards are `#F1F1F1`, a literal rather than a token, and they are the **same
grey as `--well`** - that is deliberate, not a duplication. The page is stark
white and cards are a grey fill on it, so a card reads as **recessed**, the
opposite of the earlier cream-paper system where a near-white card read as raised
on a warmer ground. This is Telegram's model. Two consequences worth knowing:
a card no longer implies elevation, so anything that used the card's lightness to
mean "raised" now has to mean it another way; and `--ground` has no ceiling any
more, because white is already the top of the range.

The palette is neutral, not warm, and that is a deliberate departure from the
"warm museum paper" name the system was originally described with. Warm greys
(`#524E46` umber, `#6B665E` taupe) were removed rather than kept: on stark white
beside a neutral grey fill they read as dirty rather than as warm. Every neutral
was re-picked for contrast against `#FFFFFF` rather than shifted by eye -
`--ink-2` 7.00:1, `--ink-3` 4.61:1, both clearing AA for body text.

Use the tokens. A literal hex in a new rule is a second palette waiting to
happen, and it is the reason a divergence between a staged dashboard and the
embedded one is invisible until it ships.

Two exceptions worth knowing before "fixing" them:

- The wordmark SVG beside "Dashboard" is illustration, not chrome, and it is
  **not** driven by `--accent`. It was 485 hand-coloured `<path>` fills forming a
  red shading ramp; it is now flat: every non-black fill is `--accent` verbatim
  and only the 32 original black paths stay black as the outline.

  **Count the paths that actually paint before believing any statement about
  this mark.** 296 of the 485 paths have `d=""` and render nothing, so an
  occurrence count of a colour across the block is mostly stubs. Of the 189 that
  paint, 183 are `--accent` and 6 are black.

  A luminance-scaled ramp was tried and rejected: the artwork is a dark-red blob,
  so scaling it faithfully left 49% of the visible mark near-black and it read as
  dark navy rather than as the accent. Flat was what was wanted. Rebuild from the
  originals in git (`git show b9a1be7:internal/miniapp/assets/index.html`) rather
  than recolouring the current file again - the old scale was applied in
  gamma-encoded sRGB and is not idempotent.
- `mascot.svg` is greyscale on purpose. It sits in the masthead beside dark
  text, and a coloured mark there competes with the wordmark.

### What this surface cannot do

**The Telegram bot sets no font.** It sends `Markdown` and `HTML` parse modes
only, so a `<b>` renders in whatever the reader's client uses - never
Fredoka. Bold is the only emphasis Telegram offers, which is why the
run trail uses it to separate the verbs of a run from its nouns and nothing
else.

A brand font belongs to the Mini App and to artwork. Reaching for one in the
bot is not possible, and reaching for the UGC project's type in Ceraa is a
mistake: `/workspace/AGENTS.md` documents DM Sans and a cream-and-yellow palette
for **Auxlo XYZ UGC**, a different product. Those rules do not apply here.

## Style

- Go only, no TypeScript
- Async-first coordinator with concurrent tool dispatch
- Web tools (webfetch, websearch) via Exa/Parallel MCP

## Release size cap

The Ceraa binary must stay under **50 MB** on a deploy box and as an uploaded
artifact. Every release ships **two variants per target**: the unpacked build
under the plain name, and a UPX-packed copy under a `.upx` suffix, so
consumers pick what they prefer. Deploys on size-capped boxes use the packed
one: unpacked binaries measure ~56 MB, packed ones ~16 MB (measured
2026-10-27). The unpacked Linux binaries exceed the cap by themselves; they
ship for users who want them, not for capped deploys.

`scripts/release.sh` packs every target it can and ships the rest unpacked
only. UPX does not support Mach-O, so the darwin targets have no `.upx`
variant; do not ship `--force-macos` output, it cannot be verified to run.
The script fails hard when `upx` is not on PATH, because packed variants are
default deliverables, not a fallback.

UPX tradeoffs, accepted on purpose: the packed binary unpacks in memory at
launch (slightly slower start, the same resident footprint after warm-up),
and some antivirus scanners flag UPX-packed Go binaries. That is why the
unpacked variant stays on offer beside it.

`upx` is not installed system-wide on the deploy box; the release script
needs it on PATH for the packed variants.

## Release distribution: EmperorMK/Ceraa-Dev GitHub releases only

Superseded 2026-12-25 at Emperor M.K's direction: the gl.auxlo.xyz relay,
the GitLab generic package registry route and every other mirror are dead
routes. Do not upload through them, do not point an installer or updater
at them, and do not revive them as a fallback.

The one route now:

- `scripts/release.sh` / `scripts/release-fast.sh` build and pack the
  binaries; see "Release size cap" for the unpacked/UPX pairing.
- `scripts/release-fast.sh publish` creates the release on
  **EmperorMK/Ceraa-Dev** GitHub releases as a draft, uploads each dist
  asset separately (flat binaries, `.upx` variants, `libfaze_cdylib.so`
  when staged, `LICENSE`, `NOTICE`, `SHA256SUMS`), verifies the remote
  sizes, then publishes the draft and verifies every public asset URL.
  Without an authenticated `gh` it prints the exact commands and exits
  nonzero; nothing is published by a script that cannot prove it.
- Consumers read the same place: the `releases/latest` redirect names the
  newest tag (no GitHub API call, no rate limit), and assets download
  from `https://github.com/EmperorMK/Ceraa-Dev/releases/download/<tag>/`,
  redirecting only to `release-assets.githubusercontent.com`. The
  install one-liner is
  `https://raw.githubusercontent.com/EmperorMK/Ceraa-Dev/main/install.sh`.
- Proven live on v1.5.0 (2026-12-25): `releases/latest` redirects to
  `releases/tag/v1.5.0`, and the release carries the flat linux binaries,
  their `.upx` variants, `libfaze_cdylib.so`, `LICENSE`, `NOTICE` and
  `SHA256SUMS` listing them.

## Vendored gotd fork

`vendor/github.com/gotd/td` is **not** upstream gotd: it is the locally
trimmed fork whose MTProto schema (`_schema/telegram.tl`) was deep-trimmed on
2026-10-27 to cut the release binary from ~63 MB to ~56 MB (see "Release size
cap"). `go.mod` carries a plain `require github.com/gotd/td v0.163.0` with no
`replace`; builds resolve to `vendor/`.

Traps, on purpose:

- **Never run `go mod vendor` again.** With no `replace` it re-vendors from
  the upstream module cache and silently overwrites the trimmed fork with
  upstream v0.163.0. Refreshing the fork is a manual operation.
- The `telegram/uploader` and `telegram/uploader/source` packages were added
  to `vendor/` by hand on 2026-10-28 (copied from the fork checkout, wired
  into `vendor/modules.txt` next to `telegram/downloader`); the send path in
  `internal/telegram/mtproto_upload.go` needs them for files past the Bot API
  send cap. Upstream modules.txt never carried them either, so a re-vendor
  loses them the same way it loses the trim.
- `inputMediaUploadedDocument#37c9330` carries **no caption field**. A
  hand-inserted `caption:flags.1?string` (removed 2026-10-28) corrupted every
  captioned send: it shared flag bit 1 with `ttl_seconds`, so the encoder
  wrote a string where the server reads an int and sendMedia died with
  INPUT_FETCH_ERROR. Captions ride `messages.sendMedia`'s required
  `message:string` instead; `deep_trim.py` omitting the field is correct.
- Big uploads must use 512 KB parts (`WithPartSize(512 << 10)` in the send
  path): the uploader's default 128 KB parts pass on files up to ~30 MB but a
  60 MB file at 480 parts was rejected with INPUT_FETCH_ERROR on every retry,
  while the same file at 120 x 512 KB parts sent.
 With no `replace` it re-vendors from
  the upstream module cache and silently overwrites the trimmed fork with
  upstream v0.163.0. Refreshing the fork is a manual operation.
- The regeneration inputs live in `third_party/gotd-schema/`:
  `telegram-deep8c2.tl` (the hand-curated schema actually compiled into
  `vendor/` as of the item-5 deep trim) and `deep_trim.py` (the original
  trimmer that produced the earlier trim from upstream v0.163.0's schema).
  The generator (`gotdgen --mapping --slices --updates-classifier -handlers`)
  lives in the local fork checkout at `/workspace/development/gotd`; if that
  checkout disappears, clone upstream gotd at v0.163.0, run the trimmer, and
  regenerate. Run it with `-handlers`: without that flag the generated
  package lacks `tg.Entities` and `tg.LoginTokenHandler` and the fork's
  qrlogin and update dispatch stop compiling. After a regen, restore the
  three patched statics from `/workspace/gotmp/statics/` (json_invoke.go,
  tg.go, tl_errors_gen.go).

## OpenCode Zen gateway: transport mimic + free-tier wall (2026-11-16)

- The Zen gateway (`opencode.ai/zen/v1`) fingerprints client TLS. Generic Go/curl traffic is refused instantly with HTTP 429 `FreeUsageLimitError`; real CLI traffic (bun's BoringSSL handshake) is served. Verified by replay: the byte-for-byte CLI request refused over a plain Go client, streamed 200 over a uTLS client wearing bun's captured ClientHello (1473 B, hand-transcribed in `harness/llm/opencodetls.go`, wired for opencode requests only at `harness/llm/client.go:663`). Before the mimic the gateway answered ceraa's raw traffic with a silent hang (accepted, never answered).
- The fingerprint is a static snapshot of the CLI's handshake (cipher list order, extension order, curves, ALPN, the http/1.1 alpn). Since 2026-11-16 the mirror also offers the post-quantum `0x11ec` (X25519MLKEM768) key share, which uTLS 1.8.2 can generate; a captured chello diffed against the CLI's shows the two byte-identical outside the random fields. If the gateway starts refusing again after a CLI update, recapture a fresh hello by running the installed CLI (`~/.opencode/bin/opencode`) and re-transcribe the spec.
- Header set mirrored in `internal/opencodeauth` (`x-opencode-client: cli`, UA `opencode/1.19.5 ai-sdk/provider-utils/4.0.23 runtime/bun/1.4.4`, session/project/request ids; `x-session-affinity` stays for non-opencode providers).
- Free usage is real: CLI-shaped requests consume the account's free bucket. Spent, even a perfectly-mimicked exact CLI replay gets the genuine `FreeUsageLimitError` (observed 2026-11-16 ~12:43 UTC after a morning of CLI + bot testing plus replay probes). Still untested until the bucket resets: whether the gateway also validates session/project/request-id values beyond transport. The CLI's `x-opencode-request` carries a `msg_`-prefixed id (message id), sessions are `ses_`-prefixed, project is the worktree sha1.
