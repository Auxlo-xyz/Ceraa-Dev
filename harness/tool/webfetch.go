package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// twitterProfileTabPattern matches a profile URL carrying a tab the timeline
// endpoint serves.
var twitterProfileTabPattern = regexp.MustCompile(`(?i)^https?://(?:www\.|mobile\.)?(?:x|twitter)\.com/([A-Za-z0-9_]{1,15})/(?:with_replies|media|highlights)/?(?:\?.*)?$`)

// twitterSearchPattern matches an x.com or twitter.com search page with its
// query string.
var twitterSearchPattern = regexp.MustCompile(`(?i)^https?://(?:www\.|mobile\.)?(?:x|twitter)\.com/search\?([^#]*)$`)

// redditThreadPattern matches a reddit thread link in the shapes it arrives
// in; redditThreadID pulls the base36 post id out of it.
var redditThreadPattern = regexp.MustCompile(`(?i)^https?://(?:(?:www|old|new|np|sh)\.)?reddit\.com/(?:(?:r|u|user)/[^/]+/)?comments/([a-z0-9]{4,12})(?:/[^/?#]+)*(?:\.[a-z]+)?/?(?:[?#].*)?$`)
var redditShortPattern = regexp.MustCompile(`(?i)^https?://redd\.it/([a-z0-9]{4,12})/?(?:[?#].*)?$`)
var redditCommentsPattern = regexp.MustCompile(`(?i)^https?://(?:(?:www|old|new|np|sh)\.)?reddit\.com/comments/([a-z0-9]{4,12})/?(?:[?#].*)?$`)

// hnItemPattern matches a Hacker News item link.
var hnItemPattern = regexp.MustCompile(`^https?://news\.ycombinator\.com/item\?id=([0-9]{1,15})$`)

// appstoreAppPattern matches an App Store app link and captures its
// storefront country and numeric id.
var appstoreAppPattern = regexp.MustCompile(`(?i)^https?://(?:apps|itunes)\.apple\.com/([a-z]{2})/app/(?:[^/?#]+/)?id([0-9]+)/?(?:[?#].*)?$`)

// fxAPIPathFor maps an X or Twitter URL onto its FxTwitter API v2 path, or
// returns "" when the URL is not one the API covers.
func fxAPIPathFor(pageURL string) string {
	if m := twitterStatusPattern.FindStringSubmatch(pageURL); m != nil {
		return "/2/status/" + m[1]
	}
	if m := twitterProfileTabPattern.FindStringSubmatch(pageURL); m != nil {
		if fxReservedHandles[strings.ToLower(m[1])] {
			return ""
		}
		return "/2/profile/" + m[1] + "/statuses?count=100"
	}
	if m := twitterSearchPattern.FindStringSubmatch(pageURL); m != nil {
		query, err := url.ParseQuery(m[1])
		if err != nil {
			return ""
		}
		q := query.Get("q")
		if q == "" {
			return ""
		}
		// x.com's f=live tab is Latest; every other tab reads as Top.
		feed := "top"
		if query.Get("f") == "live" {
			feed = "latest"
		}
		return "/2/search?q=" + url.QueryEscape(q) + "&feed=" + feed + "&count=100"
	}
	if m := twitterProfilePattern.FindStringSubmatch(pageURL); m != nil {
		if fxReservedHandles[strings.ToLower(m[1])] {
			return ""
		}
		return "/2/profile/" + m[1]
	}
	return ""
}

// fxTries is how many times a covered URL is tried before standing down:
// FxTwitter intermittently answers 404 for valid posts and pages.
const fxTries = 3

// fetchAPIJSON GETs a JSON endpoint through netguard and returns its body and
// HTTP status (0 when the request itself failed, or the body is not JSON).
func fetchAPIJSON(ctx context.Context, client *http.Client, apiURL string) (string, int) {
	if err := netguard.CheckURL(ctx, apiURL); err != nil {
		return "", 0
	}
	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return "", 0
	}
	req.Header.Set("User-Agent", "ceraa/0.1.0 (+go)")
	req.Header.Set("Accept", "application/json")
	callCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	resp, err := client.Do(req.WithContext(callCtx))
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", resp.StatusCode
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, fxMaxBytes*2))
	if err != nil {
		return "", resp.StatusCode
	}
	if json.Unmarshal(raw, new(json.RawMessage)) != nil {
		return "", resp.StatusCode
	}
	return string(raw), resp.StatusCode
}

// prettyJSON indents a JSON body and caps it for a tool-result block.
func prettyJSON(raw string) string {
	var pretty bytes.Buffer
	if json.Indent(&pretty, []byte(raw), "", "  ") != nil {
		return ""
	}
	out := pretty.String()
	if len(out) > fxMaxBytes {
		out = out[:fxMaxBytes]
	}
	return out
}

// jsonBlock renders one fetched JSON body as a fenced block under a header.
func jsonBlock(header, raw, apiURL string) string {
	body := prettyJSON(raw)
	if body == "" {
		return ""
	}
	return "## " + header + "\n\nFetched from " + apiURL + ":\n\n```json\n" + body + "\n```"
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
	raw, status := "", 0
	for attempt := 0; attempt < fxTries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 300 * time.Millisecond)
		}
		raw, status = fetchAPIJSON(ctx, client, apiURL)
		if raw != "" {
			break
		}
		// A 404 is retried because FxTwitter intermittently answers it for
		// valid posts; other 4xx answers (a rejected query, 401, 403) fail
		// at once. Network failures and 5xx are transient and retried.
		if status != 0 && status != 404 && status < 500 {
			break
		}
	}
	// FxTwitter intermittently 404s valid posts even after retries; X's own
	// syndication endpoint stands in for a single status.
	if raw == "" {
		if m := twitterStatusPattern.FindStringSubmatch(pageURL); m != nil {
			synURL := "https://cdn.syndication.twimg.com/tweet-result?id=" + m[1] + "&token=a"
			if syn, _ := fetchAPIJSON(ctx, client, synURL); syn != "" {
				return jsonBlock("Post data from X's syndication endpoint", syn, synURL)
			}
		}
		return ""
	}
	var envelope struct {
		Code   int             `json:"code"`
		Status json.RawMessage `json:"status"`
		Author json.RawMessage `json:"author"`
		User   json.RawMessage `json:"user"`
	}
	if json.Unmarshal([]byte(raw), &envelope) != nil {
		return ""
	}
	if envelope.Code != 0 && envelope.Code != 200 {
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
		// Search and timeline answers carry results rather than a status,
		// so the whole body stands in for the post.
		doc = json.RawMessage(raw)
	}
	out := prettyJSON(string(doc))
	if out == "" {
		return ""
	}
	return "## Post data from the FxTwitter API\n\nThis is the structured data straight from the FxTwitter API (fixupx), which reads X without an account; post objects follow its /2/openapi.json schema (SocialThread: code, status, thread, author). Fetched from " + apiURL + ":\n\n```json\n" + out + "\n```"
}

// arcticShiftBase is the public Arctic Shift Reddit archive API. It serves
// thread data as plain JSON with no key, so reddit.com's bot blocking never
// reaches the reader.
const arcticShiftBase = "https://arctic-shift.photon-reddit.com/api"

// arcticShiftTreeLimit caps the comment tree fetched for one thread.
const arcticShiftTreeLimit = 200

// redditThreadID returns the base36 post id a reddit thread link points at,
// or "" when the link is not one.
func redditThreadID(pageURL string) string {
	for _, re := range []*regexp.Regexp{redditThreadPattern, redditShortPattern, redditCommentsPattern} {
		if m := re.FindStringSubmatch(pageURL); m != nil {
			return strings.ToLower(m[1])
		}
	}
	return ""
}

// fetchArcticShift returns one block carrying a thread's post row and comment
// tree from the Arctic Shift archive, or "" when the archive has neither.
func fetchArcticShift(ctx context.Context, client *http.Client, postID string) string {
	postURL := arcticShiftBase + "/posts/ids?ids=" + url.QueryEscape(postID)
	raw, _ := fetchAPIJSON(ctx, client, postURL)
	if raw == "" {
		return ""
	}
	out := jsonBlock("Post data from the Arctic Shift Reddit archive (reddit.com blocks non-browser clients)", raw, postURL)
	commentsURL := arcticShiftBase + "/comments/tree?link_id=" + url.QueryEscape(postID) + "&limit=" + fmt.Sprint(arcticShiftTreeLimit)
	if comments, _ := fetchAPIJSON(ctx, client, commentsURL); comments != "" {
		if body := prettyJSON(comments); body != "" {
			out += "\n\nComment tree, fetched from " + commentsURL + ":\n\n```json\n" + body + "\n```"
		}
	}
	return out
}

// fetchJSONBlock fetches one keyless JSON endpoint and renders it as a block,
// or "" when the fetch fails.
func fetchJSONBlock(ctx context.Context, client *http.Client, apiURL, header string) string {
	raw, _ := fetchAPIJSON(ctx, client, apiURL)
	if raw == "" {
		return ""
	}
	return jsonBlock(header, raw, apiURL)
}

// fetchAuxiliary returns the keyless data block a page URL maps onto:
// FxTwitter for X and Twitter links, the Arctic Shift archive for reddit
// threads, the Algolia API for Hacker News items, the iTunes lookup API for
// App Store apps. "" when the URL matches none or every fetch fails. Best
// effort by design: the page fetch itself still stands on its own.
// youtubeVideoPattern matches a YouTube watch, shorts, live or youtu.be link
// and captures the video id.
var youtubeVideoPattern = regexp.MustCompile(`(?i)^https?://(?:www\.|m\.)?(?:youtube\.com/(?:watch\?(?:.*&)?v=|shorts/|embed/|live/)|youtu\.be/)([A-Za-z0-9_-]{6,})`)

// fetchYouTubeTranscript reads a video's captions through the player API. The
// watch page no longer carries captionTracks for anonymous fetches (bot checks),
// so the Innertube player endpoint is called directly with the ANDROID client,
// which answers without a challenge. The caption baseUrl is pre-signed; asking
// it for json3 gives timed segments that are joined into plain text. A
// PO-token-protected track answers 200 with an empty body, which is reported
// rather than passed off as a transcript.
func fetchYouTubeTranscript(ctx context.Context, client *http.Client, videoID string) string {
	body, err := json.Marshal(map[string]any{
		"context": map[string]any{"client": map[string]any{
			"clientName":    "ANDROID",
			"clientVersion": "20.10.38",
		}},
		"videoId": videoID,
	})
	if err != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://www.youtube.com/youtubei/v1/player?prettyPrint=false", bytes.NewReader(body))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "com.google.android.youtube/20.10.38 (Linux; U; Android 31) gzip")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytesFetch))
	if err != nil || resp.StatusCode >= 400 {
		return ""
	}
	var player struct {
		VideoDetails struct {
			Title  string `json:"title"`
			Author string `json:"author"`
		} `json:"videoDetails"`
		Captions struct {
			Tracklist struct {
				Tracks []struct {
					BaseURL      string `json:"baseUrl"`
					LanguageCode string `json:"languageCode"`
					Kind         string `json:"kind"`
				} `json:"captionTracks"`
			} `json:"playerCaptionsTracklistRenderer"`
		} `json:"captions"`
	}
	if err := json.Unmarshal(raw, &player); err != nil {
		return ""
	}
	tracks := player.Captions.Tracklist.Tracks
	if len(tracks) == 0 {
		return ""
	}
	pick := tracks[0]
	for _, t := range tracks {
		if t.LanguageCode == "en" && t.Kind != "asr" {
			pick = t
			break
		}
		if pick.Kind == "asr" && t.LanguageCode == "en" {
			pick = t
		}
	}
	sep := "?"
	if strings.Contains(pick.BaseURL, "?") {
		sep = "&"
	}
	capReq, err := http.NewRequestWithContext(ctx, "GET", pick.BaseURL+sep+"fmt=json3", nil)
	if err != nil {
		return ""
	}
	capReq.Header.Set("User-Agent", "com.google.android.youtube/20.10.38 (Linux; U; Android 31) gzip")
	capResp, err := client.Do(capReq)
	if err != nil {
		return ""
	}
	defer capResp.Body.Close()
	caps, _ := io.ReadAll(io.LimitReader(capResp.Body, maxResponseBytesFetch))
	var payload struct {
		Events []struct {
			Segs []struct {
				UTF8 string `json:"utf8"`
			} `json:"segs"`
		} `json:"events"`
	}
	_ = json.Unmarshal(caps, &payload)
	var text strings.Builder
	for _, e := range payload.Events {
		for _, s := range e.Segs {
			text.WriteString(s.UTF8)
		}
		text.WriteString(" ")
	}
	transcript := strings.Join(strings.Fields(text.String()), " ")
	head := fmt.Sprintf("YouTube transcript for %q", player.VideoDetails.Title)
	if player.VideoDetails.Author != "" {
		head += " by " + player.VideoDetails.Author
	}
	head += fmt.Sprintf(" (video %s, language %s", videoID, pick.LanguageCode)
	if pick.Kind == "asr" {
		head += ", auto-generated"
	}
	head += "):\n\n"
	if transcript == "" {
		return head + "the caption track returned no text: it is likely PO-token protected or rate limited. Try again later."
	}
	return head + transcript
}

func fetchAuxiliary(ctx context.Context, client *http.Client, pageURL string) string {
	if fx := fetchFxTwitter(ctx, client, pageURL); fx != "" {
		return fx
	}
	if id := redditThreadID(pageURL); id != "" {
		return fetchArcticShift(ctx, client, id)
	}
	if m := hnItemPattern.FindStringSubmatch(pageURL); m != nil {
		return fetchJSONBlock(ctx, client, "https://hn.algolia.com/api/v1/items/"+m[1], "Thread data from the Algolia HN API")
	}
	if m := appstoreAppPattern.FindStringSubmatch(pageURL); m != nil {
		return fetchJSONBlock(ctx, client, "https://itunes.apple.com/lookup?id="+m[2]+"&country="+strings.ToLower(m[1]), "App data from the iTunes lookup API")
	}
	return ""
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
	return "Fetch an HTTP(S) URL and return text, markdown (default) or html. A recently fetched URL returns a cached note unless refresh is set. Keyless sources: X post, profile, profile tabs and search URLs (f=live means Latest) via the FxTwitter API, with X syndication as fallback; reddit thread links via the Arctic Shift archive; news.ycombinator.com/item links via Algolia HN; apps.apple.com app links via iTunes lookup. To search, fetch: api.fxtwitter.com/2/search?q=...&feed=latest|top&count=100, hn.algolia.com/api/v1/search?query=...&tags=story, itunes.apple.com/search?term=...&entity=software."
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

	// A YouTube link goes through the player API: the watch page is a JS shell
	// and its captions are not in the HTML for anonymous fetches.
	if m := youtubeVideoPattern.FindStringSubmatch(url); m != nil {
		if out := fetchYouTubeTranscript(ctx, client, m[1]); out != "" {
			return out, nil
		}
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
		// X and Twitter block anonymous page fetches outright, reddit blocks
		// every non-browser client, and apps.apple.com pages are empty JS
		// shells, while the keyless APIs still answer for the same link, so
		// it falls back to those before giving up.
		if aux := fetchAuxiliary(ctx, client, url); aux != "" {
			return fmt.Sprintf("The page itself did not load (HTTP %d).\n\n%s", resp.StatusCode, aux), nil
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
	// An X or App Store page fetches to an empty JS shell, a reddit thread
	// page hides its comments behind scripts, and an HN thread reads better
	// structured: the URL's keyless data block is appended so the reader
	// sees both.
	if aux := fetchAuxiliary(ctx, client, url); aux != "" {
		out += "\n\n---\n\n" + aux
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
