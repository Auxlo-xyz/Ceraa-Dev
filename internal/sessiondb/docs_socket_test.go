package sessiondb

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// A second process beside a live daemon cannot open the faze database:
// the engine refuses the live WAL. Documents must ride the daemon's
// socket instead, which is what makes a bash-driven session export
// work while the daemon holds the store. The fake daemon here answers
// doc ops; CERAA_FAZE_DIR points at a regular file so the direct open
// fails the way the live-WAL refusal does.
func TestDocsRideSocketWhenDatabaseRefuses(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	blocker := filepath.Join(home, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CERAA_FAZE_DIR", blocker)
	if _, err := DB(); err == nil {
		t.Fatal("direct open should fail against a regular file")
	}

	sockDir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(sockDir, "session.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	docs := map[string][]byte{"goal/x/s1": []byte(`{"goal":"ship"}`)}
	go func() {
		for {
			conn, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				var lenBuf [4]byte
				if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
					return
				}
				hdr := make([]byte, binary.BigEndian.Uint32(lenBuf[:]))
				if _, err := io.ReadFull(r, hdr); err != nil {
					return
				}
				var req sockDocReq
				if err := json.Unmarshal(hdr, &req); err != nil {
					return
				}
				var payload []byte
				if req.DLen > 0 {
					payload = make([]byte, req.DLen)
					if _, err := io.ReadFull(r, payload); err != nil {
						return
					}
				}
				resp := sockDocResp{OK: true}
				var out []byte
				switch req.Op {
				case "doc-get":
					out, resp.Found = docs[req.Name]
					resp.DLen = len(out)
				case "doc-put":
					docs[req.Name] = payload
				case "doc-delete":
					delete(docs, req.Name)
				}
				rh, _ := json.Marshal(resp)
				w := bufio.NewWriter(conn)
				binary.BigEndian.PutUint32(lenBuf[:], uint32(len(rh)))
				_, _ = w.Write(lenBuf[:])
				_, _ = w.Write(rh)
				_, _ = w.Write(out)
				_ = w.Flush()
			}(conn)
		}
	}()

	raw, ok, err := DocLoad("goal/x/s1", filepath.Join(home, "s1.goal.json"))
	if err != nil || !ok || string(raw) != `{"goal":"ship"}` {
		t.Fatalf("DocLoad via socket = %q, %v, %v", raw, ok, err)
	}
	if err := DocPut("goal/x/s2", []byte(`{"goal":"next"}`)); err != nil {
		t.Fatalf("DocPut via socket: %v", err)
	}
	if string(docs["goal/x/s2"]) != `{"goal":"next"}` {
		t.Fatalf("daemon did not receive put: %q", docs["goal/x/s2"])
	}
	if err := DocDelete("goal/x/s2"); err != nil {
		t.Fatalf("DocDelete via socket: %v", err)
	}
	if _, ok, err := DocGet("goal/x/missing"); err != nil || ok {
		t.Fatalf("missing doc = %v, %v", ok, err)
	}
}
