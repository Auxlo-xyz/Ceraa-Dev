#!/usr/bin/env bash
# Build the public release artifacts: four binaries, license files and
# checksums.
#
# The system prompt is compiled into each binary from prompt/system.txt, and
# the Mini App page likewise from internal/miniapp/assets/. Neither is staged
# as a sidecar, so a released binary remains self-contained.
set -euo pipefail

cd "$(dirname "$0")/.."

# The version is the latest tag, so a release can never report a version the tag
# does not name. It was a hardcoded constant once and every release said 0.1.0.
VERSION="${1:-$(git describe --tags --abbrev=0 2>/dev/null || true)}"
[ -n "$VERSION" ] || VERSION="0.0.0-dev"
VERSION="${VERSION#v}"

if ! command -v go >/dev/null 2>&1; then
  if [ -x /usr/local/go/bin/go ]; then
    PATH="/usr/local/go/bin:$PATH"; export PATH
  elif [ -x /workspace/.local/go/bin/go ]; then
    PATH="/workspace/.local/go/bin:$PATH"; export PATH
  else
    echo "release: no go toolchain found" >&2
    exit 1
  fi
fi

rm -rf dist
mkdir -p dist

# Release binaries bake the MTProto application credential the same way
# scripts/build.sh does, read from the deploy box's env file so the source
# tree stays clean. Extractability from a shipped binary is accepted: that is
# how every Telegram client works, and the app credential identifies the
# application, not any one box.
CERAA_ENV_FILE="${CERAA_ENV_FILE:-/workspace/ceraa/runtime/env.sh}"
RELEASE_LDFLAGS="-s -w -X ceraa/internal/build.Version=$VERSION"
if [ -n "${CERAA_TG_API_ID:-}" ] && [ -n "${CERAA_TG_API_HASH:-}" ]; then
  RELEASE_LDFLAGS="$RELEASE_LDFLAGS -X ceraa/internal/telegram.bakedAPIID=$CERAA_TG_API_ID -X ceraa/internal/telegram.bakedAPIHash=$CERAA_TG_API_HASH"
elif [ -f "$CERAA_ENV_FILE" ]; then
  set -a; # shellcheck disable=SC1090
  . "$CERAA_ENV_FILE" 2>/dev/null || true
  set +a
  if [ -n "${CERAA_TG_API_ID:-}" ] && [ -n "${CERAA_TG_API_HASH:-}" ]; then
    RELEASE_LDFLAGS="$RELEASE_LDFLAGS -X ceraa/internal/telegram.bakedAPIID=$CERAA_TG_API_ID -X ceraa/internal/telegram.bakedAPIHash=$CERAA_TG_API_HASH"
  fi
fi

# A release binary without the baked MTProto app credential degrades silently:
# downloads past the Bot API 20 MB cap fall back to a refusal, which is how a
# hotfix build shipped credential-less by accident on 2026-11-02. Fail loud
# instead of shipping that.
if [ -z "${CERAA_TG_API_ID:-}" ] || [ -z "${CERAA_TG_API_HASH:-}" ]; then
  echo "release: no MTProto app credential found (set CERAA_TG_API_ID and CERAA_TG_API_HASH, or let $CERAA_ENV_FILE define them)" >&2
  echo "release: refusing to cut a release whose >20 MB downloads would silently fail" >&2
  exit 1
fi

# Same flags as scripts/build.sh: -trimpath removes absolute build paths,
# -buildvcs=false removes the commit hash, and -s -w strip the symbol table and
# DWARF. Only this script adds -X for the version, which is what makes a release
# report the tag rather than the -dev default.
# CERAA_GCFLAGS lets a memory-starved build box opt packages out of
# optimization, exactly as scripts/build.sh does (that script documents the
# why: the gotd packages peak near 3 GiB when fully optimized, which kills
# every build on a ~3 GiB budget). Same ;-separated spec list, spelled out
# the same way so bash does no word-splitting.
gcflags_args=()
if [ -n "${CERAA_GCFLAGS:-}" ]; then
  IFS=';' read -ra gcflags_specs <<< "$CERAA_GCFLAGS"
  for spec in "${gcflags_specs[@]}"; do
    gcflags_args+=("-gcflags=$spec")
  done
fi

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

targets=("linux amd64" "linux arm64" "darwin amd64" "darwin arm64")

# Fail before building anything: a toolchain discovered missing after three
# targets have already been built wastes the whole run.
for target in "${targets[@]}"; do
  set -- $target
  cc="$(cross_cc "$1" "$2")"
  if ! command -v "$cc" >/dev/null 2>&1; then
    echo "release: C toolchain '$cc' for $1/$2 not found; install it or set the matching CC_<OS>_<ARCH> override (see cross_cc)" >&2
    exit 1
  fi
done

for target in "${targets[@]}"; do
  set -- $target
  cc="$(cross_cc "$1" "$2")"
  echo "release: building ceraa-$1-$2 (CC=$cc)"
  CGO_ENABLED=1 CC="$cc" GOOS="$1" GOARCH="$2" \
    go build -trimpath -buildvcs=false \
      -ldflags="$RELEASE_LDFLAGS" \
      ${gcflags_args[@]+"${gcflags_args[@]}"} \
      -o "dist/ceraa-$1-$2" .
done

# The system prompt is compiled into the binary from prompt/system.txt and the
# Mini App page likewise from internal/miniapp/assets/. No sidecars are
# staged: the runtime serves both from memory and ignores copies beside the
# executable, so shipping them only invites editing a file that changes
# nothing.
# Release artifacts ship in two variants per target: the unpacked build under
# the plain name, and a UPX-packed copy under a .upx suffix, so consumers pick
# whichever they prefer. Deploys on size-capped boxes use the packed one: the
# unpacked binaries measure ~56 MB and the packed ones ~16 MB, under the 50 MB
# cap both on disk and as an upload. UPX does not support Mach-O, so the darwin
# targets ship unpacked only. UPX-packed Go binaries can draw antivirus false
# positives, which is why the unpacked variant stays on offer (see AGENTS.md).
if ! command -v upx >/dev/null 2>&1; then
  echo "release: upx not found on PATH; it is required for the .upx release variants" >&2
  exit 1
fi
for f in dist/ceraa-*; do
  [ -f "$f" ] || continue
  case "$f" in *.upx) continue ;; esac
  if cp "$f" "$f.upx" && upx --best "$f.upx" >/dev/null; then
    echo "release: $(basename "$f").upx packed ($(( $(stat -c %s "$f") / 1024 / 1024 )) MB -> $(( $(stat -c %s "$f.upx") / 1024 / 1024 )) MB)"
  else
    rm -f "$f.upx"
    echo "release: upx cannot pack $(basename "$f"); shipping it unpacked only" >&2
  fi
done

cp -f LICENSE NOTICE dist/

( cd dist && sha256sum ceraa-* LICENSE NOTICE > SHA256SUMS )

echo "release: version $VERSION"
echo "release: artifacts"
( cd dist && ls -1 | sed 's/^/  /' )
echo "release: checksums"
sed 's/^/  /' dist/SHA256SUMS
