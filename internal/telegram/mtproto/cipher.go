package mtproto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1" // #nosec: used by MTProto itself
	"crypto/sha256"
	"io"

	"ceraa/internal/telegram/tl"
)

// MTProto 2.0 message encryption, ported from gotd/td/crypto (Key, AuthKey,
// Keys, MessageKey, Cipher) with the AES-IGE mode implemented on top of
// crypto/aes instead of gotd/ige.

// Key represents a 2048-bit authorization key value.
type Key [256]byte

// Zero reports whether Key is zero value.
func (k Key) Zero() bool { return k == Key{} }

// ID returns auth_key_id.
func (k Key) ID() [8]byte {
	raw := sha1.Sum(k[:])
	var id [8]byte
	copy(id[:], raw[12:])
	return id
}

// WithID creates new AuthKey from Key.
func (k Key) WithID() AuthKey { return AuthKey{Value: k, ID: k.ID()} }

// AuthKey is a Key with cached id.
type AuthKey struct {
	Value Key
	ID    [8]byte
}

// Zero reports whether AuthKey is zero value.
func (a AuthKey) Zero() bool { return a == AuthKey{} }

// igeEncrypt runs AES-IGE encryption over whole blocks.
// iv must be 32 bytes (two AES blocks).
func igeEncrypt(block cipher.Block, iv, dst, src []byte) {
	const bs = aes.BlockSize
	c := iv[:bs]
	m := iv[bs:]
	var tmp [aes.BlockSize]byte
	for o := 0; o < len(src); o += bs {
		for j := 0; j < bs; j++ {
			tmp[j] = src[o+j] ^ c[j]
		}
		block.Encrypt(tmp[:], tmp[:])
		for j := 0; j < bs; j++ {
			dst[o+j] = tmp[j] ^ m[j]
		}
		c = dst[o : o+bs]
		m = src[o : o+bs]
	}
}

// igeDecrypt runs AES-IGE decryption over whole blocks.
func igeDecrypt(block cipher.Block, iv, dst, src []byte) {
	const bs = aes.BlockSize
	c := iv[:bs]
	m := iv[bs:]
	var tmp [aes.BlockSize]byte
	for o := 0; o < len(src); o += bs {
		for j := 0; j < bs; j++ {
			tmp[j] = src[o+j] ^ m[j]
		}
		block.Decrypt(tmp[:], tmp[:])
		for j := 0; j < bs; j++ {
			dst[o+j] = tmp[j] ^ c[j]
		}
		c = src[o : o+bs]
		m = dst[o : o+bs]
	}
}

func newAES(key []byte) cipher.Block {
	b, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // key length is always 32
	}
	return b
}

// countPadding returns the amount of random padding (in bytes) to append to
// a plaintext of length l before AES-IGE encryption. Ported from gotd.
func countPadding(l int, randByte byte) int {
	padding := (16 - (l % 16)) % 16
	if padding < 12 {
		padding += 16
	}
	padding += int(randByte&0x0F) * 16
	return padding
}

// sha256a = SHA256 (msg_key + substr (auth_key, x, 36)).
func sha256a(authKey *Key, msgKey *tl.Int128, x int) []byte {
	h := sha256.New()
	_, _ = h.Write(msgKey[:])
	_, _ = h.Write(authKey[x : x+36])
	return h.Sum(nil)
}

// sha256b = SHA256 (substr (auth_key, 40+x, 36) + msg_key).
func sha256b(authKey *Key, msgKey *tl.Int128, x int) []byte {
	h := sha256.New()
	_, _ = h.Write(authKey[40+x : 40+x+36])
	_, _ = h.Write(msgKey[:])
	return h.Sum(nil)
}

// computeKeys returns the (aes_key, aes_iv) pair for AES-IGE.
//
// aes_key = substr (sha256_a, 0, 8) + substr (sha256_b, 8, 16) + substr (sha256_a, 24, 8)
// aes_iv  = substr (sha256_b, 0, 8) + substr (sha256_a, 8, 16) + substr (sha256_b, 24, 8)
func computeKeys(authKey Key, msgKey tl.Int128, x int) (key, iv [32]byte) {
	a := sha256a(&authKey, &msgKey, x)
	b := sha256b(&authKey, &msgKey, x)

	copy(key[:8], a[:8])
	copy(key[8:24], b[8:24])
	copy(key[24:], a[24:32])

	copy(iv[:8], b[:8])
	copy(iv[8:24], a[8:24])
	copy(iv[24:], b[24:32])
	return
}

// computeMessageKey computes msg_key for the provided auth_key and padded
// payload: msg_key = SHA256 (substr (auth_key, 88+x, 32) + padded)[8:24].
func computeMessageKey(authKey Key, plaintextPadded []byte, x int) tl.Int128 {
	h := sha256.New()
	_, _ = h.Write(authKey[88+x : 88+x+32])
	_, _ = h.Write(plaintextPadded)
	sum := h.Sum(nil)
	var mk tl.Int128
	copy(mk[:], sum[8:24])
	return mk
}

// encryptMessage encrypts a plaintext payload under the given auth key.
// Returns the wire fields of EncryptedMessage.
func encryptMessage(k AuthKey, plaintext []byte, rand io.Reader) (authKeyID [8]byte, msgKey tl.Int128, encrypted []byte, err error) {
	var randByte [1]byte
	if _, err = io.ReadFull(rand, randByte[:]); err != nil {
		return
	}
	padded := make([]byte, 0, len(plaintext)+256)
	padded = append(padded, plaintext...)
	paddingLen := countPadding(len(plaintext), randByte[0])
	padding := make([]byte, paddingLen)
	if _, err = io.ReadFull(rand, padding); err != nil {
		return
	}
	padded = append(padded, padding...)

	msgKey = computeMessageKey(k.Value, padded, 0) // x = 0: client side
	key, iv := computeKeys(k.Value, msgKey, 0)
	block := newAES(key[:])

	encrypted = make([]byte, len(padded))
	igeEncrypt(block, iv[:], encrypted, padded)
	return k.ID, msgKey, encrypted, nil
}

// decryptMessage decrypts an EncryptedMessage payload under the given auth
// key and validates msg_key. Returns the decrypted EncryptedMessageData
// fields: salt, sessionID, messageID, seqNo and the message body.
func decryptMessage(k AuthKey, encrypted []byte) (salt, sessionID, messageID int64, seqNo int32, body []byte, err error) {
	if len(encrypted) < 8+16 || (len(encrypted)-8-16)%16 != 0 {
		return 0, 0, 0, 0, nil, errorString("invalid encrypted data padding")
	}
	var id [8]byte
	copy(id[:], encrypted[:8])
	if id != k.ID {
		return 0, 0, 0, 0, nil, errorString("unknown auth key id")
	}
	var msgKey tl.Int128
	copy(msgKey[:], encrypted[8:24])
	data := encrypted[8+16:]

	key, iv := computeKeys(k.Value, msgKey, 8) // x = 8: decrypt server side
	block := newAES(key[:])
	plaintext := make([]byte, len(data))
	igeDecrypt(block, iv[:], plaintext, data)

	// Validate msg_key: SHA256(auth_key[88+8:120+8] + plaintext)[8:24].
	expect := computeMessageKey(k.Value, plaintext, 8)
	if expect != msgKey {
		return 0, 0, 0, 0, nil, errorString("msg_key is invalid")
	}

	// Decode EncryptedMessageData.
	b := &tl.Buffer{Buf: plaintext}
	if salt, err = b.Long(); err != nil {
		return
	}
	if sessionID, err = b.Long(); err != nil {
		return
	}
	if messageID, err = b.Long(); err != nil {
		return
	}
	var v int32
	if v, err = b.Int32(); err != nil {
		return
	}
	seqNo = v
	if v, err = b.Int32(); err != nil {
		return
	}
	dataLen := int(v)
	if dataLen < 0 || dataLen%4 != 0 || dataLen > len(b.Buf) {
		return 0, 0, 0, 0, nil, errorString("message length is invalid")
	}
	if padding := len(b.Buf) - dataLen; padding > 1024 {
		return 0, 0, 0, 0, nil, errorString("padding of message is too big")
	}
	body = b.Buf[:dataLen]
	return
}
