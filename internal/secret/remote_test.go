package secret

// remote_test.go covers the session-socket path: when the daemon holds the
// faze database's flock, a CLI process reads and writes the same encrypted
// entries through the socket instead of failing to open the directory.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"ceraa/internal/paths"
	"ceraa/internal/sessiondb"
)

// stubDaemon answers the secret ops the way the daemon's socket handler does:
// encrypted entries in, encrypted entries out, no plaintext on the wire.
type stubDaemon struct {
	mu      sync.Mutex
	entries map[string]Entry
	puts    []string
	deletes []string
}

func startStubDaemon(t *testing.T, entries map[string]Entry) *stubDaemon {
	t.Helper()
	sock := paths.SocketPath()
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatalf("mkdir socket dir: %v", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	d := &stubDaemon{entries: entries}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sock)
	})
	go func() {
		for {
			conn, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			go d.serve(conn)
		}
	}()
	return d
}

func (d *stubDaemon) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return
	}
	header := make([]byte, binary.BigEndian.Uint32(lenBuf[:]))
	if _, err := io.ReadFull(r, header); err != nil {
		return
	}
	var req remoteRequest
	if err := json.Unmarshal(header, &req); err != nil {
		return
	}
	data := make([]byte, req.DLen)
	if req.DLen > 0 {
		if _, err := io.ReadFull(r, data); err != nil {
			return
		}
	}

	resp := remoteResponse{OK: true}
	var payload []byte
	d.mu.Lock()
	switch req.Op {
	case "secret-snapshot":
		payload, _ = json.Marshal(d.entries)
	case "secret-put":
		var entry Entry
		if err := json.Unmarshal(data, &entry); err != nil {
			resp = remoteResponse{Error: err.Error()}
		} else {
			d.entries[req.Name] = entry
			d.puts = append(d.puts, req.Name)
		}
	case "secret-delete":
		delete(d.entries, req.Name)
		d.deletes = append(d.deletes, req.Name)
	default:
		resp = remoteResponse{Error: "unknown op " + req.Op}
	}
	d.mu.Unlock()

	resp.DLen = len(payload)
	hj, _ := json.Marshal(resp)
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(hj)))
	w := bufio.NewWriter(conn)
	_, _ = w.Write(lenBuf[:])
	_, _ = w.Write(hj)
	if len(payload) > 0 {
		_, _ = w.Write(payload)
	}
	_ = w.Flush()
}

func TestRemoteStoreRoundTrip(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	key := bytes.Repeat([]byte{7}, 32)
	enc, nonce, err := encrypt(key, "existing", "existing-value")
	if err != nil {
		t.Fatal(err)
	}
	d := startStubDaemon(t, map[string]Entry{"existing": {Encrypted: enc, Nonce: nonce, V: 2}})

	remote, loaded, err := dialRemote()
	if err != nil {
		t.Fatalf("dialRemote: %v", err)
	}
	if _, ok := loaded["existing"]; !ok {
		t.Fatal("snapshot did not carry the daemon's entry")
	}

	mu.Lock()
	defaultStore = &store{key: key, entries: loaded, remote: remote}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		defaultStore = nil
		mu.Unlock()
	})

	if v, err := Get("existing"); err != nil || v != "existing-value" {
		t.Fatalf("Get = %q, %v; want existing-value", v, err)
	}

	if err := Set("new-key", "new-value"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	d.mu.Lock()
	stored, ok := d.entries["new-key"]
	d.mu.Unlock()
	if !ok {
		t.Fatal("Set did not reach the daemon")
	}
	if v, err := decryptEntry(key, "new-key", stored); err != nil || v != "new-value" {
		t.Fatalf("daemon holds %q, %v; want new-value", v, err)
	}

	if err := Delete("existing"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	d.mu.Lock()
	_, still := d.entries["existing"]
	d.mu.Unlock()
	if still {
		t.Fatal("Delete did not reach the daemon")
	}
}

func TestInitFallsBackToTheDaemonSocket(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	t.Setenv("CERAA_SESSION_FILE", filepath.Join(home, "sessions"))
	t.Setenv("CERAA_FAZE_DIR", "")
	keyFile := filepath.Join(home, "sessions", "secret.key")
	secretFile := filepath.Join(home, "sessions", "secrets.json")

	key, err := loadOrCreateKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	enc, nonce, err := encrypt(key, "remote-key", "from-daemon")
	if err != nil {
		t.Fatal(err)
	}
	startStubDaemon(t, map[string]Entry{"remote-key": {Encrypted: enc, Nonce: nonce, V: 2}})

	// Make the direct open fail the way the daemon's flock makes it fail:
	// the database path is not a directory. Init cannot tell the causes
	// apart, and the fallback it takes is the same for any open error.
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sessions", "faze"), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sessiondb.Close(); err != nil {
		t.Fatalf("close cached sessiondb: %v", err)
	}

	if err := Init(keyFile, secretFile); err != nil {
		t.Fatalf("Init did not fall back to the socket: %v", err)
	}
	t.Cleanup(func() {
		mu.Lock()
		defaultStore = nil
		mu.Unlock()
	})

	if v, err := Get("remote-key"); err != nil || v != "from-daemon" {
		t.Fatalf("Get = %q, %v; want from-daemon", v, err)
	}
}
