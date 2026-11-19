package sessionstore

// socket.go lets a process that cannot open the faze database reach the one
// the daemon holds. The daemon serves the storage interface on a local unix
// socket; a CLI dials it, and only when nothing answers does it open the
// database directly.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"ceraa/internal/logger"
	"ceraa/internal/paths"
)

// SocketName is the file name of the session socket under the data dir.
const SocketName = "session.sock"

func socketPath() (string, error) {
	return filepath.Join(paths.DataDir(), SocketName), nil
}

// sockRequest is one operation over the session socket. Data carries the
// session record on save and comes back on load.
type sockRequest struct {
	Op   string `json:"op"`
	ID   string `json:"id,omitempty"`
	Data []byte `json:"data,omitempty"`
}

type sockResponse struct {
	OK    bool     `json:"ok"`
	Error string   `json:"error,omitempty"`
	Data  []byte   `json:"data,omitempty"`
	Found bool     `json:"found,omitempty"`
	MT    int64    `json:"mtime_nanos,omitempty"`
	IDs   []string `json:"ids,omitempty"`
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
	dec := json.NewDecoder(conn)
	enc := json.NewEncoder(conn)
	for {
		var req sockRequest
		if err := dec.Decode(&req); err != nil {
			return
		}
		if err := enc.Encode(answerSock(&req, st)); err != nil {
			return
		}
	}
}

func answerSock(req *sockRequest, st storage) sockResponse {
	switch req.Op {
	case "load":
		data, err := st.Load(req.ID)
		if os.IsNotExist(err) {
			return sockResponse{OK: true}
		}
		if err != nil {
			return sockResponse{Error: err.Error()}
		}
		return sockResponse{OK: true, Data: data, Found: true}
	case "save":
		if err := st.Save(req.ID, req.Data); err != nil {
			return sockResponse{Error: err.Error()}
		}
		return sockResponse{OK: true}
	case "delete":
		if err := st.Delete(req.ID); err != nil {
			return sockResponse{Error: err.Error()}
		}
		return sockResponse{OK: true}
	case "exists":
		return sockResponse{OK: true, Found: st.Exists(req.ID)}
	case "modified":
		mt, err := st.Modified(req.ID)
		if err != nil {
			return sockResponse{Error: err.Error()}
		}
		return sockResponse{OK: true, Found: true, MT: mt.UnixNano()}
	case "list":
		ids, err := st.List()
		if err != nil {
			return sockResponse{Error: err.Error()}
		}
		return sockResponse{OK: true, IDs: ids}
	}
	return sockResponse{Error: "unknown op " + req.Op}
}

// socketStorage speaks the session socket protocol: one request, one
// response, a fresh connection per call. A unix connect is cheap, and a
// per-call connection leaves nothing half-open when the daemon goes away.
type socketStorage struct {
	sock string
}

// dialSessionSocket returns a socket-backed storage when the daemon's socket
// answers, and false when it does not, leaving the direct faze open as the
// fallback.
func dialSessionSocket(sock string) (socketStorage, bool) {
	conn, err := net.DialTimeout("unix", sock, 300*time.Millisecond)
	if err != nil {
		return socketStorage{}, false
	}
	// Probe with a cheap op, so a socket file with nothing behind it does not
	// pass as a server.
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		_ = conn.Close()
		return socketStorage{}, false
	}
	if err := json.NewEncoder(conn).Encode(sockRequest{Op: "exists", ID: "probe"}); err != nil {
		_ = conn.Close()
		return socketStorage{}, false
	}
	var resp sockResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil || !resp.OK {
		_ = conn.Close()
		return socketStorage{}, false
	}
	_ = conn.Close()
	return socketStorage{sock: sock}, true
}

func (s socketStorage) call(req sockRequest) (sockResponse, error) {
	conn, err := net.DialTimeout("unix", s.sock, time.Second)
	if err != nil {
		return sockResponse{}, fmt.Errorf("connect session socket: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
		return sockResponse{}, err
	}
	if err := json.NewEncoder(conn).Encode(&req); err != nil {
		return sockResponse{}, err
	}
	var resp sockResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return sockResponse{}, err
	}
	if resp.Error != "" {
		return sockResponse{}, errors.New(resp.Error)
	}
	return resp, nil
}

func (s socketStorage) Load(id string) ([]byte, error) {
	resp, err := s.call(sockRequest{Op: "load", ID: id})
	if err != nil {
		return nil, err
	}
	if !resp.Found {
		return nil, os.ErrNotExist
	}
	return resp.Data, nil
}

func (s socketStorage) Save(id string, data []byte) error {
	_, err := s.call(sockRequest{Op: "save", ID: id, Data: data})
	return err
}

func (s socketStorage) Delete(id string) error {
	_, err := s.call(sockRequest{Op: "delete", ID: id})
	return err
}

func (s socketStorage) Exists(id string) bool {
	resp, err := s.call(sockRequest{Op: "exists", ID: id})
	return err == nil && resp.Found
}

func (s socketStorage) Modified(id string) (time.Time, error) {
	resp, err := s.call(sockRequest{Op: "modified", ID: id})
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, resp.MT), nil
}

func (s socketStorage) List() ([]string, error) {
	resp, err := s.call(sockRequest{Op: "list"})
	if err != nil {
		return nil, err
	}
	return resp.IDs, nil
}
