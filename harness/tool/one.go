package tool

// one.go is the One (withone.ai) connector face: one tool over the actions of
// every app the user's One account is connected to. One holds the provider
// credentials and enforces the grant on every call; this tool only ever sees an
// API key, an action id, a connection key and the app's own answer.
//
// The key is resolved by name at call time, like run_command_with_secret: a
// spec is persisted to the session, so the value must never enter it, the
// output, or an error.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"ceraa/harness/operation"
	"ceraa/internal/secret"
)

// oneAPIBase is a variable so tests can point the tool at a local server.
var oneAPIBase = "https://api.withone.ai"

// oneSecretName is the stored secret resolved at call time.
const oneSecretName = "ONE_KEY"

// oneHTTPClient bounds a hung provider; tests swap it.
var oneHTTPClient = &http.Client{Timeout: 60 * time.Second}

// oneLookupSecret resolves the key. Tests replace it.
var oneLookupSecret = func() (string, bool) { return secret.Lookup(oneSecretName) }

// oneMaxBody caps what a passthrough answer can put in the context.
const oneMaxBody = 1 << 20

// OneTool calls One's API: list the connected accounts, search an app's
// actions, and run an action through the passthrough.
type OneTool struct{}

func (t *OneTool) Name() string { return "one" }

func (t *OneTool) Description() string {
	return "Call One (withone.ai), the connector layer over the user's connected apps (Gmail, Slack, Notion, HubSpot, ...). " +
		"op=accounts lists the connections this account can reach; op=search finds an app's actions from plain words (returns systemId, method, path, access); " +
		"op=run executes one action through One's passthrough, which attaches the connection's credentials and enforces the grant. " +
		"Requires the stored secret ONE_KEY. PUT/PATCH/DELETE need confirm=true. " +
		"Typical flow: accounts -> search <platform> <what you want> -> run with the action's systemId, method and path."
}

func (t *OneTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"op": map[string]any{"type": "string", "enum": []string{"accounts", "search", "run"},
				"description": "accounts: list reachable connections. search: find actions of one app. run: execute one action."},
			"platform":          map[string]any{"type": "string", "description": "App name for search, e.g. gmail or hubspot."},
			"query":             map[string]any{"type": "string", "description": "What you want to do, in plain words (search)."},
			"include_knowledge": map[string]any{"type": "boolean", "description": "Search: include each match's knowledge guide."},
			"action_id":         map[string]any{"type": "string", "description": "The action's systemId from search (run)."},
			"connection_key":    map[string]any{"type": "string", "description": "The connection key from accounts, e.g. live::hubspot::default::abc123 (run)."},
			"method":            map[string]any{"type": "string", "description": "The action's HTTP method from search (run)."},
			"path":              map[string]any{"type": "string", "description": "The action's path with placeholders filled in, e.g. /crm/v3/objects/contacts (run)."},
			"query_string":      map[string]any{"type": "string", "description": "Optional query string forwarded to the app, e.g. limit=10 (run)."},
			"body":              map[string]any{"type": "string", "description": "Optional request body, forwarded unchanged (JSON or form-encoded)."},
			"confirm":           map[string]any{"type": "boolean", "description": "Required for PUT, PATCH and DELETE: says the caller means to change or remove data."},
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
		spec.Args["method"] = method
		spec.Args["action_id"] = actionID
		spec.Args["connection_key"] = connectionKey
		spec.Args["path"] = path
		spec.Args["query_string"], _ = args["query_string"].(string)
		spec.Args["body"], _ = args["body"].(string)
	default:
		return operation.Spec{}, fmt.Errorf("unknown op %q; use accounts, search or run", op)
	}
	return spec, nil
}

func (t *OneTool) TranslateResult(op operation.Operation) string { return op.Output }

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
	path, _ := args["path"].(string)
	queryString, _ := args["query_string"].(string)
	body, _ := args["body"].(string)

	if !strings.HasPrefix(path, "/") {
		path = "/" + path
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
