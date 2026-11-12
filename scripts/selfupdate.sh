#!/usr/bin/env bash
# Ceraa self-update helper.
#
# Swaps the running bot's binary for the latest release from the public
# mirror (auxloxyz/ceraa) and restarts it. The swap's outcome crosses the
# restart as a receipt file in the data directory; the new image reads it at
# boot and reports to the owner's chat, so nobody has to message the bot to
# learn whether the update took.
#
# Usage:
#   selfupdate.sh [--check] [--force] [--unpacked] [--runtime DIR]
#
#   --check      print current and latest, change nothing
#   --force      install even when not newer (downgrade or same version)
#   --unpacked   install the plain .gz variant instead of the packed .upx
#   --runtime    override the runtime dir (default $CERAA_RUNTIME_DIR)
#
# Environment:
#   CERAA_RUNTIME_DIR  where run_ceraa.sh and bot-stdout.log live
#                      (default /workspace/ceraa/runtime)
#   CERAA_HOME         Ceraa's data dir; the receipt lands here
#                      (default $HOME/.config/ceraa)
#
# The packed (.upx) variant is the default: size-capped deploys use it. The
# unpacked variant is for machines that cannot exec packed binaries.
set -euo pipefail

RUNTIME_DIR="${CERAA_RUNTIME_DIR:-/workspace/ceraa/runtime}"
BIN="$RUNTIME_DIR/bin/ceraa"
LOG="$RUNTIME_DIR/bot-stdout.log"
DATA_DIR="${CERAA_HOME:-$HOME/.config/ceraa}"
MIRROR_API="https://gitlab.com/api/v4/projects/88247287"

FORCE=0
CHECK=0
VARIANT="packed"
while [ $# -gt 0 ]; do
  case "$1" in
    --check)    CHECK=1 ;;
    --force)    FORCE=1 ;;
    --unpacked) VARIANT="unpacked" ;;
    --runtime)  RUNTIME_DIR="$2"; BIN="$RUNTIME_DIR/bin/ceraa"; LOG="$RUNTIME_DIR/bot-stdout.log"; shift ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
  shift
done

log() { echo "selfupdate: $*"; }
die() { echo "selfupdate: $*" >&2; exit 1; }

command -v curl >/dev/null || die "curl not found"
command -v python3 >/dev/null || die "python3 not found"
[ -x "$BIN" ] || die "bot binary not found at $BIN"

current=$("$BIN" version 2>/dev/null | head -1 | awk '{print $2}')
[ -n "$current" ] || die "cannot read the current version from $BIN version"

log "fetching latest release from the mirror"
latest=$(curl -fsSL "$MIRROR_API/releases?per_page=1" \
  | python3 -c 'import json,sys; r=json.load(sys.stdin); print(r[0]["tag_name"] if r else "")') \
  || die "cannot list releases"
[ -n "$latest" ] || die "the mirror has no releases"
latest_no_v="${latest#v}"

stripped_current="${current#v}"
stripped_latest="$latest_no_v"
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
release_json=$(curl -fsSL "$MIRROR_API/releases/$latest") || die "cannot read release $latest"
asset_name=$(printf '%s' "$release_json" | python3 -c '
import json, sys
r = json.load(sys.stdin)
want = ".upx" if ("'"$VARIANT"'" == "packed") else ".gz"
for link in r.get("assets", {}).get("links", []):
    name = link.get("name", "")
    low = name.lower()
    if low.endswith(want) and "linux" in low and "amd64" in low:
        print(link["direct_asset_url"] if "direct_asset_url" in link else link["url"])
        break
') || die "cannot parse release assets"
[ -n "$asset_name" ] || die "no linux-amd64 $VARIANT asset on $latest"
sums_url=$(printf '%s' "$release_json" | python3 -c '
import json, sys
r = json.load(sys.stdin)
for link in r.get("assets", {}).get("links", []):
    if link.get("name") == "SHA256SUMS":
        print(link["direct_asset_url"] if "direct_asset_url" in link else link["url"])
        break
')
[ -n "$sums_url" ] || die "no SHA256SUMS on $latest"

stage=$(mktemp -d /tmp/ceraa-selfupdate.XXXXXX)
trap 'rm -rf "$stage"' EXIT
log "downloading $asset_name"
curl -fsSL -o "$stage/$asset_name" "$asset_name" || die "download failed: $asset_name"
curl -fsSL -o "$stage/SHA256SUMS" "$sums_url" || die "download failed: SHA256SUMS"
( cd "$stage" && sha256sum -c --ignore-missing SHA256SUMS >/dev/null ) \
  || die "checksum mismatch for $asset_name"
log "checksum ok"

# The receipt is written before anything moves: the new image consumes it at
# boot and reports to the owner's chat. Chat id is left empty on purpose; the
# bot resolves its own owner.
notice="$DATA_DIR/selfupdate-notice.json"
mkdir -p "$DATA_DIR"
python3 - "$current" "$latest" "$notice" <<'PY'
import json, sys, time
_, current, latest, path = sys.argv
notice = {"from": "v" + current, "to": latest, "ok": True,
          "chat_id": 0, "at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
with open(path, "w") as f:
    json.dump(notice, f)
PY

bot_pids() { pgrep -x ceraa 2>/dev/null || true; }
stop_bot() {
  pids=$(bot_pids)
  [ -n "$pids" ] || return 0
  log "stopping the running bot ($pids)"
  kill -TERM $pids 2>/dev/null || true
  for _ in $(seq 1 10); do
    pids=$(bot_pids)
    [ -n "$pids" ] || return 0
    sleep 1
  done
  pids=$(bot_pids)
  [ -n "$pids" ] && kill -9 $pids 2>/dev/null || true
  return 0
}
start_bot() {
  log "starting the bot"
  ( cd "$RUNTIME_DIR" && setsid bash run_ceraa.sh </dev/null >>bot-stdout.log 2>&1 & )
}
bot_alive() { [ -n "$(bot_pids)" ]; }
bot_ready() { bot_alive && tail -20 "$LOG" 2>/dev/null | grep -q "telegram polling start"; }

swap() {
  mkdir -p "$RUNTIME_DIR/bin"
  cp "$stage/$asset_name" "$BIN.new"
  chmod +x "$BIN.new"
  mv "$BIN" "$BIN.prev-$stripped_current"
  mv "$BIN.new" "$BIN"
}

was_running=0
bot_alive && was_running=1

swap
log "swapped $stripped_current -> $stripped_latest"

stop_bot
start_bot

ready=0
for _ in $(seq 1 45); do
  if bot_ready; then ready=1; break; fi
  sleep 2
done

if [ "$ready" = 1 ]; then
  log "updated: $stripped_current -> $stripped_latest, bot is polling"
  exit 0
fi

log "the new binary did not come up; rolling back"
stop_bot
rm -f "$BIN"
mv "$BIN.prev-$stripped_current" "$BIN"
python3 - "$current" "$latest" "$notice" <<'PY'
import json, sys, time
_, current, latest, path = sys.argv
notice = {"from": "v" + current, "to": latest, "ok": False,
          "chat_id": 0, "at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
with open(path, "w") as f:
    json.dump(notice, f)
PY
start_bot
ok=0
for _ in $(seq 1 45); do
  if bot_ready; then ok=1; break; fi
  sleep 2
done
if [ "$ok" = 1 ]; then
  log "rolled back to $stripped_current, bot is polling; the new image will report the failed update"
else
  log "rolled back to $stripped_current but the bot is still not polling; check $LOG"
fi
exit 1
