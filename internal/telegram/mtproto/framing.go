package mtproto

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"ceraa/internal/telegram/tl"
)

// Intermediate transport framing, ported from gotd/td/proto/codec and
// gotd/td/transport. The client starts with the 0xeeeeeeee tag, then each
// message is a 4-byte little-endian length followed by the payload.

var intermediateStart = [4]byte{0xee, 0xee, 0xee, 0xee}

// maxMessageSize is the maximum MTProto transport message size.
const maxMessageSize = 1 << 24 // 16 MB

type framedConn struct {
	conn net.Conn

	writeMux sync.Mutex
	readMux  sync.Mutex
}

// dialFramed dials through the dialer and performs the intermediate
// transport handshake (writes the protocol tag).
func dialFramed(ctx context.Context, dialer Dialer) (*framedConn, error) {
	nc, err := dialer(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := nc.Write(intermediateStart[:]); err != nil {
		_ = nc.Close()
		return nil, err
	}
	return &framedConn{conn: nc}, nil
}

func setDeadline(nc net.Conn, ctx context.Context) error {
	if err := nc.SetDeadline(time.Time{}); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		return nc.SetDeadline(deadline)
	}
	return nil
}

// Send writes one framed message.
func (f *framedConn) Send(ctx context.Context, b *tl.Buffer) error {
	if b.Len() == 0 || b.Len() > maxMessageSize {
		return fmt.Errorf("invalid message length %d", b.Len())
	}
	if b.Len()%4 != 0 {
		return fmt.Errorf("payload is not aligned, expected align by 4")
	}

	f.writeMux.Lock()
	defer f.writeMux.Unlock()

	if err := setDeadline(f.conn, ctx); err != nil {
		return err
	}
	hdr := make([]byte, 4)
	binary.LittleEndian.PutUint32(hdr, uint32(b.Len()))
	if _, err := f.conn.Write(hdr); err != nil {
		return err
	}
	_, err := f.conn.Write(b.Buf)
	return err
}

// Recv reads one framed message. A four-byte payload is a transport-level
// protocol error code (e.g. -404), reported as *ProtocolErr.
func (f *framedConn) Recv(ctx context.Context, b *tl.Buffer) error {
	f.readMux.Lock()
	defer f.readMux.Unlock()

	if err := setDeadline(f.conn, ctx); err != nil {
		return err
	}
	var lb [4]byte
	if _, err := io.ReadFull(f.conn, lb[:]); err != nil {
		return err
	}
	n := binary.LittleEndian.Uint32(lb[:])
	if n == 0 || n > maxMessageSize {
		return fmt.Errorf("invalid message length %d", n)
	}
	b.ResetN(int(n))
	if _, err := io.ReadFull(f.conn, b.Buf); err != nil {
		return err
	}
	if b.Len() == tl.Word {
		code, err := b.Int32()
		if err != nil {
			return err
		}
		return &ProtocolErr{Code: -code}
	}
	return nil
}

// Close closes the underlying connection.
func (f *framedConn) Close() error { return f.conn.Close() }
