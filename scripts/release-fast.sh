#!/usr/bin/env bash
# Fast release path for Ceraa: the same artifacts as scripts/release.sh, cut
# into short independently re-runnable stages so no single run hits the box's
# ~15 minute run cap, with the two linux binaries packed in parallel instead
# of one after another.
#
#   release-fast.sh build      four release binaries (flags identical to release.sh)
#   release-fast.sh pack       upx the linux pair in parallel, gzip all four,
#                              stage LICENSE/NOTICE, write SHA256SUMS
#   release-fast.sh publish    publish dist/ as a GitHub release on
#                              EmperorMK/Ceraa-Dev, the only place Ceraa Dev
#                              releases go: draft first, each asset uploaded
#                              separately, remote sizes verified against the
#                              local files, then the draft is published and
#                              every asset URL verified at its exact size
#   release-fast.sh all        the three in order (one long run)
#
# Publishing needs an authenticated gh (gh auth status). Without one,
# publish prints the exact commands to run and exits nonzero, so a
# missing credential can never read as a published release.
# Build flags must stay in sync with scripts/build.sh and scripts/release.sh;
# those scripts document why each flag exists.
#
# The Go build cache lives on /tmp by default and a sandbox restart wipes /tmp,
# so the first build after a restart compiles cold and slower; every later
# build in the same container lifetime is a warm incremental one.
set -euo pipefail
cd "$(dirname "$0")/.."

STAGE="${1:-all}"
DRYRUN="${DRYRUN:-0}"

export GOMEMLIMIT="${GOMEMLIMIT:-2400MiB}"
export GOMAXPROCS="${GOMAXPROCS:-3}"
export GOCACHE="${GOCACHE:-/tmp/gocache}"

VERSION="$(git describe --tags --abbrev=0 2>/dev/null || true)"
[ -n "$VERSION" ] || VERSION="0.0.0-dev"
VERSION="${VERSION#v}"

CERAA_ENV_FILE="${CERAA_ENV_FILE:-/workspace/ceraa/runtime/env.sh}"

need_go() {
  if ! command -v go >/dev/null 2>&1; then
    local candidate
    for candidate in /usr/local/go/bin /workspace/tools/go/bin /workspace/.local/go/bin; do
      if [ -x "$candidate/go" ]; then PATH="$candidate:$PATH"; export PATH; break; fi
    done
  fi
  command -v go >/dev/null 2>&1 || { echo "release-fast: no go toolchain found" >&2; exit 1; }
}

need_upx() {
  UPX_BIN="$(command -v upx 2>/dev/null || true)"
  if [ -z "$UPX_BIN" ]; then
    local candidate
    for candidate in /tmp/upxd/upx-5.0.2-amd64_linux/upx /workspace/tools/upx/upx; do
      if [ -x "$candidate" ]; then UPX_BIN="$candidate"; break; fi
    done
  fi
  [ -n "$UPX_BIN" ] || { echo "release-fast: upx not found on PATH or /tmp/upxd; it is required for the .upx variants" >&2; exit 1; }
}

# Release binaries bake the MTProto application credential exactly as
# scripts/build.sh does, read from the deploy box's env file. A release
# without it degrades silently (downloads past the Bot API 20 MB cap refuse);
# release.sh documents the 2026-11-02 incident, so fail loud here too.
release_ldflags() {
  local LDFLAGS="-s -w -X ceraa/internal/build.Version=$VERSION"
  if [ -z "${CERAA_TG_API_ID:-}" ] || [ -z "${CERAA_TG_API_HASH:-}" ]; then
    if [ -f "$CERAA_ENV_FILE" ]; then
      set -a; . "$CERAA_ENV_FILE" 2>/dev/null || true; set +a
    fi
  fi
  if [ -n "${CERAA_TG_API_ID:-}" ] && [ -n "${CERAA_TG_API_HASH:-}" ]; then
    LDFLAGS="$LDFLAGS -X ceraa/internal/telegram.bakedAPIID=$CERAA_TG_API_ID -X ceraa/internal/telegram.bakedAPIHash=$CERAA_TG_API_HASH"
  else
    echo "release-fast: no MTProto app credential found (set CERAA_TG_API_ID and CERAA_TG_API_HASH, or let $CERAA_ENV_FILE define them); refusing to cut a release whose >20 MB downloads would silently fail" >&2
    exit 1
  fi
  printf '%s' "$LDFLAGS"
}

do_build() {
  need_go
  local LDFLAGS; LDFLAGS="$(release_ldflags)"
  local gcflags_args=() specs=() spec
  if [ -n "${CERAA_GCFLAGS:-}" ]; then
    IFS=';' read -ra specs <<< "$CERAA_GCFLAGS"
    for spec in "${specs[@]}"; do gcflags_args+=("-gcflags=$spec"); done
  fi
  rm -rf dist
  mkdir -p dist
  # cgo is mandatory: fazeffi (the session store) is a cgo binding with no
  # pure-Go fallback, so every target needs a C toolchain. Cross targets need
  # one for their target triple; CC_<OS>_<ARCH> overrides the default.
  cross_cc() { # $1=GOOS $2=GOARCH
    case "$1/$2" in
      linux/amd64)  echo "${CC:-gcc}" ;;
      linux/arm64)  echo "${CC_LINUX_ARM64:-aarch64-linux-gnu-gcc}" ;;
      darwin/amd64) echo "${CC_DARWIN_AMD64:-x86_64-apple-darwin-cc}" ;;
      darwin/arm64) echo "${CC_DARWIN_ARM64:-arm64-apple-darwin-cc}" ;;
    esac
  }
  local targets=("linux amd64" "linux arm64" "darwin amd64" "darwin arm64")
  local target cc
  # Fail before building anything: a toolchain discovered missing after three
  # targets have already been built wastes the whole run.
  for target in "${targets[@]}"; do
    set -- $target
    cc="$(cross_cc "$1" "$2")"
    if ! command -v "$cc" >/dev/null 2>&1; then
      echo "release-fast: C toolchain '$cc' for $1/$2 not found; install it or set the matching CC_<OS>_<ARCH> override (see cross_cc)" >&2
      exit 1
    fi
  done
  for target in "${targets[@]}"; do
    set -- $target
    cc="$(cross_cc "$1" "$2")"
    echo "release-fast: building ceraa-$1-$2 (CC=$cc)"
    CGO_ENABLED=1 CC="$cc" GOOS="$1" GOARCH="$2" \
      go build -trimpath -buildvcs=false \
      -ldflags="$LDFLAGS" \
      ${gcflags_args[@]+"${gcflags_args[@]}"} \
      -o "dist/ceraa-$1-$2" .
  done
}

do_pack() {
  need_upx
  local f
  for f in dist/ceraa-linux-amd64 dist/ceraa-linux-arm64 dist/ceraa-darwin-amd64 dist/ceraa-darwin-arm64; do
    [ -f "$f" ] || { echo "release-fast: missing $f; run 'release-fast.sh build' first" >&2; exit 1; }
  done
  local avail_mb; avail_mb="$(free -m | awk '/^Mem:/{print $7}')"
  pack_one() {
    cp "$1" "$1.upx"
    if timeout 420 "$UPX_BIN" -9 "$1.upx" >/dev/null; then
      echo "release-fast: packed $(basename "$1").upx ($(( $(stat -c %s "$1") / 1024 / 1024 )) -> $(( $(stat -c %s "$1.upx") / 1024 / 1024 )) MB)"
    else
      rm -f "$1.upx"
      echo "release-fast: upx could not pack $(basename "$1"); shipping it unpacked only" >&2
    fi
  }
  if [ "${avail_mb:-0}" -ge 1500 ]; then
    echo "release-fast: packing the two linux binaries in parallel (${avail_mb} MB available)"
    pack_one dist/ceraa-linux-amd64 &
    pack_one dist/ceraa-linux-arm64 &
    wait
  else
    echo "release-fast: only ${avail_mb} MB free; packing sequentially"
    pack_one dist/ceraa-linux-amd64
    pack_one dist/ceraa-linux-arm64
  fi
  # -n strips the gzip header timestamp, so rebuilding an identical tree reproduces the same .gz bytes (upx output still embeds a build time and cannot be made byte-stable).
  # UPX does not support Mach-O, so the darwin targets ship unpacked only;
  # gzip keeps the original files: the unpacked variant stays on offer (see
  # AGENTS.md on the antivirus false-positive tradeoff).
  for f in ceraa-linux-amd64 ceraa-linux-arm64 ceraa-darwin-amd64 ceraa-darwin-arm64; do
    gzip -9 -n -k -f "dist/$f"
    echo "release-fast: gzipped $f.gz"
  done
  cp -f LICENSE NOTICE dist/
  # SHA256SUMS covers every asset the release will carry, including the
  # faze cdylib when it has been staged into dist/ before pack: the
  # updater verifies the library against this same file and skips the
  # leg when the library is not listed.
  local sums_files=(ceraa-* LICENSE NOTICE)
  [ -f dist/libfaze_cdylib.so ] && sums_files+=(libfaze_cdylib.so)
  ( cd dist && sha256sum "${sums_files[@]}" > SHA256SUMS )
}

do_publish() {
  # Ceraa Dev releases go only to EmperorMK/Ceraa-Dev GitHub releases.
  # Staged the way AGENTS.md prescribes: draft first, each asset uploaded
  # separately with its own exit status judged (never through a pipe),
  # remote sizes verified, and only then draft=false.
  local REPO="EmperorMK/Ceraa-Dev"
  local TAG="v$VERSION"
  [ -f dist/SHA256SUMS ] || { echo "release-fast: dist/SHA256SUMS missing; run 'release-fast.sh pack' first" >&2; exit 1; }
  [ "$VERSION" != "0.0.0-dev" ] || { echo "release-fast: no version tag found; refusing to publish $TAG" >&2; exit 1; }
  local assets=() f
  for f in dist/*; do
    [ -f "$f" ] && assets+=("$f")
  done
  [ "${#assets[@]}" -gt 0 ] || { echo "release-fast: dist/ is empty; run 'release-fast.sh pack' first" >&2; exit 1; }
  if [ ! -f dist/libfaze_cdylib.so ]; then
    echo "release-fast: warning: dist/libfaze_cdylib.so is absent, so this release carries no faze cdylib asset and updaters will skip the library leg" >&2
  fi
  print_publish_commands() {
    echo "release-fast: publish $TAG to https://github.com/$REPO/releases with:"
    echo "  gh release create $TAG --repo $REPO --draft --title $TAG --notes-file <notes>"
    for f in "${assets[@]}"; do
      echo "  gh release upload $TAG $f --repo $REPO --clobber"
    done
    echo "  gh api -X PATCH repos/$REPO/releases/<draft-id> -F draft=false"
    echo "release-fast: asset URLs will be https://github.com/$REPO/releases/download/$TAG/<asset>"
  }
  if [ "$DRYRUN" = "1" ]; then
    echo "release-fast: DRYRUN - would publish ${#assets[@]} assets from dist/ as $TAG on $REPO"
    print_publish_commands
    return 0
  fi
  if ! command -v gh >/dev/null 2>&1 || ! gh auth status >/dev/null 2>&1; then
    echo "release-fast: gh is missing or not authenticated; nothing was published" >&2
    print_publish_commands
    exit 1
  fi
  local is_draft=""
  if is_draft="$(gh release view "$TAG" --repo "$REPO" --json isDraft --jq .isDraft 2>/dev/null)"; then
    echo "release-fast: release $TAG already exists on $REPO (draft=$is_draft); uploading into it"
  else
    echo "release-fast: creating draft release $TAG on $REPO"
    gh release create "$TAG" --repo "$REPO" --draft --title "$TAG" \
      --notes "Ceraa Dev $TAG. Assets: flat and UPX-packed binaries, SHA256SUMS beside them." \
      || { echo "release-fast: draft creation failed; check for a leftover draft before retrying (see AGENTS.md publishing gotchas)" >&2; exit 1; }
    is_draft="true"
  fi
  for f in "${assets[@]}"; do
    local out rc
    out="$(gh release upload "$TAG" "$f" --repo "$REPO" --clobber 2>&1)"; rc=$?
    if [ $rc -ne 0 ]; then
      echo "release-fast: FAIL upload $f rc=$rc ${out:0:200}" >&2
      exit 1
    fi
    echo "release-fast: uploaded $f ($(stat -c %s "$f") bytes)"
  done
  # Verify the remote asset set and sizes before publishing the draft.
  gh api "repos/$REPO/releases/tags/$TAG" | python3 -c '
import json, os, sys
release = json.load(sys.stdin)
remote = {a["name"]: a["size"] for a in release.get("assets", [])}
fail = 0
for name in sorted(os.listdir("dist")):
    path = os.path.join("dist", name)
    if not os.path.isfile(path):
        continue
    want = os.path.getsize(path)
    got = remote.get(name)
    if got != want:
        print(f"release-fast: VERIFY FAIL {name} remote={got} want={want}")
        fail = 1
    else:
        print(f"release-fast: ok {name} ({got} bytes)")
sys.exit(fail)
' || { echo "release-fast: remote asset verification FAILED; the draft stays unpublished" >&2; exit 1; }
  if [ "$is_draft" = "true" ]; then
    local draft_id
    draft_id="$(gh api "repos/$REPO/releases/tags/$TAG" --jq .id)"
    gh api -X PATCH "repos/$REPO/releases/$draft_id" -F draft=false >/dev/null \
      || { echo "release-fast: publishing the draft failed" >&2; exit 1; }
    echo "release-fast: published $TAG"
  fi
  echo "release-fast: verifying public asset URLs"
  local fail=0 code got local_size
  for f in "${assets[@]}"; do
    local name="$(basename "$f")"
    local_size="$(stat -c %s "$f")"
    read -r code got < <(curl -sIL -o /dev/null -w '%{http_code} %{size_download}' "https://github.com/$REPO/releases/download/$TAG/$name" || echo "000 0")
    # size_download is 0 for a HEAD chain; fall back to the final
    # Content-Length header when curl reports no body size.
    if [ "$got" = "0" ]; then
      got="$(curl -sIL "https://github.com/$REPO/releases/download/$TAG/$name" | tr -d '\r' | awk 'tolower($1)=="content-length:"{v=$2} END{print v+0}')"
    fi
    if [ "$code" != "200" ] || [ "$got" != "$local_size" ]; then
      echo "release-fast: VERIFY FAIL $name http=$code got=$got want=$local_size"
      fail=1
    else
      echo "release-fast: ok $name (200, $got bytes) https://github.com/$REPO/releases/download/$TAG/$name"
    fi
  done
  [ "$fail" = "0" ] || { echo "release-fast: URL verification FAILED" >&2; exit 1; }
  echo "release-fast: $TAG is live at https://github.com/$REPO/releases/tag/$TAG"
}

run_stage() {
  local name="$1" s; shift
  s="$(date +%s)"
  "$@"
  echo "release-fast: stage $name took $(( $(date +%s) - s ))s"
}

case "$STAGE" in
  build)   run_stage build do_build ;;
  pack)    run_stage pack do_pack ;;
  publish) run_stage publish do_publish ;;
  all)     run_stage build do_build; run_stage pack do_pack; run_stage publish do_publish ;;
  *) echo "usage: release-fast.sh build|pack|publish|all" >&2; exit 2 ;;
esac
