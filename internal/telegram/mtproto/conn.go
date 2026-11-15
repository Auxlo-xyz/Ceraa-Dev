package mtproto

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"ceraa/internal/telegram/tl"
)

// Minimal MTProto 2.0 client transport, ported from gotd/td/mtproto +
// gotd/td/exchange + gotd/td/proto with the dependencies that pull fat into
// the binary removed. Only the surface internal/telegram needs is kept:
// connect (with DH key exchange or a restored key), RPC invoke with salt
// retry, ping keep-alive, acks, salt rotation and session callbacks.

// Handler will be called on received messages.
type Handler interface {
	OnMessage(b *tl.Buffer) error
	OnSession(session Session) error
}

// Dialer creates the raw transport connection.
type Dialer func(ctx context.Context) (net.Conn, error)

// Session represents connection state.
type Session struct {
	ID      int64
	Key     AuthKey
	Salt    int64
	PermKey AuthKey // always zero here; kept for call-site compatibility
}

// Options of Conn.
type Options struct {
	DC                int
	Key               AuthKey
	Salt              int64
	Handler           Handler
	Random            io.Reader
	DialTimeout       time.Duration
	ExchangeTimeout   time.Duration
	SaltFetchInterval time.Duration
	PingTimeout       time.Duration
	PingInterval      time.Duration
	CompressThreshold int
}

func (opt *Options) setDefaults() {
	if opt.DC == 0 {
		opt.DC = 2
	}
	if opt.Random == nil {
		opt.Random = rand.Reader
	}
	if opt.DialTimeout == 0 {
		opt.DialTimeout = 35 * time.Second
	}
	if opt.ExchangeTimeout == 0 {
		opt.ExchangeTimeout = time.Minute
	}
	if opt.SaltFetchInterval == 0 {
		opt.SaltFetchInterval = time.Hour
	}
	if opt.PingTimeout == 0 {
		opt.PingTimeout = 15 * time.Second
	}
	if opt.PingInterval == 0 {
		opt.PingInterval = time.Minute
	}
	if opt.CompressThreshold == 0 {
		opt.CompressThreshold = 1024
	}
	if opt.Handler == nil {
		opt.Handler = nopHandler{}
	}
}

type nopHandler struct{}

func (nopHandler) OnMessage(*tl.Buffer) error { return nil }
func (nopHandler) OnSession(Session) error    { return nil }

// Conn represents an MTProto client connection to Telegram.
type Conn struct {
	dc      int
	dialer  Dialer
	conn    *framedConn
	handler Handler
	rand    io.Reader

	messageID    *messageIDGen
	messageIDBuf *messageIDBuf

	sessionMux sync.RWMutex
	authKey    AuthKey
	salt       int64
	sessionID  int64
	salts      []futureSalt

	sentContentMessages int32
	reqMux              sync.Mutex

	pendingMux sync.Mutex
	pending    map[int64]chan pendingResult

	ackMux sync.Mutex
	acks   []int64

	pingMux sync.Mutex
	pings   map[int64]chan struct{}

	gotSession     chan struct{}
	gotSessionOnce sync.Once

	exchangeLock sync.RWMutex

	compressThreshold int
	dialTimeout       time.Duration
	exchangeTimeout   time.Duration
	saltFetchInterval time.Duration
	pingTimeout       time.Duration
	pingInterval      time.Duration

	ran    atomic.Bool
	closed atomic.Bool
}

type pendingResult struct {
	body []byte
	err  error
}

// New creates new unstarted connection.
func New(dialer Dialer, opt Options) *Conn {
	opt.setDefaults()
	return &Conn{
		dc:                opt.DC,
		dialer:            dialer,
		handler:           opt.Handler,
		rand:              opt.Random,
		messageID:         newMessageIDGen(),
		messageIDBuf:      newMessageIDBuf(100),
		pending:           make(map[int64]chan pendingResult),
		pings:             make(map[int64]chan struct{}),
		gotSession:        make(chan struct{}),
		authKey:           opt.Key,
		salt:              opt.Salt,
		compressThreshold: opt.CompressThreshold,
		dialTimeout:       opt.DialTimeout,
		exchangeTimeout:   opt.ExchangeTimeout,
		saltFetchInterval: opt.SaltFetchInterval,
		pingTimeout:       opt.PingTimeout,
		pingInterval:      opt.PingInterval,
	}
}

func (c *Conn) closeConn() {
	if c.closed.Swap(true) {
		return
	}
	c.sessionMux.RLock()
	fc := c.conn
	c.sessionMux.RUnlock()
	if fc != nil {
		_ = fc.Close()
	}
}

// Run connects and runs the connection until the context is done or one of
// the background loops fails, calling f once the connection is ready.
func (c *Conn) Run(ctx context.Context, f func(ctx context.Context) error) error {
	if !c.ran.CompareAndSwap(false, true) {
		return errorString("do Run on closed connection")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := c.connect(ctx); err != nil {
		return err
	}

	loopErr := make(chan error, 4)
	var loopWG sync.WaitGroup
	loop := func(fn func(ctx context.Context) error) {
		loopWG.Add(1)
		go func() {
			defer loopWG.Done()
			loopErr <- fn(ctx)
		}()
	}
	loop(c.readLoop)
	loop(c.pingLoop)
	loop(c.ackLoop)
	loop(c.saltLoop)

	fDone := make(chan error, 1)
	go func() { fDone <- f(ctx) }()

	// Wake on the first loop failure, or on user function completion.
	for i := 0; i < 4; i++ {
		select {
		case err := <-loopErr:
			if err == nil || errors.Is(err, context.Canceled) {
				continue
			}
			cancel()
			c.closeConn()
			<-fDone
			loopWG.Wait()
			return fmt.Errorf("loop: %w", err)
		case err := <-fDone:
			cancel()
			c.closeConn()
			loopWG.Wait()
			return err
		}
	}
	cancel()
	c.closeConn()
	return <-fDone
}

// connect dials and either restores the stored auth key or runs the DH
// exchange to create one.
func (c *Conn) connect(ctx context.Context) error {
	connectCtx := ctx
	if c.dialTimeout > 0 {
		var cancel context.CancelFunc
		connectCtx, cancel = context.WithTimeout(ctx, c.dialTimeout)
		defer cancel()
	}

	fc, err := dialFramed(connectCtx, c.dialer)
	if err != nil {
		return fmt.Errorf("dial failed: %w", err)
	}
	c.sessionMux.Lock()
	c.conn = fc
	c.sessionMux.Unlock()

	if c.authKey.Zero() {
		if err := c.createAuthKey(connectCtx); err != nil {
			_ = fc.Close()
			return fmt.Errorf("create auth key: %w", err)
		}
		return nil
	}
	if c.sessionID == 0 {
		if err := c.newSessionID(); err != nil {
			return err
		}
	}
	return nil
}

func (c *Conn) newSessionID() error {
	var buf [8]byte
	if _, err := io.ReadFull(c.rand, buf[:]); err != nil {
		return err
	}
	c.sessionMux.Lock()
	c.sessionID = int64(byteOrder.Uint64(buf[:]))
	c.sessionMux.Unlock()
	return nil
}

var byteOrder = binaryLittleEndian()

func binaryLittleEndian() *binaryHelper { return &binaryHelper{} }

type binaryHelper struct{}

func (binaryHelper) Uint64(b []byte) uint64 {
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
}

// session returns current connection state.
func (c *Conn) session() Session {
	c.updateSalt()
	c.sessionMux.RLock()
	defer c.sessionMux.RUnlock()
	return Session{Key: c.authKey, Salt: c.salt, ID: c.sessionID}
}

func (c *Conn) storeSalt(salt int64) {
	c.sessionMux.Lock()
	c.salt = salt
	c.sessionMux.Unlock()
}

func (c *Conn) resetSalts() {
	c.sessionMux.Lock()
	c.salts = nil
	c.sessionMux.Unlock()
}

func (c *Conn) updateSalt() {
	target := time.Now().Add(5 * time.Minute).Unix()
	c.sessionMux.Lock()
	defer c.sessionMux.Unlock()
	for _, s := range c.salts {
		if int64(s.ValidUntil) > target {
			if c.salt != s.ServerSalt {
				c.salt = s.ServerSalt
			}
			return
		}
	}
}

// createAuthKey runs the DH exchange and installs the new key.
func (c *Conn) createAuthKey(ctx context.Context) error {
	c.exchangeLock.Lock()
	defer c.exchangeLock.Unlock()

	r, err := c.runExchange(ctx)
	if err != nil {
		return err
	}
	c.sessionMux.Lock()
	c.authKey = r.key
	c.sessionID = r.sessionID
	c.salt = r.salt
	c.sessionMux.Unlock()
	return nil
}

func (c *Conn) handleAuthKeyNotFound(ctx context.Context) error {
	if err := c.createAuthKey(ctx); err != nil {
		return fmt.Errorf("unable to create auth key: %w", err)
	}
	// Pending requests were never executed (the server had lost the key),
	// so retrying them once is safe.
	c.failAllPending(errAuthKeyRotated)
	return nil
}

// --- message id generation (ported from gotd/td/proto) ---

type messageIDGen struct {
	mux  sync.Mutex
	nano int64
}

func newMessageIDGen() *messageIDGen { return &messageIDGen{} }

func (g *messageIDGen) new(now time.Time, typ int) int64 {
	g.mux.Lock()
	defer g.mux.Unlock()

	const minResolutionNanos = 10
	nano := now.UnixNano()
	if nano > g.nano {
		g.nano = nano
	} else {
		g.nano += minResolutionNanos
	}

	intPart := nano / 1e9
	fracPart := nano % 1e9
	fracPart &= -4
	fracPart += int64(typ)
	return intPart<<32 | fracPart
}

type messageIDBuf struct {
	mux sync.Mutex
	buf []int64
}

func newMessageIDBuf(n int) *messageIDBuf {
	return &messageIDBuf{buf: make([]int64, n)}
}

func (b *messageIDBuf) consume(newID int64) bool {
	b.mux.Lock()
	defer b.mux.Unlock()

	minIDx := 0
	var minID int64
	for i, id := range b.buf {
		if id == newID {
			return false
		}
		if id < minID {
			minIDx = i
			minID = id
		}
	}
	if newID < minID {
		return false
	}
	b.buf[minIDx] = newID
	return true
}

// --- outgoing messages ---

func (c *Conn) nextMsgSeq(content bool) (msgID int64, seqNo int32) {
	c.reqMux.Lock()
	defer c.reqMux.Unlock()

	msgID = c.messageID.new(time.Now(), 0) // MessageFromClient
	seqNo = c.sentContentMessages * 2
	if content {
		seqNo++
		c.sentContentMessages++
	}
	return
}

// Invoke sends a content message (odd seqno) and waits for the result.
func (c *Conn) Invoke(ctx context.Context, input tl.Encoder, output tl.Decoder) error {
	for attempt := 0; attempt < 2; attempt++ {
		msgID, seqNo := c.nextMsgSeq(true)
		ch := make(chan pendingResult, 1)
		c.pendingMux.Lock()
		c.pending[msgID] = ch
		c.pendingMux.Unlock()

		err := c.writeMessage(ctx, msgID, seqNo, input)
		if err != nil {
			c.removePending(msgID)
			return err
		}

		select {
		case res := <-ch:
			if res.err == nil {
				b := &tl.Buffer{Buf: res.body}
				return output.Decode(b)
			}
			var bad *badMessageError
			if errors.As(res.err, &bad) && bad.Code == codeIncorrectServerSalt && attempt == 0 {
				c.storeSalt(bad.NewSalt)
				c.resetSalts()
				continue
			}
			if errors.Is(res.err, errAuthKeyRotated) && attempt == 0 {
				continue
			}
			return res.err
		case <-ctx.Done():
			c.removePending(msgID)
			return ctx.Err()
		}
	}
	return errorString("unreachable")
}

func (c *Conn) removePending(msgID int64) {
	c.pendingMux.Lock()
	delete(c.pending, msgID)
	c.pendingMux.Unlock()
}

func (c *Conn) failAllPending(err error) {
	c.pendingMux.Lock()
	pending := c.pending
	c.pending = make(map[int64]chan pendingResult)
	c.pendingMux.Unlock()
	for _, ch := range pending {
		select {
		case ch <- pendingResult{err: err}:
		default:
		}
	}
}

func (c *Conn) deliverResult(msgID int64, res pendingResult) {
	c.pendingMux.Lock()
	ch, ok := c.pending[msgID]
	delete(c.pending, msgID)
	c.pendingMux.Unlock()
	if ok {
		select {
		case ch <- res:
		default:
		}
	}
}

func (c *Conn) writeMessage(ctx context.Context, msgID int64, seqNo int32, payload tl.Encoder) error {
	// Block writes during key exchange.
	c.exchangeLock.RLock()
	defer c.exchangeLock.RUnlock()

	b := new(tl.Buffer)
	if err := payload.Encode(b); err != nil {
		return err
	}
	if c.compressThreshold > 0 && b.Len() > c.compressThreshold {
		var gz bytes.Buffer
		w := gzip.NewWriter(&gz)
		if _, err := w.Write(b.Buf); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		wrapped := new(tl.Buffer)
		wrapped.PutID(idGZIP)
		wrapped.PutBytes(gz.Bytes())
		b = wrapped
	}

	s := c.session()
	data := new(tl.Buffer)
	data.PutLong(s.Salt)
	data.PutLong(s.ID)
	data.PutLong(msgID)
	data.PutInt32(seqNo)
	data.PutInt32(int32(b.Len()))
	data.Put(b.Buf)

	keyID, msgKey, encrypted, err := encryptMessage(s.Key, data.Buf, c.rand)
	if err != nil {
		return err
	}
	out := new(tl.Buffer)
	out.Put(keyID[:])
	out.PutInt128(msgKey)
	out.Put(encrypted)
	return c.send(ctx, out)
}

func (c *Conn) writeServiceMessage(ctx context.Context, payload tl.Encoder) error {
	msgID, seqNo := c.nextMsgSeq(false)
	return c.writeMessage(ctx, msgID, seqNo, payload)
}

func (c *Conn) send(ctx context.Context, b *tl.Buffer) error {
	c.sessionMux.RLock()
	fc := c.conn
	c.sessionMux.RUnlock()
	if fc == nil {
		return errorString("connection is not open")
	}
	return fc.Send(ctx, b)
}

// --- incoming messages ---

func (c *Conn) readLoop(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		b := new(tl.Buffer)
		if err := c.recv(ctx, b); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var perr *ProtocolErr
			if errors.As(err, &perr) && perr.Code == 404 {
				if err := c.handleAuthKeyNotFound(ctx); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("read: %w", err)
		}
		if err := c.consumeMessage(ctx, b); err != nil {
			return fmt.Errorf("consume: %w", err)
		}
	}
}

func (c *Conn) recv(ctx context.Context, b *tl.Buffer) error {
	c.sessionMux.RLock()
	fc := c.conn
	c.sessionMux.RUnlock()
	if fc == nil {
		return errorString("connection is not open")
	}
	return fc.Recv(ctx, b)
}

func (c *Conn) consumeMessage(ctx context.Context, b *tl.Buffer) error {
	s := c.session()
	salt, sessionID, messageID, seqNo, body, err := decryptMessage(s.Key, b.Buf)
	if err != nil {
		return err
	}
	_ = salt

	if sessionID != s.ID {
		// Rejected message.
		return nil
	}
	if err := checkMessageID(time.Now(), messageID); err != nil {
		return nil
	}
	if !c.messageIDBuf.consume(messageID) {
		return nil
	}

	if err := c.handleMessage(ctx, messageID, seqNo, &tl.Buffer{Buf: body}); err != nil {
		// Handling errors do not kill the connection (gotd parity).
		return nil
	}

	if seqNo&0x01 != 0 {
		c.queueAck(messageID)
	}
	return nil
}

// checkMessageID validates the message id window and type.
func checkMessageID(now time.Time, rawID int64) error {
	typ := rawID % 4
	if typ != 1 && typ != 3 {
		return errorString("unexpected message id type")
	}
	created := time.Unix(rawID>>32, int64(int32(rawID))).UTC()
	if created.Before(now) && now.Sub(created) > 300*time.Second {
		return errorString("created too far in past")
	}
	if created.Sub(now) > 30*time.Second {
		return errorString("created too far in future")
	}
	return nil
}

func (c *Conn) handleMessage(ctx context.Context, msgID int64, seqNo int32, b *tl.Buffer) error {
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	switch id {
	case idRPCResult:
		return c.handleResult(b)
	case idNewSessionCreated:
		return c.handleSessionCreated(b)
	case idMsgsAck:
		return nil
	case idBadMsgNotification, idBadServerSalt:
		return c.handleBadMsg(b)
	case idPong:
		return c.handlePong(b)
	case idMsgContainer:
		var container msgContainer
		if err := container.Decode(b); err != nil {
			return err
		}
		for _, msg := range container.Messages {
			if err := c.handleMessage(ctx, msgID, seqNo, &tl.Buffer{Buf: msg.Body}); err != nil {
				return err
			}
		}
		return nil
	case idGZIP:
		data, err := b.Bytes()
		if err != nil {
			return err
		}
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return err
		}
		content, err := io.ReadAll(zr)
		if err != nil {
			return err
		}
		return c.handleMessage(ctx, msgID, seqNo, &tl.Buffer{Buf: content})
	case idFutureSalts:
		return c.handleFutureSalts(b)
	case idPing:
		// Server ping: answer with pong.
		if _, err := b.Long(); err != nil {
			return err
		}
		pingID, err := b.Long()
		if err != nil {
			return err
		}
		return c.writeServiceMessage(ctx, pongFor(pingID))
	default:
		return c.handler.OnMessage(b)
	}
}

func pongFor(pingID int64) *pongWire {
	return &pongWire{PingID: pingID}
}

type pongWire struct{ PingID int64 }

func (r pongWire) Encode(b *tl.Buffer) error {
	b.PutID(idPong)
	b.PutLong(0) // msg_id
	b.PutLong(r.PingID)
	return nil
}

func (c *Conn) handleResult(b *tl.Buffer) error {
	var res rpcResult
	if err := res.Decode(b); err != nil {
		return err
	}
	inner := &tl.Buffer{Buf: res.Result}
	id, err := inner.PeekID()
	if err != nil {
		return err
	}
	if id == idGZIP {
		data, err := inner.Bytes()
		if err != nil {
			return err
		}
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return err
		}
		content, err := io.ReadAll(zr)
		if err != nil {
			return err
		}
		inner = &tl.Buffer{Buf: content}
		if id, err = inner.PeekID(); err != nil {
			return err
		}
	}

	switch id {
	case idRPCError:
		var rpcErr rpcErrorMessage
		if err := rpcErr.Decode(inner); err != nil {
			return err
		}
		c.deliverResult(res.ReqMsgID, pendingResult{err: NewRPCError(rpcErr.Code, rpcErr.Message)})
		return nil
	case idPong:
		return c.handlePong(inner)
	case idRPCAnswerUnknown:
		c.deliverResult(res.ReqMsgID, pendingResult{err: errorString("rpc answer unknown")})
		return nil
	case idRPCAnswerDropped, idRPCAnswerDroppedRunning:
		c.deliverResult(res.ReqMsgID, pendingResult{err: errorString("rpc answer dropped")})
		return nil
	default:
		c.deliverResult(res.ReqMsgID, pendingResult{body: res.Result})
		return nil
	}
}

func (c *Conn) handleSessionCreated(b *tl.Buffer) error {
	var s newSessionCreated
	if err := s.Decode(b); err != nil {
		return err
	}
	c.storeSalt(s.ServerSalt)
	c.gotSessionOnce.Do(func() { close(c.gotSession) })
	return c.handler.OnSession(c.session())
}

func (c *Conn) handleBadMsg(b *tl.Buffer) error {
	var bad badMsg
	if err := bad.Decode(b); err != nil {
		return err
	}
	c.deliverResult(bad.BadMsgID, pendingResult{err: badMessageError{Code: bad.ErrorCode, NewSalt: bad.NewSalt}})
	return nil
}

func (c *Conn) handlePong(b *tl.Buffer) error {
	var p pongMsg
	if err := p.Decode(b); err != nil {
		return err
	}
	c.pingMux.Lock()
	ch, ok := c.pings[p.PingID]
	if ok {
		close(ch)
		delete(c.pings, p.PingID)
	}
	c.pingMux.Unlock()
	return nil
}

func (c *Conn) handleFutureSalts(b *tl.Buffer) error {
	var f futureSaltsMsg
	if err := f.Decode(b); err != nil {
		return err
	}
	c.sessionMux.Lock()
	c.salts = f.Salts
	c.sessionMux.Unlock()
	return nil
}

// --- background loops ---

func (c *Conn) queueAck(msgID int64) {
	c.ackMux.Lock()
	c.acks = append(c.acks, msgID)
	c.ackMux.Unlock()
}

func (c *Conn) ackLoop(ctx context.Context) error {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.ackMux.Lock()
			if len(c.acks) == 0 {
				c.ackMux.Unlock()
				continue
			}
			ids := c.acks
			c.acks = nil
			c.ackMux.Unlock()
			if err := c.writeServiceMessage(ctx, msgsAck{MsgIDs: ids}); err != nil {
				return err
			}
		}
	}
}

func (c *Conn) pingLoop(ctx context.Context) error {
	delay := c.pingInterval + c.pingTimeout
	ticker := time.NewTicker(c.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := c.pingDelayDisconnect(ctx, int(delay.Seconds())); err != nil {
				// A missed pong means the connection is dead.
				return fmt.Errorf("disconnect (pong missed): %w", err)
			}
		}
	}
}

func (c *Conn) pingDelayDisconnect(ctx context.Context, delay int) error {
	var idBuf [8]byte
	if _, err := io.ReadFull(c.rand, idBuf[:]); err != nil {
		return err
	}
	pingID := int64(byteOrder.Uint64(idBuf[:]))

	pong := make(chan struct{})
	c.pingMux.Lock()
	c.pings[pingID] = pong
	c.pingMux.Unlock()
	defer func() {
		c.pingMux.Lock()
		delete(c.pings, pingID)
		c.pingMux.Unlock()
	}()

	if err := c.writeServiceMessage(ctx, pingDelayDisconnect{PingID: pingID, DisconnectDelay: delay}); err != nil {
		return err
	}

	select {
	case <-pong:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(c.pingTimeout):
		return errorString("pong timed out")
	}
}

func (c *Conn) saltLoop(ctx context.Context) error {
	select {
	case <-c.gotSession:
	case <-ctx.Done():
		return nil
	}
	if err := c.writeServiceMessage(ctx, getFutureSalts{Num: 4}); err != nil {
		return err
	}
	ticker := time.NewTicker(c.saltFetchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := c.writeServiceMessage(ctx, getFutureSalts{Num: 4}); err != nil {
				return err
			}
		}
	}
}
