package sessiondb

// docs_socket.go is the second-process path for documents. The faze
// engine refuses to open a database whose WAL is live in another
// process, so a CLI export running beside the daemon cannot open the
// store at all. Session records already ride the daemon's unix socket
// for exactly this reason; documents now do too, through the doc ops
// the daemon serves. Direct access stays first: the daemon itself
// never dials its own socket.

import (
	"bufio"
	"ceraa/internal/envs"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"

	"ceraa/internal/agentcap"

	"ceraa/internal/paths"
)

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

// docViaSocket sends one document op to the daemon. A dial failure is
// an error the caller treats as no daemon; an answer is authoritative.
func docViaSocket(op, name, legacyPath string, payload []byte) ([]byte, bool, error) {
	conn, err := net.DialTimeout("unix", paths.SocketPath(), time.Second)
	if err != nil {
		return nil, false, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	hdr, err := json.Marshal(sockDocReq{Op: op, Name: name, Path: legacyPath, Cap: envs.Raw(agentcap.EnvName), DLen: len(payload)})
	if err != nil {
		return nil, false, err
	}
	w := bufio.NewWriter(conn)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(hdr)))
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
	r := bufio.NewReaderSize(conn, 64*1024)
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, false, err
	}
	respHdr := make([]byte, binary.BigEndian.Uint32(lenBuf[:]))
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
