package mcp

// http.go: the streamable HTTP face of the client. A remote mcp endpoint is
// a URL, not a child process: the same initialize, notifications/initialized,
// tools/list and tools/call travel as JSON-RPC 2.0 over POST, and the answer
// may come back as one JSON document or as a server-sent event stream that
// stays open after the answer lands. Nothing runs on this box - that is the
// point of the transport - so the client carries no spawn, no sandbox and no
// restart machinery; a failed request marks the client dead and the next
// call re-handshakes, the same recovery a dead child gets.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"ceraa/harness/netguard"
	"ceraa/internal/build"
)

// endpointAccept is what a request advertises: one JSON document or an event
// stream, either is a legal answer.
const endpointAccept = "application/json, text/event-stream"

// maxBodyBytes bounds one endpoint read: a broken or hostile endpoint cannot
// exhaust memory with one answer.
const maxBodyBytes = 32 << 20

// wireEnvelope is one JSON-RPC frame off the wire, shaped for the two fields
// the client acts on.
type wireEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// NewHTTP builds a client that talks to a remote mcp endpoint over
// streamable HTTP. The headers ride every request; the install lane passes
// the endpoint's Authorization here, so the token lives in the secret store
// and never in the manifest.
//
// The endpoint is untrusted input with a credential attached, so the
// transport is the netguard one (private, loopback and metadata
// destinations refused at dial time, DNS rebinding included), redirects
// are refused (a 3xx would carry the Authorization header to whatever
// host it names), and validateEndpoint requires https before the first
// request: a secret must never travel to a plaintext or inward URL.
func NewHTTP(endpoint string, headers http.Header) *Client {
	return &Client{
		endpoint: endpoint, hdr: headers, nextID: 1,
		httpc: &http.Client{
			Transport: netguard.Transport(),
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// NewHTTPForTest is NewHTTP without endpoint validation, for httptest
// servers on loopback. Production code must use NewHTTP.
func NewHTTPForTest(endpoint string, headers http.Header) *Client {
	c := NewHTTP(endpoint, headers)
	c.insecureTest = true
	c.httpc = &http.Client{}
	return c
}

// ValidateEndpoint is the remote-endpoint admission check, shared by the
// client and the install/config lanes so every route in agrees: https
// only, no userinfo, and netguard's SSRF wall on the resolved addresses.
func ValidateEndpoint(ctx context.Context, raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("remote mcp endpoint %q is not a URL with a host", raw)
	}
	if parsed.Scheme != "https" {
		return fmt.Errorf("remote mcp endpoint %q is not https; credentials and tool traffic never travel in plaintext", raw)
	}
	if parsed.User != nil {
		return fmt.Errorf("remote mcp endpoint %q carries userinfo; credentials belong in the secret store, not the URL", raw)
	}
	return netguard.CheckURL(ctx, raw)
}

// validateEndpoint runs ValidateEndpoint unless this is a test client.
func (c *Client) validateEndpoint(ctx context.Context) error {
	if c.insecureTest {
		return nil
	}
	return ValidateEndpoint(ctx, c.endpoint)
}

// newEndpointRequest builds one POST to the endpoint with everything the
// transport requires: the JSON body, the accept pair, the session the
// endpoint granted, the protocol revision it answered with, and the
// credentials the install lane recorded.
func (c *Client) newEndpointRequest(ctx context.Context, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", endpointAccept)
	req.Header.Set("User-Agent", "ceraa/"+build.Version)
	for k, vs := range c.hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if c.session != "" {
		req.Header.Set("MCP-Session-Id", c.session)
	}
	if c.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", c.protocol)
	}
	return req, nil
}

// httpRequest sends one request over the endpoint and returns its result.
// Transport failures mark the client dead, so the next call re-handshakes;
// a JSON-RPC error response does not, the server is alive.
func (c *Client) httpRequest(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := c.validateEndpoint(ctx); err != nil {
		c.dead = true
		return nil, err
	}
	id := c.nextID
	c.nextID++
	// A nil params is omitted, not marshalled as null: strict remote servers
	// (context7 was the first seen) answer tools/list with HTTP 400 when a
	// "params":null rides along, the same rule the stdio path already keeps.
	reqBody := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		reqBody["params"] = params
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	env, err := c.endpointRound(ctx, id, method, body)
	if err != nil {
		c.dead = true
		return nil, err
	}
	if env.Error != nil {
		return nil, fmt.Errorf("%s: %s", method, env.Error.Message)
	}
	return env.Result, nil
}

// httpNotify sends one notification. No answer is expected; a 2xx with no
// body is the normal receipt.
func (c *Client) httpNotify(method string) error {
	if err := c.validateEndpoint(context.Background()); err != nil {
		c.dead = true
		return err
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	if err != nil {
		return err
	}
	req, err := c.newEndpointRequest(context.Background(), body)
	if err != nil {
		return err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		c.dead = true
		return err
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("MCP-Session-Id"); s != "" {
		c.session = s
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.dead = true
		return endpointStatusError(method, resp.StatusCode)
	}
	return nil
}

// endpointRound carries one request to the endpoint and returns the
// envelope that answers it, whichever shape the answer arrives in.
func (c *Client) endpointRound(ctx context.Context, id int, method string, body []byte) (*wireEnvelope, error) {
	req, err := c.newEndpointRequest(ctx, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("MCP-Session-Id"); s != "" {
		c.session = s
	}
	if code := resp.StatusCode; code < 200 || code >= 300 {
		return nil, endpointStatusError(method, code)
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return c.readEventStream(resp.Body, method, id)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if len(raw) > maxBodyBytes {
		return nil, fmt.Errorf("%s: the endpoint answered with more than the %d MiB read cap", method, maxBodyBytes>>20)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%s: the endpoint answered HTTP %d with an empty body", method, resp.StatusCode)
	}
	var env wireEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%s: unreadable response: %w", method, err)
	}
	if len(env.ID) > 0 && string(env.ID) != strconv.Itoa(id) {
		return nil, fmt.Errorf("%s: the endpoint answered with a response to another request", method)
	}
	return &env, nil
}

// readEventStream consumes one server-sent event stream and returns the
// response answering id. The stream may carry notifications and keepalive
// comments first and can stay open after the answer lands, so the read
// stops at the response rather than at the stream's end.
func (c *Client) readEventStream(body io.Reader, method string, id int) (*wireEnvelope, error) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), maxBodyBytes)
	var data strings.Builder
	flush := func() (*wireEnvelope, error) {
		if data.Len() == 0 {
			return nil, nil
		}
		payload := data.String()
		data.Reset()
		var env wireEnvelope
		if json.Unmarshal([]byte(payload), &env) != nil {
			return nil, nil // not a JSON-RPC frame: noise or a comment, skip it
		}
		if id != 0 && (len(env.ID) == 0 || string(env.ID) != strconv.Itoa(id)) {
			return nil, nil // a notification or another request's answer
		}
		return &env, nil
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimPrefix(line, "data:")
			value = strings.TrimPrefix(value, " ")
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
		case line == "":
			env, err := flush()
			if env != nil || err != nil {
				return env, err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: reading the event stream: %w", method, err)
	}
	env, err := flush()
	if env != nil || err != nil {
		return env, err
	}
	return nil, fmt.Errorf("%s: the event stream carried no response to this request", method)
}

// endpointStatusError names an HTTP status the way the code reads: the
// number, then what it means for this request.
func endpointStatusError(method string, code int) error {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%s: HTTP %d: the endpoint refused the credentials", method, code)
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return fmt.Errorf("%s: HTTP %d: no mcp endpoint answered there", method, code)
	case http.StatusTooManyRequests:
		return fmt.Errorf("%s: HTTP %d: the endpoint is rate limiting", method, code)
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Errorf("%s: HTTP %d: the endpoint is down or unreachable", method, code)
	}
	return fmt.Errorf("%s: HTTP %d", method, code)
}
