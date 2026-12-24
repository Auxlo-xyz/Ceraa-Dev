package primitives

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"

	"ceraa/internal/envs"
)

// Scripted HTTP from the bash tool carries browser-shaped headers by
// default. A bare `curl https://api.example.com/x` announces itself as
// curl, a bare requests.get announces python-requests, and plenty of
// endpoints answer those with a 403 or a challenge page where a browser
// shape gets the real response. So one coherent browser profile is
// picked per bash call (randomised across calls, stable within one, the
// way a real browser session looks) and small PATH shims for curl,
// wget, python and python3 add the headers the call did not set itself:
//
//	User-Agent, Accept, Accept-Language from the profile
//	Origin and Referer derived from the target's own origin
//	Content-Type: application/json when the body is JSON-shaped
//
// An explicit header always wins: the shims parse the arguments (and
// curlrc/wgetrc, and the session headers in Python) and only fill the
// names nobody set. `command curl ...` bypasses a shim entirely, and
// CERAA_HTTP_HEADERS=off turns the whole thing off, in the daemon's
// environment or exported inside the shell.
//
// The shims are bash scripts in the call's private spool directory,
// prepended to PATH for that call only. They resolve the real binary
// from the rest of PATH at invocation time, so a venv python or a
// session-exported PATH still decides which python actually runs. The
// Python side is a sitecustomize on a PYTHONPATH the python shim adds
// for its own child only; it patches requests, httpx and urllib
// lazily, when (and if) the script imports them, and never imports
// them itself.

type httpProfile struct {
	userAgent string
	accept    string
	language  string
}

// httpProfiles are coherent browser shapes: the Accept and language
// beside a user agent are ones that browser plausibly sends. Accept
// leads with JSON (scripted calls are usually API calls) and keeps a
// */* fallback so a page or file download still negotiates.
var httpProfiles = []httpProfile{
	{
		userAgent: "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
		accept:    "application/json, text/plain, */*;q=0.8",
		language:  "en-US,en;q=0.9",
	},
	{
		userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		accept:    "application/json, text/plain, */*;q=0.8",
		language:  "en-US,en;q=0.9",
	},
	{
		userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36",
		accept:    "application/json, */*;q=0.8",
		language:  "en-GB,en;q=0.9",
	},
	{
		userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:133.0) Gecko/20100101 Firefox/133.0",
		accept:    "application/json, text/plain, */*;q=0.8",
		language:  "en-US,en;q=0.5",
	},
	{
		userAgent: "Mozilla/5.0 (X11; Linux x86_64; rv:128.0) Gecko/20100101 Firefox/128.0",
		accept:    "application/json, */*;q=0.8",
		language:  "en-GB,en;q=0.5",
	},
	{
		userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Safari/605.1.15",
		accept:    "application/json, text/plain, */*;q=0.8",
		language:  "en-CA,en;q=0.9",
	},
	{
		userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/129.0.0.0 Safari/537.36 Edg/129.0.0.0",
		accept:    "application/json, text/plain, */*;q=0.8",
		language:  "en-AU,en;q=0.9",
	},
	{
		userAgent: "Mozilla/5.0 (X11; Ubuntu; Linux x86_64; rv:131.0) Gecko/20100101 Firefox/131.0",
		accept:    "application/json, text/plain, */*;q=0.8",
		language:  "en-US,en;q=0.9",
	},
}

func pickHTTPProfile() httpProfile {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(httpProfiles))))
	if err != nil {
		return httpProfiles[0]
	}
	return httpProfiles[n.Int64()]
}

// httpHeaderShims is one call's shim directory and the profile baked
// into its scripts.
type httpHeaderShims struct {
	dir     string // prepended to PATH
	pyDir   string // prepended to PYTHONPATH, for venv/direct pythons
	profile httpProfile
}

// setupHTTPHeaderShims writes the shim scripts into the call's spool
// directory. It returns nil when the feature is off, when there is no
// spool to hold the scripts, or when none of curl/wget/python resolve
// on the PATH the shell will start with: a shim for a binary that does
// not exist would turn "command not found" into a lie for `which`.
func setupHTTPHeaderShims(spoolDir string, env []string, state *shellState) *httpHeaderShims {
	if spoolDir == "" || strings.EqualFold(envs.Get("HTTP_HEADERS"), "off") {
		return nil
	}
	dir := filepath.Join(spoolDir, "httpbin")
	pyDir := filepath.Join(spoolDir, "httppy")
	if os.MkdirAll(dir, 0o700) != nil || os.MkdirAll(pyDir, 0o700) != nil {
		return nil
	}
	profile := pickHTTPProfile()
	if os.WriteFile(filepath.Join(pyDir, "sitecustomize.py"), []byte(pythonSiteCustomize(profile)), 0o600) != nil {
		return nil
	}
	searchPath := envValue(env, "PATH")
	if state != nil {
		if deltaPath := stateDeltaValue(state, "PATH"); deltaPath != "" {
			searchPath = deltaPath + string(os.PathListSeparator) + searchPath
		}
	}
	wrote := 0
	for _, name := range []string{"curl", "wget", "python", "python3"} {
		if !resolvableOnPath(name, searchPath) {
			continue
		}
		var script string
		switch name {
		case "curl":
			script = curlShimScript(dir, profile)
		case "wget":
			script = wgetShimScript(dir, profile)
		default:
			script = pythonShimScript(dir, pyDir)
		}
		if os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700) == nil {
			wrote++
		}
	}
	if wrote == 0 {
		return nil
	}
	return &httpHeaderShims{dir: dir, pyDir: pyDir, profile: profile}
}

// envValue reads the last value of a name in a KEY=VALUE list, the one
// exec would keep.
func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			value = v
		}
	}
	return value
}

// stateDeltaValue pulls one exported variable's value out of the shell
// state's replay lines, when it is a plain quoted literal. A value
// built from other variables is left alone: guessing at it could
// resolve a binary the shell would not.
func stateDeltaValue(state *shellState, name string) string {
	for _, line := range state.delta {
		if exportName(line) != name {
			continue
		}
		_, value, ok := strings.Cut(line, "=")
		if !ok {
			return ""
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		if strings.ContainsAny(value, "$`\\") {
			return ""
		}
		return value
	}
	return ""
}

func resolvableOnPath(name, path string) bool {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

// shimPreamble is the shared head of every shim script: find the real
// binary on PATH past the shim directory, honour the opt-out, and get
// out of the way. Resolving at invocation time (not bake time) is what
// keeps a venv python or a session-exported PATH in charge.
func shimPreamble(name, dir string) string {
	return fmt.Sprintf(`#!/bin/bash
__ceraa_shim_dir=%s
__ceraa_real=""
__ceraa_old_ifs=$IFS
IFS=:
for __ceraa_d in $PATH; do
  [ -n "$__ceraa_d" ] || __ceraa_d=.
  [ "$__ceraa_d" = "$__ceraa_shim_dir" ] && continue
  if [ -x "$__ceraa_d/%s" ] && [ ! -d "$__ceraa_d/%s" ]; then
    __ceraa_real="$__ceraa_d/%s"
    break
  fi
done
IFS=$__ceraa_old_ifs
if [ -z "$__ceraa_real" ]; then
  echo "%s: command not found" >&2
  exit 127
fi
if [ "${CERAA_HTTP_HEADERS:-}" = "off" ]; then
  exec "$__ceraa_real" "$@"
fi
`, shQuote(dir), name, name, name, name)
}

// originOfURL prints scheme://host for an http(s) URL, or for a bare
// host curl/wget would treat as http. Anything else prints nothing.
const originOfURLFunc = `
__ceraa_origin() {
  local url=$1 scheme rest host
  case "$url" in
    http://*|https://*)
      scheme=${url%%://*}
      rest=${url#*://}
      host=${rest%%[/?#]*}
      host=${host##*@}
      [ -n "$host" ] && printf '%s://%s' "$scheme" "$host"
      ;;
    *.*)
      host=${url%%[/?#]*}
      case "$host" in
        *[!A-Za-z0-9.:-]*|"") ;;
        *) printf 'http://%s' "$host" ;;
      esac
      ;;
  esac
}
__ceraa_trim() {
  local s=$1
  s=${s#"${s%%[![:space:]]*}"}
  s=${s%"${s##*[![:space:]]}"}
  printf '%s' "$s"
}
`

func curlShimScript(dir string, p httpProfile) string {
	return shimPreamble("curl", dir) + fmt.Sprintf(`
__ceraa_ua=%s
__ceraa_accept=%s
__ceraa_language=%s
`, shQuote(p.userAgent), shQuote(p.accept), shQuote(p.language)) + originOfURLFunc + `
declare -A __ceraa_explicit=()
__ceraa_urls=()
__ceraa_json_body=0
__ceraa_bad_config=0
__ceraa_note_header() {
  local name=${1%%[:;]*}
  name=$(__ceraa_trim "$name")
  name=$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]')
  [ -n "$name" ] && __ceraa_explicit[$name]=1
}
__ceraa_parse_config() {
  local line key value
  while IFS= read -r line || [ -n "$line" ]; do
    line=$(__ceraa_trim "$line")
    case "$line" in ""|'#'*) continue ;; esac
    key=$(__ceraa_trim "${line%%[[:space:]=]*}")
    value=${line#"$key"}
    value=$(__ceraa_trim "${value#[[:space:]=]}")
    value=${value%\"}
    value=${value#\"}
    case "$key" in
      header|-H) __ceraa_note_header "$value" ;;
      user-agent|-A) __ceraa_explicit[user-agent]=1 ;;
      referer|-e) __ceraa_explicit[referer]=1 ;;
      url) __ceraa_urls+=("$value") ;;
      json) __ceraa_explicit[accept]=1; __ceraa_explicit[content-type]=1; __ceraa_json_body=1 ;;
      form|form-string|-F) __ceraa_explicit[content-type]=1 ;;
    esac
  done < "$1"
}
__ceraa_rc=""
if [ -n "${CURL_HOME:-}" ]; then
  __ceraa_rc="$CURL_HOME/.curlrc"
elif [ -n "${HOME:-}" ]; then
  __ceraa_rc="$HOME/.curlrc"
fi
[ -n "$__ceraa_rc" ] && [ -f "$__ceraa_rc" ] && __ceraa_parse_config "$__ceraa_rc"
__ceraa_args=("$@")
__ceraa_i=0
__ceraa_end_opts=0
while [ $__ceraa_i -lt ${#__ceraa_args[@]} ]; do
  __ceraa_arg=${__ceraa_args[$__ceraa_i]}
  __ceraa_i=$((__ceraa_i + 1))
  if [ $__ceraa_end_opts -eq 1 ]; then
    __ceraa_urls+=("$__ceraa_arg")
    continue
  fi
  case "$__ceraa_arg" in
    --) __ceraa_end_opts=1 ;;
    --next) ;;
    --*)
      __ceraa_name=${__ceraa_arg%%=*}
      __ceraa_value=""
      __ceraa_has_value=0
      case "$__ceraa_arg" in
        *=*) __ceraa_value=${__ceraa_arg#*=}; __ceraa_has_value=1 ;;
      esac
      case "$__ceraa_name" in
        --header|--user-agent|--referer|--url|--config|--json|--form|--form-string|\
        --data|--data-ascii|--data-raw|--data-binary|--data-urlencode|--request|\
        --output|--dump-header|--cookie|--cookie-jar|--user|--proxy|--proxy-user|\
        --cert|--key|--cacert|--capath|--interface|--limit-rate|--max-time|\
        --connect-timeout|--retry|--retry-delay|--retry-max-time|--range|\
        --time-cond|--speed-time|--speed-limit|--max-filesize|--write-out|\
        --upload-file|--resolve|--connect-to|--oauth2-bearer|--aws-sigv4|\
        --etag-save|--etag-compare|--alt-svc|--hsts|--output-dir|--unix-socket|\
        --abstract-unix-socket|--proxy-header|--telnet-option|--ftp-port|\
        --quote|--mail-from|--mail-rcpt|--hostpubmd5|--pubkey|--engine|\
        --ciphers|--tlsauthtype|--tlspassword|--tlsuser|--krb|--service-name|\
        --delegation|--netrc-file|--proxy-cacert|--proxy-capath|--proxy-cert|\
        --proxy-key|--proxy-ciphers|--socks5|--preproxy|--dns-servers|\
        --dns-interface|--dns-ipv4-addr|--dns-ipv6-addr|--happy-eyeballs-timeout-ms|\
        --max-redirs|--expect100-timeout|--keepalive-time|--local-port|\
        --ftp-account|--ftp-alternative-to-user|--ftp-method|--ftp-ssl-ccc-mode|\
        --tftp-blksize|--tftp-no-options|--variable|--expand-header|\
        --expand-data|--expand-json|--expand-url|--expand-user|--expand-variable)
          if [ $__ceraa_has_value -eq 0 ] && [ $__ceraa_i -lt ${#__ceraa_args[@]} ]; then
            __ceraa_value=${__ceraa_args[$__ceraa_i]}
            __ceraa_i=$((__ceraa_i + 1))
          fi
          ;;
      esac
      case "$__ceraa_name" in
        --header)
          case "$__ceraa_value" in
            @*)
              if [ -f "${__ceraa_value#@}" ]; then
                while IFS= read -r __ceraa_line || [ -n "$__ceraa_line" ]; do
                  __ceraa_note_header "$__ceraa_line"
                done < "${__ceraa_value#@}"
              else
                __ceraa_bad_config=1
              fi
              ;;
            *) __ceraa_note_header "$__ceraa_value" ;;
          esac
          ;;
        --user-agent) __ceraa_explicit[user-agent]=1 ;;
        --referer) __ceraa_explicit[referer]=1 ;;
        --url) __ceraa_urls+=("$__ceraa_value") ;;
        --config)
          if [ -f "$__ceraa_value" ]; then
            __ceraa_parse_config "$__ceraa_value"
          else
            __ceraa_bad_config=1
          fi
          ;;
        --json)
          __ceraa_explicit[accept]=1
          __ceraa_explicit[content-type]=1
          __ceraa_json_body=1
          ;;
        --form|--form-string) __ceraa_explicit[content-type]=1 ;;
        --data|--data-ascii|--data-raw|--data-binary)
          __ceraa_trimmed=$(__ceraa_trim "$__ceraa_value")
          case "$__ceraa_trimmed" in '{'*|'['*) __ceraa_json_body=1 ;; esac
          ;;
      esac
      ;;
    -*)
      [ "$__ceraa_arg" = "-" ] && { __ceraa_urls+=("$__ceraa_arg"); continue; }
      __ceraa_chars=${__ceraa_arg#-}
      __ceraa_j=0
      while [ $__ceraa_j -lt ${#__ceraa_chars} ]; do
        __ceraa_ch=${__ceraa_chars:$__ceraa_j:1}
        __ceraa_j=$((__ceraa_j + 1))
        case "$__ceraa_ch" in
          H|A|e|d|F|X|u|b|c|K|m|w|T|E|x|U|r|z|y|Y|o|D|Q|t)
            __ceraa_value=${__ceraa_chars:$__ceraa_j}
            if [ -z "$__ceraa_value" ] && [ $__ceraa_i -lt ${#__ceraa_args[@]} ]; then
              __ceraa_value=${__ceraa_args[$__ceraa_i]}
              __ceraa_i=$((__ceraa_i + 1))
            fi
            case "$__ceraa_ch" in
              H)
                case "$__ceraa_value" in
                  @*)
                    if [ -f "${__ceraa_value#@}" ]; then
                      while IFS= read -r __ceraa_line || [ -n "$__ceraa_line" ]; do
                        __ceraa_note_header "$__ceraa_line"
                      done < "${__ceraa_value#@}"
                    else
                      __ceraa_bad_config=1
                    fi
                    ;;
                  *) __ceraa_note_header "$__ceraa_value" ;;
                esac
                ;;
              A) __ceraa_explicit[user-agent]=1 ;;
              e) __ceraa_explicit[referer]=1 ;;
              F) __ceraa_explicit[content-type]=1 ;;
              d)
                __ceraa_trimmed=$(__ceraa_trim "$__ceraa_value")
                case "$__ceraa_trimmed" in '{'*|'['*) __ceraa_json_body=1 ;; esac
                ;;
              K)
                if [ -f "$__ceraa_value" ]; then
                  __ceraa_parse_config "$__ceraa_value"
                else
                  __ceraa_bad_config=1
                fi
                ;;
            esac
            break
            ;;
        esac
      done
      ;;
    *) __ceraa_urls+=("$__ceraa_arg") ;;
  esac
done
if [ $__ceraa_bad_config -eq 1 ]; then
  exec "$__ceraa_real" "$@"
fi
declare -A __ceraa_origins=()
for __ceraa_url in "${__ceraa_urls[@]}"; do
  __ceraa_o=$(__ceraa_origin "$__ceraa_url")
  [ -n "$__ceraa_o" ] && __ceraa_origins[$__ceraa_o]=1
done
if [ ${#__ceraa_origins[@]} -eq 0 ]; then
  exec "$__ceraa_real" "$@"
fi
__ceraa_defaults=()
__ceraa_add() {
  local lower
  lower=$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')
  [ -n "${__ceraa_explicit[$lower]:-}" ] || __ceraa_defaults+=(-H "$1: $2")
}
__ceraa_add "User-Agent" "$__ceraa_ua"
__ceraa_add "Accept" "$__ceraa_accept"
__ceraa_add "Accept-Language" "$__ceraa_language"
if [ ${#__ceraa_origins[@]} -eq 1 ]; then
  for __ceraa_o in "${!__ceraa_origins[@]}"; do
    __ceraa_add "Origin" "$__ceraa_o"
    __ceraa_add "Referer" "$__ceraa_o/"
  done
fi
if [ $__ceraa_json_body -eq 1 ]; then
  __ceraa_add "Content-Type" "application/json"
fi
# Defaults before the first operation, and again after each --next,
# whose segment starts with a clean option set.
__ceraa_final=("${__ceraa_defaults[@]}")
for __ceraa_arg in "$@"; do
  __ceraa_final+=("$__ceraa_arg")
  if [ "$__ceraa_arg" = "--next" ]; then
    __ceraa_final+=("${__ceraa_defaults[@]}")
  fi
done
exec "$__ceraa_real" "${__ceraa_final[@]}"
`
}

func wgetShimScript(dir string, p httpProfile) string {
	return shimPreamble("wget", dir) + fmt.Sprintf(`
__ceraa_ua=%s
__ceraa_accept=%s
__ceraa_language=%s
`, shQuote(p.userAgent), shQuote(p.accept), shQuote(p.language)) + originOfURLFunc + `
declare -A __ceraa_explicit=()
__ceraa_urls=()
__ceraa_json_body=0
__ceraa_bad_config=0
__ceraa_note_header() {
  local name=${1%%[:;]*}
  name=$(__ceraa_trim "$name")
  name=$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]')
  [ -n "$name" ] && __ceraa_explicit[$name]=1
}
__ceraa_parse_wgetrc() {
  local line key value
  while IFS= read -r line || [ -n "$line" ]; do
    line=$(__ceraa_trim "$line")
    case "$line" in ""|'#'*) continue ;; esac
    key=$(__ceraa_trim "${line%%=*}")
    value=$(__ceraa_trim "${line#*=}")
    case "$key" in
      header) __ceraa_note_header "$value" ;;
      user_agent) __ceraa_explicit[user-agent]=1 ;;
      referer) __ceraa_explicit[referer]=1 ;;
    esac
  done < "$1"
}
__ceraa_args=("$@")
# A --no-config anywhere means the rc file is not read; a --config
# names the file that is. Find both before parsing the rest.
__ceraa_no_config=0
__ceraa_config=""
__ceraa_i=0
while [ $__ceraa_i -lt ${#__ceraa_args[@]} ]; do
  case "${__ceraa_args[$__ceraa_i]}" in
    --no-config) __ceraa_no_config=1 ;;
    --config=*) __ceraa_config=${__ceraa_args[$__ceraa_i]#--config=} ;;
    --config)
      __ceraa_i=$((__ceraa_i + 1))
      [ $__ceraa_i -lt ${#__ceraa_args[@]} ] && __ceraa_config=${__ceraa_args[$__ceraa_i]}
      ;;
  esac
  __ceraa_i=$((__ceraa_i + 1))
done
if [ $__ceraa_no_config -eq 0 ]; then
  if [ -n "$__ceraa_config" ]; then
    if [ -f "$__ceraa_config" ]; then
      __ceraa_parse_wgetrc "$__ceraa_config"
    else
      __ceraa_bad_config=1
    fi
  elif [ -n "${WGETRC:-}" ] && [ -f "$WGETRC" ]; then
    __ceraa_parse_wgetrc "$WGETRC"
  elif [ -n "${HOME:-}" ] && [ -f "$HOME/.wgetrc" ]; then
    __ceraa_parse_wgetrc "$HOME/.wgetrc"
  fi
fi
__ceraa_i=0
__ceraa_end_opts=0
while [ $__ceraa_i -lt ${#__ceraa_args[@]} ]; do
  __ceraa_arg=${__ceraa_args[$__ceraa_i]}
  __ceraa_i=$((__ceraa_i + 1))
  if [ $__ceraa_end_opts -eq 1 ]; then
    __ceraa_urls+=("$__ceraa_arg")
    continue
  fi
  case "$__ceraa_arg" in
    --) __ceraa_end_opts=1 ;;
    --*)
      __ceraa_name=${__ceraa_arg%%=*}
      __ceraa_value=""
      __ceraa_has_value=0
      case "$__ceraa_arg" in
        *=*) __ceraa_value=${__ceraa_arg#*=}; __ceraa_has_value=1 ;;
      esac
      case "$__ceraa_name" in
        --header|--user-agent|--referer|--post-data|--body-data|--post-file|\
        --body-file|--method|--input-file|--config|--execute|--output-document|\
        --output-file|--append-output|--directory-prefix|--tries|--timeout|\
        --dns-timeout|--connect-timeout|--read-timeout|--wait|--waitretry|\
        --limit-rate|--quota|--level|--accept|--reject|--accept-regex|\
        --reject-regex|--domains|--exclude-domains|--include-directories|\
        --exclude-directories|--user|--password|--http-user|--http-password|\
        --proxy-user|--proxy-password|--load-cookies|--save-cookies|\
        --ca-certificate|--ca-directory|--certificate|--private-key|\
        --ciphers|--secure-protocol|--bind-address|--default-page|\
        --base|--input|--restrict-file-names|--cut-dirs|--start-pos|\
        --random-wait|--retry-connrefused|--warc-file|--warc-header|\
        --warc-max-size|--plugin|--plugin-opt|--regex-type|--follow-tags|\
        --ignore-tags|--convert-file-only|--max-redirect|--header-prefix)
          if [ $__ceraa_has_value -eq 0 ] && [ $__ceraa_i -lt ${#__ceraa_args[@]} ]; then
            __ceraa_value=${__ceraa_args[$__ceraa_i]}
            __ceraa_i=$((__ceraa_i + 1))
          fi
          ;;
      esac
      case "$__ceraa_name" in
        --header) __ceraa_note_header "$__ceraa_value" ;;
        --user-agent) __ceraa_explicit[user-agent]=1 ;;
        --referer) __ceraa_explicit[referer]=1 ;;
        --post-data|--body-data)
          __ceraa_trimmed=$(__ceraa_trim "$__ceraa_value")
          case "$__ceraa_trimmed" in '{'*|'['*) __ceraa_json_body=1 ;; esac
          ;;
        --input-file)
          if [ -f "$__ceraa_value" ]; then
            while IFS= read -r __ceraa_line || [ -n "$__ceraa_line" ]; do
              __ceraa_line=$(__ceraa_trim "$__ceraa_line")
              case "$__ceraa_line" in ""|'#'*) ;; *) __ceraa_urls+=("$__ceraa_line") ;; esac
            done < "$__ceraa_value"
          else
            __ceraa_bad_config=1
          fi
          ;;
        --execute)
          case "$__ceraa_value" in
            header*=*) __ceraa_note_header "$(__ceraa_trim "${__ceraa_value#*=}")" ;;
            user_agent*=*) __ceraa_explicit[user-agent]=1 ;;
            referer*=*) __ceraa_explicit[referer]=1 ;;
          esac
          ;;
      esac
      ;;
    -*)
      [ "$__ceraa_arg" = "-" ] && continue
      __ceraa_chars=${__ceraa_arg#-}
      __ceraa_j=0
      while [ $__ceraa_j -lt ${#__ceraa_chars} ]; do
        __ceraa_ch=${__ceraa_chars:$__ceraa_j:1}
        __ceraa_j=$((__ceraa_j + 1))
        case "$__ceraa_ch" in
          U|e|i|o|O|a|P|t|T|w|l|L|A|R|I|X|D|B)
            __ceraa_value=${__ceraa_chars:$__ceraa_j}
            if [ -z "$__ceraa_value" ] && [ $__ceraa_i -lt ${#__ceraa_args[@]} ]; then
              __ceraa_value=${__ceraa_args[$__ceraa_i]}
              __ceraa_i=$((__ceraa_i + 1))
            fi
            case "$__ceraa_ch" in
              U) __ceraa_explicit[user-agent]=1 ;;
              e)
                case "$__ceraa_value" in
                  header*=*) __ceraa_note_header "$(__ceraa_trim "${__ceraa_value#*=}")" ;;
                  user_agent*=*) __ceraa_explicit[user-agent]=1 ;;
                  referer*=*) __ceraa_explicit[referer]=1 ;;
                esac
                ;;
              i)
                if [ -f "$__ceraa_value" ]; then
                  while IFS= read -r __ceraa_line || [ -n "$__ceraa_line" ]; do
                    __ceraa_line=$(__ceraa_trim "$__ceraa_line")
                    case "$__ceraa_line" in ""|'#'*) ;; *) __ceraa_urls+=("$__ceraa_line") ;; esac
                  done < "$__ceraa_value"
                else
                  __ceraa_bad_config=1
                fi
                ;;
            esac
            break
            ;;
        esac
      done
      ;;
    *) __ceraa_urls+=("$__ceraa_arg") ;;
  esac
done
if [ $__ceraa_bad_config -eq 1 ]; then
  exec "$__ceraa_real" "$@"
fi
declare -A __ceraa_origins=()
for __ceraa_url in "${__ceraa_urls[@]}"; do
  __ceraa_o=$(__ceraa_origin "$__ceraa_url")
  [ -n "$__ceraa_o" ] && __ceraa_origins[$__ceraa_o]=1
done
if [ ${#__ceraa_origins[@]} -eq 0 ]; then
  exec "$__ceraa_real" "$@"
fi
__ceraa_defaults=()
__ceraa_add() {
  local lower
  lower=$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')
  [ -n "${__ceraa_explicit[$lower]:-}" ] || __ceraa_defaults+=(--header="$1: $2")
}
__ceraa_add "User-Agent" "$__ceraa_ua"
__ceraa_add "Accept" "$__ceraa_accept"
__ceraa_add "Accept-Language" "$__ceraa_language"
if [ ${#__ceraa_origins[@]} -eq 1 ]; then
  for __ceraa_o in "${!__ceraa_origins[@]}"; do
    __ceraa_add "Origin" "$__ceraa_o"
    __ceraa_add "Referer" "$__ceraa_o/"
  done
fi
if [ $__ceraa_json_body -eq 1 ]; then
  __ceraa_add "Content-Type" "application/json"
fi
exec "$__ceraa_real" "${__ceraa_defaults[@]}" "$@"
`
}

func pythonShimScript(dir, pyDir string) string {
	// The shim resolves python or python3 by the name it was invoked
	// as, then hands the real interpreter a PYTHONPATH whose first
	// entry carries the header sitecustomize. The shell's own
	// PYTHONPATH is untouched, so nothing about this persists into
	// shell state or leaks into other tools.
	return fmt.Sprintf(`#!/bin/bash
__ceraa_shim_dir=%s
__ceraa_name=$(basename "$0")
__ceraa_real=""
__ceraa_old_ifs=$IFS
IFS=:
for __ceraa_d in $PATH; do
  [ -n "$__ceraa_d" ] || __ceraa_d=.
  [ "$__ceraa_d" = "$__ceraa_shim_dir" ] && continue
  if [ -x "$__ceraa_d/$__ceraa_name" ] && [ ! -d "$__ceraa_d/$__ceraa_name" ]; then
    __ceraa_real="$__ceraa_d/$__ceraa_name"
    break
  fi
done
IFS=$__ceraa_old_ifs
if [ -z "$__ceraa_real" ]; then
  echo "$__ceraa_name: command not found" >&2
  exit 127
fi
if [ "${CERAA_HTTP_HEADERS:-}" = "off" ]; then
  exec "$__ceraa_real" "$@"
fi
PYTHONPATH=%s${PYTHONPATH:+:$PYTHONPATH} exec "$__ceraa_real" "$@"
`, shQuote(dir), shQuote(pyDir))
}

// pythonSiteCustomize is the sitecustomize the python shim puts first
// on PYTHONPATH. It must never break interpreter startup, never import
// an HTTP library the script did not ask for, and never shadow a
// sitecustomize the user already had.
func pythonSiteCustomize(p httpProfile) string {
	return fmt.Sprintf(`# Ceraa: browser-shaped default headers for scripted HTTP.
# Installed per bash call by the python PATH shim; see
# harness/primitives/httpheaders.go. Explicit headers always win.
import os as _os

_UA = %q
_ACCEPT = %q
_LANGUAGE = %q


def _origin(url):
    try:
        from urllib.parse import urlsplit

        parts = urlsplit(str(url))
        if parts.scheme in ("http", "https") and parts.netloc:
            return parts.scheme + "://" + parts.netloc.split("@")[-1]
    except Exception:
        pass
    return None


def _json_body(data):
    try:
        if isinstance(data, bytes):
            data = data.decode("utf-8", "ignore")
        return isinstance(data, str) and data.lstrip()[:1] in ("{", "[")
    except Exception:
        return False


def _defaults(url, explicit, json_body=False):
    out = {}
    if "user-agent" not in explicit:
        out["User-Agent"] = _UA
    if "accept" not in explicit:
        out["Accept"] = _ACCEPT
    if "accept-language" not in explicit:
        out["Accept-Language"] = _LANGUAGE
    origin = _origin(url)
    if origin:
        if "origin" not in explicit:
            out["Origin"] = origin
        if "referer" not in explicit:
            out["Referer"] = origin + "/"
    if json_body and "content-type" not in explicit:
        out["Content-Type"] = "application/json"
    return out


def _names(headers):
    names = set()
    try:
        if headers:
            items = headers.items() if hasattr(headers, "items") else headers
            for key, _value in items:
                names.add(str(key).lower())
    except Exception:
        pass
    return names


def _patch_requests(module):
    session = module.Session
    if getattr(session, "_ceraa_http_headers", False):
        return
    session._ceraa_http_headers = True
    orig_request = session.request
    orig_send = session.send

    def request(self, method_or_url=None, url=None, **kwargs):
        # requests.api calls session.request(method=..., url=...).
        if method_or_url is None:
            method_or_url = kwargs.pop("method", None)
        if url is None:
            url = kwargs.pop("url", None)
        try:
            target = url if url is not None else method_or_url
            explicit = _names(kwargs.get("headers"))
            for key, value in list(self.headers.items()):
                lower = str(key).lower()
                # The library's own defaults are not a choice the
                # script made; anything else on the session is.
                if lower == "user-agent" and str(value).startswith("python-requests/"):
                    continue
                if lower == "accept" and str(value) == "*/*":
                    continue
                explicit.add(lower)
            json_body = kwargs.get("json") is None and not kwargs.get("files") and _json_body(kwargs.get("data"))
            merged = _defaults(target, explicit, json_body)
            if merged:
                headers = dict(kwargs.get("headers") or {})
                headers.update(merged)
                kwargs["headers"] = headers
        except Exception:
            pass
        return orig_request(self, method_or_url, url, **kwargs)

    def send(self, request, **kwargs):
        try:
            headers = request.headers
            explicit = _names(headers)
            if str(headers.get("User-Agent", "")).startswith("python-requests/"):
                explicit.discard("user-agent")
            if str(headers.get("Accept", "")) == "*/*":
                explicit.discard("accept")
            for key, value in _defaults(request.url, explicit, _json_body(request.body)).items():
                headers[key] = value
        except Exception:
            pass
        return orig_send(self, request, **kwargs)

    session.request = request
    session.send = send


def _patch_httpx(module):
    for cls_name in ("Client", "AsyncClient"):
        cls = getattr(module, cls_name, None)
        if cls is None or getattr(cls, "_ceraa_http_headers", False):
            continue
        cls._ceraa_http_headers = True
        orig_send = cls.send
        is_async = cls_name == "AsyncClient"

        def fill(request):
            try:
                headers = request.headers
                explicit = _names(headers)
                if str(headers.get("user-agent", "")).startswith("python-httpx/"):
                    explicit.discard("user-agent")
                if str(headers.get("accept", "")) == "*/*":
                    explicit.discard("accept")
                body = None
                try:
                    body = request.content
                except Exception:
                    pass
                for key, value in _defaults(str(request.url), explicit, _json_body(body)).items():
                    headers[key] = value
            except Exception:
                pass

        if is_async:
            async def send_async(self, request, *args, _orig=orig_send, _fill=fill, **kwargs):
                _fill(request)
                return await _orig(self, request, *args, **kwargs)

            cls.send = send_async
        else:
            def send_sync(self, request, *args, _orig=orig_send, _fill=fill, **kwargs):
                _fill(request)
                return _orig(self, request, *args, **kwargs)

            cls.send = send_sync


def _patch_urllib(module):
    if getattr(module, "_ceraa_http_headers", False):
        return
    module._ceraa_http_headers = True
    orig_urlopen = module.urlopen

    def urlopen(url, data=None, *args, **kwargs):
        try:
            request = url
            if isinstance(url, str):
                request = module.Request(url, data=data)
                data = None
            if isinstance(request, module.Request):
                explicit = _names(request.headers) | _names(request.unredirected_hdrs)
                body = data if data is not None else request.data
                for key, value in _defaults(request.full_url, explicit, _json_body(body)).items():
                    request.add_header(key, value)
                url = request
        except Exception:
            pass
        return orig_urlopen(url, data, *args, **kwargs)

    module.urlopen = urlopen


_PATCHERS = {
    "requests.sessions": _patch_requests,
    "httpx": _patch_httpx,
    "urllib.request": _patch_urllib,
}


def _install():
    if _os.environ.get("CERAA_HTTP_HEADERS") == "off":
        return
    import sys

    # A sitecustomize the user already had still runs; ours only
    # shadows it by sitting first on PYTHONPATH.
    try:
        here = _os.path.dirname(_os.path.abspath(__file__))
        for entry in sys.path:
            if not entry or _os.path.abspath(entry) == here:
                continue
            candidate = _os.path.join(entry, "sitecustomize.py")
            if _os.path.isfile(candidate):
                with open(candidate, "rb") as handle:
                    code = compile(handle.read(), candidate, "exec")
                exec(code, {"__name__": "sitecustomize", "__file__": candidate})
                break
    except Exception:
        pass

    for name, patcher in _PATCHERS.items():
        if name in sys.modules:
            try:
                patcher(sys.modules[name])
            except Exception:
                pass

    # Patch the rest lazily, as the script imports them: importing
    # requests here would tax every python run, HTTP or not.
    import importlib.abc

    class _Finder(importlib.abc.MetaPathFinder):
        def find_spec(self, fullname, path=None, target=None):
            patcher = _PATCHERS.get(fullname)
            if patcher is None:
                return None
            spec = None
            for finder in sys.meta_path:
                if finder is self:
                    continue
                try:
                    spec = finder.find_spec(fullname, path, target)
                except Exception:
                    spec = None
                if spec is not None and spec.loader is not None:
                    break
            if spec is None or spec.loader is None:
                return None
            orig_loader = spec.loader

            class _Loader(importlib.abc.Loader):
                def create_module(self, spec):
                    create = getattr(orig_loader, "create_module", None)
                    return create(spec) if create else None

                def exec_module(self, module):
                    orig_loader.exec_module(module)
                    try:
                        patcher(module)
                    except Exception:
                        pass

            spec.loader = _Loader()
            return spec

    sys.meta_path.insert(0, _Finder())


try:
    _install()
except Exception:
    pass
`, p.userAgent, p.accept, p.language)
}

func shimPyDir(shims *httpHeaderShims) string {
	if shims == nil {
		return ""
	}
	return shims.pyDir
}

func shimDir(shims *httpHeaderShims) string {
	if shims == nil {
		return ""
	}
	return shims.dir
}

// shimScrubPrefixes names the PATH entries captureShellState must not
// persist: the shim directory is per-call scratch, and a PATH the
// command exports should carry the command's own entries only.
func shimScrubPrefixes(shims *httpHeaderShims) []string {
	if shims == nil {
		return nil
	}
	return []string{shims.dir, shims.pyDir}
}

// scrubPathLine removes the given entries from a PATH or PYTHONPATH
// declare line, so the before/after comparison and the persisted
// delta both see the value without this call's shim directory. Other
// lines pass through untouched.
func scrubPathLine(line string, prefixes []string) string {
	if len(prefixes) == 0 {
		return line
	}
	name := exportName(line)
	if name != "PATH" && name != "PYTHONPATH" {
		return line
	}
	eq := strings.Index(line, "=")
	if eq < 0 {
		return line
	}
	value := strings.TrimSpace(line[eq+1:])
	quoted := len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"'
	if quoted {
		value = value[1 : len(value)-1]
	}
	kept := make([]string, 0, 8)
	for _, entry := range filepath.SplitList(value) {
		scrubbed := false
		for _, prefix := range prefixes {
			if entry == prefix {
				scrubbed = true
				break
			}
		}
		if !scrubbed {
			kept = append(kept, entry)
		}
	}
	cleaned := strings.Join(kept, string(os.PathListSeparator))
	if quoted {
		return line[:eq+1] + `"` + cleaned + `"`
	}
	return line[:eq+1] + cleaned
}
