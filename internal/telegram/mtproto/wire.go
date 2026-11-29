package mtproto

import (
	"ceraa/internal/telegram/tl"
)

// TL constructor ids for the service messages this transport speaks.
// Values match the vendored gotd/td/mt definitions.
const (
	idReqPQMulti         = 0xbe7e8ef1
	idResPQ              = 0x05162463
	idPQInnerDataDC      = 0xa9f55f95
	idReqDHParams        = 0xd712e4be
	idServerDHParamsFail = 0x79cb045d
	idServerDHParamsOk   = 0xd0e8075c
	idServerDHInnerData  = 0xb5890dba
	idClientDHInnerData  = 0x6643b654
	idSetClientDHParams  = 0xf5045f1f
	idDhGenOk            = 0x3bcbf734
	idDhGenRetry         = 0x46dc1fb9
	idDhGenFail          = 0xa69dae02

	idPing                    = 0x7abe77ec
	idPong                    = 0x347773c5
	idPingDelayDisconnect     = 0xf3427b8c
	idMsgsAck                 = 0x62d6b459
	idBadMsgNotification      = 0xa7eff811
	idBadServerSalt           = 0xedab447b
	idNewSessionCreated       = 0x9ec20908
	idGetFutureSalts          = 0xb921bd04
	idFutureSalts             = 0xae500895
	idMsgContainer            = 0x73f1f8dc
	idGZIP                    = 0x3072cfa1
	idRPCResult               = 0xf35c6d01
	idRPCError                = 0x2144ca19
	idRPCAnswerUnknown        = 0x5e2ad36e
	idRPCAnswerDropped        = 0xa43ad8b7
	idRPCAnswerDroppedRunning = 0xcd78e586
)

type reqPQMulti struct{ nonce tl.Int128 }

func (r reqPQMulti) Encode(b *tl.Buffer) error {
	b.PutID(idReqPQMulti)
	b.PutInt128(r.nonce)
	return nil
}

type resPQ struct {
	Nonce        tl.Int128
	ServerNonce  tl.Int128
	Pq           []byte
	Fingerprints []int64
}

func (r *resPQ) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idResPQ); err != nil {
		return err
	}
	var err error
	if r.Nonce, err = b.Int128(); err != nil {
		return err
	}
	if r.ServerNonce, err = b.Int128(); err != nil {
		return err
	}
	if r.Pq, err = b.Bytes(); err != nil {
		return err
	}
	n, err := b.VectorHeader()
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		v, err := b.Long()
		if err != nil {
			return err
		}
		r.Fingerprints = append(r.Fingerprints, v)
	}
	return nil
}

type pqInnerDataDC struct {
	Pq, P, Q    []byte
	Nonce       tl.Int128
	ServerNonce tl.Int128
	NewNonce    tl.Int256
	DC          int
}

func (r pqInnerDataDC) Encode(b *tl.Buffer) error {
	b.PutID(idPQInnerDataDC)
	b.PutBytes(r.Pq)
	b.PutBytes(r.P)
	b.PutBytes(r.Q)
	b.PutInt128(r.Nonce)
	b.PutInt128(r.ServerNonce)
	b.PutInt256(r.NewNonce)
	b.PutInt(r.DC)
	return nil
}

type reqDHParams struct {
	Nonce, ServerNonce   tl.Int128
	P, Q                 []byte
	PublicKeyFingerprint int64
	EncryptedData        []byte
}

func (r reqDHParams) Encode(b *tl.Buffer) error {
	b.PutID(idReqDHParams)
	b.PutInt128(r.Nonce)
	b.PutInt128(r.ServerNonce)
	b.PutBytes(r.P)
	b.PutBytes(r.Q)
	b.PutLong(r.PublicKeyFingerprint)
	b.PutBytes(r.EncryptedData)
	return nil
}

type serverDHParamsOk struct {
	Nonce           tl.Int128
	ServerNonce     tl.Int128
	EncryptedAnswer []byte
}

func (r *serverDHParamsOk) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idServerDHParamsOk); err != nil {
		return err
	}
	var err error
	if r.Nonce, err = b.Int128(); err != nil {
		return err
	}
	if r.ServerNonce, err = b.Int128(); err != nil {
		return err
	}
	if r.EncryptedAnswer, err = b.Bytes(); err != nil {
		return err
	}
	return nil
}

type serverDHInnerData struct {
	Nonce       tl.Int128
	ServerNonce tl.Int128
	DhPrime     []byte
	G           int
	GA          []byte
	ServerTime  int
}

func (r *serverDHInnerData) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idServerDHInnerData); err != nil {
		return err
	}
	var err error
	if r.Nonce, err = b.Int128(); err != nil {
		return err
	}
	if r.ServerNonce, err = b.Int128(); err != nil {
		return err
	}
	if r.DhPrime, err = b.Bytes(); err != nil {
		return err
	}
	if r.G, err = b.Int(); err != nil {
		return err
	}
	if r.GA, err = b.Bytes(); err != nil {
		return err
	}
	if r.ServerTime, err = b.Int(); err != nil {
		return err
	}
	return nil
}

type clientDHInnerData struct {
	Nonce       tl.Int128
	ServerNonce tl.Int128
	RetryID     int64
	GB          []byte
}

func (r clientDHInnerData) Encode(b *tl.Buffer) error {
	b.PutID(idClientDHInnerData)
	b.PutInt128(r.Nonce)
	b.PutInt128(r.ServerNonce)
	b.PutLong(r.RetryID)
	b.PutBytes(r.GB)
	return nil
}

type setClientDHParams struct {
	Nonce, ServerNonce tl.Int128
	EncryptedData      []byte
}

func (r setClientDHParams) Encode(b *tl.Buffer) error {
	b.PutID(idSetClientDHParams)
	b.PutInt128(r.Nonce)
	b.PutInt128(r.ServerNonce)
	b.PutBytes(r.EncryptedData)
	return nil
}

type dhGenResult struct {
	Kind          int // 0 fail, 1 ok, 2 retry
	Nonce         tl.Int128
	ServerNonce   tl.Int128
	NewNonceHash1 tl.Int128
}

func (r *dhGenResult) Decode(b *tl.Buffer) error {
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	switch id {
	case idDhGenOk:
		r.Kind = 1
	case idDhGenRetry:
		r.Kind = 2
	case idDhGenFail:
		r.Kind = 0
	default:
		return tl.NewUnexpectedID(id)
	}
	if err := b.ConsumeID(id); err != nil {
		return err
	}
	if r.Nonce, err = b.Int128(); err != nil {
		return err
	}
	if r.ServerNonce, err = b.Int128(); err != nil {
		return err
	}
	if r.NewNonceHash1, err = b.Int128(); err != nil {
		return err
	}
	return nil
}

type msgsAck struct{ MsgIDs []int64 }

func (r msgsAck) Encode(b *tl.Buffer) error {
	b.PutID(idMsgsAck)
	b.PutVectorHeader(len(r.MsgIDs))
	for _, id := range r.MsgIDs {
		b.PutLong(id)
	}
	return nil
}

type badMsg struct {
	BadMsgID    int64
	BadMsgSeqno int
	ErrorCode   int
	NewSalt     int64
	salt        bool
}

func (r *badMsg) Decode(b *tl.Buffer) error {
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	r.salt = id == idBadServerSalt
	if err := b.ConsumeID(id); err != nil {
		return err
	}
	if r.BadMsgID, err = b.Long(); err != nil {
		return err
	}
	if r.salt {
		if r.NewSalt, err = b.Long(); err != nil {
			return err
		}
		return nil
	}
	v, err := b.Int()
	if err != nil {
		return err
	}
	r.BadMsgSeqno = v
	if v, err = b.Int(); err != nil {
		return err
	}
	r.ErrorCode = v
	return nil
}

type newSessionCreated struct {
	FirstMsgID int64
	UniqueID   int64
	ServerSalt int64
}

func (r *newSessionCreated) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idNewSessionCreated); err != nil {
		return err
	}
	var err error
	if r.FirstMsgID, err = b.Long(); err != nil {
		return err
	}
	if r.UniqueID, err = b.Long(); err != nil {
		return err
	}
	if r.ServerSalt, err = b.Long(); err != nil {
		return err
	}
	return nil
}

type pongMsg struct {
	MsgID  int64
	PingID int64
}

func (r *pongMsg) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idPong); err != nil {
		return err
	}
	var err error
	if r.MsgID, err = b.Long(); err != nil {
		return err
	}
	if r.PingID, err = b.Long(); err != nil {
		return err
	}
	return nil
}

type pingDelayDisconnect struct {
	PingID          int64
	DisconnectDelay int
}

func (r pingDelayDisconnect) Encode(b *tl.Buffer) error {
	b.PutID(idPingDelayDisconnect)
	b.PutLong(r.PingID)
	b.PutInt(r.DisconnectDelay)
	return nil
}

type getFutureSalts struct{ Num int }

func (r getFutureSalts) Encode(b *tl.Buffer) error {
	b.PutID(idGetFutureSalts)
	b.PutInt(r.Num)
	return nil
}

type futureSalt struct {
	ValidUntil int
	ServerSalt int64
}

type futureSaltsMsg struct {
	ReqMsgID int64
	Now      int
	Salts    []futureSalt
}

func (r *futureSaltsMsg) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idFutureSalts); err != nil {
		return err
	}
	var err error
	if r.ReqMsgID, err = b.Long(); err != nil {
		return err
	}
	if r.Now, err = b.Int(); err != nil {
		return err
	}
	n, err := b.VectorHeader()
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		v, err := b.Int()
		if err != nil {
			return err
		}
		salt, err := b.Long()
		if err != nil {
			return err
		}
		r.Salts = append(r.Salts, futureSalt{ValidUntil: v, ServerSalt: salt})
	}
	return nil
}

type containerMsg struct {
	ID    int64
	SeqNo int
	Bytes int
	Body  []byte
}

func (r *containerMsg) Decode(b *tl.Buffer) error {
	var err error
	if r.ID, err = b.Long(); err != nil {
		return err
	}
	if r.SeqNo, err = b.Int(); err != nil {
		return err
	}
	if r.Bytes, err = b.Int(); err != nil {
		return err
	}
	if r.Bytes < 0 || r.Bytes > 1024*1024 {
		return errorString("message length is too big")
	}
	r.Body = make([]byte, r.Bytes)
	return b.ConsumeN(r.Body, r.Bytes)
}

type msgContainer struct {
	Messages []containerMsg
}

func (r *msgContainer) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idMsgContainer); err != nil {
		return err
	}
	n, err := b.Int()
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		var msg containerMsg
		if err := msg.Decode(b); err != nil {
			return err
		}
		r.Messages = append(r.Messages, msg)
	}
	return nil
}

type rpcResult struct {
	ReqMsgID int64
	Result   []byte
}

func (r *rpcResult) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idRPCResult); err != nil {
		return err
	}
	var err error
	if r.ReqMsgID, err = b.Long(); err != nil {
		return err
	}
	r.Result = append(r.Result[:0], b.Buf...)
	b.Skip(len(b.Buf))
	return nil
}

type rpcErrorMessage struct {
	Code    int
	Message string
}

func (r *rpcErrorMessage) Decode(b *tl.Buffer) error {
	if err := b.ConsumeID(idRPCError); err != nil {
		return err
	}
	var err error
	if r.Code, err = b.Int(); err != nil {
		return err
	}
	if r.Message, err = b.String(); err != nil {
		return err
	}
	return nil
}
