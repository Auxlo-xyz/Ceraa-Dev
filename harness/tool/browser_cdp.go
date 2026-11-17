package tool

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// The driver on this file speaks the DevTools protocol directly over one
// websocket directly. The surface the tool layer needs
// is narrow (navigate, screenshot, read, click, type, eval), and each piece
// maps to one or two protocol commands, so the extra library was only carrying
// a generic client for calls this driver makes a handful of ways.

// browserDriver is the surface the tool layer needs. Keeping it this narrow is
// what lets the tool be tested without a browser, and keeps the browser
// specifics in one place.
type browserDriver interface {
	Navigate(ctx context.Context, rawURL string) (pageInfo, error)
	Screenshot(ctx context.Context, path string, fullPage bool, selector string) error
	Text(ctx context.Context, selector string) (string, error)
	HTML(ctx context.Context, selector string) (string, error)
	Click(ctx context.Context, selector string) error
	Type(ctx context.Context, selector, text string, submit bool) error
	Eval(ctx context.Context, script string) (string, error)
	Info(ctx context.Context) (pageInfo, error)
	Close() error
}

// browserFileMover is the file-transfer slice of a browser driver. It is a
// separate interface so test drivers that never touch files keep compiling;
// the upload and download actions are offered only when the driver implements
// it.
type browserFileMover interface {
	Upload(ctx context.Context, selector string, files []string) error
	Download(ctx context.Context, selector, url, dir string) (string, error)
}

type pageInfo struct {
	URL    string
	Title  string
	Status int
}

// cdpMessage is one DevTools protocol frame. Requests and responses share the
// shape; responses carry an ID, events carry a method name.
type cdpMessage struct {
	ID     int64             `json:"id,omitempty"`
	Method string            `json:"method,omitempty"`
	Params json.RawMessage   `json:"params,omitempty"`
	Result json.RawMessage   `json:"result,omitempty"`
	Error  *cdpProtocolError `json:"error,omitempty"`

	SessionID string `json:"sessionId,omitempty"`
}

// cdpProtocolError is the protocol's own error object on a failed response.
type cdpProtocolError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpProtocolError) Error() string {
	return fmt.Sprintf("devtools error %d: %s", e.Code, e.Message)
}

// cdpConn is a websocket connection to a browser's DevTools endpoint. One
// reader goroutine fans responses out to waiting callers and events out to
// subscribers; writes are serialized behind a mutex.
type cdpConn struct {
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan cdpMessage
	subs    map[string]map[chan cdpMessage]struct{}
	closed  bool
}

// dialCDP opens the connection and starts its reader.
func dialCDP(ctx context.Context, wsURL string) (*cdpConn, error) {
	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	defer cancelDial()
	raw, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	// Responses scale with the page: a full-page screenshot or a long html
	// read is several megabytes of base64. The library's 32 KiB default
	// rejects anything bigger and drops the whole connection, so a
	// screenshot of even a modest page killed the browser link.
	raw.SetReadLimit(64 << 20)
	runCtx, cancel := context.WithCancel(context.Background())
	c := &cdpConn{
		conn:    raw,
		ctx:     runCtx,
		cancel:  cancel,
		pending: make(map[int64]chan cdpMessage),
		subs:    make(map[string]map[chan cdpMessage]struct{}),
	}
	go c.readLoop()
	return c, nil
}

// close shuts the websocket down and wakes every pending caller.
func (c *cdpConn) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	_ = c.conn.Close(websocket.StatusNormalClosure, "browser tool done")
	c.cancel()
}

// errConnClosed is what callers see once the connection is gone.
var errConnClosed = errors.New("browser connection closed")

func (c *cdpConn) readLoop() {
	for {
		_, data, err := c.conn.Read(c.ctx)
		if err != nil {
			c.cancel()
			c.mu.Lock()
			waiters := c.pending
			c.pending = make(map[int64]chan cdpMessage)
			c.mu.Unlock()
			for _, ch := range waiters {
				select {
				case ch <- cdpMessage{}:
				default:
				}
			}
			return
		}
		var msg cdpMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		c.dispatch(msg)
	}
}

func (c *cdpConn) dispatch(msg cdpMessage) {
	if msg.ID != 0 {
		c.mu.Lock()
		ch := c.pending[msg.ID]
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- msg:
			default:
			}
		}
		return
	}
	if msg.Method == "" {
		return
	}
	c.mu.Lock()
	listeners := make([]chan cdpMessage, 0, len(c.subs[msg.Method]))
	for ch := range c.subs[msg.Method] {
		listeners = append(listeners, ch)
	}
	c.mu.Unlock()
	for _, ch := range listeners {
		select {
		case ch <- msg:
		default:
		}
	}
}

// call sends one command and waits for its response. An empty sessionID is a
// browser-level command; otherwise the command runs inside one target.
func (c *cdpConn) call(ctx context.Context, sessionID, method string, params, result any) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errConnClosed
	}
	c.nextID++
	id := c.nextID
	ch := make(chan cdpMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	payload := cdpMessage{ID: id, Method: method}
	if sessionID != "" {
		payload.SessionID = sessionID
	}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			return err
		}
		payload.Params = raw
	}
	data, err := json.Marshal(payload)
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}

	c.writeMu.Lock()
	err = c.conn.Write(ctx, websocket.MessageText, data)
	c.writeMu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if result != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, result)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case <-c.ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return errConnClosed
	}
}

// subscribe returns a channel that receives events named method. The returned
// func unsubscribes. Subscribers must drain quickly; delivery drops rather
// than blocking the reader.
func (c *cdpConn) subscribe(method string) (chan cdpMessage, func()) {
	ch := make(chan cdpMessage, 8)
	c.mu.Lock()
	if c.subs[method] == nil {
		c.subs[method] = make(map[chan cdpMessage]struct{})
	}
	c.subs[method][ch] = struct{}{}
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		delete(c.subs[method], ch)
		c.mu.Unlock()
	}
}

// cdpSession is one attached target inside a cdpConn.
type cdpSession struct {
	conn *cdpConn
	id   string
}

func (s *cdpSession) call(ctx context.Context, method string, params, result any) error {
	return s.conn.call(ctx, s.id, method, params, result)
}

// cdpEvalResult is the shape Runtime.evaluate answers with.
type cdpEvalResult struct {
	Result           cdpRemoteObject `json:"result"`
	ExceptionDetails *cdpException   `json:"exceptionDetails,omitempty"`
}

type cdpRemoteObject struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value,omitempty"`
}

type cdpException struct {
	Text      string `json:"text"`
	Exception *struct {
		Description string `json:"description"`
	} `json:"exception,omitempty"`
}

func (e *cdpException) message() string {
	if e.Exception != nil && e.Exception.Description != "" {
		return e.Exception.Description
	}
	return e.Text
}

// evaluate runs an expression on the session and returns the raw response.
func (s *cdpSession) evaluate(ctx context.Context, expression string) (cdpEvalResult, error) {
	var out cdpEvalResult
	err := s.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
	}, &out)
	if err != nil {
		return out, err
	}
	if out.ExceptionDetails != nil {
		return out, fmt.Errorf("%s", out.ExceptionDetails.message())
	}
	return out, nil
}

// evaluateString runs an expression whose result is a JSON string and returns it.
func (s *cdpSession) evaluateString(ctx context.Context, expression string) (string, error) {
	out, err := s.evaluate(ctx, expression)
	if err != nil {
		return "", err
	}
	var value string
	if err := json.Unmarshal(out.Result.Value, &value); err != nil {
		return "", err
	}
	return value, nil
}

// cdpDriver is the real browser, driven over the DevTools protocol.
type cdpDriver struct {
	mu         sync.Mutex
	conn       *cdpConn
	session    *cdpSession
	cmd        *exec.Cmd
	profileDir string

	// status tracks the main frame's document response. Both fields are
	// touched from the reader goroutine, so they are atomics.
	status    atomic.Int32
	mainFrame atomic.Value // string
}

// newCDPDriver launches a browser, preferring one already installed on the
// host.
//
// Downloading a browser is a large, slow, and unnecessary step when the host
// already has a working one. The driver speaks CDP to whichever binary is
// found, so the library is not tied to the browser it controls.
func newCDPDriver(ctx context.Context) (browserDriver, error) {
	launchCtx, cancel := context.WithTimeout(ctx, browserLaunchTimeout)
	defer cancel()

	binary, err := resolveBrowserBinary(launchCtx)
	if err != nil {
		return nil, err
	}

	cmd, wsURL, profileDir, err := startBrowserProcess(launchCtx, binary)
	if err != nil && browserLibraryHint(err) != "" {
		// A loader failure is a host this build predates: it used to point at
		// one absolute directory. Provision the libraries once and try again;
		// a launch that still fails reports both failures.
		if provisionErr := provisionBrowserLibraries(binary); provisionErr != nil {
			return nil, fmt.Errorf("launch %s: %w%s (installing the missing libraries failed: %v)",
				binary, err, browserLibraryHint(err), provisionErr)
		}
		cmd, wsURL, profileDir, err = startBrowserProcess(launchCtx, binary)
	}
	if err != nil {
		return nil, fmt.Errorf("launch %s: %w%s", binary, err, browserLibraryHint(err))
	}

	conn, err := dialCDP(launchCtx, wsURL)
	if err != nil {
		killBrowserProcess(cmd, profileDir)
		return nil, fmt.Errorf("connect to chromium: %w", err)
	}
	driver, err := newCDPDriverFromConn(conn, launchCtx)
	if err != nil {
		conn.close()
		killBrowserProcess(cmd, profileDir)
		return nil, err
	}
	if cmd != nil {
		driver.cmd = cmd
		driver.profileDir = profileDir
	}
	// The launch context is only for starting up. Binding the browser to it
	// would cancel the whole session the moment this function returned.
	return driver, nil
}

// newCDPDriverFromConn attaches a page on an already-connected browser: the
// last page target there is, a fresh one when the browser has none. It enables
// the domains the driver tracks (page lifecycle, network status) before the
// first action runs, so a fast page cannot slip past the listeners.
func newCDPDriverFromConn(conn *cdpConn, ctx context.Context) (*cdpDriver, error) {
	targetID, err := pickPageTarget(ctx, conn)
	if err != nil {
		return nil, err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := conn.call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	}, &attached); err != nil {
		return nil, fmt.Errorf("attach to page: %w", err)
	}
	d := &cdpDriver{
		conn:    conn,
		session: &cdpSession{conn: conn, id: attached.SessionID},
	}
	// The Network listener needs the main frame's ID, which only a
	// Page.frameNavigated event carries. Both listeners live for the session.
	frameCh, unsubFrame := conn.subscribe("Page.frameNavigated")
	go func() {
		for {
			select {
			case msg, ok := <-frameCh:
				if !ok {
					return
				}
				var ev struct {
					Frame struct {
						ID       string `json:"id"`
						ParentID string `json:"parentId"`
					} `json:"frame"`
				}
				if json.Unmarshal(msg.Params, &ev) == nil && ev.Frame.ParentID == "" {
					d.mainFrame.Store(ev.Frame.ID)
				}
			case <-conn.ctx.Done():
				return
			}
		}
	}()
	_ = unsubFrame
	responseCh, unsubResponse := conn.subscribe("Network.responseReceived")
	go func() {
		for {
			select {
			case msg, ok := <-responseCh:
				if !ok {
					return
				}
				var ev struct {
					Type     string `json:"type"`
					Response struct {
						Status  int    `json:"status"`
						FrameID string `json:"frameId"`
					} `json:"response"`
				}
				if json.Unmarshal(msg.Params, &ev) != nil {
					continue
				}
				frameID, _ := d.mainFrame.Load().(string)
				if ev.Type == "Document" && frameID != "" && ev.Response.FrameID == frameID {
					d.status.Store(int32(ev.Response.Status))
				}
			case <-conn.ctx.Done():
				return
			}
		}
	}()
	_ = unsubResponse
	if err := d.session.call(ctx, "Page.enable", nil, nil); err != nil {
		return nil, fmt.Errorf("enable page events: %w", err)
	}
	if err := d.session.call(ctx, "Network.enable", nil, nil); err != nil {
		return nil, fmt.Errorf("enable network events: %w", err)
	}
	return d, nil
}

// pickPageTarget returns the target ID of the last page in the browser, so an
// attach resumes the page the previous action left open.
func pickPageTarget(ctx context.Context, conn *cdpConn) (string, error) {
	var targets struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := conn.call(ctx, "", "Target.getTargets", nil, &targets); err != nil {
		return "", fmt.Errorf("list pages: %w", err)
	}
	for i := len(targets.TargetInfos) - 1; i >= 0; i-- {
		if targets.TargetInfos[i].Type == "page" {
			return targets.TargetInfos[i].TargetID, nil
		}
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := conn.call(ctx, "", "Target.createTarget", map[string]any{
		"url": "about:blank",
	}, &created); err != nil {
		return "", fmt.Errorf("open page: %w", err)
	}
	return created.TargetID, nil
}

func (d *cdpDriver) Navigate(ctx context.Context, rawURL string) (pageInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return pageInfo{}, errors.New("browser has no page")
	}
	return d.navigateLocked(ctx, rawURL)
}

// navigateLocked is Navigate without the locking, so a download that already
// holds the driver can navigate to its URL.
func (d *cdpDriver) navigateLocked(ctx context.Context, rawURL string) (pageInfo, error) {
	// Subscribe before the navigation starts: a page that loads inside the
	// navigate round trip must not have its load event already missed.
	loadCh, unsub := d.conn.subscribe("Page.loadEventFired")
	defer unsub()
	d.status.Store(0)
	if err := d.session.call(ctx, "Page.navigate", map[string]any{"url": rawURL}, nil); err != nil {
		return pageInfo{}, fmt.Errorf("navigate to %s: %w", rawURL, err)
	}
	// Navigation can resolve before client-side rendering settles, so wait for
	// the document rather than returning a half-built page. A page that never
	// finishes loading still reports what it has, same as before.
	select {
	case <-loadCh:
	case <-ctx.Done():
	}
	return d.infoLocked(ctx)
}

func (d *cdpDriver) Info(ctx context.Context) (pageInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.infoLocked(ctx)
}

func (d *cdpDriver) infoLocked(ctx context.Context) (pageInfo, error) {
	if d.session == nil {
		return pageInfo{}, errors.New("browser has no page")
	}
	encoded, err := d.session.evaluateString(ctx, `JSON.stringify({url: location.href, title: document.title})`)
	if err != nil {
		return pageInfo{}, fmt.Errorf("read page info: %w", err)
	}
	var info struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(encoded), &info); err != nil {
		return pageInfo{}, fmt.Errorf("read page info: %w", err)
	}
	result := pageInfo{Status: int(d.status.Load())}
	if info.URL != "" {
		result.URL = info.URL
	}
	if info.Title != "" {
		result.Title = info.Title
	}
	return result, nil
}

func (d *cdpDriver) Screenshot(ctx context.Context, path string, fullPage bool, selector string) error {
	png, err := d.capture(ctx, fullPage, selector)
	if err != nil {
		return err
	}
	if len(png) == 0 {
		return fmt.Errorf("screenshot of %s produced no image", screenshotTarget(selector))
	}
	if err := os.WriteFile(path, png, 0o644); err != nil {
		return fmt.Errorf("write screenshot to %s: %w", path, err)
	}
	return nil
}

// capture takes the raw PNG: the element box when a selector is given, the
// whole document for fullPage, else the viewport.
func (d *cdpDriver) capture(ctx context.Context, fullPage bool, selector string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return nil, errors.New("browser has no page")
	}
	params := map[string]any{"format": "png", "fromSurface": true}
	switch {
	case selector != "":
		box, err := d.elementBoxLocked(ctx, selector)
		if err != nil {
			return nil, err
		}
		params["clip"] = map[string]any{
			"x": box.X, "y": box.Y,
			"width": box.W, "height": box.H,
			"scale": 1,
		}
		params["captureBeyondViewport"] = true
	case fullPage:
		var metrics cdpLayoutMetrics
		if err := d.session.call(ctx, "Page.getLayoutMetrics", nil, &metrics); err != nil {
			return nil, fmt.Errorf("measure page: %w", err)
		}
		if metrics.CSSContentSize == nil {
			return nil, errors.New("page has no content size")
		}
		params["clip"] = map[string]any{
			"x": 0, "y": 0,
			"width":  metrics.CSSContentSize.Width,
			"height": metrics.CSSContentSize.Height,
			"scale":  1,
		}
		params["captureBeyondViewport"] = true
	}
	var res struct {
		Data string `json:"data"`
	}
	if err := d.session.call(ctx, "Page.captureScreenshot", params, &res); err != nil {
		return nil, fmt.Errorf("capture screenshot: %w", err)
	}
	png, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, fmt.Errorf("decode screenshot: %w", err)
	}
	return png, nil
}

// setViewport applies the CLI's emulation override: page size and scale, plus
// touch emulation for the mobile profile.
func (d *cdpDriver) setViewport(ctx context.Context, width, height int, dpr float64, mobile bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return errors.New("browser has no page")
	}
	if err := d.session.call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": width, "height": height,
		"deviceScaleFactor": dpr, "mobile": mobile,
	}, nil); err != nil {
		return err
	}
	if mobile {
		return d.session.call(ctx, "Emulation.setTouchEmulationEnabled", map[string]any{
			"enabled": true, "maxTouchPoints": 5,
		}, nil)
	}
	return d.session.call(ctx, "Emulation.setTouchEmulationEnabled", map[string]any{
		"enabled": false,
	}, nil)
}

func screenshotTarget(selector string) string {
	if selector != "" {
		return selector
	}
	return "the page"
}

type cdpBox struct {
	X, Y, W, H float64
}

// elementBoxLocked scrolls an element into view and returns its page-relative
// box, which is the coordinate space captureBeyondViewport clips against.
func (d *cdpDriver) elementBoxLocked(ctx context.Context, selector string) (cdpBox, error) {
	encoded, err := json.Marshal(selector)
	if err != nil {
		return cdpBox{}, err
	}
	out, err := d.session.evaluate(ctx, fmt.Sprintf(
		`(function(){var el=document.querySelector(%s); if(!el) return null; el.scrollIntoView({block:'center', inline:'center'}); var r=el.getBoundingClientRect(); return JSON.stringify({x:r.x+window.scrollX, y:r.y+window.scrollY, width:r.width, height:r.height});})()`,
		encoded))
	if err != nil {
		return cdpBox{}, fmt.Errorf("find %q: %w", selector, err)
	}
	if string(out.Result.Value) == "null" {
		return cdpBox{}, fmt.Errorf("find %q: no element matched", selector)
	}
	var raw struct {
		X      float64 `json:"x"`
		Y      float64 `json:"y"`
		Width  float64 `json:"width"`
		Height float64 `json:"height"`
	}
	if err := json.Unmarshal(out.Result.Value, &raw); err != nil {
		return cdpBox{}, fmt.Errorf("find %q: %w", selector, err)
	}
	return cdpBox{X: raw.X, Y: raw.Y, W: raw.Width, H: raw.Height}, nil
}

type cdpLayoutMetrics struct {
	CSSContentSize *struct {
		Width  float64 `json:"width"`
		Height float64 `json:"height"`
	} `json:"cssContentSize"`
}

func (d *cdpDriver) Text(ctx context.Context, selector string) (string, error) {
	text, err := d.elementString(ctx, selector, "innerText", "textContent")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}

func (d *cdpDriver) HTML(ctx context.Context, selector string) (string, error) {
	return d.elementString(ctx, selector, "outerHTML", "outerHTML")
}

// elementString reads one property off the selected element, falling back to
// the page body when no selector is given.
func (d *cdpDriver) elementString(ctx context.Context, selector, primary, fallback string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return "", errors.New("browser has no page")
	}
	var expr string
	if selector == "" {
		expr = fmt.Sprintf(
			`(function(){var el=document.body; if(!el) return ''; return el.%s||el.%s||'';})()`,
			primary, fallback)
	} else {
		encoded, err := json.Marshal(selector)
		if err != nil {
			return "", err
		}
		expr = fmt.Sprintf(
			`(function(){var el=document.querySelector(%s); if(!el) el=document.body; if(!el) return ''; return el.%s||el.%s||'';})()`,
			encoded, primary, fallback)
	}
	out, err := d.session.evaluate(ctx, expr)
	if err != nil {
		return "", fmt.Errorf("read from %q: %w", selector, err)
	}
	var value string
	if err := json.Unmarshal(out.Result.Value, &value); err != nil {
		return "", fmt.Errorf("read from %q: %w", selector, err)
	}
	return value, nil
}

func (d *cdpDriver) Click(ctx context.Context, selector string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return errors.New("browser has no page")
	}
	return d.clickLocked(ctx, selector)
}

// clickLocked is Click without the locking, so a sequence that already holds
// the driver (a download trigger) can click.
func (d *cdpDriver) clickLocked(ctx context.Context, selector string) error {
	box, err := d.elementBoxLocked(ctx, selector)
	if err != nil {
		return err
	}
	x, y := box.X+box.W/2, box.Y+box.H/2
	mouse := func(t string) error {
		return d.session.call(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": t, "x": x, "y": y,
			"button": "left", "clickCount": 1,
		}, nil)
	}
	if err := mouse("mouseMoved"); err != nil {
		return fmt.Errorf("click %q: %w", selector, err)
	}
	if err := mouse("mousePressed"); err != nil {
		return fmt.Errorf("click %q: %w", selector, err)
	}
	if err := mouse("mouseReleased"); err != nil {
		return fmt.Errorf("click %q: %w", selector, err)
	}
	return nil
}

func (d *cdpDriver) Type(ctx context.Context, selector, text string, submit bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return errors.New("browser has no page")
	}
	encoded, err := json.Marshal(selector)
	if err != nil {
		return err
	}
	// Focus and replace the element's content the way the old driver did:
	// select all, then insert, so existing text is replaced rather than
	// appended to.
	out, err := d.session.evaluate(ctx, fmt.Sprintf(
		`(function(){var el=document.querySelector(%s); if(!el) return false; el.focus(); document.execCommand('selectAll',false,null); document.execCommand('insertText',false,%s); return true;})()`,
		encoded, mustJSONString(text)))
	if err != nil {
		return fmt.Errorf("type into %q: %w", selector, err)
	}
	if string(out.Result.Value) == "false" {
		return fmt.Errorf("find %q: no element matched", selector)
	}
	if !submit {
		return nil
	}
	// Enter on the focused element submits most forms, including ones with no
	// submit button of their own.
	loadCh, unsub := d.conn.subscribe("Page.loadEventFired")
	defer unsub()
	if err := d.pressEnter(ctx); err != nil {
		return fmt.Errorf("submit after typing: %w", err)
	}
	// A submission that navigates is normal; a page that never finishes
	// loading must not fail the call, because the typing itself already
	// succeeded.
	select {
	case <-loadCh:
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
	}
	return nil
}

// pressEnter sends a real Enter key press, which is what forms listen for.
func (d *cdpDriver) pressEnter(ctx context.Context) error {
	down := map[string]any{
		"type": "keyDown", "key": "Enter", "code": "Enter",
		"windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
		"text": "\r", "unmodifiedText": "\r",
	}
	up := map[string]any{
		"type": "keyUp", "key": "Enter", "code": "Enter",
		"windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
	}
	if err := d.session.call(ctx, "Input.dispatchKeyEvent", down, nil); err != nil {
		return err
	}
	return d.session.call(ctx, "Input.dispatchKeyEvent", up, nil)
}

// mustJSONString renders text as a JS string literal; text is tool input that
// is already in memory, so a marshal failure cannot happen in practice.
func mustJSONString(s string) string {
	encoded, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(encoded)
}

func (d *cdpDriver) Eval(ctx context.Context, script string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return "", errors.New("browser has no page")
	}

	// The old driver always sent the script as
	// `function() { return (<js>).apply(this, arguments) }`, so a bare
	// expression such as `document.title` would be called as a function and
	// fail. Wrapping it keeps ordinary expressions working, and a caller who
	// does pass a function still gets it called.
	js := script
	if !isFunctionExpression(script) {
		js = fmt.Sprintf("function() { return (function() { return (%s) }).call(this) }", script)
	}
	out, err := d.session.evaluate(ctx, "("+js+")()")
	if err != nil && js != script {
		// The script was a statement body rather than an expression, so it
		// cannot be parenthesised. Run it as a body instead.
		out, err = d.session.evaluate(ctx, "(function() { "+script+" })()")
	}
	if err != nil {
		return "", fmt.Errorf("evaluate script: %w", err)
	}
	if out.Result.Type == "undefined" || len(out.Result.Value) == 0 {
		return "null", nil
	}
	// returnByValue hands back JSON; re-indenting it matches the pretty
	// output the tool always produced.
	var indented bytes.Buffer
	if err := json.Indent(&indented, out.Result.Value, "", "  "); err != nil {
		return string(out.Result.Value), nil
	}
	return indented.String(), nil
}

// isFunctionExpression reports whether a script is already callable, so the
// function wrapping is what the caller intended.
func isFunctionExpression(script string) bool {
	trimmed := strings.TrimSpace(script)
	return strings.HasPrefix(trimmed, "function") ||
		strings.HasPrefix(trimmed, "async function") ||
		strings.HasPrefix(trimmed, "async (") ||
		strings.HasPrefix(trimmed, "() =>") ||
		strings.HasPrefix(trimmed, "async () =>")
}

func (d *cdpDriver) Close() error {
	d.mu.Lock()
	if d.conn == nil {
		d.mu.Unlock()
		return nil
	}
	conn := d.conn
	cmd := d.cmd
	profileDir := d.profileDir
	d.conn = nil
	d.session = nil
	d.cmd = nil
	d.profileDir = ""
	d.mu.Unlock()

	// A browser that already exited still counts as closed; reporting it
	// would turn routine cleanup into a tool failure.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = conn.call(shutdownCtx, "", "Browser.close", nil, nil)
	conn.close()
	killBrowserProcess(cmd, profileDir)
	return nil
}

// killBrowserProcess is the backstop after Browser.close: a browser that
// ignored the graceful close is killed, and its throwaway profile removed.
func killBrowserProcess(cmd *exec.Cmd, profileDir string) {
	if cmd != nil && cmd.Process != nil {
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
		}
	}
	if profileDir != "" {
		_ = os.RemoveAll(profileDir)
	}
}

// Upload points a file input element at local files. The DOM domain is what
// can attach files: no page script can set an input's files, so the call
// resolves the element's node and hands the paths to the browser itself.
func (d *cdpDriver) Upload(ctx context.Context, selector string, files []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil {
		return errors.New("browser has no page")
	}
	var doc struct {
		Root struct {
			NodeID int64 `json:"nodeId"`
		} `json:"root"`
	}
	if err := d.session.call(ctx, "DOM.getDocument", map[string]any{}, &doc); err != nil {
		return fmt.Errorf("upload %q: %w", selector, err)
	}
	var hit struct {
		NodeID int64 `json:"nodeId"`
	}
	if err := d.session.call(ctx, "DOM.querySelector", map[string]any{"nodeId": doc.Root.NodeID, "selector": selector}, &hit); err != nil {
		return fmt.Errorf("upload %q: %w", selector, err)
	}
	if hit.NodeID == 0 {
		return fmt.Errorf("upload %q: no element matched", selector)
	}
	if err := d.session.call(ctx, "DOM.setFileInputFiles", map[string]any{"files": files, "nodeId": hit.NodeID}, nil); err != nil {
		return fmt.Errorf("upload %q: %w", selector, err)
	}
	return nil
}

// Download triggers a file download and waits for it to land. With a selector
// the download starts by clicking that element; with a URL it starts by
// navigating there. The download path is pointed at dir through the browser's
// download behavior, and the wait polls for a new file whose size has
// stopped growing, so a half-written file is not reported as finished.
func (d *cdpDriver) Download(ctx context.Context, selector, url, dir string) (string, error) {
	d.mu.Lock()
	if d.session == nil {
		d.mu.Unlock()
		return "", errors.New("browser has no page")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		d.mu.Unlock()
		return "", err
	}
	before := map[string]bool{}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			before[e.Name()] = true
		}
	}
	behavior := func(method string) error {
		return d.session.call(ctx, method, map[string]any{"behavior": "allow", "downloadPath": dir, "eventsEnabled": true}, nil)
	}
	if err := behavior("Browser.setDownloadBehavior"); err != nil {
		// Older builds only accept the page-scoped spelling.
		if err2 := behavior("Page.setDownloadBehavior"); err2 != nil {
			d.mu.Unlock()
			return "", fmt.Errorf("enable downloads: %w", err)
		}
	}
	var triggerErr error
	if url != "" {
		_, triggerErr = d.navigateLocked(ctx, url)
	} else {
		triggerErr = d.clickLocked(ctx, selector)
	}
	d.mu.Unlock()
	if triggerErr != nil {
		return "", triggerErr
	}
	deadline := time.Now().Add(45 * time.Second)
	lastPath := ""
	lastSize := int64(-1)
	stable := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		newest, newestMod := "", time.Time{}
		for _, e := range entries {
			if before[e.Name()] {
				continue
			}
			info, err := e.Info()
			if err != nil || info.IsDir() {
				continue
			}
			if info.ModTime().After(newestMod) {
				newest, newestMod = e.Name(), info.ModTime()
			}
		}
		if newest == "" {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, newest))
		if err != nil {
			continue
		}
		if newest == lastPath && info.Size() == lastSize {
			stable++
			if stable >= 2 {
				return filepath.Join(dir, newest), nil
			}
		} else {
			stable = 0
			lastPath, lastSize = newest, info.Size()
		}
	}
	if lastPath != "" {
		return filepath.Join(dir, lastPath), fmt.Errorf("download did not settle within 45s; the partial file is kept at %s", filepath.Join(dir, lastPath))
	}
	return "", errors.New("no file appeared within 45s")
}
