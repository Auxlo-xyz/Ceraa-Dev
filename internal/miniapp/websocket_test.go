package miniapp

import (
	"bufio"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ceraa/harness/event"
)

// The frame codec reads a masked client frame and writes an unmasked server
// one, which is exactly the asymmetry RFC 6455 requires.
func TestWSFrameCodec(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	c := &wsConn{conn: server, br: bufio.NewReader(server)}

	go func() {
		payload := []byte("hello")
		mask := [4]byte{1, 2, 3, 4}
		frame := []byte{0x80 | wsText, 0x80 | byte(len(payload)), 1, 2, 3, 4}
		for i, b := range payload {
			frame = append(frame, b^mask[i%4])
		}
		_, _ = client.Write(frame)
	}()

	op, payload, err := c.readFrame()
	if err != nil || op != wsText || string(payload) != "hello" {
		t.Fatalf("readFrame = %d %q %v", op, payload, err)
	}
}

// The handshake answers with the RFC 6455 accept key for the sample nonce,
// and bus events then arrive as JSON text frames.
func TestAppWSHandshakeAndPush(t *testing.T) {
	bus := event.New()
	srv := httptest.NewServer(New(Config{AppToken: "tok", SessionID: "web", Bus: bus, FilesDir: t.TempDir()}).Handler())
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// The token goes through the format verb rather than sitting in the
	// literal after the scheme: a redaction sweep over the tree once
	// replaced that literal with a placeholder, leaving a header line
	// with no colon that the server refused with a bare 400.
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer %s\r\n\r\n", addr, "tok")
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		t.Fatalf("handshake status = %q, %v", status, err)
	}
	var accept string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(strings.ToLower(line), "sec-websocket-accept:") {
			accept = strings.TrimSpace(line[len("sec-websocket-accept:"):])
		}
		if line == "\r\n" {
			break
		}
	}
	if accept != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("accept = %q, want the RFC sample", accept)
	}

	bus.Publish(event.Event{Type: event.TypeContent, SessionID: "web", Data: map[string]any{"delta": "hi"}})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	hdr := make([]byte, 2)
	if _, err := br.Read(hdr); err != nil {
		t.Fatal(err)
	}
	if hdr[0]&0x0f != wsText {
		t.Fatalf("opcode = %d, want text", hdr[0]&0x0f)
	}
	payload := make([]byte, int(hdr[1]&0x7f))
	if _, err := br.Read(payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `"delta":"hi"`) || !strings.Contains(string(payload), `"seq":1`) {
		t.Fatalf("frame = %s", payload)
	}
}
