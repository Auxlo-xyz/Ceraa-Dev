#!/usr/bin/env bash
# Ceraa self-update helper.
#
# Swaps the installed binary for the latest Ceraa Dev release from
# EmperorMK/Ceraa-Dev GitHub releases, the only place releases are
# published. With a runtime-dir layout it also restarts
# the bot and rolls back if the new binary does not come up polling;
# without one it swaps the binary and leaves the restart to whoever
# supervises the service, because killing every process named ceraa
# and guessing how to start it again is how an update takes a healthy
# install down. The outcome crosses the restart as a receipt file in
# the data directory, written after the swap it describes.
#
# Usage:
#   selfupdate.sh [--check] [--force] [--unpacked] [--runtime DIR]
#
#   --check      print current and latest, change nothing
#   --force      install even when not newer (downgrade or same version)
#   --unpacked   install the plain flat variant instead of the packed .upx
#   --runtime    point at a runtime-dir layout (run_ceraa.sh, bin/ceraa,
#                bot-stdout.log); same as setting CERAA_RUNTIME_DIR
#
# Environment:
#   CERAA_RUNTIME_DIR  optional runtime-dir layout; without it the binary is
#                      resolved from PATH (what install.sh sets up)
#   CERAA_HOME         Ceraa's data dir; the receipt lands here
#                      (default $HOME/.config/ceraa)
#
# The packed (.upx) variant is the default: size-capped deploys use it. The
# unpacked variant is for machines that cannot exec packed binaries.
set -euo pipefail

RUNTIME_DIR="${CERAA_RUNTIME_DIR:-}"
BIN=""
LOG=""
DATA_DIR="${CERAA_HOME:-$HOME/.config/ceraa}"
REPO="EmperorMK/Ceraa-Dev"

FORCE=0
CHECK=0
VARIANT="packed"
while [ $# -gt 0 ]; do
  case "$1" in
    --check)    CHECK=1 ;;
    --force)    FORCE=1 ;;
    --unpacked) VARIANT="unpacked" ;;
    --runtime)  [ $# -ge 2 ] || { echo "selfupdate: --runtime needs a directory" >&2; exit 2; }
                RUNTIME_DIR="$2"; shift ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
  shift
done

log() { echo "selfupdate: $*"; }
die() { echo "selfupdate: $*" >&2; exit 1; }

command -v curl >/dev/null || die "curl not found"
command -v python3 >/dev/null || die "python3 not found"
command -v sha256sum >/dev/null || die "sha256sum not found"

# Downloads stay on the publisher's hosts, initial URL and redirect
# chain alike: the checksum is same-source, so whoever chooses the
# host chooses both the bytes and the digest that blesses them.
check_url() {
  case "$1" in
    https://github.com/*|https://release-assets.githubusercontent.com/*) ;;
    *) die "refusing download from non-GitHub host: $1" ;;
  esac
}
download() { # download URL OUT
  check_url "$1"
  eff=$(curl --proto '=https' --proto-redir '=https' -fsSL -o "$2" -w '%{url_effective}' "$1") \
    || die "download failed: $1"
  check_url "$eff"
}

# Resolve the bot binary. A runtime-dir install keeps the bin/ceraa layout;
# a plain install.sh install puts ceraa on PATH. A symlinked binary is
# resolved so the swap replaces the target, not the link.
if [ -n "$RUNTIME_DIR" ]; then
  BIN="$RUNTIME_DIR/bin/ceraa"
  LOG="$RUNTIME_DIR/bot-stdout.log"
fi
if [ -z "$BIN" ]; then
  BIN="$(command -v ceraa 2>/dev/null || true)"
fi
[ -n "$BIN" ] || die "cannot find the ceraa binary: set CERAA_RUNTIME_DIR (runtime-dir layout) or make sure ceraa is on PATH"
[ -x "$BIN" ] || die "bot binary not found or not executable: $BIN"
if [ -L "$BIN" ]; then
  resolved=$(readlink -f "$BIN" 2>/dev/null || true)
  [ -n "$resolved" ] && BIN="$resolved"
fi
[ -w "$(dirname "$BIN")" ] || die "binary directory $(dirname "$BIN") is not writable"

current=$("$BIN" version 2>/dev/null | head -1 | awk '{print $2}')
[ -n "$current" ] || die "cannot read the current version from $BIN version"
stripped_current="${current#v}"
case "$stripped_current" in
  *[!A-Za-z0-9.+-]*) die "current version $current is not a release version" ;;
esac

log "fetching latest release from EmperorMK/Ceraa-Dev"
# The newest tag comes from the releases/latest redirect target: no
# GitHub API call, so no unauthenticated rate limit is spent here.
latest_url=$(curl --proto '=https' --proto-redir '=https' -fsSL -o /dev/null -w '%{url_effective}' \
  "https://github.com/$REPO/releases/latest") || die "cannot resolve the latest release"
check_url "$latest_url"
case "$latest_url" in
  https://github.com/$REPO/releases/tag/v*) latest="v${latest_url##*/releases/tag/v}" ;;
  *) die "latest release redirect $latest_url names no tag" ;;
esac
case "$latest" in
  v[0-9]*.[0-9]*.[0-9]*) ;;
  *) die "latest tag $latest is not a release tag" ;;
esac
case "$latest" in
  *[!A-Za-z0-9.+-]*) die "latest tag $latest carries characters a release tag does not" ;;
esac
stripped_latest="${latest#v}"

newer=$([ "$stripped_current" = "$(printf '%s\n%s\n' "$stripped_current" "$stripped_latest" | sort -V | head -1)" ] \
  && [ "$stripped_current" != "$stripped_latest" ] && echo yes || echo no)
log "current: $stripped_current   latest: $stripped_latest   newer: $newer"
if [ "$CHECK" = 1 ]; then
  exit 0
fi
if [ "$newer" != "yes" ] && [ "$FORCE" != 1 ]; then
  log "already up to date, nothing to do"
  exit 0
fi

log "resolving the $VARIANT linux-amd64 asset on $latest"
# Assets live at predictable releases/download/<tag>/ URLs: the packed
# .upx variant by default, the plain flat binary for --unpacked, and
# SHA256SUMS beside both.
case "$VARIANT" in
  packed)   asset_name="ceraa-linux-amd64.upx" ;;
  unpacked) asset_name="ceraa-linux-amd64" ;;
  *) die "unknown variant $VARIANT" ;;
esac
base="https://github.com/$REPO/releases/download/$latest"
asset_url="$base/$asset_name"
sums_url="$base/SHA256SUMS"

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
log "downloading $asset_name"
download "$asset_url" "$stage/$asset_name"
download "$sums_url" "$stage/SHA256SUMS"
# Exact-name checksum: the entry must exist and must match. The old
# --ignore-missing form passed when the file was absent entirely.
verify() { # verify NAME, in $stage
  grep " $1\$" "$stage/SHA256SUMS" > "$stage/expected" \
    || die "no checksum for $1 in SHA256SUMS"
  want=$(awk '{print $1}' "$stage/expected")
  got=$(sha256sum "$stage/$1" | awk '{print $1}')
  [ "$want" = "$got" ] || die "checksum mismatch for $1"
}
verify "$asset_name"
log "checksum ok"

# Stage the runnable binary: both variants are the binary itself, packed
# or flat. The staged binary must report the version being installed
# before anything on disk moves.
staged="$stage/ceraa-new"
cp "$stage/$asset_name" "$staged"
chmod 0755 "$staged"
staged_version=$("$staged" version 2>/dev/null | head -1 | awk '{print $2}')
[ "${staged_version#v}" = "$stripped_latest" ] \
  || die "staged binary reports version ${staged_version:-unknown}, want $stripped_latest; not swapping"

notice="$DATA_DIR/selfupdate-notice.json"
write_notice() { # write_notice OK(true|false)
  mkdir -p "$DATA_DIR"
  chmod 700 "$DATA_DIR" 2>/dev/null || true
  python3 - "$stripped_current" "$latest" "$notice" "$1" <<'PY'
import json, os, sys, time
_, current, latest, path, ok = sys.argv
notice = {"from": "v" + current, "to": latest, "ok": ok == "true",
          "chat_id": 0, "at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
tmp = path + ".tmp"
with open(tmp, "w") as f:
    json.dump(notice, f)
os.chmod(tmp, 0o600)
os.replace(tmp, path)
PY
}

prev="$BIN.prev-$stripped_current"
swap() {
  cp -p "$BIN" "$prev" || die "cannot save current binary to $prev"
  chmod 0755 "$prev"
  tmpbin="$(dirname "$BIN")/.ceraa-update-$$"
  cp "$staged" "$tmpbin" || die "cannot stage new binary beside $BIN"
  chmod 0755 "$tmpbin"
  mv "$tmpbin" "$BIN" || die "cannot swap $BIN"
}

# Restart and rollback only exist for the runtime-dir layout, the one
# shape whose start command and log this script actually knows.
bot_pids() { pgrep -x ceraa 2>/dev/null || true; }
stop_bot() {
  pids=$(bot_pids)
  [ -n "$pids" ] || return 0
  log "stopping the running bot ($pids)"
  # shellcheck disable=SC2086
  kill -TERM $pids 2>/dev/null || true
  for _ in $(seq 1 10); do
    pids=$(bot_pids)
    [ -n "$pids" ] || return 0
    sleep 1
  done
  pids=$(bot_pids)
  # shellcheck disable=SC2086
  [ -n "$pids" ] && kill -9 $pids 2>/dev/null || true
  return 0
}
start_bot() {
  log "starting the bot"
  ( cd "$RUNTIME_DIR" && setsid bash run_ceraa.sh </dev/null >>bot-stdout.log 2>&1 & )
}
have_log() { [ -n "$LOG" ] && [ -f "$LOG" ]; }
bot_alive() { [ -n "$(bot_pids)" ]; }
bot_ready() { bot_alive && { ! have_log || tail -20 "$LOG" 2>/dev/null | grep -q "telegram polling start"; }; }
wait_ready() {
  cycles=0
  for _ in $(seq 1 45); do
    cycles=$((cycles + 1))
    if bot_ready && { have_log || [ "$cycles" -ge 8 ]; }; then
      return 0
    fi
    sleep 2
  done
  return 1
}

if [ -z "$RUNTIME_DIR" ] || [ ! -f "$RUNTIME_DIR/run_ceraa.sh" ]; then
  swap
  write_notice true
  log "swapped $stripped_current -> $stripped_latest at $BIN (previous kept at $prev)"
  log "restart the service to run the new binary; this layout has no known start command, so nothing was killed or started"
  exit 0
fi

was_running=0
bot_alive && was_running=1

swap
write_notice true
log "swapped $stripped_current -> $stripped_latest"

if [ "$was_running" != 1 ]; then
  log "bot was not running; new binary is in place for the next start"
  exit 0
fi

stop_bot
start_bot
if wait_ready; then
  log "updated: $stripped_current -> $stripped_latest, bot is polling"
  exit 0
fi

log "the new binary did not come up; rolling back"
stop_bot
[ -x "$prev" ] || die "rollback copy $prev is missing; manual recovery needed"
tmpbin="$(dirname "$BIN")/.ceraa-rollback-$$"
cp "$prev" "$tmpbin" && chmod 0755 "$tmpbin" && mv "$tmpbin" "$BIN" \
  || die "rollback swap failed; previous binary is at $prev"
write_notice false
start_bot
if wait_ready; then
  log "rolled back to $stripped_current, bot is polling; the new image will report the failed update"
else
  log "rolled back to $stripped_current but the bot is still not polling; check $LOG"
fi
exit 1
