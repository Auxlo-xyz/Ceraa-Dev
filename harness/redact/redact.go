// Package redact scrubs secrets from text and structured data before
// persistence, so credentials that a bot reads (via ReadFile, Glob results,
// shell output) never enter the transcript permanently.
package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Exact-value redaction.
//
// The patterns above are high precision by design, which is also their limit: a
// user's own secret has no vendor prefix, so a random passphrase read back by
// `env` or echoed by a provider in an error line sails straight through. A value
// the process already holds can be matched literally, with no guessing, so the
// application registers each one it stores and everything leaving the process is
// scrubbed against it as well.
//
// This is what makes it safe to hand a secret to a subprocess at all. Without it,
// a tool that injects a value into an environment is one `env` away from putting
// it in the model's context.
var (
	literalsMu    sync.RWMutex
	literals      = map[string]struct{}{}
	shortLiterals = map[string]struct{}{}
	// literalsGen moves whenever the registered set actually changes.
	// Callers that redact incrementally (the session store watermark)
	// compare it against the generation they last redacted under: a
	// new literal can hide in text that was clean a save ago, so a
	// changed generation forces a full re-redact.
	literalsGen uint64
	// sortedLiterals and sortedShorts are the scrub order, rebuilt
	// only when literalsGen moves instead of on every field scrubbed.
	sortedLiterals []string
	sortedShorts   []string
	sortedGen      uint64
	sortedValid    bool
)

// Generation reports the current literal-set generation. It changes
// only when a registration or reset changes the set, never on a
// duplicate registration.
func Generation() uint64 {
	literalsMu.RLock()
	defer literalsMu.RUnlock()
	return literalsGen
}

// MinLiteralLength is the shortest value worth matching literally.
//
// Scrubbing is substring replacement, so a short secret would corrupt unrelated
// text everywhere it appeared — a three-character secret would blank out most of
// a transcript. Below this length a value is not protectable by matching, and
// pretending otherwise would damage more than it saved.
const MinLiteralLength = 8

// RegisterLiteral adds a stored value to the exact-match scrub list.
//
// A no-op for an empty or very short value; see MinLiteralLength for why.
func RegisterLiteral(value string) {
	if len(value) < MinLiteralLength {
		return
	}
	literalsMu.Lock()
	defer literalsMu.Unlock()
	if _, ok := literals[value]; !ok {
		literals[value] = struct{}{}
		literalsGen++
	}
}

// MinShortLiteralLength is the shortest user secret matched at all. Below
// four characters a value is indistinguishable from ordinary text even at
// word boundaries, so it stays unprotectable by matching.
const MinShortLiteralLength = 4

// RegisterSecretValue arms scrubbing for a value a person stored as a
// secret. Long values match as substrings like RegisterLiteral; a short
// one (4 to 7 chars, a PIN or passphrase fragment) matches only where it
// stands alone, flanked by non-word characters or the ends of the text,
// so `pin=7392` is scrubbed while an unrelated `17392` or `x7392y` is
// left whole. Internal metadata (expiry stamps, token types) must keep
// using RegisterLiteral, or ordinary words would be masked everywhere.
func RegisterSecretValue(value string) {
	if len(value) >= MinLiteralLength {
		RegisterLiteral(value)
		return
	}
	if len(value) < MinShortLiteralLength {
		return
	}
	literalsMu.Lock()
	defer literalsMu.Unlock()
	if _, ok := shortLiterals[value]; !ok {
		shortLiterals[value] = struct{}{}
		literalsGen++
	}
}

// ResetLiterals clears the registered values. For tests, and for a store that
// has been reloaded.
func ResetLiterals() {
	literalsMu.Lock()
	defer literalsMu.Unlock()
	if len(literals) > 0 || len(shortLiterals) > 0 {
		literalsGen++
	}
	literals = map[string]struct{}{}
	shortLiterals = map[string]struct{}{}
}

// RegisteredLiterals reports how many exact values are registered, so a caller can
// assert the scrubber is armed rather than assuming it.
func RegisteredLiterals() int {
	literalsMu.RLock()
	defer literalsMu.RUnlock()
	return len(literals) + len(shortLiterals)
}

// scrubLiterals replaces every registered value, longest first.
//
// Longest first because the values overlap in practice — a token and a prefix of
// it — and replacing the short one first would leave a tail of the long one
// behind, which is still most of the secret.
func scrubLiterals(text string) string {
	values, shorts := sortedLiteralLists()
	for _, value := range values {
		if strings.Contains(text, value) {
			text = strings.ReplaceAll(text, value, Mask(value))
		}
	}
	for _, value := range shorts {
		text = scrubShortLiteral(text, value)
	}
	return text
}

// sortedLiteralLists returns the cached longest-first scrub order,
// rebuilding it only when the literal set changed since the last build.
// The returned slices are shared and must not be mutated.
func sortedLiteralLists() (values, shorts []string) {
	literalsMu.RLock()
	if sortedValid && sortedGen == literalsGen {
		values, shorts = sortedLiterals, sortedShorts
		literalsMu.RUnlock()
		return values, shorts
	}
	literalsMu.RUnlock()
	literalsMu.Lock()
	defer literalsMu.Unlock()
	if sortedValid && sortedGen == literalsGen {
		return sortedLiterals, sortedShorts
	}
	values = make([]string, 0, len(literals))
	for value := range literals {
		values = append(values, value)
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	shorts = make([]string, 0, len(shortLiterals))
	for value := range shortLiterals {
		shorts = append(shorts, value)
	}
	sort.Slice(shorts, func(i, j int) bool { return len(shorts[i]) > len(shorts[j]) })
	sortedLiterals, sortedShorts = values, shorts
	sortedGen = literalsGen
	sortedValid = true
	return values, shorts
}

// scrubShortLiteral masks value only where it stands alone: the bytes
// around a match must not be word characters, so a short secret embedded
// in a longer identifier or number is not a disclosure of it.
func scrubShortLiteral(text, value string) string {
	var b strings.Builder
	for {
		i := strings.Index(text, value)
		if i < 0 {
			b.WriteString(text)
			return b.String()
		}
		end := i + len(value)
		beforeOK := i == 0 || !isWordByte(text[i-1])
		afterOK := end == len(text) || !isWordByte(text[end])
		if beforeOK && afterOK {
			b.WriteString(text[:i])
			b.WriteString(Mask(value))
		} else {
			b.WriteString(text[:end])
		}
		text = text[end:]
	}
}

func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

const redactionMarker = "«redacted"

// HasMarker reports whether text already carries a redaction marker, so a
// caller can tell a credential was scrubbed without seeing the value.
func HasMarker(text string) bool { return strings.Contains(text, redactionMarker) }

// Pattern is one credential shape in the shared table. Name identifies the
// shape in findings and decisions; RE matches it; SecretGroup is the capture
// group holding the credential itself, zero being the whole match. The table
// is written once, here, and every scanner and redactor reads it, so they
// cannot disagree about what a credential looks like.
type Pattern struct {
	Name        string
	RE          *regexp.Regexp
	SecretGroup int
	// noMarkerRecheck marks the shapes whose whole-match mask skips text an
	// earlier pass already masked: a marker inside a longer candidate must
	// not be masked a second time.
	noMarkerRecheck bool
	// exemptPlaceholder skips a candidate that names a credential instead
	// of being one (<token>, NAME). Only for shapes where position, not a
	// key, asserts the value: flag values and URL userinfo. A key=value
	// pair is left alone, because the key already says it is a credential.
	exemptPlaceholder bool
	// exemptCountKeys skips key=value matches whose key names a token
	// count (input_tokens, total_tokens, token_count): usage accounting
	// in a serialized session record matched the credential shape and
	// the mask replaced a bare JSON number, corrupting the document.
	exemptCountKeys bool
}

// defaultPatterns is the shared credential table, built once at startup.
// High precision by design: only known credential formats, so scrubbing
// never rewrites real code in transcripts. Order matters: FindFirst answers
// in table order, and SecretsInText applies the shapes in this order.
var defaultPatterns = []Pattern{
	// Stripe-like, Anthropic, OpenAI
	{Name: "provider api key", RE: regexp.MustCompile(`\bsk-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{16,}`), noMarkerRecheck: true},
	// xAI (Grok)
	// Telegram bot token: <bot id>:<35 chars>. It rides in every Bot API URL,
	// so any url.Error quoting the request carries it whole.
	{Name: "telegram bot token", RE: regexp.MustCompile(`\d{5,}:[A-Za-z0-9_-]{30,}\b`), noMarkerRecheck: true},
	{Name: "xai api key", RE: regexp.MustCompile(`\bxai-[A-Za-z0-9_-]{20,}`), noMarkerRecheck: true},
	// Groq
	{Name: "groq api key", RE: regexp.MustCompile(`\bgsk_[A-Za-z0-9]{40,}`), noMarkerRecheck: true},
	// HuggingFace
	{Name: "huggingface token", RE: regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}`), noMarkerRecheck: true},
	// GitHub tokens
	{Name: "github token", RE: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}`), noMarkerRecheck: true},
	{Name: "github fine grained token", RE: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`), noMarkerRecheck: true},
	// Slack
	{Name: "slack token", RE: regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{20,}`), noMarkerRecheck: true},
	// AWS Access Key ID
	{Name: "aws access key id", RE: regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), noMarkerRecheck: true},
	// Google API Key
	{Name: "google api key", RE: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}`), noMarkerRecheck: true},
	// npm
	{Name: "npm token", RE: regexp.MustCompile(`\bnpm_[A-Za-z0-9]{20,}`), noMarkerRecheck: true},
	// JWT
	{Name: "json web token", RE: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`), noMarkerRecheck: true},
	{Name: "bearer token", RE: regexp.MustCompile(`(?i)(\bbearer\s+)([A-Za-z0-9._~+/=-]{12,})`), SecretGroup: 2, noMarkerRecheck: true},
	// key=value patterns - use ReplaceAllStringFunc for manual handling since Go regexp lacks backrefs
	{Name: "credential in a key value pair", RE: regexp.MustCompile(`(?i)\b((?:[A-Za-z0-9_-]*_)?(?:api[_-]?key|apikey|secret|token|password|passwd|authorization|auth[_-]?token|access[_-]?key|private[_-]?key)s?)(["']?\s*[=:]\s*)(["']?)([A-Za-z0-9._~+/=-]{8,})["']?`), SecretGroup: 4, exemptCountKeys: true},
	// key= suffix patterns (X_KEY=value, xai-key=value)
	{Name: "credential in a key suffix pair", RE: regexp.MustCompile(`(?i)\b([A-Za-z][A-Za-z0-9_-]*[_-]key)s?(=)(["']?)([A-Za-z0-9._~+/=-]+)`), SecretGroup: 4},
	// --flag value, --flag=value flags
	{Name: "credential in a command flag", RE: regexp.MustCompile(`(--(?:token|password|passwd|api-key|apikey|secret|access-key|auth-token)(?:=|\s+))(["']?)([A-Za-z0-9._~+/=-]+)`), SecretGroup: 3, exemptPlaceholder: true},
	// URL with password: scheme://user:secret@host
	{Name: "credential in a url", RE: regexp.MustCompile(`(\b[a-z][a-z0-9+.-]*://[^\s/:@'"]+:)([^\s/@'"«»]+)(@)`), SecretGroup: 2, exemptPlaceholder: true},
}

// Mask renders the redaction marker form: the marker and the length, never
// the value. It is the one masked form in the codebase, so a masked
// credential reads the same wherever it is found.
func Mask(value string) string {
	return "«redacted " + strconv.Itoa(len(value)) + " chars»"
}

// secretSpan returns the span of the credential inside one match: the
// capture group the pattern named, or the whole match when the pattern
// named none or the group did not take part.
func secretSpan(pattern Pattern, match []int) (int, int) {
	group := pattern.SecretGroup
	if group < 0 || 2*group+1 >= len(match) {
		group = 0
	}
	start, end := match[2*group], match[2*group+1]
	if start < 0 {
		return match[0], match[1]
	}
	return start, end
}

// FindFirst scans text for a credential-shaped value and returns the first
// match in table order, masked. The name tells the reader which shape
// matched; the value itself never comes back.
func FindFirst(text string) (name, masked string, ok bool) {
	for _, pattern := range defaultPatterns {
		indexes := pattern.RE.FindAllStringSubmatchIndex(text, -1)
		if len(indexes) == 0 {
			continue
		}
		start, end := secretSpan(pattern, indexes[0])
		if start < 0 {
			continue
		}
		return pattern.Name, Mask(text[start:end]), true
	}
	return "", "", false
}

// MaskAll masks every credential-shaped value in a text, keeping the context
// around each value: "api_key=«redacted 16 chars»" tells a reader that a
// credential was found and where, which a bare marker does not.
func MaskAll(text string) string {
	if text == "" {
		return text
	}
	out := text
	for _, pattern := range defaultPatterns {
		out = maskPattern(pattern, out, true)
	}
	return out
}

// isVariableRef reports whether a candidate value is a shell variable
// reference: $VAR or ${VAR}, nothing else around it. Such a reference names
// a secret a caller injects later; it is not a literal value, and masking
// it erases the URL userinfo delimiters around it for nothing.
var variableRefRe = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*$|^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)

func isVariableRef(value string) bool {
	return variableRefRe.MatchString(value)
}

// placeholderRe matches values that name a credential instead of being
// one: an angle-bracket stand-in (<token>) or an environment-style
// identifier (NAME, ADMIN_TOKEN, YOUR_API_KEY). Masking those mangles help
// text ("--secret NAME") without hiding anything.
var placeholderRe = regexp.MustCompile(`^<[A-Za-z0-9_.-]+>$|^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)

var placeholderWords = map[string]bool{
	"name": true, "value": true, "token": true, "secret": true,
	"password": true, "pass": true, "key": true, "user": true,
	"username": true, "xxx": true, "redacted": true, "changeme": true,
}

func isPlaceholder(value string) bool {
	return placeholderWords[strings.ToLower(value)] || placeholderRe.MatchString(value)
}

// maskPattern replaces the credential in every match of one shape, masking
// only the credential span (the pattern's secret group) so the structure
// around it survives. exemptRefs skips shell variable references; the
// noMarkerRecheck shapes skip a span that is already a redaction marker,
// so scrubbing never masks its own output.
func maskPattern(pattern Pattern, text string, exemptRefs bool) string {
	indexes := pattern.RE.FindAllStringSubmatchIndex(text, -1)
	if len(indexes) == 0 {
		return text
	}
	var b strings.Builder
	last := 0
	for _, match := range indexes {
		start, end := secretSpan(pattern, match)
		if start < 0 || start < last {
			continue
		}
		value := text[start:end]
		if pattern.exemptCountKeys && len(match) >= 4 && match[2] >= 0 && isTokenCountKey(text[match[2]:match[3]]) {
			continue
		}
		if exemptRefs && isVariableRef(value) {
			continue
		}
		if exemptRefs && pattern.exemptPlaceholder && isPlaceholder(value) {
			continue
		}
		if pattern.noMarkerRecheck && strings.HasPrefix(value, redactionMarker) {
			continue
		}
		b.WriteString(text[last:start])
		b.WriteString(Mask(value))
		last = end
	}
	b.WriteString(text[last:])
	return b.String()
}

// RegisteredInText scrubs only values the process registered as secrets,
// with no credential-shape patterns. This is the provider-send scrub: a
// prompt may legitimately discuss "api_key=..." shapes or carry code that
// pattern masking would corrupt, but a value this process actually holds
// as a secret must never leave in a request body, whoever pasted it there.
func RegisteredInText(text string) string {
	if len(text) < MinShortLiteralLength {
		return text
	}
	return scrubLiterals(text)
}

// SecretsInText scrubs credential-shaped values and every registered exact
// value from arbitrary text. Each shape masks only the credential span (the
// pattern's secret group), the same spans MaskAll masks, so the structure
// around a credential survives: archived tool-call arguments stay parseable
// ("secret":"«redacted N chars»" instead of a marker swallowing the key,
// colon and quotes) and a credential in a URL keeps its scheme and
// userinfo delimiters. A value that is a shell variable reference is left
// whole: it names a secret, it is not one.
func SecretsInText(text string) string {
	if len(text) < MinShortLiteralLength {
		return text
	}
	// Literals first: they are exact, so they beat a pattern that would only
	// partially match, and a masked value must not be re-matched by a later pass.
	out := scrubLiterals(text)
	if !mightContainCredential(out) {
		return out
	}
	for _, pattern := range defaultPatterns {
		out = maskPattern(pattern, out, true)
	}

	return out
}

// mightContainCredential is a conservative prefilter for the pattern
// table: every shape needs one of these markers, so text with none of
// them cannot match and skips the regex pass. Persistence redaction runs
// over whole transcripts on every save, and the regex table over
// megabytes of clean prose was the cost that kept it off that path.
func mightContainCredential(text string) bool {
	lower := strings.ToLower(text)
	for _, marker := range []string{
		"sk-", "xai-", "gsk_", "hf_", "ghp_", "gho_", "ghu_", "ghs_", "ghr_",
		"github_pat_", "xox", "akia", "aiza", "npm_", "eyj", "bearer",
		"token", "secret", "password", "passwd", "apikey", "api_key", "api-key",
		"authorization", "access_key", "access-key", "private_key", "private-key",
		"auth_token", "_key", "-key", "--", "://",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	// Telegram bot token: five or more digits, a colon, then the secret.
	digits := 0
	for i := 0; i < len(text); i++ {
		if text[i] >= '0' && text[i] <= '9' {
			digits++
			continue
		}
		if text[i] == ':' && digits >= 5 {
			return true
		}
		digits = 0
	}
	return false
}

// Secrets scrubs credential values from structured data (JSON-like).
// Handles map[string]string (env vars) and slice of {name, value} objects.
func Secrets(input interface{}) interface{} {
	return redactRecursive(input, 0)
}

func redactRecursive(input interface{}, depth int) interface{} {
	if depth > 12 {
		return input
	}
	switch v := input.(type) {
	case string:
		return SecretsInText(v)
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for k, val := range v {
			if isSecretName(k) {
				if s, ok := val.(string); ok {
					out[k] = Mask(s)
					continue
				}
			}
			out[k] = redactRecursive(val, depth+1)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(v))
		for k, val := range v {
			if isSecretName(k) {
				out[k] = Mask(val)
			} else {
				out[k] = SecretsInText(val)
			}
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			// ACP env entry: {"name": "...", "value": "..."}
			if isEnvEntry(item) {
				entry := item.(map[string]interface{})
				name := entry["name"].(string)
				if isSecretName(name) {
					entry["value"] = Mask(entry["value"].(string))
				} else {
					entry["value"] = SecretsInText(entry["value"].(string))
				}
				out[i] = entry
				continue
			}
			out[i] = redactRecursive(item, depth+1)
		}
		return out
	default:
		return input
	}
}

// isTokenCountKey reports whether a key names usage accounting rather
// than a credential: input_tokens and its kin hold counts, and masking
// them corrupts serialized records without hiding anything.
func isTokenCountKey(name string) bool {
	lower := strings.ToLower(name)
	return lower == "tokens" || strings.HasSuffix(lower, "_tokens") ||
		strings.HasSuffix(lower, "-tokens") || strings.HasSuffix(lower, "_token_count") ||
		strings.HasSuffix(lower, "-token-count")
}

func isSecretName(name string) bool {
	lower := strings.ToLower(name)
	if isTokenCountKey(lower) {
		return false
	}
	secretParts := []string{"token", "secret", "password", "passwd", "apikey", "api_key", "authorization", "auth_token"}
	for _, part := range secretParts {
		if strings.Contains(lower, part) {
			return true
		}
	}
	// "key" as standalone or suffix, but not "public_key"
	if lower == "key" {
		return true
	}
	if strings.HasSuffix(lower, "_key") || strings.HasSuffix(lower, "-key") || strings.HasSuffix(lower, ".key") {
		// Allow public_key / public-key (not sensitive)
		if strings.Contains(lower, "public") {
			return false
		}
		return true
	}
	return false
}

func isEnvEntry(item interface{}) bool {
	m, ok := item.(map[string]interface{})
	if !ok {
		return false
	}
	_, hasName := m["name"]
	_, hasValue := m["value"]
	return hasName && hasValue
}

// Tag builds the redacted log tag for a secret-shaped value: its length and
// a short sha256 prefix, never the value itself. Two equal values get equal
// tags, so a log reader can tell "the same credential twice" from "two
// different credentials" without learning either.
func Tag(value string) string {
	if value == "" {
		return "empty"
	}
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("len=%d sha256=%s", len([]rune(value)), hex.EncodeToString(sum[:4]))
}
