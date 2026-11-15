package mtproto

import (
	"crypto/rsa"
	"crypto/sha1" // #nosec: used by MTProto itself
	"crypto/x509"
	_ "embed"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"sync"

	"ceraa/internal/telegram/tl"
)

// Embedded Telegram server RSA public keys, carried over from the vendored
// gotd copy of https://my.telegram.org/apps.
//
//go:embed public_keys.pem
var publicKeysPEM []byte

// PublicKey is a public Telegram server key.
type PublicKey struct {
	RSA *rsa.PublicKey
}

// Zero denotes that current PublicKey is zero value.
func (k PublicKey) Zero() bool { return k.RSA == nil }

// Fingerprint computes the key fingerprint as defined in MTProto:
// rsa_public_key n:string e:string = RSAPublicKey,
// fingerprint = SHA1(n e)[12:20] read as little-endian int64.
func (k PublicKey) Fingerprint() int64 {
	buf := new(tl.Buffer)
	buf.PutBytes(k.RSA.N.Bytes())
	buf.PutBytes(new(big.Int).SetInt64(int64(k.RSA.E)).Bytes())
	sum := sha1.Sum(buf.Buf)
	return int64(binary.LittleEndian.Uint64(sum[12:20]))
}

// parsePublicKeys parses PEM-encoded RSA public keys (PKCS#1 or PKIX).
func parsePublicKeys(data []byte) ([]PublicKey, error) {
	var keys []PublicKey
	for {
		block, rest := pem.Decode(data)
		if block == nil {
			break
		}
		key, err := x509.ParsePKCS1PublicKey(block.Bytes)
		if err != nil {
			k, err2 := x509.ParsePKIXPublicKey(block.Bytes)
			if err2 != nil {
				return nil, err
			}
			rsaKey, ok := k.(*rsa.PublicKey)
			if !ok {
				return nil, errorString("unexpected public key type")
			}
			keys = append(keys, PublicKey{RSA: rsaKey})
			data = rest
			continue
		}
		keys = append(keys, PublicKey{RSA: key})
		data = rest
	}
	return keys, nil
}

var (
	parsedKeysOnce sync.Once
	parsedKeysVal  []PublicKey
)

// embeddedKeys returns the vendored Telegram server public keys.
func embeddedKeys() []PublicKey {
	parsedKeysOnce.Do(func() {
		keys, err := parsePublicKeys(publicKeysPEM)
		if err != nil {
			panic(err)
		}
		parsedKeysVal = keys
	})
	return parsedKeysVal
}
