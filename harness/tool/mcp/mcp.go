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
	"os/exec"
	"strings"
	"sync"
	"time"
)

// protocolVersion is what this client offers; the child answers with the
// revision it speaks.
const protocolVersion = "2025-06-18"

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

	mu      sync.Mutex
	started bool
	dead    bool
	cmd     *exec.Cmd
	done    chan error
	stdin   io.WriteCloser
	stdout  *bufio.Scanner
	tools   []ToolDef
	nextID  int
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

// Call forwards one tools/call and returns the child's text. A result the
// child marked as an error comes back as an error carrying that text; the
// message is the model-facing content, so nothing is added to it.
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
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("%s: unreadable result: %w", name, err)
	}
	texts := make([]string, 0, len(res.Content))
	for _, part := range res.Content {
		if part.Type == "text" || part.Type == "" {
			texts = append(texts, part.Text)
		}
	}
	text := strings.Join(texts, "\n")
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
	c.tools = nil
	c.nextID = 1
	c.started = true
	c.dead = false

	if _, err := c.request(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "ceraa"},
	}); err != nil {
		c.shutdown()
		return fmt.Errorf("handshake: %w", err)
	}
	if err := c.notify("notifications/initialized"); err != nil {
		c.shutdown()
		return fmt.Errorf("handshake: %w", err)
	}
	raw, err := c.request(ctx, "tools/list", nil)
	if err != nil {
		c.shutdown()
		return fmt.Errorf("tool list: %w", err)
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
		return fmt.Errorf("tool list: %w", err)
	}
	c.tools = make([]ToolDef, 0, len(list.Tools))
	for _, t := range list.Tools {
		c.tools = append(c.tools, ToolDef{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	return nil
}

// request writes one request and waits for its response. The read runs in a
// goroutine so a cancelled context unblocks: the child is killed and the
// abandoned read drains on the closed pipe. The goroutine captures its own
// pipe references and shares nothing, so a later start cannot race it.
func (c *Client) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID
	c.nextID++
	stdin := c.stdin
	scanner := c.stdout
	line, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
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
		ch <- reply{nil, fmt.Errorf("%s: the child stopped answering: %w", method, cause)}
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
