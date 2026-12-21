package tool

// mcpstate.go: where mcp state lives.
//
// One source of truth: the session database. The operator's mcps.yaml,
// the trust decisions and the auto lane's manifest are documents in the faze
// store's doc namespace, the same home goals, evaluations and archives use.
// The files under the data dir survive only as legacy import paths: a file
// that reads back is imported once and removed, and a file strictly newer
// than the stored document wins, so a hand edit while the bot runs is never
// shadowed by a stale copy.
//
// The operator CLI runs outside the bot process and the faze directory is
// single-process, so when the bot is live the CLI reaches the same documents
// over session.sock instead of opening the database. Direct access is the
// fallback when no daemon is serving.

import (
	"bufio"
	"ceraa/internal/envs"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"

	"ceraa/harness/sessionstore"
	"ceraa/internal/agentcap"
	"ceraa/internal/paths"
	"ceraa/internal/sessiondb"
)

const (
	docMcpsConfig = "mcps/config"
	docMcpsTrust  = "mcps/trust"
	docMcpsAuto   = "mcps/auto"
)

// sockDocReq mirrors the session socket's request header for the document
// ops. It stays local on purpose: the wire contract is the daemon's, not an
// API this package owns.
type sockDocReq struct {
	Op   string `json:"op"`
	Name string `json:"name,omitempty"`
	Path string `json:"path,omitempty"`
	Cap  string `json:"cap,omitempty"`
	DLen int    `json:"dlen,omitempty"`
}

type sockDocResp struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Found bool   `json:"found,omitempty"`
	DLen  int    `json:"dlen,omitempty"`
}

// docViaSocket sends one document op over session.sock. A dial failure
// returns err != nil and the caller falls back to direct access; an answer
// from the daemon is authoritative, including its error.
func docViaSocket(op, name, legacyPath string, payload []byte) ([]byte, bool, error) {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{
		Name: filepath.Join(paths.DataDir(), sessionstore.SocketName),
		Net:  "unix",
	})
	if err != nil {
		return nil, false, err
	}
	defer conn.Close()
	hdr, err := json.Marshal(sockDocReq{Op: op, Name: name, Path: legacyPath, Cap: envs.Raw(agentcap.EnvName), DLen: len(payload)})
	if err != nil {
		return nil, false, err
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(hdr)))
	w := bufio.NewWriter(conn)
	if _, err := w.Write(lenBuf[:]); err != nil {
		return nil, false, err
	}
	if _, err := w.Write(hdr); err != nil {
		return nil, false, err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return nil, false, err
		}
	}
	if err := w.Flush(); err != nil {
		return nil, false, err
	}
	r := bufio.NewReader(conn)
	var respLen [4]byte
	if _, err := io.ReadFull(r, respLen[:]); err != nil {
		return nil, false, err
	}
	respHdr := make([]byte, binary.BigEndian.Uint32(respLen[:]))
	if _, err := io.ReadFull(r, respHdr); err != nil {
		return nil, false, err
	}
	var resp sockDocResp
	if err := json.Unmarshal(respHdr, &resp); err != nil {
		return nil, false, err
	}
	var data []byte
	if resp.DLen > 0 {
		data = make([]byte, resp.DLen)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, false, err
		}
	}
	if !resp.OK {
		return nil, false, fmt.Errorf("session socket: %s", resp.Error)
	}
	return data, resp.Found, nil
}

// mcpStateLoad reads an mcp document, the socket first so a CLI call
// lands on the daemon's copy, the database direct when no daemon serves.
func mcpStateLoad(name, legacyPath string) ([]byte, bool, error) {
	if raw, ok, err := docViaSocket("doc-get", name, legacyPath, nil); err == nil {
		return raw, ok, nil
	}
	return sessiondb.DocLoad(name, legacyPath)
}

// mcpStateSave writes an mcp document the same way.
func mcpStateSave(name string, raw []byte) error {
	if _, _, err := docViaSocket("doc-put", name, "", raw); err == nil {
		return nil
	}
	return sessiondb.DocPut(name, raw)
}

// mcpStateDelete removes an mcp document the same way.
func mcpStateDelete(name string) error {
	if _, _, err := docViaSocket("doc-delete", name, "", nil); err == nil {
		return nil
	}
	return sessiondb.DocDelete(name)
}
