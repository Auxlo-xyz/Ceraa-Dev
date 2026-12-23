// Package mcp is a minimal Model Context Protocol client over stdio: it
// spawns one child process, shakes hands, caches the tools the child serves
// and forwards calls to them. It speaks only what Ceraa needs - initialize,
// notifications/initialized, tools/list and tools/call - as line-delimited
// JSON-RPC 2.0.
//
// Calls are serialized one request at a time, because the companion serves
// them that way too. A child that dies is restarted on the next call, and a
// cancelled call kills the child, so a stopped run never leaves a scan
// running unattended. When the process exits the child exits with it: its
// stdin closes, its read loop ends.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"ceraa/internal/build"
)

// ProtocolVersion is what this client offers; the child answers with the
// revision it speaks.
const ProtocolVersion = "2025-06-18"

// defaultCallTimeout bounds a call whose context carries no deadline. A scan
// can run minutes; it should not run forever.
const defaultCallTimeout = 30 * time.Minute

// maxLineBytes bounds one protocol frame read back from the child. Scan
// results can be long; the cap is there so a broken child cannot exhaust
// memory with one line.
const maxLineBytes = 32 << 20

// ToolDef is one tool the child serves: its catalogue entry, taken from the
// child's own list.
type ToolDef struct {
	Name        string
	Description string
	Schema      map[string]any
}

// Client owns one MCP child process. It is safe for concurrent use; the
// calls serialize.
type Client struct {
	bin  string
	args []string
	// Env is the child's environment; nil inherits this process's.
	Env []string
	// Dir is the child's working directory; empty inherits this process's.
	Dir string
	// Sandbox, when set, runs right after the child starts, while start is
	// still in flight: the hook where a spawn profile caps the child's
	// resources before it gets further. An error kills the child and fails
	// the start, never a silent uncapped run. It survives restarts, because
	// start is also the restart path.
	Sandbox func(*exec.Cmd) error

	// A remote endpoint runs no child: when endpoint is set the client
	// speaks the same four methods over streamable HTTP instead. hdr
	// carries the per-endpoint headers the install lane recorded (the
	// bearer token among them), session the id the endpoint granted on
	// initialize.
	endpoint string
	// insecureTest skips the https/netguard endpoint validation. Only
	// NewHTTPForTest sets it, for httptest servers on loopback; no
	// production path may.
	insecureTest bool
	hdr          http.Header
	session      string
	httpc        *http.Client
	// stderr collects what a stdio child writes there, capped, so a child
	// that dies at startup names its cause instead of failing as an
	// unreadable EOF.
	stderr *errCap

	mu      sync.Mutex
	started bool
	dead    bool
	cmd     *exec.Cmd
	done    chan error
	stdin   io.WriteCloser
	stdout  *bufio.Scanner
	tools   []ToolDef
	nextID  int
	// protocol is the revision the child answered the handshake with. It
	// may be older than the one offered; it is recorded, never rejected.
	protocol string
}

// New builds a client for the given command. Nothing runs until Start or the
// first Call.
func New(bin string, args ...string) *Client {
	return &Client{bin: bin, args: args, nextID: 1}
}

// Start spawns the child and completes the handshake. It is also the restart
// path: Call starts a fresh child when the previous one died.
func (c *Client) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.start(ctx)
}

// Tools returns the child's catalogue, valid after a successful Start.
func (c *Client) Tools() []ToolDef {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ToolDef(nil), c.tools...)
}

// contentBlock is one block of a tool result. The protocol allows text,
// image, audio, resource links and embedded resources; a block the client
// does not know is carried as its raw type and summarized like the rest.
type contentBlock struct {
	Type     string            `json:"type"`
	Text     string            `json:"text"`
	Data     string            `json:"data"`
	MimeType string            `json:"mimeType"`
	URI      string            `json:"uri"`
	Name     string            `json:"name"`
	Resource *embeddedResource `json:"resource"`
}

// embeddedResource is the resource carried inside a "resource" block.
type embeddedResource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
	Blob     string `json:"blob"`
}

// renderContent turns the child's content blocks into one model-facing
// string. Text passes through; every other shape the protocol allows is
// summarized in place rather than dropped, so a tool answering with a
// picture or a linked resource still tells the model what came back.
// Base64 payloads are never inlined: a model cannot read them and one
// would swamp the transcript.
func renderContent(blocks []contentBlock) string {
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case "text", "":
			if block.Text != "" {
				texts = append(texts, block.Text)
			}
		case "image", "audio":
			kind := block.Type
			if block.MimeType != "" {
				kind = block.MimeType
			}
			texts = append(texts, fmt.Sprintf("[%s: %s, %d base64 bytes omitted]", block.Type, kind, len(block.Data)))
		case "resource_link":
			label := block.Name
			if label == "" {
				label = block.URI
			}
			if block.URI != "" {
				texts = append(texts, fmt.Sprintf("[resource link: %s %s]", label, block.URI))
			}
		case "resource":
			if block.Resource == nil {
				continue
			}
			if block.Resource.Text != "" {
				texts = append(texts, block.Resource.Text)
				continue
			}
			kind := block.Resource.MimeType
			if kind == "" {
				kind = "unknown type"
			}
			texts = append(texts, fmt.Sprintf("[embedded resource: %s, %s, %d base64 bytes omitted]", block.Resource.URI, kind, len(block.Resource.Blob)))
		}
	}
	return strings.Join(texts, "\n")
}

// Call forwards one tools/call and returns the child's result as one
// model-facing string. A result the child marked as an error comes back as
// an error carrying that text; nothing is added to it.
func (c *Client) Call(ctx context.Context, name string, args map[string]any) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultCallTimeout)
		defer cancel()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensure(ctx); err != nil {
		return "", err
	}
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.request(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	var res struct {
		Content    []contentBlock  `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("%s: unreadable result: %w", name, err)
	}
	text := renderContent(res.Content)
	// A server may answer with structured content alone and no text
	// blocks; the structured payload is the model-facing answer then.
	if text == "" && len(res.Structured) > 0 {
		text = string(res.Structured)
	}
	if res.IsError {
		if text == "" {
			return "", fmt.Errorf("%s failed", name)
		}
		return "", errors.New(text)
	}
	return text, nil
}

// Close shuts the child down: stdin closes, the child's read loop ends, and
// the wait is bounded before a kill.
// Dead reports whether the child is known to have exited. A closed client
// is dead too; either way the next call respawns it.
func (c *Client) Dead() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dead || !c.started
}

func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shutdown()
}

// ensure starts the child when none is running or the last one died.
func (c *Client) ensure(ctx context.Context) error {
	if c.started && !c.dead {
		return nil
	}
	return c.start(ctx)
}

func (c *Client) start(ctx context.Context) error {
	c.shutdown()
	c.nextID = 1
	if c.endpoint != "" {
		c.started = true
		c.dead = false
		c.tools = nil
		return c.handshake(ctx)
	}
	cmd := exec.Command(c.bin, c.args...)
	if c.Dir != "" {
		cmd.Dir = c.Dir
	}
	if c.Env != nil {
		cmd.Env = c.Env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	c.stderr = newErrCap(16 << 10)
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn %s: %w", c.bin, err)
	}
	if c.Sandbox != nil {
		if err := c.Sandbox(cmd); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return fmt.Errorf("sandbox: %w", err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	c.cmd = cmd
	c.done = done
	c.stdin = stdin
	c.stdout = bufio.NewScanner(stdout)
	c.stdout.Buffer(make([]byte, 64*1024), maxLineBytes)
	c.started = true
	c.dead = false
	return c.handshake(ctx)
}

// handshake completes initialize, notifications/initialized and tools/list
// over whichever transport start set up, and caches the tool catalogue.
func (c *Client) handshake(ctx context.Context) error {
	raw, err := c.request(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "ceraa", "version": build.Version},
	})
	if err != nil {
		c.shutdown()
		return fmt.Errorf("that MCP server did not start up properly: %w%s", err, c.stderrTail())
	}
	// The child answers with the revision it speaks, which may be older
	// than the one offered. Every shape this client uses, tools/list and
	// tools/call, is stable across those revisions, so the reply is
	// recorded and never rejected: a healthy server still negotiating
	// 2024-11-05 works.
	var hello struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(raw, &hello)
	c.protocol = hello.ProtocolVersion
	if err := c.notify("notifications/initialized"); err != nil {
		c.shutdown()
		return fmt.Errorf("that MCP server did not start up properly: %w%s", err, c.stderrTail())
	}
	raw, err = c.request(ctx, "tools/list", nil)
	if err != nil {
		c.shutdown()
		return fmt.Errorf("that MCP server did not list its tools: %w%s", err, c.stderrTail())
	}
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		c.shutdown()
		return fmt.Errorf("that MCP server did not list its tools: %w%s", err, c.stderrTail())
	}
	c.tools = make([]ToolDef, 0, len(list.Tools))
	for _, t := range list.Tools {
		c.tools = append(c.tools, ToolDef{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	return nil
}

// stderrTail is the child's last stderr words, for an error that should
// carry them.
func (c *Client) stderrTail() string {
	if c.stderr == nil {
		return ""
	}
	return c.stderr.tail()
}

// errCap is a capped stderr sink: a child that dies at startup usually says
// why on stderr, and the handshake error should carry those words, not just
// an EOF.
type errCap struct {
	mu  sync.Mutex
	buf bytes.Buffer
	cap int
}

func newErrCap(limit int) *errCap { return &errCap{cap: limit} }

func (e *errCap) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.buf.Len() >= e.cap {
		return len(p), nil
	}
	n, _ := e.buf.Write(p)
	if e.buf.Len() > e.cap {
		e.buf.Truncate(e.cap)
	}
	return n, nil
}

// tail is the last of what was collected, for an error message.
func (e *errCap) tail() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	text := strings.TrimSpace(e.buf.String())
	if text == "" {
		return ""
	}
	if len(text) > 1024 {
		text = text[len(text)-1024:]
	}
	return " (it said: " + text + ")"
}

// request writes one request and waits for its response. The read runs in a
// goroutine so a cancelled context unblocks: the child is killed and the
// abandoned read drains on the closed pipe. The goroutine captures its own
// pipe references and shares nothing, so a later start cannot race it.
func (c *Client) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.endpoint != "" {
		return c.httpRequest(ctx, method, params)
	}
	id := c.nextID
	c.nextID++
	stdin := c.stdin
	scanner := c.stdout
	// A nil params marshals as JSON null, and servers built on the TypeScript
	// SDK go quiet on it: tools/list with "params":null answered initialize
	// then never answered, while the same request with no params field lists
	// cleanly. Omit the key rather than send a null.
	frame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		frame["params"] = params
	}
	line, err := json.Marshal(frame)
	if err == nil {
		_, err = stdin.Write(append(line, '\n'))
	}
	if err != nil {
		c.dead = true
		return nil, fmt.Errorf("%s: %w", method, err)
	}

	type reply struct {
		raw json.RawMessage
		err error
	}
	ch := make(chan reply, 1)
	want := fmt.Sprintf("%d", id)
	go func() {
		for scanner.Scan() {
			text := bytes.TrimSpace(scanner.Bytes())
			if len(text) == 0 {
				continue
			}
			var env struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(text, &env) != nil || len(env.ID) == 0 || string(env.ID) == "null" {
				continue // a notification: nothing to answer
			}
			if string(env.ID) != want {
				continue // not ours: never ours, calls are serialized
			}
			if env.Error != nil {
				ch <- reply{nil, fmt.Errorf("%s: %s", method, env.Error.Message)}
			} else {
				ch <- reply{env.Result, nil}
			}
			return
		}
		cause := io.ErrUnexpectedEOF
		if err := scanner.Err(); err != nil {
			cause = err
		}
		ch <- reply{nil, fmt.Errorf("%s: that MCP server stopped answering: %w", method, cause)}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			c.dead = true
			return nil, r.err
		}
		return r.raw, nil
	case <-ctx.Done():
		c.dead = true
		c.kill()
		return nil, ctx.Err()
	}
}

// notify writes a notification: no id, no answer expected.
func (c *Client) notify(method string) error {
	if c.endpoint != "" {
		return c.httpNotify(method)
	}
	line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method})
	if err != nil {
		return err
	}
	if _, err := c.stdin.Write(append(line, '\n')); err != nil {
		c.dead = true
		return err
	}
	return nil
}

// kill stops the child now. Called with the lock held.
func (c *Client) kill() {
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

// shutdown closes the child and its pipes. Called with the lock held.
func (c *Client) shutdown() error {
	if c.endpoint != "" {
		c.started = false
		c.dead = false
		c.tools = nil
		return nil
	}
	if c.cmd == nil {
		return nil
	}
	var err error
	if c.stdin != nil {
		err = c.stdin.Close()
		c.stdin = nil
	}
	c.kill()
	if c.done != nil {
		select {
		case <-c.done:
		case <-time.After(5 * time.Second):
		}
	}
	c.cmd = nil
	c.done = nil
	c.stdout = nil
	c.started = false
	c.dead = false
	c.tools = nil
	return err
}
