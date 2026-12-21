package sessionstore

// socket.go lets a process that cannot open the faze database reach the one
// the daemon holds. The daemon serves the storage interface on a local unix
// socket; a CLI locked out of the database dials it, and only when nothing
// answers does it open the database directly.
//
// The wire carries a 4-byte big-endian header length, the JSON header, then
// the raw payload when the header declares one. Record bytes ride raw rather
// than base64 inside JSON: a 13 MB record otherwise costs its size again as
// a base64 string plus a second allocation decoding it, on both ends, on
// every call.

import (
	"bufio"
	"ceraa/internal/envs"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ceraa/internal/agentcap"
	"ceraa/internal/logger"
	"ceraa/internal/paths"
	"ceraa/internal/secret"
)

// SocketName is the file name of the session socket under the session dir.
const SocketName = paths.SocketName

// maxHeader and maxPayload bound what a frame may claim, so a garbage length
// cannot drive a giant allocation. Real headers are tiny; a record payload is
// legitimately tens of megabytes.
const (
	maxHeader  = 1 << 20
	maxPayload = 1 << 29
)

func socketPath() (string, error) {
	return paths.SocketPath(), nil
}

// CascadeDeleteFunc performs a full cascade delete in the daemon
// process, where bridge state and in-memory caches live. The telegram
// package registers it; the socket serves it to the operator CLI so a
// CLI delete while the daemon runs behaves exactly like a mini app
// delete. Descendants never reach it: authorizeSock does not list it.
type CascadeDeleteFunc func(id string) ([]string, error)

var cascadeDelete CascadeDeleteFunc

// RegisterCascadeDelete installs the daemon-side cascade handler.
func RegisterCascadeDelete(fn CascadeDeleteFunc) { cascadeDelete = fn }

// CascadeDeleteRemote asks a running daemon to cascade-delete id over
// the session socket. handled is false when no daemon answers, so the
// caller falls back to deleting directly.
func CascadeDeleteRemote(id string) (deleted []string, handled bool, err error) {
	sock, serr := socketPath()
	if serr != nil {
		return nil, false, nil
	}
	st, ok := dialSessionSocket(sock)
	if !ok {
		return nil, false, nil
	}
	resp, _, cerr := st.call(&sockRequest{Op: "cascade-delete", ID: id}, nil)
	if cerr != nil {
		return nil, true, cerr
	}
	return resp.IDs, true, nil
}

// sockRequest is one operation over the session socket. On save the record
// bytes ride after the header; load returns them the same way. The Data the
// callers hold goes through call's payload argument, never through this
// struct's JSON.
type sockRequest struct {
	Op   string `json:"op"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Path string `json:"path,omitempty"`
	// Cap is the agent-shell capability, when the caller carries one.
	// Descendants of the daemon (mcp children, agent shells) are
	// authorized by it alone; see authorizeSock.
	Cap  string `json:"cap,omitempty"`
	DLen int    `json:"dlen,omitempty"`
}

type sockResponse struct {
	OK    bool     `json:"ok"`
	Error string   `json:"error,omitempty"`
	Found bool     `json:"found,omitempty"`
	MT    int64    `json:"mtime_nanos,omitempty"`
	IDs   []string `json:"ids,omitempty"`
	DLen  int      `json:"dlen,omitempty"`
}

// Serve answers session operations on the local unix socket until ctx ends.
// It is a daemon-side duty: the process that holds the faze database is the
// one that serves it, always over the faze storage.
func Serve(ctx context.Context) error {
	sock, err := socketPath()
	if err != nil {
		return err
	}
	return serveOn(ctx, sock, newFazeStorage())
}

func serveOn(ctx context.Context, sock string, st storage) error {
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		return err
	}
	// A socket file left behind by a crash would block the bind.
	_ = os.Remove(sock)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return fmt.Errorf("listen session socket: %w", err)
	}
	// Only processes of the same account should reach the daemon's session
	// database.
	if cerr := os.Chmod(sock, 0o600); cerr != nil {
		logger.Get().Warn("sessionstore: chmod socket: " + cerr.Error())
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			// A closed listener after the context ended is the normal
			// shutdown; anything else is a real accept failure.
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept session socket: %w", err)
		}
		go serveSessionConn(conn, st)
	}
}

func serveSessionConn(conn net.Conn, st storage) {
	defer conn.Close()
	descendant := peerIsDescendant(peerPID(conn))
	r := bufio.NewReaderSize(conn, 64*1024)
	w := bufio.NewWriter(conn)
	for {
		var req sockRequest
		data, err := readRequest(r, &req)
		if err != nil {
			return
		}
		resp, out := answerSock(&req, data, st, descendant)
		if err := writeResponse(w, &resp, out); err != nil {
			return
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

// authorizeSock decides what a daemon descendant may ask the socket.
// The operator's CLI runs outside the daemon's tree and keeps full
// access. A descendant (auto-installed mcp, agent shell, anything the
// daemon spawned) gets only what its agent capability grants: export
// its own session, import dry-run, and for owner scope a real import.
// Secret ops, session listing and deletion, and mcp trust/config docs
// are never descendant ops, capability or not, so an mcp cannot approve
// itself or read the secret store through the socket.
func authorizeSock(req *sockRequest, descendant bool) bool {
	if !descendant {
		return true
	}
	switch req.Op {
	case "ping", "cap-check":
		return true
	case "load", "modified":
		return agentcap.Check(req.Cap, agentcap.OpExportOwn, req.ID)
	case "exists":
		return agentcap.Check(req.Cap, agentcap.OpExportOwn, req.ID) ||
			agentcap.Check(req.Cap, agentcap.OpImportDryRun, "") ||
			agentcap.Check(req.Cap, agentcap.OpImport, "")
	case "save":
		return agentcap.Check(req.Cap, agentcap.OpImport, "")
	case "doc-get":
		if strings.HasPrefix(req.Name, "mcps/") {
			return false
		}
		if agentcap.Check(req.Cap, agentcap.OpImport, "") {
			return true
		}
		sess, ok := agentcap.Session(req.Cap)
		return ok && agentcap.Check(req.Cap, agentcap.OpExportOwn, sess) &&
			strings.HasSuffix(req.Name, "/"+sess)
	case "doc-put":
		if strings.HasPrefix(req.Name, "mcps/") {
			return false
		}
		return agentcap.Check(req.Cap, agentcap.OpImport, "")
	}
	return false
}

func answerSock(req *sockRequest, data []byte, st storage, descendant bool) (sockResponse, []byte) {
	if !authorizeSock(req, descendant) {
		return sockResponse{Error: "op " + req.Op + " is not available to a daemon descendant without a scoped capability"}, nil
	}
	if req.Op == "ping" {
		return sockResponse{OK: true}, nil
	}
	switch req.Op {
	case "load":
		rec, err := st.Load(req.ID)
		if os.IsNotExist(err) {
			return sockResponse{OK: true}, nil
		}
		if err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true, Found: true, DLen: len(rec)}, rec
	case "save":
		if err := st.Save(req.ID, data); err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true}, nil
	case "delete":
		if err := st.Delete(req.ID); err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true}, nil
	case "cascade-delete":
		if cascadeDelete == nil {
			return sockResponse{Error: "cascade delete is not available in this daemon; restart it and retry"}, nil
		}
		deleted, err := cascadeDelete(req.ID)
		if err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true, IDs: deleted}, nil
	case "exists":
		return sockResponse{OK: true, Found: st.Exists(req.ID)}, nil
	case "modified":
		mt, err := st.Modified(req.ID)
		if err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true, Found: true, MT: mt.UnixNano()}, nil
	case "list":
		ids, err := st.List()
		if err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true, IDs: ids}, nil
	case "cap-check":
		// The CLI asks whether an agent-shell capability grants an op.
		// Minting is deliberately not a socket op: only the daemon
		// process creates capabilities, a shell can only spend one.
		return sockResponse{OK: true, Found: agentcap.Check(req.Name, req.Path, req.ID)}, nil
	case "secret-snapshot":
		// Encrypted entries only: the caller holds the same key file and
		// decrypts locally, so the daemon never hands out plaintext.
		raw, err := secret.Snapshot()
		if err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true}, raw
	case "secret-put":
		if err := secret.PutEntry(req.Name, data); err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true}, nil
	case "secret-delete":
		if err := secret.DeleteEntry(req.Name); err != nil {
			return sockResponse{Error: err.Error()}, nil
		}
		return sockResponse{OK: true}, nil
	case "doc-get", "doc-put", "doc-delete":
		ds, ok := st.(docStorage)
		if !ok {
			return sockResponse{Error: "docs are not served by this storage"}, nil
		}
		switch req.Op {
		case "doc-get":
			raw, found, err := ds.DocGet(req.Name, req.Path)
			if err != nil {
				return sockResponse{Error: err.Error()}, nil
			}
			return sockResponse{OK: true, Found: found}, raw
		case "doc-put":
			if err := ds.DocPut(req.Name, data); err != nil {
				return sockResponse{Error: err.Error()}, nil
			}
			return sockResponse{OK: true}, nil
		default:
			if err := ds.DocDelete(req.Name); err != nil {
				return sockResponse{Error: err.Error()}, nil
			}
			return sockResponse{OK: true}, nil
		}
	}
	return sockResponse{Error: "unknown op " + req.Op}, nil
}

// docStorage is the optional document side-door. Documents in the session
// database (mcp state, goals, the rest of the doc namespace) are not
// session records, so only a backend that holds the faze database answers
// them. They are served over the socket so a caller that cannot open the
// database while this process holds it still reaches the same bytes.
type docStorage interface {
	DocGet(name, legacyPath string) ([]byte, bool, error)
	DocPut(name string, data []byte) error
	DocDelete(name string) error
}

// writeFrame writes one header JSON blob, then the payload when there is
// one, each behind a 4-byte big-endian length.
func writeFrame(w *bufio.Writer, header []byte, data []byte) error {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(header)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	if len(data) > 0 {
		// The payload length rides in the header's dlen, not a second
		// prefix; readers trust the header and read dlen bytes raw.
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	return nil
}

func writeResponse(w *bufio.Writer, resp *sockResponse, data []byte) error {
	resp.DLen = len(data)
	hj, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return writeFrame(w, hj, data)
}

func readRequest(r *bufio.Reader, req *sockRequest) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n > maxHeader {
		return nil, fmt.Errorf("session socket: header too large: %d", n)
	}
	hj := make([]byte, n)
	if _, err := io.ReadFull(r, hj); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(hj, req); err != nil {
		return nil, err
	}
	return readPayload(r, req.DLen)
}

func readResponse(r *bufio.Reader, resp *sockResponse) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n > maxHeader {
		return nil, fmt.Errorf("session socket: header too large: %d", n)
	}
	hj := make([]byte, n)
	if _, err := io.ReadFull(r, hj); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(hj, resp); err != nil {
		return nil, err
	}
	return readPayload(r, resp.DLen)
}

func readPayload(r *bufio.Reader, dlen int) ([]byte, error) {
	if dlen == 0 {
		return nil, nil
	}
	if dlen > maxPayload {
		return nil, fmt.Errorf("session socket: payload too large: %d", dlen)
	}
	data := make([]byte, dlen)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	return data, nil
}

// socketStorage speaks the session socket protocol: one framed request, one
// framed response, a fresh connection per call. A unix connect is cheap, and
// a per-call connection leaves nothing half-open when the daemon goes away.
type socketStorage struct {
	sock string
}

// dialSessionSocket returns a socket-backed storage when the daemon answers
// the framed protocol, and false when it does not, leaving the direct faze
// open as the fallback.
func dialSessionSocket(sock string) (socketStorage, bool) {
	conn, err := net.DialTimeout("unix", sock, 300*time.Millisecond)
	if err != nil {
		return socketStorage{}, false
	}
	defer conn.Close()
	// Probe with a cheap op, so a socket file with nothing behind it does not
	// pass as a server.
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return socketStorage{}, false
	}
	w := bufio.NewWriter(conn)
	hj, err := json.Marshal(sockRequest{Op: "ping"})
	if err != nil {
		return socketStorage{}, false
	}
	if err := writeFrame(w, hj, nil); err != nil {
		return socketStorage{}, false
	}
	if err := w.Flush(); err != nil {
		return socketStorage{}, false
	}
	r := bufio.NewReaderSize(conn, 64*1024)
	var resp sockResponse
	if _, err := readResponse(r, &resp); err != nil || !resp.OK {
		return socketStorage{}, false
	}
	return socketStorage{sock: sock}, true
}

func (s socketStorage) call(req *sockRequest, data []byte) (sockResponse, []byte, error) {
	conn, err := net.DialTimeout("unix", s.sock, time.Second)
	if err != nil {
		return sockResponse{}, nil, fmt.Errorf("connect session socket: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
		return sockResponse{}, nil, err
	}
	req.DLen = len(data)
	if req.Cap == "" {
		req.Cap = envs.Raw(agentcap.EnvName)
	}
	hj, err := json.Marshal(req)
	if err != nil {
		return sockResponse{}, nil, err
	}
	w := bufio.NewWriter(conn)
	if err := writeFrame(w, hj, data); err != nil {
		return sockResponse{}, nil, err
	}
	if err := w.Flush(); err != nil {
		return sockResponse{}, nil, err
	}
	r := bufio.NewReaderSize(conn, 64*1024)
	var resp sockResponse
	out, err := readResponse(r, &resp)
	if err != nil {
		return sockResponse{}, nil, err
	}
	if resp.Error != "" {
		return sockResponse{}, nil, errors.New(resp.Error)
	}
	return resp, out, nil
}

func (s socketStorage) Load(id string) ([]byte, error) {
	resp, out, err := s.call(&sockRequest{Op: "load", ID: id}, nil)
	if err != nil {
		return nil, err
	}
	if !resp.Found {
		return nil, os.ErrNotExist
	}
	return out, nil
}

func (s socketStorage) Save(id string, data []byte) error {
	_, _, err := s.call(&sockRequest{Op: "save", ID: id}, data)
	return err
}

func (s socketStorage) Delete(id string) error {
	_, _, err := s.call(&sockRequest{Op: "delete", ID: id}, nil)
	return err
}

func (s socketStorage) Exists(id string) bool {
	resp, _, err := s.call(&sockRequest{Op: "exists", ID: id}, nil)
	return err == nil && resp.Found
}

func (s socketStorage) Modified(id string) (time.Time, error) {
	resp, _, err := s.call(&sockRequest{Op: "modified", ID: id}, nil)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, resp.MT), nil
}

func (s socketStorage) List() ([]string, error) {
	resp, _, err := s.call(&sockRequest{Op: "list"}, nil)
	if err != nil {
		return nil, err
	}
	return resp.IDs, nil
}
