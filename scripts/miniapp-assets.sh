#!/usr/bin/env sh
# Regenerates the gzipped Mini App assets the binary embeds.
#
# index.html is the source: markup, CSS and the JSX app. The page served is
# assembled from it here, not shipped as written: React and ReactDOM are inlined
# from vendor/ instead of fetched from unpkg, and the JSX block is compiled with
# esbuild instead of being sent to the phone for Babel to compile. The result
# makes no third-party requests and has no in-browser compile step.
#
# The served page carries a marker naming the sha256 of index.html it was built
# from, and TestEmbeddedAssetsMatchTheirSources fails when the two disagree, so
# editing the source without rerunning this script is visible instead of silent.
#
# -n drops the gzip timestamp and the filename so the output depends only on
# the content: an unchanged source reproduces the same bytes, and a diff means
# the page really changed.
set -eu

cd "$(dirname "$0")/../internal/miniapp/assets"

for src in index.html mascot.svg vendor/react.production.min.js vendor/react-dom.production.min.js vendor/telegram-web-app.js vendor/gsap.min.js vendor/Flip.min.js vendor/MorphSVGPlugin.min.js vendor/gsap-LICENSE.txt; do
  [ -f "$src" ] || { echo "miniapp-assets: missing $src" >&2; exit 1; }
done
command -v esbuild >/dev/null 2>&1 || { echo "miniapp-assets: esbuild not found" >&2; exit 1; }

tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT

# The JSX block is the only script with a type attribute, so it is cut out by
# its opening tag and ends at the first closing tag.
awk '/<script type="text\/babel">/{p=1; next} p&&/<\/script>/{exit} p{print}' index.html > "$tmpdir/app.jsx"
[ -s "$tmpdir/app.jsx" ] || { echo "miniapp-assets: no JSX block in index.html" >&2; exit 1; }
esbuild --loader:.jsx=jsx --jsx=transform --log-level=warning "$tmpdir/app.jsx" --outfile="$tmpdir/app.js"
# Telegram's WebApp bridge is shipped unminified upstream; minify here so the
# served page stays small.
esbuild --minify --log-level=warning vendor/telegram-web-app.js --outfile="$tmpdir/tg.js"

marker="<!-- miniapp-assets: built from index.html sha256=$(sha256sum index.html | cut -d' ' -f1) -->"

awk -v jsx="$tmpdir/app.js" -v react="vendor/react.production.min.js" -v reactdom="vendor/react-dom.production.min.js" -v tg="$tmpdir/tg.js" -v gsap="vendor/gsap.min.js" -v flip="vendor/Flip.min.js" -v morph="vendor/MorphSVGPlugin.min.js" -v marker="$marker" '
  function inline(path) {
    print "<script>"
    while ((getline line < path) > 0) print line
    close(path)
    print "</script>"
  }
  /<script type="text\/babel">/ {
    print "<script>"
    while ((getline line < jsx) > 0) print line
    close(jsx)
    print "</script>"
    p = 1
    next
  }
  p && /<\/script>/ { p = 0; next }
  p { next }
  /vendor\/telegram-web-app\.js/ { inline(tg); next }
  /unpkg\.com\/react@18/ { inline(react); next }
  /unpkg\.com\/react-dom@18/ { inline(reactdom); next }
  /unpkg\.com\/@babel/ { next }
  /vendor\/gsap\.min\.js/ { inline(gsap); next }
  /vendor\/Flip\.min\.js/ { inline(flip); next }
  /vendor\/MorphSVGPlugin\.min\.js/ { inline(morph); next }
  /<head>/ { print; print marker; next }
  { print }
' index.html > "$tmpdir/index.served.html"

gzip -9 -n -c "$tmpdir/index.served.html" > index.html.gz
if ! gzip -dc index.html.gz | cmp -s - "$tmpdir/index.served.html"; then
  echo "miniapp-assets: index.html.gz does not round-trip" >&2
  exit 1
fi
echo "miniapp-assets: index.html -> index.html.gz (React, GSAP and Telegram bridge inlined, JSX compiled)"

tmp="mascot.svg.gz.tmp"
gzip -9 -n -c mascot.svg > "$tmp"
if ! gzip -dc "$tmp" | cmp -s - mascot.svg; then
  rm -f "$tmp"
  echo "miniapp-assets: mascot.svg does not round-trip through gzip" >&2
  exit 1
fi
mv "$tmp" mascot.svg.gz
echo "miniapp-assets: mascot.svg -> mascot.svg.gz"
