package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"ceraa/harness/netguard"
	"ceraa/harness/operation"
)

const (
	exaURL          = "https://mcp.exa.ai/mcp"
	parallelURL     = "https://search.parallel.ai/mcp"
	maxNumResults   = 20
	maxContextChars = 50000

	searchTimeoutSecs = 25
)

// WebSearchTool searches the web via Exa or Parallel backends.
type WebSearchTool struct {
	apiKey   string
	provider string // "exa" or "parallel", empty = auto
}

func (w *WebSearchTool) Name() string { return "websearch" }
func (w *WebSearchTool) Description() string {
	return "Search the web."
}

func (w *WebSearchTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":                map[string]any{"type": "string"},
			"numResults":           map[string]any{"type": "integer", "description": fmt.Sprintf("Results to return; default 8, at most %d.", maxNumResults)},
			"livecrawl":            map[string]any{"type": "string", "description": "fallback or preferred."},
			"type":                 map[string]any{"type": "string", "description": "auto, fast, or deep."},
			"contextMaxCharacters": map[string]any{"type": "integer", "description": fmt.Sprintf("Most context characters to return; default 10000, at most %d.", maxContextChars)},
		},
		"required": []string{"query"},
	}
}

func (w *WebSearchTool) Translate(args map[string]any) (operation.Spec, error) {
	query, ok := args["query"].(string)
	if !ok || query == "" {
		return operation.Spec{}, fmt.Errorf("give what to search for")
	}
	numResults := 8
	if n, ok := args["numResults"].(float64); ok {
		numResults = int(n)
	} else if n, ok := args["numResults"].(int); ok {
		numResults = n
	}
	if numResults <= 0 {
		numResults = 8
	}
	if numResults > maxNumResults {
		numResults = maxNumResults
	}

	return operation.Spec{Type: "websearch", Args: map[string]any{
		"query":                query,
		"numResults":           numResults,
		"livecrawl":            args["livecrawl"],
		"type":                 args["type"],
		"contextMaxCharacters": contextMaxCharacters(args["contextMaxCharacters"]),
	}}, nil
}

func contextMaxCharacters(value any) int {
	max := 10000
	if n, ok := value.(float64); ok {
		max = int(n)
	} else if n, ok := value.(int); ok {
		max = n
	}
	if max <= 0 {
		return 10000
	}
	if max > maxContextChars {
		return maxContextChars
	}
	return max
}

func (w *WebSearchTool) TranslateResult(op operation.Operation) string {
	return op.Output
}

func (w *WebSearchTool) Run(spec operation.Spec) (string, error) {
	return w.RunContext(context.Background(), spec)
}

func (w *WebSearchTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	query, _ := spec.Args["query"].(string)
	numResults := 8
	if n, ok := spec.Args["numResults"].(float64); ok {
		numResults = int(n)
	} else if n, ok := spec.Args["numResults"].(int); ok {
		numResults = n
	}
	provider := w.provider
	if provider == "" {
		provider = "exa" // default to exa, could implement parallel
	}
	maxContext := contextMaxCharacters(spec.Args["contextMaxCharacters"])

	if provider == "exa" {
		return w.searchExa(ctx, query, numResults, maxContext)
	}
	return w.searchParallel(ctx, query, numResults, spec.Args["session_id"])
}

type exaArgs struct {
	Query           string `json:"query"`
	Type            string `json:"type"`
	NumResults      int    `json:"numResults"`
	Livecrawl       string `json:"livecrawl"`
	ContextMaxChars *int   `json:"contextMaxCharacters,omitempty"`
}

type mcpRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      int            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

type mcpResult struct {
	Result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
}

func (w *WebSearchTool) searchExa(ctx context.Context, query string, numResults, maxContext int) (string, error) {
	url := exaURL
	if w.apiKey != "" {
		url = fmt.Sprintf("%s?exaApiKey=%s", exaURL, w.apiKey)
	}

	args := exaArgs{
		Query:           query,
		Type:            "auto",
		NumResults:      numResults,
		Livecrawl:       "fallback",
		ContextMaxChars: &maxContext,
	}

	payload := mcpRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params: map[string]any{
			"name":      "web_search_exa",
			"arguments": args,
		},
	}

	return callMcp(ctx, url, payload, searchTimeoutSecs, nil)
}

func (w *WebSearchTool) searchParallel(ctx context.Context, query string, numResults int, rawSessionID any) (string, error) {
	sessionID, _ := rawSessionID.(string)
	if sessionID == "" {
		sessionID = "default"
	}
	args := map[string]any{
		"objective":      query,
		"search_queries": []string{query},
		"session_id":     sessionID,
	}

	payload := mcpRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params: map[string]any{
			"name":      "web_search",
			"arguments": args,
		},
	}

	headers := map[string]string{
		"User-Agent": "ceraa/0.1.0",
	}
	if w.apiKey != "" {
		headers["Authorization"] = fmt.Sprintf("Bearer %s", w.apiKey)
	}

	return callMcp(ctx, parallelURL, payload, searchTimeoutSecs, headers)
}

type sessionIDKey struct{}

func callMcp(ctx context.Context, url string, payload mcpRequest, timeoutSecs int, headers map[string]string) (string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	// Fixed https backends carrying a search key (header, and query for
	// Exa): the guarded transport pins the validated address and drops
	// any proxy, and redirects are refused so the key cannot follow a
	// cross-host hop.
	if err := netguard.CheckURL(ctx, url); err != nil {
		return "", err
	}
	client := &http.Client{
		Timeout:   time.Duration(timeoutSecs) * time.Second,
		Transport: netguard.Transport(),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("I could not reach search right now, so there are no results. Try again in a moment.")
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", fmt.Errorf("Search did not answer here, so there are no results. Try again in a moment.")
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("Search did not answer here (status %d), so there are no results. Try again in a moment.", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", err
	}

	return parseMcpResponse(string(bodyBytes))
}

func parseMcpResponse(body string) (string, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "No search results found. Please try a different query.", nil
	}

	// Try direct JSON first
	if strings.HasPrefix(trimmed, "{") {
		var result mcpResult
		if err := json.Unmarshal([]byte(trimmed), &result); err == nil {
			for _, c := range result.Result.Content {
				if c.Text != "" {
					return c.Text, nil
				}
			}
		}
	}

	// Try SSE lines
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		var result mcpResult
		if err := json.Unmarshal([]byte(data), &result); err == nil {
			for _, c := range result.Result.Content {
				if c.Text != "" {
					return c.Text, nil
				}
			}
		}
	}

	return "No search results found. Please try a different query.", nil
}

func NewWebSearchTool(apiKey, provider string) *WebSearchTool {
	return &WebSearchTool{apiKey: apiKey, provider: provider}
}
