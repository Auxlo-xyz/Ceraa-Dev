package mtproto

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"time"

	"ceraa/internal/telegram/tl"
)

// Client-side DH key exchange flow, ported from gotd/td/exchange.Run.

type exchangeResult struct {
	key       AuthKey
	sessionID int64
	salt      int64
}

// unencryptedMessage is the plaintext framing used during key exchange:
// auth_key_id(0) + msg_id + message_data_len + data.
func encodeUnencrypted(msgID int64, e tl.Encoder) (*tl.Buffer, error) {
	b := new(tl.Buffer)
	if err := e.Encode(b); err != nil {
		return nil, err
	}
	f := new(tl.Buffer)
	f.PutLong(0) // auth_key_id
	f.PutLong(msgID)
	f.PutInt32(int32(b.Len()))
	f.Put(b.Buf)
	return f, nil
}

func decodeUnencrypted(b *tl.Buffer) (msgID int64, data []byte, err error) {
	keyID, err := b.Long()
	if err != nil {
		return 0, nil, err
	}
	if keyID != 0 {
		return 0, nil, fmt.Errorf("unexpected auth_key_id %d of plaintext message", keyID)
	}
	if msgID, err = b.Long(); err != nil {
		return 0, nil, err
	}
	dataLen, err := b.Int32()
	if err != nil {
		return 0, nil, err
	}
	if dataLen < 0 || int(dataLen) > b.Len() {
		return 0, nil, errorString("invalid plaintext message length")
	}
	data = b.Buf[:dataLen]
	return msgID, data, nil
}

func (c *Conn) writeUnencrypted(ctx context.Context, e tl.Encoder) error {
	msgID := c.messageID.new(time.Now(), 0) // MessageFromClient
	f, err := encodeUnencrypted(msgID, e)
	if err != nil {
		return err
	}
	return c.send(ctx, f)
}

func (c *Conn) readUnencrypted(ctx context.Context, d tl.Decoder) error {
	for {
		b := new(tl.Buffer)
		if err := c.recv(ctx, b); err != nil {
			var perr *ProtocolErr
			if errors.As(err, &perr) && perr.Code == 404 {
				continue
			}
			return err
		}
		msgID, data, err := decodeUnencrypted(b)
		if err != nil {
			return err
		}
		// Server response message ids have yield 1.
		if msgID%4 != 1 {
			return errorString("bad msg type")
		}
		return d.Decode(&tl.Buffer{Buf: data})
	}
}

func (c *Conn) runExchange(ctx context.Context) (exchangeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.exchangeTimeout)
	defer cancel()

	// 1. DH exchange initiation.
	nonce, err := randInt128(c.rand)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("client nonce generation: %w", err)
	}
	if err := c.writeUnencrypted(ctx, reqPQMulti{nonce}); err != nil {
		return exchangeResult{}, fmt.Errorf("write req_pq_multi: %w", err)
	}

	// 2. resPQ#05162463.
	var res resPQ
	if err := c.readUnencrypted(ctx, &res); err != nil {
		return exchangeResult{}, fmt.Errorf("read resPQ: %w", err)
	}
	if res.Nonce != nonce {
		return exchangeResult{}, errorString("resPQ nonce mismatch")
	}
	serverNonce := res.ServerNonce

	// Select the first public key matching a server fingerprint.
	var selected *PublicKey
	for i := range embeddedKeys() {
		k := embeddedKeys()[i]
		f := k.Fingerprint()
		for _, fingerprint := range res.Fingerprints {
			if fingerprint == f {
				selected = &k
				break
			}
		}
		if selected != nil {
			break
		}
	}
	if selected == nil {
		return exchangeResult{}, errorString("key fingerprint not found")
	}

	// 3. Decompose pq into prime factors p < q.
	pq := new(big.Int).SetBytes(res.Pq)
	pqMax := new(big.Int).Exp(big.NewInt(2), big.NewInt(63), nil)
	if pq.Cmp(pqMax) > 0 {
		return exchangeResult{}, errorString("server provided bad pq")
	}
	p, q, err := decomposePQ(pq, c.rand)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("decompose pq: %w", err)
	}
	pBytes := p.Bytes()
	qBytes := q.Bytes()

	// 4. req_DH_params with RSA-encrypted p_q_inner_data.
	newNonce, err := randInt256(c.rand)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("generate new nonce: %w", err)
	}
	inner := pqInnerDataDC{
		Pq:          res.Pq,
		Nonce:       nonce,
		ServerNonce: serverNonce,
		NewNonce:    newNonce,
		P:           pBytes,
		Q:           qBytes,
		DC:          c.dc,
	}
	b := new(tl.Buffer)
	if err := inner.Encode(b); err != nil {
		return exchangeResult{}, err
	}
	encryptedData, err := rsaPad(b.Buf, selected.RSA, c.rand)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("rsa pad: %w", err)
	}
	if err := c.writeUnencrypted(ctx, reqDHParams{
		Nonce:                nonce,
		ServerNonce:          serverNonce,
		P:                    pBytes,
		Q:                    qBytes,
		PublicKeyFingerprint: selected.Fingerprint(),
		EncryptedData:        encryptedData,
	}); err != nil {
		return exchangeResult{}, fmt.Errorf("write req_DH_params: %w", err)
	}

	// 5. server_DH_params_ok#d0e8075c.
	b2 := new(tl.Buffer)
	if err := c.readUnencrypted(ctx, &rawPeek{b: b2}); err != nil {
		return exchangeResult{}, fmt.Errorf("read server_DH_params: %w", err)
	}
	if id, err := b2.PeekID(); err != nil {
		return exchangeResult{}, err
	} else if id == idServerDHParamsFail {
		return exchangeResult{}, errorString("server respond with server_DH_params_fail")
	}
	var dhParams serverDHParamsOk
	if err := dhParams.Decode(b2); err != nil {
		return exchangeResult{}, err
	}
	if dhParams.Nonce != nonce {
		return exchangeResult{}, errorString("server_DH_params_ok nonce mismatch")
	}
	if dhParams.ServerNonce != serverNonce {
		return exchangeResult{}, errorString("server_DH_params_ok server nonce mismatch")
	}

	tmpKey, tmpIV := tempAESKeys(newNonce.BigInt(), serverNonce.BigInt())
	data, err := decryptExchangeAnswer(dhParams.EncryptedAnswer, tmpKey, tmpIV)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("exchange answer decrypt: %w", err)
	}
	var innerDH serverDHInnerData
	if err := innerDH.Decode(&tl.Buffer{Buf: data}); err != nil {
		return exchangeResult{}, err
	}
	if innerDH.Nonce != nonce {
		return exchangeResult{}, errorString("server_DH_inner_data nonce mismatch")
	}
	if innerDH.ServerNonce != serverNonce {
		return exchangeResult{}, errorString("server_DH_inner_data server nonce mismatch")
	}

	dhPrime := new(big.Int).SetBytes(innerDH.DhPrime)
	if err := checkDH(innerDH.G, dhPrime); err != nil {
		return exchangeResult{}, fmt.Errorf("check DH params: %w", err)
	}
	gA := new(big.Int).SetBytes(innerDH.GA)

	// 6. g_b = g^b mod dh_prime.
	randMax := new(big.Int).SetBit(new(big.Int), rsaKeyBits, 1)
	bParam, err := rand.Int(c.rand, randMax)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("number b generation: %w", err)
	}
	gB := new(big.Int).Exp(big.NewInt(int64(innerDH.G)), bParam, dhPrime)

	if err := checkDHParams(dhPrime, big.NewInt(int64(innerDH.G)), gA, gB); err != nil {
		return exchangeResult{}, fmt.Errorf("key exchange failed: invalid params: %w", err)
	}

	clientInner := clientDHInnerData{
		Nonce:       innerDH.Nonce,
		ServerNonce: innerDH.ServerNonce,
		GB:          gB.Bytes(),
		RetryID:     0, // first attempt
	}
	cb := new(tl.Buffer)
	if err := clientInner.Encode(cb); err != nil {
		return exchangeResult{}, err
	}
	clientEncrypted, err := encryptExchangeAnswer(c.rand, cb.Buf, tmpKey, tmpIV)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("exchange answer encrypt: %w", err)
	}

	if err := c.writeUnencrypted(ctx, setClientDHParams{
		Nonce:         nonce,
		ServerNonce:   serverNonce,
		EncryptedData: clientEncrypted,
	}); err != nil {
		return exchangeResult{}, fmt.Errorf("write set_client_DH_params: %w", err)
	}

	// 7. auth_key = g_a^b mod dh_prime; verify dh_gen_ok.
	b3 := new(tl.Buffer)
	if err := c.readUnencrypted(ctx, &rawPeek{b: b3}); err != nil {
		return exchangeResult{}, fmt.Errorf("read DhGen message: %w", err)
	}
	var genRes dhGenResult
	if err := genRes.Decode(b3); err != nil {
		return exchangeResult{}, fmt.Errorf("decode DhGen answer: %w", err)
	}
	if genRes.Nonce != nonce {
		return exchangeResult{}, errorString("DhGen nonce mismatch")
	}
	if genRes.ServerNonce != serverNonce {
		return exchangeResult{}, errorString("DhGen server nonce mismatch")
	}

	switch genRes.Kind {
	case 1: // dh_gen_ok
		keyBytes := make([]byte, 256)
		authKeyBig := new(big.Int).Exp(gA, bParam, dhPrime)
		authKeyBig.FillBytes(keyBytes)

		var key Key
		copy(key[:], keyBytes)
		keyID := key.ID()

		if nonceHash1(newNonce, key) != genRes.NewNonceHash1 {
			return exchangeResult{}, errorString("key exchange verification failed: hash mismatch")
		}

		salt := serverSalt(newNonce, serverNonce)
		var sessBuf [8]byte
		if _, err := rand.Read(sessBuf[:]); err != nil {
			return exchangeResult{}, err
		}
		return exchangeResult{
			key:       AuthKey{Value: key, ID: keyID},
			sessionID: int64(uint64(sessBuf[0]) | uint64(sessBuf[1])<<8 | uint64(sessBuf[2])<<16 | uint64(sessBuf[3])<<24 |
				uint64(sessBuf[4])<<32 | uint64(sessBuf[5])<<40 | uint64(sessBuf[6])<<48 | uint64(sessBuf[7])<<56),
			salt: salt,
		}, nil
	case 2:
		return exchangeResult{}, fmt.Errorf("dh_gen_retry: %x", genRes.NewNonceHash1)
	default:
		return exchangeResult{}, fmt.Errorf("dh_gen_fail: %x", genRes.NewNonceHash1)
	}
}

// rawPeek decodes nothing: it is a Decoder that hands the whole payload to a
// caller-provided buffer, used where the constructor id decides the next step.
type rawPeek struct{ b *tl.Buffer }

func (r *rawPeek) Decode(src *tl.Buffer) error {
	r.b.Buf = append(r.b.Buf[:0], src.Buf...)
	return nil
}

// decryptExchangeAnswer ports crypto.DecryptExchangeAnswer (AES-IGE with
// tmp_aes_key, then SHA1-prefix guessing).
func decryptExchangeAnswer(data, key, iv []byte) ([]byte, error) {
	if len(data)%16 != 0 {
		return nil, errorString("invalid len of data_with_hash")
	}
	block := newAES(key)
	out := make([]byte, len(data))
	igeDecrypt(block, iv, out, data)
	dst := guessDataWithHash(out)
	if dst == nil {
		return nil, errorString("guess data from data_with_hash")
	}
	return dst, nil
}

// encryptExchangeAnswer ports crypto.EncryptExchangeAnswer.
func encryptExchangeAnswer(random interface{ Read([]byte) (int, error) }, answer, key, iv []byte) ([]byte, error) {
	answerWithHash, err := makeDataWithHash(answer, random)
	if err != nil {
		return nil, err
	}
	block := newAES(key)
	dst := make([]byte, len(answerWithHash))
	igeEncrypt(block, iv, dst, answerWithHash)
	return dst, nil
}
