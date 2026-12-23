package miniapp

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	"ceraa/harness/event"
)

// wsMagic is the GUID RFC 6455 mixes into the accept key.
const wsMagic = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Opcodes the transport understands. Only text is ever sent by the server;
// ping/close are exchanged by both ends.
const (
	wsText  = 0x1
	wsClose = 0x8
	wsPing  = 0x9
	wsPong  = 0xA
)

// wsConn is one upgraded connection. Writes are serialized because the reader
// (pong, close) and the event pump both write.
type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	mu   sync.Mutex
}

// writeFrame writes one final, unmasked server frame.
func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var hdr [10]byte
	hdr[0] = 0x80 | opcode
	n := 2
	switch {
	case len(payload) < 126:
		hdr[1] = byte(len(payload))
	case len(payload) <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:], uint16(len(payload)))
		n = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(len(payload)))
		n = 10
	}
	if _, err := c.conn.Write(hdr[:n]); err != nil {
		return err
	}
	_, err := c.conn.Write(payload)
	return err
}

// writeJSON sends one text frame carrying v as JSON.
func (c *wsConn) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(wsText, b)
}

// readFrame reads one client frame. Client frames must be masked; the mask is
// removed here so callers see plain payloads.
func (c *wsConn) readFrame() (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	if !masked {
		return 0, nil, errors.New("client frame is not masked")
	}
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	// The app only ever sends small control payloads; refuse anything that
	// would let one client pin memory.
	if length > 1<<20 {
		return 0, nil, errors.New("client frame too large")
	}
	var mask [4]byte
	if _, err := io.ReadFull(c.br, mask[:]); err != nil {
		return 0, nil, err
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return opcode, payload, nil
}

// headerHas reports whether a comma separated header carries the token.
func headerHas(h http.Header, name, token string) bool {
	for _, part := range strings.Split(h.Get(name), ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// wsFrame is the JSON shape the app receives: the Ceraa event under a stable
// type name, numbered so a reconnecting client can resume after lastSeq.
type wsFrame struct {
	Type string         `json:"type"`
	Seq  int            `json:"seq"`
	Data map[string]any `json:"data"`
}

// handleAppWS upgrades the request and forwards the session's events as JSON
// frames. Incoming text frames are the app's hello/resume; resume is answered
// by replaying nothing yet (the client reconciles from /v1/messages), and
// pings are answered so the connection stays up through proxies.
func (s *Server) handleAppWS(w http.ResponseWriter, r *http.Request) {
	if !s.appGate(w, r) {
		return
	}
	if !headerHas(r.Header, "Connection", "upgrade") || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "That connection did not make sense. Refresh and try again.", http.StatusBadRequest)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "That connection did not make sense. Refresh and try again.", http.StatusBadRequest)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "That connection could not be opened. Refresh and try again.", http.StatusInternalServerError)
		return
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	sum := sha1.Sum([]byte(key + wsMagic))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n"); err != nil {
		return
	}
	c := &wsConn{conn: conn, br: brw.Reader}

	var events <-chan event.Event
	if s.cfg.Bus != nil {
		events = s.cfg.Bus.Subscribe(s.cfg.SessionID, 64)
		defer s.cfg.Bus.Unsubscribe(s.cfg.SessionID, events)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			op, payload, err := c.readFrame()
			if err != nil {
				return
			}
			switch op {
			case wsPing:
				_ = c.writeFrame(wsPong, payload)
			case wsClose:
				_ = c.writeFrame(wsClose, payload)
				return
			}
		}
	}()

	seq := 0
	for {
		select {
		case <-done:
			return
		case e, ok := <-events:
			if !ok {
				return
			}
			seq++
			if err := c.writeJSON(wsFrame{Type: string(e.Type), Seq: seq, Data: e.Data}); err != nil {
				return
			}
		}
	}
}
