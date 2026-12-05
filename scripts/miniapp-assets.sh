#!/usr/bin/env sh
# Regenerates the gzipped Mini App assets the binary embeds.
#
# The binary serves assets/index.html.gz and assets/mascot.svg.gz (see
# internal/miniapp/assets.go), not the plain files beside them. Editing the
# source and rebuilding without this step therefore keeps serving the old
# page, and nothing fails: the edit is simply invisible. Run this after
# touching either source; TestEmbeddedAssetsMatchTheirSources fails while
# they disagree.
#
# -n drops the gzip timestamp and the filename so the output depends only on
# the content: an unchanged source reproduces the same bytes, and a diff
# means the page really changed.
set -eu

cd "$(dirname "$0")/../internal/miniapp/assets"

for src in index.html mascot.svg; do
  [ -f "$src" ] || { echo "miniapp-assets: missing $src" >&2; exit 1; }
  tmp="$src.gz.tmp"
  gzip -9 -n -c "$src" > "$tmp"
  if ! gzip -dc "$tmp" | cmp -s - "$src"; then
    rm -f "$tmp"
    echo "miniapp-assets: $src does not round-trip through gzip" >&2
    exit 1
  fi
  mv "$tmp" "$src.gz"
  echo "miniapp-assets: $src -> $src.gz"
done
