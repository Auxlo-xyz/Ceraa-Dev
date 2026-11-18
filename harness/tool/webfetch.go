package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"ceraa/harness/netguard"
	"ceraa/harness/operation"
)

const (
	maxResponseBytesFetch = 5 * 1024 * 1024
	defaultTimeoutSecs    = 30
	maxTimeoutSecs        = 120
)

// fxAPIBase is the FxTwitter API host. It reads posts and profiles from X
// without an account and answers plain JSON shaped like the /2/openapi.json
// schema (SocialThread: code, status, thread, author).
const fxAPIBase = "https://api.fxtwitter.com"

// fxMaxBytes caps the appended data block, so one oversized post cannot
// swallow the whole tool result.
const fxMaxBytes = 16 << 10

// twitterStatusPattern matches an X or Twitter post URL in every shape a
// link comes in, and captures the status id.
var twitterStatusPattern = regexp.MustCompile(`(?i)^https?://(?:www\.|mobile\.)?(?:x|twitter)\.com/(?:[^/]+|i/web)/status(?:es)?/([0-9]+)(?:[/?#].*)?$`)

// twitterProfilePattern matches a bare profile URL. Whether the handle is a
// real account is left to the API; reserved in-app paths are refused here.
var twitterProfilePattern = regexp.MustCompile(`(?i)^https?://(?:www\.|mobile\.)?(?:x|twitter)\.com/([A-Za-z0-9_]{1,15})/?(?:\?.*)?$`)

// fxReservedHandles are the in-app paths a bare x.com/<word> link can point
// at instead of a profile.
var fxReservedHandles = map[string]bool{
	"home": true, "i": true, "search": true, "settings": true,
	"notifications": true, "messages": true, "compose": true,
	"explore": true, "intent": true, "bookmarks": true,
	"hashtag": true, "jobs": true, "personalization": true,
}

// fxAPIPathFor maps an X or Twitter URL onto its FxTwitter API v2 path, or
// returns "" when the URL is not one the API covers.
func fxAPIPathFor(pageURL string) string {
	if m := twitterStatusPattern.FindStringSubmatch(pageURL); m != nil {
		return "/2/status/" + m[1]
	}
	if m := twitterProfilePattern.FindStringSubmatch(pageURL); m != nil {
		if fxReservedHandles[strings.ToLower(m[1])] {
			return ""
		}
		return "/2/profile/" + m[1]
	}
	return ""
}

// fetchFxTwitter returns a formatted FxTwitter data block for an X or Twitter
// URL, or "" when the URL is not one the API covers or the API call fails.
// Best effort by design: the page fetch itself still stands on its own.
func fetchFxTwitter(ctx context.Context, client *http.Client, pageURL string) string {
	apiPath := fxAPIPathFor(pageURL)
	if apiPath == "" {
		return ""
	}
	apiURL := fxAPIBase + apiPath
	if err := netguard.CheckURL(ctx, apiURL); err != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "ceraa/0.1.0 (+go)")
	req.Header.Set("Accept", "application/json")
	callCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	resp, err := client.Do(req.WithContext(callCtx))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, fxMaxBytes*2))
	if err != nil {
		return ""
	}
	var envelope struct {
		Code   int             `json:"code"`
		Status json.RawMessage `json:"status"`
		Author json.RawMessage `json:"author"`
		User   json.RawMessage `json:"user"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Code != 200 {
		return ""
	}
	doc := envelope.Status
	if len(doc) == 0 {
		doc = envelope.Author
	}
	if len(doc) == 0 {
		doc = envelope.User
	}
	if len(doc) == 0 {
		return ""
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, doc, "", "  ") != nil {
		return ""
	}
	out := pretty.String()
	if len(out) > fxMaxBytes {
		out = out[:fxMaxBytes]
	}
	return "## Post data from the FxTwitter API\n\nThis is the post's structured data straight from the FxTwitter API (fixupx), which reads X without an account and serves the /2/openapi.json schema (SocialThread: code, status, thread, author). Fetched from " + apiURL + ":\n\n```json\n" + out + "\n```"
}

// WebFetchTool fetches content from HTTP/HTTPS URLs and returns text or markdown.
type WebFetchTool struct {
	// scope is the session this instance last served; it keys the page cache
	// so one session's repeat fetch can never claim another session's fetch.
	// Guarded, because the runner sets it while calls may be in flight.
	mu    sync.Mutex
	scope string
}

// SetSessionScope tells the tool which session its calls belong to. Tools are
// constructed without one and the runner knows it, so the runner hands it
// over on the way to its first dispatch.
func (w *WebFetchTool) SetSessionScope(sessionID string) {
	w.mu.Lock()
	w.scope = sessionID
	w.mu.Unlock()
}

func (w *WebFetchTool) currentScope() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.scope
}

func (w *WebFetchTool) Name() string { return "webfetch" }
func (w *WebFetchTool) Description() string {
	return "Fetch content from an HTTP or HTTPS URL and return it as text or markdown. Markdown is the default. A URL fetched recently in this session returns a short cached note unless refresh is set."
}

func (w *WebFetchTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":     map[string]any{"type": "string", "description": "The HTTP or HTTPS URL to fetch content from"},
			"format":  map[string]any{"type": "string", "enum": []string{"text", "markdown", "html"}, "description": "Output format; defaults to markdown."},
			"timeout": map[string]any{"type": "integer", "description": fmt.Sprintf("Optional timeout in seconds (maximum: %d)", maxTimeoutSecs)},
			"refresh": map[string]any{"type": "boolean", "description": "Set true to bypass the session page cache and fetch a fresh copy"},
		},
		"required": []string{"url"},
	}
}

func (w *WebFetchTool) Translate(args map[string]any) (operation.Spec, error) {
	url, ok := args["url"].(string)
	if !ok || url == "" {
		return operation.Spec{}, fmt.Errorf("url is required")
	}
	format := "markdown"
	if f, ok := args["format"].(string); ok && f != "" {
		format = f
	}
	timeout := defaultTimeoutSecs
	if t, ok := args["timeout"].(float64); ok && t > 0 && t <= maxTimeoutSecs {
		timeout = int(t)
	}
	refresh := false
	if r, ok := args["refresh"].(bool); ok {
		refresh = r
	}
	return operation.Spec{Type: "webfetch", Args: map[string]any{
		"url":     url,
		"format":  format,
		"timeout": timeout,
		"refresh": refresh,
	}}, nil
}

func (w *WebFetchTool) TranslateResult(op operation.Operation) string {
	return op.Output
}

func (w *WebFetchTool) Run(spec operation.Spec) (string, error) {
	return w.RunContext(context.Background(), spec)
}

func (w *WebFetchTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	url, _ := spec.Args["url"].(string)
	format, _ := spec.Args["format"].(string)
	timeout, _ := spec.Args["timeout"].(int)
	refresh, _ := spec.Args["refresh"].(bool)

	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return "", fmt.Errorf("URL must use http:// or https://")
	}
	// A page fetched recently in this session returns a note instead of the
	// page again. One measured session fetched the same page four times across
	// runs, each fetch paying full bytes for text the model already had; the
	// cache key carries the session, so the note is only ever about a fetch
	// this session's model actually made, and refresh bypasses it outright.
	if !refresh && url != "" {
		if stub, ok := fetchCacheLookup(w.currentScope(), url); ok {
			return stub, nil
		}
	}
	// Refused here so the model gets a message naming the address rather than a
	// connection error. netguard.Transport enforces it again at connect time,
	// because a name can answer differently between this check and the dial.
	if err := netguard.CheckURL(ctx, url); err != nil {
		return "", err
	}

	client := &http.Client{
		Timeout:   time.Duration(timeout) * time.Second,
		Transport: netguard.Transport(),
	}

	// First attempt: browser user agent
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	switch format {
	case "markdown":
		req.Header.Set("Accept", "text/markdown;q=1.0, text/x-markdown;q=0.9, text/plain;q=0.8, text/html;q=0.7, */*;q=0.1")
	case "text":
		req.Header.Set("Accept", "text/plain;q=1.0, text/markdown;q=0.9, text/html;q=0.8, */*;q=0.1")
	case "html":
		req.Header.Set("Accept", "text/html;q=1.0, application/xhtml+xml;q=0.9, text/plain;q=0.8, */*;q=0.1")
	default:
		req.Header.Set("Accept", "text/markdown;q=1.0, */*;q=0.1")
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// Cloudflare challenge fallback: retry with ceraa user agent
	if resp.StatusCode == 403 && resp.Header.Get("cf-mitigated") == "challenge" {
		req.Header.Set("User-Agent", "ceraa/0.1.0 (+go)")
		resp, err = client.Do(req)
		if err != nil {
			return "", fmt.Errorf("fallback request failed: %w", err)
		}
		defer resp.Body.Close()
	}

	if resp.StatusCode >= 400 {
		// X and Twitter block anonymous page fetches outright, while the
		// FxTwitter API still answers for the same link, so a status or
		// profile URL falls back to it before giving up.
		if fx := fetchFxTwitter(ctx, client, url); fx != "" {
			return fmt.Sprintf("The page itself did not load (HTTP %d).\n\n%s", resp.StatusCode, fx), nil
		}
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytesFetch))
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}

	contentType := resp.Header.Get("Content-Type")
	mime := getMime(contentType)

	if strings.HasPrefix(mime, "image/") && mime != "image/svg+xml" {
		return "", fmt.Errorf("unsupported image content type: %s", mime)
	}
	if !isTextualMime(mime) {
		return "", fmt.Errorf("unsupported content type: %s", mime)
	}

	content := string(body)
	out, err := convert(content, url, contentType, format)
	if err != nil {
		return "", err
	}
	// An X or Twitter page fetches to an empty JS shell; the post's real data
	// comes from the FxTwitter API instead, appended so the reader sees both.
	if fx := fetchFxTwitter(ctx, client, url); fx != "" {
		out += "\n\n---\n\n" + fx
	}
	fetchCacheStore(w.currentScope(), url, out)
	return out, nil
}

const (
	// fetchCacheTTL bounds how long a served page stands in for a refetch.
	// The stub carries the copy's age, so a model that needs fresher content
	// knows the cached note is about old bytes and can pass refresh.
	fetchCacheTTL = 30 * time.Minute
	// fetchCacheMaxURLs caps the urls one session's cache remembers. Overflow
	// drops the whole map rather than half-keeping it: losing dedup for a
	// while is cheap, serving a stale page would not be.
	fetchCacheMaxURLs = 512
)

type fetchCacheEntry struct {
	output    string
	fetchedAt time.Time
}

// fetchCache is package-level because tool registries are rebuilt more often
// than sessions change: a fresh registry per run would drop a tool-attached
// cache exactly between the runs whose repeat fetches it exists to absorb.
var fetchCache = struct {
	sync.Mutex
	byScope map[string]map[string]fetchCacheEntry
}{byScope: make(map[string]map[string]fetchCacheEntry)}

func fetchCacheLookup(scope, pageURL string) (string, bool) {
	fetchCache.Lock()
	defer fetchCache.Unlock()
	entry, ok := fetchCache.byScope[scope][pageURL]
	if !ok || time.Since(entry.fetchedAt) > fetchCacheTTL {
		return "", false
	}
	age := time.Since(entry.fetchedAt).Round(time.Second)
	return fmt.Sprintf("cached: %s was fetched %s ago in this session (%d chars); no refetch. Pass \"refresh\": true to fetch a fresh copy.", pageURL, age, len(entry.output)), true
}

func fetchCacheStore(scope, pageURL, output string) {
	if output == "" {
		return
	}
	fetchCache.Lock()
	defer fetchCache.Unlock()
	byURL := fetchCache.byScope[scope]
	if byURL == nil {
		if len(fetchCache.byScope) >= fetchCacheMaxURLs {
			fetchCache.byScope = make(map[string]map[string]fetchCacheEntry)
		}
		byURL = make(map[string]fetchCacheEntry)
		fetchCache.byScope[scope] = byURL
	}
	if len(byURL) >= fetchCacheMaxURLs {
		byURL = make(map[string]fetchCacheEntry)
		fetchCache.byScope[scope] = byURL
	}
	byURL[pageURL] = fetchCacheEntry{output: output, fetchedAt: time.Now()}
}

// looksLikeHTML reports whether a body is HTML whatever its content-type
// header says. Servers that omit or mislabel the header are common enough,
// and one mislabeled page once passed through unconverted at 177 kb of raw
// markup into a session's context. The body outranks the header: converting
// an HTML-looking body can only shrink it.
func looksLikeHTML(content string) bool {
	trimmed := strings.TrimLeft(content, "\ufeff \t\r\n")
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html")
}

func getMime(ct string) string {
	if idx := strings.Index(ct, ";"); idx >= 0 {
		ct = ct[:idx]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func isTextualMime(mime string) bool {
	if mime == "" {
		return true
	}
	return strings.HasPrefix(mime, "text/") ||
		mime == "application/json" ||
		strings.HasSuffix(mime, "+json") ||
		mime == "application/xml" ||
		strings.HasSuffix(mime, "+xml") ||
		mime == "application/javascript" ||
		mime == "application/x-javascript"
}

// convert turns an HTML body into the requested shape. The old version mapped
// both text and markdown to the same tag stripper, so the schema's promise of
// markdown was never kept; markdown now means headings, lists, links and fenced
// code, and text means the same flow with the syntax removed.
func convert(content, pageURL, contentType, format string) (string, error) {
	mime := getMime(contentType)
	if !strings.Contains(mime, "text/html") && !strings.Contains(mime, "xhtml") && !looksLikeHTML(content) {
		return content, nil
	}
	switch format {
	case "html":
		return content, nil
	case "text":
		return renderHTML(content, pageURL, true), nil
	default:
		return renderHTML(content, pageURL, false), nil
	}
}
