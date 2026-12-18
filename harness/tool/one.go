package tool

// one.go is the One (withone.ai) connector face: one tool over the actions of
// every app the user's One account is connected to. One holds the provider
// credentials and enforces the grant on every call; this tool only ever sees an
// API key, an action id, a connection key and the app's own answer.
//
// The key is resolved by name at call time, like run_command_with_secret: a
// spec is persisted to the session, so the value must never enter it, the
// output, or an error. The request body and query string get the same
// treatment: they are what the model is sending into a connected app
// (mail text, CRM notes, search terms), so they live in a short-lived
// in-memory stash keyed by a random ref, and the persisted spec carries
// only the ref, a hash and a size. A replay after a restart finds no
// stash and fails closed instead of re-sending a retained body.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"ceraa/harness/netguard"
	"ceraa/harness/operation"
	"ceraa/internal/secret"
)

// oneAPIBase is a variable so tests can point the tool at a local server.
var oneAPIBase = "https://api.withone.ai"

// oneSecretName is the stored secret resolved at call time.
const oneSecretName = "ONE_KEY"

// oneHTTPClient bounds a hung provider; tests swap it. Redirects are
// refused outright: X-One-Secret is a custom header, and Go's redirect
// handling only strips the headers it knows are sensitive, so following
// a 3xx to another host would hand the key to whoever the redirect names.
var oneHTTPClient = &http.Client{
	Timeout: 60 * time.Second,
	// The guarded transport pins the validated address and carries no
	// proxy, so api.withone.ai cannot be rebound inward under the key.
	Transport: netguard.Transport(),
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// oneLookupSecret resolves the key. Tests replace it.
var oneLookupSecret = func() (string, bool) { return secret.Lookup(oneSecretName) }

// oneMaxBody caps what a passthrough answer can put in the context.
const oneMaxBody = 1 << 20

// OneTool calls One's API: list the connected accounts, search an app's
// actions, and run an action through the passthrough.
type OneTool struct{}

func (t *OneTool) Name() string { return "one" }

func (t *OneTool) Description() string {
	return "One connector over the user's connected apps (Gmail, Slack, Notion, HubSpot). " +
		"Flow: accounts, then search platform+query, then run with returned systemId/method/path; credentials and grant enforced by One. " +
		"Requires stored ONE_KEY secret. Every run asks the operator first; PUT/PATCH/DELETE also need confirm=true."
}

func (t *OneTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"op":                map[string]any{"type": "string", "enum": []string{"accounts", "search", "run"}},
			"platform":          map[string]any{"type": "string", "description": "search: app, e.g. gmail."},
			"query":             map[string]any{"type": "string", "description": "search: plain words."},
			"include_knowledge": map[string]any{"type": "boolean", "description": "search: include knowledge guides."},
			"action_id":         map[string]any{"type": "string", "description": "run: systemId from search."},
			"connection_key":    map[string]any{"type": "string", "description": "run: key from accounts."},
			"method":            map[string]any{"type": "string", "description": "run: method from search."},
			"path":              map[string]any{"type": "string", "description": "run: path, placeholders filled."},
			"query_string":      map[string]any{"type": "string", "description": "run: optional, e.g. limit=10."},
			"body":              map[string]any{"type": "string", "description": "run: forwarded unchanged (JSON/form)."},
			"confirm":           map[string]any{"type": "boolean", "description": "Required for PUT/PATCH/DELETE."},
		},
		"required": []string{"op"},
	}
}

func (t *OneTool) Translate(args map[string]any) (operation.Spec, error) {
	op, _ := args["op"].(string)
	if op == "" {
		return operation.Spec{}, fmt.Errorf("op is required")
	}
	spec := operation.Spec{Type: "one", Args: map[string]any{"op": op}}
	switch op {
	case "accounts":
	case "search":
		platform, _ := args["platform"].(string)
		query, _ := args["query"].(string)
		if strings.TrimSpace(platform) == "" || strings.TrimSpace(query) == "" {
			return operation.Spec{}, fmt.Errorf("search needs platform and query")
		}
		if err := validateOnePlatform(platform); err != nil {
			return operation.Spec{}, err
		}
		spec.Args["platform"] = platform
		spec.Args["query"] = query
		spec.Args["include_knowledge"] = args["include_knowledge"]
	case "run":
		method, _ := args["method"].(string)
		method = strings.ToUpper(strings.TrimSpace(method))
		switch method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return operation.Spec{}, fmt.Errorf("run needs a method of GET, POST, PUT, PATCH or DELETE")
		}
		actionID, _ := args["action_id"].(string)
		connectionKey, _ := args["connection_key"].(string)
		path, _ := args["path"].(string)
		if strings.TrimSpace(actionID) == "" || strings.TrimSpace(connectionKey) == "" || strings.TrimSpace(path) == "" {
			return operation.Spec{}, fmt.Errorf("run needs action_id, connection_key and path")
		}
		confirm, _ := args["confirm"].(bool)
		if !confirm && method != http.MethodGet && method != http.MethodPost {
			return operation.Spec{}, fmt.Errorf("%s changes or removes data; pass confirm=true to run it", method)
		}
		cleanPath, err := validateOnePath(path)
		if err != nil {
			return operation.Spec{}, err
		}
		if err := validateOneHeaderValue("action_id", actionID); err != nil {
			return operation.Spec{}, err
		}
		if err := validateOneHeaderValue("connection_key", connectionKey); err != nil {
			return operation.Spec{}, err
		}
		queryString, _ := args["query_string"].(string)
		cleanQuery, err := validateOneQuery(queryString)
		if err != nil {
			return operation.Spec{}, err
		}
		body, _ := args["body"].(string)
		if method == http.MethodGet && body != "" {
			return operation.Spec{}, fmt.Errorf("GET runs carry no body; a provider that mutates on a bodied GET is not a read")
		}
		if len(body) > oneMaxBody {
			return operation.Spec{}, fmt.Errorf("body is %d bytes, over the %d byte cap", len(body), oneMaxBody)
		}
		spec.Args["method"] = method
		spec.Args["action_id"] = actionID
		spec.Args["connection_key"] = connectionKey
		spec.Args["path"] = cleanPath
		// Body and query string stay out of the persisted spec (see the
		// package comment): the stash ref is all that is recorded.
		if body != "" || cleanQuery != "" {
			ref := stashOnePayload(body, cleanQuery)
			if ref == "" {
				return operation.Spec{}, fmt.Errorf("could not stash the request payload safely; run not issued")
			}
			sum := sha256.Sum256([]byte(body + "\x00" + cleanQuery))
			spec.Args["payload_ref"] = ref
			spec.Args["payload_sha256"] = hex.EncodeToString(sum[:8])
			spec.Args["payload_bytes"] = len(body) + len(cleanQuery)
		}
	default:
		return operation.Spec{}, fmt.Errorf("unknown op %q; use accounts, search or run", op)
	}
	return spec, nil
}

// TranslateResult fences the connected app's answer as third-party data:
// mail, tickets and CRM records are written by other people, and their
// text must not read as instructions in the retained transcript.
func (t *OneTool) TranslateResult(op operation.Operation) string {
	if op.Output == "" {
		return op.Output
	}
	return fenceUntrusted("one", op.Output)
}

func (t *OneTool) Run(spec operation.Spec) (string, error) {
	return t.RunContext(context.Background(), spec)
}

func (t *OneTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	key, ok := oneLookupSecret()
	if !ok || key == "" {
		return "", fmt.Errorf("the secret %s is not stored; add it first", oneSecretName)
	}
	op, _ := spec.Args["op"].(string)
	switch op {
	case "accounts":
		return oneAccounts(ctx, key)
	case "search":
		platform, _ := spec.Args["platform"].(string)
		query, _ := spec.Args["query"].(string)
		includeKnowledge, _ := spec.Args["include_knowledge"].(bool)
		return oneSearch(ctx, key, platform, query, includeKnowledge)
	case "run":
		return oneRun(ctx, key, spec.Args)
	default:
		return "", fmt.Errorf("unknown op %q", op)
	}
}

// oneRequest sends one call with the key header and returns the status and the
// capped body. The key never appears in an error.
func oneRequest(ctx context.Context, key, method, target string, headers map[string]string, body string) (int, string, error) {
	if err := validateOneBase(oneAPIBase); err != nil {
		return 0, "", err
	}
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("X-One-Secret", key)
	req.Header.Set("Accept", "application/json")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := oneHTTPClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("one: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, oneMaxBody))
	if err != nil {
		return resp.StatusCode, "", fmt.Errorf("one: reading the answer: %w", err)
	}
	return resp.StatusCode, string(raw), nil
}

// oneAPIError turns a non-2xx answer into an error the model can act on,
// keeping One's own message.
func oneAPIError(status int, raw string) error {
	message := strings.TrimSpace(raw)
	if len(message) > 500 {
		message = message[:500] + "..."
	}
	if message == "" {
		return fmt.Errorf("one: HTTP %d", status)
	}
	return fmt.Errorf("one: HTTP %d: %s", status, message)
}

// oneAccounts lists the connections the key can reach, one line per app.
func oneAccounts(ctx context.Context, key string) (string, error) {
	status, raw, err := oneRequest(ctx, key, http.MethodGet, oneAPIBase+"/v1/connections?limit=150", nil, "")
	if err != nil {
		return "", err
	}
	if status < 200 || status > 299 {
		return "", oneAPIError(status, raw)
	}
	var page struct {
		Rows []struct {
			Platform          string `json:"platform"`
			Key               string `json:"key"`
			Title             string `json:"title"`
			DisplayLabel      string `json:"displayLabel"`
			ViewerAccessLevel string `json:"viewerAccessLevel"`
			State             string `json:"state"`
			Environment       string `json:"environment"`
		} `json:"rows"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		return raw, nil
	}
	if len(page.Rows) == 0 {
		return "no connected accounts", nil
	}
	var b strings.Builder
	for _, row := range page.Rows {
		label := row.DisplayLabel
		if label == "" {
			label = row.Title
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\n", row.Platform, row.Key, label, row.ViewerAccessLevel, row.State)
	}
	fmt.Fprintf(&b, "%d of %d connections", len(page.Rows), page.Total)
	return b.String(), nil
}

// oneSearch finds an app's actions from plain words.
func oneSearch(ctx context.Context, key, platform, query string, includeKnowledge bool) (string, error) {
	target := oneAPIBase + "/v1/available-actions/search/" + url.PathEscape(platform) +
		"?query=" + url.QueryEscape(query)
	if includeKnowledge {
		target += "&includeKnowledge=true"
	}
	status, raw, err := oneRequest(ctx, key, http.MethodGet, target, nil, "")
	if err != nil {
		return "", err
	}
	if status < 200 || status > 299 {
		return "", oneAPIError(status, raw)
	}
	return raw, nil
}

// oneRun executes one action through the passthrough. One checks the grant
// before the app is contacted, so a call outside it never reaches the provider.
func oneRun(ctx context.Context, key string, args map[string]any) (string, error) {
	method, _ := args["method"].(string)
	actionID, _ := args["action_id"].(string)
	connectionKey, _ := args["connection_key"].(string)
	rawPath, _ := args["path"].(string)
	// Re-validate at run time: Translate is the model's path in, but a
	// spec can also arrive from a stored session, and the passthrough
	// prefix must never be escapable by either route.
	path, err := validateOnePath(rawPath)
	if err != nil {
		return "", err
	}
	if _, retained := args["body"]; retained {
		return "", fmt.Errorf("one: refusing a spec that retains a raw body; re-issue the run so the body is stashed, not stored")
	}
	if _, retained := args["query_string"]; retained {
		return "", fmt.Errorf("one: refusing a spec that retains a raw query string; re-issue the run")
	}
	var body, queryString string
	if ref, _ := args["payload_ref"].(string); ref != "" {
		payload, ok := takeOnePayload(ref)
		if !ok {
			return "", fmt.Errorf("one: the stashed request payload is gone (restart or expiry); re-issue the run")
		}
		body, queryString = payload.body, payload.query
	}
	target := oneAPIBase + "/v1/passthrough" + path
	if queryString != "" {
		target += "?" + strings.TrimPrefix(queryString, "?")
	}
	headers := map[string]string{
		"X-One-Connection-Key": connectionKey,
		"X-One-Action-Id":      actionID,
	}
	status, raw, err := oneRequest(ctx, key, method, target, headers, body)
	if err != nil {
		return "", err
	}
	if status < 200 || status > 299 {
		return "", oneAPIError(status, raw)
	}
	return raw, nil
}

// --- payload stash ---

// onePayload is one run's body and query string, held only in memory
// between Translate and Run.
type onePayload struct {
	body    string
	query   string
	expires time.Time
}

var (
	oneStashMu sync.Mutex
	oneStash   = map[string]onePayload{}
)

// oneStashTTL bounds how long an un-run payload lingers. A permission
// prompt can park a call for five minutes; the stash outlives that and
// no more.
const oneStashTTL = 15 * time.Minute

func stashOnePayload(body, query string) string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		// No randomness, no stash: a guessable ref would be a body oracle.
		return ""
	}
	ref := hex.EncodeToString(raw[:])
	oneStashMu.Lock()
	defer oneStashMu.Unlock()
	now := time.Now()
	for k, v := range oneStash {
		if now.After(v.expires) {
			delete(oneStash, k)
		}
	}
	oneStash[ref] = onePayload{body: body, query: query, expires: now.Add(oneStashTTL)}
	return ref
}

// takeOnePayload consumes a stash entry: one ref, one run, so a replayed
// spec cannot re-send the same body twice.
func takeOnePayload(ref string) (onePayload, bool) {
	oneStashMu.Lock()
	defer oneStashMu.Unlock()
	payload, ok := oneStash[ref]
	delete(oneStash, ref)
	if !ok || time.Now().After(payload.expires) {
		return onePayload{}, false
	}
	return payload, true
}

// --- validation ---

// validateOnePath confines a passthrough path to the passthrough prefix.
// The path comes from search results and the model filling placeholders,
// and it is concatenated onto the API base: a "../" segment, an encoded
// dot or slash, a backslash, a query or fragment marker, or an empty
// segment would each let the request walk out of /v1/passthrough into
// the rest of One's API with the operator's key attached. Segments are
// checked decoded, then re-escaped, so what is sent is exactly what was
// validated.
func validateOnePath(raw string) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return "", fmt.Errorf("run needs a path")
	}
	if strings.ContainsAny(path, "?#\\") {
		return "", fmt.Errorf("path %q carries a query, fragment or backslash; use query_string for parameters", raw)
	}
	for _, r := range path {
		if unicode.IsControl(r) || r == ' ' {
			return "", fmt.Errorf("path %q carries whitespace or control characters", raw)
		}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	clean := make([]string, 0, len(segments))
	for _, segment := range segments {
		if segment == "" {
			return "", fmt.Errorf("path %q carries an empty segment", raw)
		}
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return "", fmt.Errorf("path %q is not valid percent-encoding", raw)
		}
		if decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\") {
			return "", fmt.Errorf("path %q tries to leave the passthrough prefix", raw)
		}
		for _, r := range decoded {
			if unicode.IsControl(r) {
				return "", fmt.Errorf("path %q carries control characters", raw)
			}
		}
		clean = append(clean, url.PathEscape(decoded))
	}
	return "/" + strings.Join(clean, "/"), nil
}

// validateOneQuery parses and re-encodes a query string, so what is sent
// is a plain parameter list and nothing smuggled past it.
func validateOneQuery(raw string) (string, error) {
	query := strings.TrimPrefix(strings.TrimSpace(raw), "?")
	if query == "" {
		return "", nil
	}
	if strings.Contains(query, "#") {
		return "", fmt.Errorf("query_string carries a fragment marker")
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return "", fmt.Errorf("query_string is not a parameter list: %w", err)
	}
	return values.Encode(), nil
}

// validateOneHeaderValue keeps action and connection identifiers
// header-safe: they ride as X-One-* headers, and a control character
// there is a header injection attempt, not an identifier.
func validateOneHeaderValue(field, value string) error {
	if len(value) > 512 {
		return fmt.Errorf("%s is implausibly long", field)
	}
	for _, r := range value {
		if unicode.IsControl(r) || r == ' ' {
			return fmt.Errorf("%s carries whitespace or control characters", field)
		}
	}
	return nil
}

// validateOnePlatform keeps the search platform a single path segment of
// plain name characters.
func validateOnePlatform(platform string) error {
	for _, r := range platform {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
		default:
			return fmt.Errorf("platform %q is not a plain app name", platform)
		}
	}
	return nil
}

// validateOneBase refuses to send the key anywhere but an https base.
// A loopback base is the test seam and nothing else; production is the
// compiled-in https endpoint.
func validateOneBase(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("one: API base %q is not a URL", base)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	if host == "localhost" {
		return nil
	}
	return fmt.Errorf("one: refusing to send the key to a non-https API base")
}

// RedactPersistedArgs returns the copy of a tool call's arguments that
// may be retained in a session: for One runs the body and query string
// are replaced by their size and hash. Every other tool passes through
// unchanged. The coordinator applies this to the stored operation and
// the stored transcript tool call, so retention matches the spec.
func RedactPersistedArgs(name string, args map[string]any) map[string]any {
	if name != "one" || args == nil {
		return args
	}
	body, hasBody := args["body"].(string)
	query, hasQuery := args["query_string"].(string)
	if !hasBody && !hasQuery {
		return args
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	if hasBody && body != "" {
		sum := sha256.Sum256([]byte(body))
		out["body"] = fmt.Sprintf("[not retained: %d bytes, sha256 %s]", len(body), hex.EncodeToString(sum[:8]))
	}
	if hasQuery && query != "" {
		sum := sha256.Sum256([]byte(query))
		out["query_string"] = fmt.Sprintf("[not retained: %d bytes, sha256 %s]", len(query), hex.EncodeToString(sum[:8]))
	}
	return out
}

// RedactToolCallArgsJSON is RedactPersistedArgs for the raw JSON argument
// string a transcript tool call carries.
func RedactToolCallArgsJSON(name, raw string) string {
	if name != "one" || raw == "" {
		return raw
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return raw
	}
	redacted := RedactPersistedArgs(name, args)
	encoded, err := json.Marshal(redacted)
	if err != nil {
		return raw
	}
	return string(encoded)
}
