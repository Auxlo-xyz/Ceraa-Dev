#!/usr/bin/env sh
# Install Ceraa from a prebuilt binary.
#
# The release contains compiled binaries only. The system prompt and Mini App are
# embedded, so installation does not need source or sidecar assets. The
# self-update helper is the one exception: it ships as a repo file, not a
# release asset, so install.sh fetches it from the installed tag.
#
# Usage:
#   curl --proto '=https' --proto-redir '=https' -fsSL https://gitlab.com/auxloxyz/ceraa/-/raw/main/install.sh | sh
#   curl --proto '=https' --proto-redir '=https' -fsSL https://gitlab.com/auxloxyz/ceraa/-/raw/main/install.sh | sh -s -- --version v0.2.0
#
# Options, passed after `--`:
#   --version VERSION   release tag to install (default: the latest release)
#   --dir PATH          install directory (default: /usr/local/bin, else ~/.local/bin)
#   --verify-only       check the download and checksum, then stop
set -eu

# REPO is the GitLab project path, percent-encoded as the API asks for it.
REPO="auxloxyz%2Fceraa"
VERSION=""
INSTALL_DIR=""
VERIFY_ONLY=0

die() { echo "install: $*" >&2; exit 1; }
info() { echo "install: $*"; }

# Same-source checksums mean the host choice is the trust choice: whoever
# serves the asset also serves the SHA256SUMS that blesses it. Downloads
# therefore stay on the publisher's hosts, initial URL and every redirect
# hop alike (curl's --proto-redir pins the scheme; the effective URL
# check pins the host the chain actually landed on). Signing the sums
# would replace this and is a deferred product decision.
check_gitlab_url() {
  case "$1" in
    https://gitlab.com/*|https://storage.googleapis.com/*) ;;
    *) echo "install: refusing download from non-GitLab host: $1" >&2; return 1 ;;
  esac
}
check_github_url() {
  case "$1" in
    https://github.com/*|https://*.githubusercontent.com/*) ;;
    *) echo "install: refusing download from non-GitHub host: $1" >&2; return 1 ;;
  esac
}
# dl_gitlab URL OUT / dl_github URL OUT: download, then verify where the
# redirect chain landed before the bytes are trusted.
dl_gitlab() {
  check_gitlab_url "$1" || return 1
  _eff="$(curl --proto '=https' --proto-redir '=https' -fsSL -o "$2" -w '%{url_effective}' "$1")" || return 1
  check_gitlab_url "$_eff"
}
dl_github() {
  check_github_url "$1" || return 1
  _eff="$(curl --proto '=https' --proto-redir '=https' -fsSL -o "$2" -w '%{url_effective}' "$1")" || return 1
  check_github_url "$_eff"
}

while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="${2:?--version needs a value}"; shift 2 ;;
    --dir) INSTALL_DIR="${2:?--dir needs a value}"; shift 2 ;;
    --verify-only) VERIFY_ONLY=1; shift ;;
    -h|--help)
      sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'
      exit 0 ;;
    *) die "unknown option $1" ;;
  esac
done

# The version rides into API and download URLs; only a release tag shape
# may do that, never a path fragment.
check_version() {
  case "$1" in
    v[0-9]*.[0-9]*.[0-9]*) ;;
    *) die "version $1 is not a release tag like v1.4.9" ;;
  esac
  case "$1" in
    *[!A-Za-z0-9.+-]*) die "version $1 carries characters a release tag does not" ;;
  esac
}
[ -z "$VERSION" ] || check_version "$VERSION"

need() { command -v "$1" >/dev/null 2>&1 || die "$1 is required but not on PATH"; }
need uname
need tar

# Platform detection. The release names files ceraa-<os>-<arch>, so this only has
# to agree with the names built by the release workflow.
os="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$os" in
  linux)  os="linux" ;;
  darwin) os="darwin" ;;
  *) die "unsupported operating system: $os (this release ships linux and darwin builds)" ;;
esac

arch="$(uname -m)"
case "$arch" in
  x86_64|amd64)  arch="amd64" ;;
  aarch64|arm64) arch="arm64" ;;
  *) die "unsupported architecture: $arch (this release ships amd64 and arm64 builds)" ;;
esac

asset="ceraa-$os-$arch"

# Resolve the release. The API is used rather than the /releases/latest redirect so
# a wrong tag produces a clear message instead of an HTML page.
# Resolve the release. The API is used rather than the /releases/latest redirect so
# a wrong tag produces a clear message instead of an HTML page. The release JSON
# is fetched in both cases: it names the tag when none was asked for, and it
# carries the URLs the release's assets actually live at.
if [ -z "$VERSION" ]; then
  api="https://gitlab.com/api/v4/projects/$REPO/releases/permalink/latest"
  info "resolving the latest release"
else
  api="https://gitlab.com/api/v4/projects/$REPO/releases/$VERSION"
fi
body="$(curl --proto '=https' --proto-redir '=https' -fsSL "$api")" || die "could not reach $api"
if [ -z "$VERSION" ]; then
  VERSION="$(printf '%s' "$body" | sed -n 's/.*"tag_name":[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)"
  [ -n "$VERSION" ] || die "could not read a tag_name from the GitLab API response"
  check_version "$VERSION"
fi
info "installing $VERSION ($asset)"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT INT TERM

# The release's own asset links are where the bytes live; the package registry
# path stays as the fallback for a release that names no links.
base="https://gitlab.com/api/v4/projects/$REPO/packages/generic/ceraa/$VERSION"
link_url() {
  _rest="${body#*\"name\":\"$1\",\"url\":\"}"
  [ "$_rest" = "$body" ] && return 1
  printf '%s' "${_rest%%\"*}"
}
sums_url="$(link_url SHA256SUMS || true)"
asset_url="$(link_url "$asset" || true)"
gzipped=0
if [ -z "$asset_url" ]; then
  # Since v1.1.0 the unpacked binaries ship gzipped: they outgrew the ~50 MB
  # upload cap. The plain name is tried first so a release that carries raw
  # binaries again keeps working with no changes here.
  asset_url="$(link_url "$asset.gz" || true)"
  gzipped=1
fi
[ -n "$sums_url" ] || sums_url="$base/SHA256SUMS"
[ -n "$asset_url" ] || asset_url="$base/$asset"
dl="$asset"
if [ "$gzipped" -eq 1 ]; then dl="$asset.gz"; fi
info "downloading"
dl_gitlab "$asset_url" "$tmp/$dl" || die "download failed: $asset_url"
dl_gitlab "$sums_url" "$tmp/SHA256SUMS" || die "download failed: $sums_url"
# Match by suffix and not by prefix: a substring match would also accept
# "ceraa-linux-amd64-notreally".
info "verifying checksum"
verify() {
  name="$1"
  ( cd "$tmp" && grep " $name\$" SHA256SUMS > "$tmp/expected" ) \
    || die "no checksum for $name in SHA256SUMS"
  want="$(awk '{print $1}' "$tmp/expected")"
  got="$(sha256sum "$tmp/$name" | awk '{print $1}')"
  [ "$want" = "$got" ] || die "checksum mismatch for $name
  expected $want
  got      $got
The download is corrupt or was tampered with. Do not run it."
}
verify "$dl"
if [ "$VERIFY_ONLY" -eq 1 ]; then
  info "checksum OK. Not installing because --verify-only was passed."
  exit 0
fi

# A gzipped download is unpacked and the inner binary is verified against the
# raw hash that SHA256SUMS also lists.
if [ "$gzipped" -eq 1 ]; then
  need gzip
  info "gunzipping"
  gunzip -c "$tmp/$dl" > "$tmp/$asset" || die "gunzip failed for $dl"
  verify "$asset"
fi

# Install location. A system directory needs root, and asking for sudo in a pipe
# is a bad idea, so an unwritable /usr/local/bin falls back to ~/.local/bin.
if [ -z "$INSTALL_DIR" ]; then
  if [ -w /usr/local/bin ] 2>/dev/null || [ "$(id -u)" = "0" ]; then
    INSTALL_DIR=/usr/local/bin
  else
    INSTALL_DIR="$HOME/.local/bin"
  fi
fi
mkdir -p "$INSTALL_DIR" || die "could not create $INSTALL_DIR"
[ -w "$INSTALL_DIR" ] || die "$INSTALL_DIR is not writable"

chmod 0755 "$tmp/$asset"
mv "$tmp/$asset" "$INSTALL_DIR/ceraa" || die "could not write $INSTALL_DIR/ceraa"

info "installed $INSTALL_DIR/ceraa"

# The self-update helper lives in the repo, not among the release assets, so it
# is fetched from the installed tag only. There is no fallback to main: an
# unverified executable script from a moving branch is exactly what the
# checksum discipline above exists to refuse, and a tag that predates the
# helper simply installs without it.
selfup_raw() {
  _url="https://gitlab.com/api/v4/projects/$REPO/repository/files/scripts%2Fselfupdate.sh/raw?ref=$1"
  check_gitlab_url "$_url" || return 1
  curl --proto '=https' --proto-redir '=https' -fsSL "$_url" 2>/dev/null
}
selfup="$(selfup_raw "$VERSION")"
case "$selfup" in
  *selfupdate*)
    printf '%s\n' "$selfup" > "$tmp/selfupdate.sh"
    chmod 0755 "$tmp/selfupdate.sh"
    mv "$tmp/selfupdate.sh" "$INSTALL_DIR/ceraa-selfupdate" || die "could not write $INSTALL_DIR/ceraa-selfupdate"
    info "installed $INSTALL_DIR/ceraa-selfupdate"
    ;;
  *)
    info "could not fetch scripts/selfupdate.sh; install it from a repo checkout if you want the self-update helper"
    ;;
esac

# Companions and the faze library resolve from GitHub releases, the same
# way the binary provisions them at runtime: the releases/latest redirect
# names the newest tag (no API call, no token), and the assets live at
# predictable releases/download/v<version>/ URLs beside a SHA256SUMS that
# lists them. Every leg below warns and leaves the ceraa install standing
# when it cannot resolve: no release yet, assets not attached yet, or a
# checksum that does not match.

# gh_latest REPO: print the newest release version, without the v, by
# following the releases/latest redirect to its tag URL.
gh_latest() {
  _url="$(curl --proto '=https' --proto-redir '=https' -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$1/releases/latest" 2>/dev/null)" || return 1
  case "$_url" in
    https://github.com/*) ;;
    *) return 1 ;;
  esac
  case "$_url" in
    */releases/tag/v*) printf '%s' "${_url##*/releases/tag/v}" ;;
    *) return 1 ;;
  esac
}

# sha256_of FILE: print the file digest, with whichever tool exists.
sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    return 1
  fi
}

# sum_ok FILE SUMS NAME: the digest SHA256SUMS lists for NAME matches FILE.
sum_ok() {
  _want="$(awk -v f="$3" '{n=$2; sub(/^\.\//,"",n)} n==f{print $1}' "$2")"
  _got="$(sha256_of "$1")" || return 1
  [ -n "$_want" ] && [ "$_want" = "$_got" ]
}

# faze_in_range VERSION: the library is dlopened into ceraa and speaks a
# C ABI to the secret store, so latest is gated, not blind. This mirrors
# the runtime gate in internal/provision/companions.go (floor 0.3.0,
# ceiling below 1.0.0); keep the two in sync. Without it, a reinstall
# after a Faze 1.0 release would drop an incompatible library beside the
# binary, and the runtime deliberately never replaces a library whose
# version it does not know.
faze_in_range() {
  awk -v v="$1" 'BEGIN {
    n = split(v, a, ".")
    if (n != 3) exit 1
    for (i = 1; i <= 3; i++) if (a[i] !~ /^[0-9]+$/) exit 1
    if (a[1] != 0) exit 1
    exit !(a[2] >= 3)
  }'
}

# The faze store lives in a Rust cdylib that must sit next to the binary:
# ceraa dlopens libfaze_cdylib.so from its own directory at startup. It
# ships as a tarball on the Faze release; a leg that cannot resolve warns
# and leaves the ceraa install standing (the binary provisions the
# library itself on first start).
install_faze_lib() {
  solib=libfaze_cdylib.so
  if [ "$os/$arch" != "linux/amd64" ]; then
    info "skipping $solib: it ships a linux/amd64 build only (this platform is $os/$arch)"
    return 0
  fi
  if ! fver="$(gh_latest EmperorMK/Faze)"; then
    info "skipping $solib: could not resolve the latest Faze release from GitHub"
    return 0
  fi
  if ! faze_in_range "$fver"; then
    info "skipping $solib: latest Faze $fver is outside the compatible range 0.3.0 to below 1.0.0, ceraa will provision a compatible library itself"
    return 0
  fi
  tarball="faze-cdylib-$fver-linux-amd64.tar.gz"
  base="https://github.com/EmperorMK/Faze/releases/download/v$fver"
  dl_github "$base/$tarball" "$tmp/$tarball" 2>/dev/null || {
    info "skipping $solib: could not download $tarball from the Faze v$fver release"
    return 0
  }
  dl_github "$base/SHA256SUMS" "$tmp/faze-SHA256SUMS" 2>/dev/null || {
    info "skipping $solib: could not download the Faze v$fver SHA256SUMS"
    return 0
  }
  if ! sum_ok "$tmp/$tarball" "$tmp/faze-SHA256SUMS" "$tarball"; then
    info "skipping $solib: checksum missing or mismatch, do not trust the download"
    return 0
  fi
  # Extract into a scratch directory and move only the named library out
  # of it; tar entry names are never used as install paths.
  mkdir -p "$tmp/faze-lib"
  tar -xzf "$tmp/$tarball" -C "$tmp/faze-lib" || {
    info "skipping $solib: could not extract $tarball"
    return 0
  }
  found="$(find "$tmp/faze-lib" -name "$solib" -type f | head -1)"
  if [ -z "$found" ]; then
    info "skipping $solib: $tarball does not contain it"
    return 0
  fi
  chmod 0644 "$found"
  if mv "$found" "$INSTALL_DIR/$solib"; then
    info "installed $INSTALL_DIR/$solib (faze $fver)"
  else
    info "could not write $INSTALL_DIR/$solib: ceraa will provision it on first start"
  fi
}
install_faze_lib

# Companions. Browsing lives in the standalone ocellus CLI (the inbuilt
# browser was removed) and the security set lives in the anomis CLI, so a
# ceraa install pulls both alongside. Each comes from its own latest
# GitHub release, checksum-verified the same way.
companion() { # name repo note
  name="$1"
  repo="$2"
  note="$3"
  if [ "$os/$arch" != "linux/amd64" ]; then
    info "skipping $name: it ships linux/amd64 builds only (this platform is $os/$arch)"
    return 0
  fi
  if ! cver="$(gh_latest "$repo")"; then
    info "skipping $name: could not resolve its latest release from GitHub"
    return 0
  fi
  cas="$name-linux-amd64"
  base="https://github.com/$repo/releases/download/v$cver"
  dl_github "$base/$cas" "$tmp/$cas" 2>/dev/null || {
    info "skipping $name: could not download $cas from its v$cver release"
    return 0
  }
  dl_github "$base/SHA256SUMS" "$tmp/$cas.sum" 2>/dev/null || {
    info "skipping $name: could not download its SHA256SUMS"
    return 0
  }
  if ! sum_ok "$tmp/$cas" "$tmp/$cas.sum" "$cas"; then
    info "skipping $name: checksum missing or mismatch, do not trust the download"
    return 0
  fi
  chmod 0755 "$tmp/$cas"
  if ! mv "$tmp/$cas" "$INSTALL_DIR/$name"; then
    info "skipping $name: could not write $INSTALL_DIR/$name"
    return 0
  fi
  info "installed $INSTALL_DIR/$name ($cver)"
  info "$note"
}

companion ocellus "EmperorMK/ocellus" "first \`ocellus open\` downloads its own chrome build (~615 MB) to ~/.config/ocellus/browser"
companion anomis "EmperorMK/anomis" "anomis keeps its state under ~/.config/anomis"

# The prompt is compiled into the binary and cannot be overridden at runtime.

case ":$PATH:" in
  *":$INSTALL_DIR:"*) ;;
  *)
    info ""
    info "$INSTALL_DIR is not on your PATH. Add this to your shell profile:"
    info "    export PATH=\"\$PATH:$INSTALL_DIR\""
    info ""
    ;;
esac

info "run 'ceraa chat' to start, or 'ceraa setup' for the Telegram bridge"
info "check for updates with 'ceraa-selfupdate --check'"
