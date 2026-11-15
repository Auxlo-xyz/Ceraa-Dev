package mtproto

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" // #nosec: used by MTProto itself
	"crypto/sha256"
	"encoding/binary"
	"io"
	"math/big"

	"ceraa/internal/telegram/tl"
)

// MTProto DH key exchange primitives, ported from gotd/td/crypto and
// gotd/td/exchange. Only the client-side pieces this transport needs.

const rsaKeyBits = 2048

const (
	rsaPadDataLimit       = 144
	dataWithPaddingLength = 192
	dataWithHashLength    = dataWithPaddingLength + sha256.Size
	tempKeySize           = 32
)

func sha1Bytes(a, b []byte) []byte {
	h := sha1.New()
	_, _ = h.Write(a)
	_, _ = h.Write(b)
	return h.Sum(nil)
}

// tempAESKeys returns tmp_aes_key/tmp_aes_iv for the DH exchange.
func tempAESKeys(newNonce, serverNonce *big.Int) (key, iv []byte) {
	nn := make([]byte, 32)
	newNonce.FillBytes(nn)
	sn := make([]byte, 16)
	serverNonce.FillBytes(sn)

	nnSn := sha1Bytes(nn, sn)
	snNn := sha1Bytes(sn, nn)
	nnNn := sha1Bytes(nn, nn)

	key = append(key, nnSn...)
	key = append(key, snNn[:12]...)

	iv = append(iv, snNn[12:20]...)
	iv = append(iv, nnNn...)
	iv = append(iv, nn[:4]...)
	return
}

// serverSalt computes the server salt from the new_nonce and server_nonce:
// (new_nonce[0:8] XOR server_nonce[0:8]) read as a little-endian int64.
func serverSalt(newNonce tl.Int256, serverNonce tl.Int128) int64 {
	var raw [8]byte
	copy(raw[:], newNonce[:8])
	for i := range raw {
		raw[i] ^= serverNonce[i]
	}
	return int64(binary.LittleEndian.Uint64(raw[:]))
}

// nonceHash1 = SHA1(SHA1(new_nonce + 0x01 + sha1(auth_key)[0:8]))[4:20],
// used to verify dh_gen_ok.
func nonceHash1(newNonce tl.Int256, key Key) tl.Int128 {
	ks := sha1.Sum(key[:])
	buf := make([]byte, 0, 32+1+8)
	buf = append(buf, newNonce[:]...)
	buf = append(buf, 1)
	buf = append(buf, ks[:8]...)
	sum := sha1.Sum(buf)
	var r tl.Int128
	copy(r[:], sum[4:20])
	return r
}

// decomposePQ factors pq into p < q. Ported from gotd crypto/pq.go.
func decomposePQ(pq *big.Int, randSource io.Reader) (*big.Int, *big.Int, error) {
	var (
		value0  = big.NewInt(0)
		value1  = big.NewInt(1)
		value15 = big.NewInt(15)
		value17 = big.NewInt(17)
		rndMax  = big.NewInt(0).SetBit(big.NewInt(0), 64, 1)

		y        = big.NewInt(0)
		whatNext = big.NewInt(0)

		a = big.NewInt(0)
		b = big.NewInt(0)
		c = big.NewInt(0)

		b2 = big.NewInt(0)

		z = big.NewInt(0)
	)

	what := big.NewInt(0).Set(pq)
	g := big.NewInt(0)
	i := 0
	for !(g.Cmp(value1) == 1 && g.Cmp(what) == -1) {
		v, err := rand.Int(randSource, rndMax)
		if err != nil {
			return nil, nil, err
		}
		v = v.And(v, value15)
		v = v.Add(v, value17)
		v = v.Mod(v, what)

		x, err := rand.Int(randSource, rndMax)
		if err != nil {
			return nil, nil, err
		}
		whatNext.Sub(what, value1)
		x = x.Mod(x, whatNext)
		x = x.Add(x, value1)

		y.Set(x)
		lim := 1 << (uint(i) + 18)
		j := 1
		flag := true

		for j < lim && flag {
			a.Set(x)
			b.Set(x)
			c.Set(v)

			for b.Cmp(value0) == 1 {
				b2.SetInt64(0)
				if b2.And(b, value1).Cmp(value0) == 1 {
					c.Add(c, a)
					if c.Cmp(what) >= 0 {
						c.Sub(c, what)
					}
				}
				a.Add(a, a)
				if a.Cmp(what) >= 0 {
					a.Sub(a, what)
				}
				b.Rsh(b, 1)
			}
			x.Set(c)

			z.SetInt64(0)
			if x.Cmp(y) == -1 {
				z.Add(what, x)
				z.Sub(z, y)
			} else {
				z.Sub(x, y)
			}
			g.GCD(nil, nil, z, what)

			if (j & (j - 1)) == 0 {
				y.Set(x)
			}
			j++

			if g.Cmp(value1) != 0 {
				flag = false
			}
		}
		i++
	}

	p := big.NewInt(0).Set(g)
	q := big.NewInt(0).Div(what, g)

	if p.Cmp(q) == 1 {
		p, q = q, p
	}

	return p, q, nil
}

// rsaPad ports crypto.RSAPad exactly (proof-of-work style padding used by
// Telegram for req_DH_params.encrypted_data).
func rsaPad(data []byte, key *rsa.PublicKey, randomSource io.Reader) ([]byte, error) {
	if len(data) > rsaPadDataLimit {
		return nil, errorString("data length is bigger than 144")
	}

	dataWithPadding := make([]byte, dataWithPaddingLength)
	copy(dataWithPadding, data)
	if _, err := io.ReadFull(randomSource, dataWithPadding[len(data):]); err != nil {
		return nil, err
	}

	// data_pad_reversed := BYTE_REVERSE(data_with_padding)
	dataPadReversed := make([]byte, dataWithPaddingLength)
	copy(dataPadReversed, dataWithPadding)
	for i, j := 0, len(dataPadReversed)-1; i < j; i, j = i+1, j-1 {
		dataPadReversed[i], dataPadReversed[j] = dataPadReversed[j], dataPadReversed[i]
	}

	for {
		// temp_key := random 32 bytes
		tempKey := make([]byte, tempKeySize)
		if _, err := io.ReadFull(randomSource, tempKey); err != nil {
			return nil, err
		}

		// data_with_hash := data_pad_reversed + SHA256(temp_key + data_with_padding)
		h := sha256.New()
		_, _ = h.Write(tempKey)
		_, _ = h.Write(dataWithPadding)
		dataWithHash := h.Sum(nil)
		dataWithHash = append(dataPadReversed, dataWithHash...) // 192 + 32 = 224

		// aes_encrypted := AES256_IGE(data_with_hash, temp_key, 0)
		aesEncrypted := make([]byte, len(dataWithHash))
		block := newAES(tempKey)
		var zeroIV [32]byte
		igeEncrypt(block, zeroIV[:], aesEncrypted, dataWithHash)

		// temp_key_xor := temp_key XOR SHA256(aes_encrypted)
		aesEncryptedHash := sha256.Sum256(aesEncrypted)
		tempKeyXor := make([]byte, tempKeySize)
		for i := range tempKeyXor {
			tempKeyXor[i] = tempKey[i] ^ aesEncryptedHash[i]
		}

		// key_aes_encrypted := temp_key_xor + aes_encrypted (256 bytes)
		keyAESEncrypted := make([]byte, 0, tempKeySize+dataWithHashLength)
		keyAESEncrypted = append(keyAESEncrypted, tempKeyXor...)
		keyAESEncrypted = append(keyAESEncrypted, aesEncrypted...)

		if big.NewInt(0).SetBytes(keyAESEncrypted).Cmp(key.N) >= 0 {
			continue
		}
		return rsaEncryptRaw(keyAESEncrypted, key), nil
	}
}

func rsaEncryptRaw(data []byte, key *rsa.PublicKey) []byte {
	z := new(big.Int).SetBytes(data)
	e := big.NewInt(int64(key.E))
	c := new(big.Int).Exp(z, e, key.N)
	res := make([]byte, 256)
	c.FillBytes(res)
	return res
}

func paddedLen16(l int) int {
	n := 16 * (l / 16)
	if n < l {
		n += 16
	}
	return n
}

// makeDataWithHash: data_with_hash := SHA1(data) + data + (0-15 random bytes),
// total length divisible by 16.
func makeDataWithHash(data []byte, random io.Reader) ([]byte, error) {
	dataWithHash := make([]byte, paddedLen16(len(data)+sha1.Size))
	h := sha1.Sum(data)
	copy(dataWithHash, h[:])
	copy(dataWithHash[sha1.Size:], data)
	if _, err := io.ReadFull(random, dataWithHash[sha1.Size+len(data):]); err != nil {
		return nil, err
	}
	return dataWithHash, nil
}

// guessDataWithHash recovers data from data_with_hash.
func guessDataWithHash(dataWithHash []byte) []byte {
	if len(dataWithHash) <= sha1.Size {
		return nil
	}
	v := dataWithHash[:sha1.Size]
	for i := 0; i < 16; i++ {
		if len(dataWithHash)-i < sha1.Size {
			return nil
		}
		data := dataWithHash[sha1.Size : len(dataWithHash)-i]
		h := sha1.Sum(data)
		if bytes.Equal(h[:], v) {
			return data
		}
	}
	return nil
}

// checkGP ports crypto.CheckGP: g in 2..7 and a quadratic residue mod p.
func checkGP(g int, p *big.Int) error {
	var result bool
	switch g {
	case 2:
		result = checkSubgroup(p, 8, 7)
	case 3:
		result = checkSubgroup(p, 3, 2)
	case 4:
		result = true
	case 5:
		result = checkSubgroup(p, 5, 1, 4)
	case 6:
		result = checkSubgroup(p, 24, 19, 23)
	case 7:
		result = checkSubgroup(p, 7, 3, 5, 6)
	default:
		return errorString("unexpected g value")
	}
	if !result {
		return errorString("g should be a quadratic residue mod p")
	}
	return nil
}

func checkSubgroup(p *big.Int, divider int64, expected ...int64) bool {
	rem := new(big.Int).Rem(p, big.NewInt(divider)).Int64()
	for _, e := range expected {
		if rem == e {
			return true
		}
	}
	return false
}

// checkDH ports crypto.CheckDH: safe 2048-bit prime and quadratic residue g.
func checkDH(g int, p *big.Int) error {
	if p.BitLen() != rsaKeyBits {
		return errorString("p should be 2^2047 < p < 2^2048")
	}
	if err := checkGP(g, p); err != nil {
		return err
	}
	if !p.ProbablyPrime(64) {
		return errorString("p is not prime number")
	}
	sub := new(big.Int).Sub(p, big.NewInt(1))
	pr := new(big.Int).Quo(sub, big.NewInt(2))
	if !pr.ProbablyPrime(64) {
		return errorString("(p-1)/2 is not prime number")
	}
	return nil
}

func inRange(x, min, max *big.Int) bool {
	return x.Cmp(min) > 0 && x.Cmp(max) < 0
}

// checkDHParams ports crypto.CheckDHParams (range conditions only).
func checkDHParams(dhPrime, g, gA, gB *big.Int) error {
	one := big.NewInt(1)
	dhPrimeMinusOne := new(big.Int).Sub(dhPrime, one)
	if !inRange(g, one, dhPrimeMinusOne) {
		return errorString("kex: bad g, g must be 1 < g < dh_prime - 1")
	}
	if !inRange(gA, one, dhPrimeMinusOne) {
		return errorString("kex: bad g_a, g_a must be 1 < g_a < dh_prime - 1")
	}
	if !inRange(gB, one, dhPrimeMinusOne) {
		return errorString("kex: bad g_b, g_b must be 1 < g_b < dh_prime - 1")
	}

	safetyRangeMin := new(big.Int).Exp(big.NewInt(2), big.NewInt(rsaKeyBits-64), nil)
	safetyRangeMax := new(big.Int).Sub(dhPrime, safetyRangeMin)
	if !inRange(gA, safetyRangeMin, safetyRangeMax) {
		return errorString("kex: bad g_a, g_a must be 2^(2048-64) < g_a < dh_prime - 2^(2048-64)")
	}
	if !inRange(gB, safetyRangeMin, safetyRangeMax) {
		return errorString("kex: bad g_b, g_b must be 2^(2048-64) < g_b < dh_prime - 2^(2048-64)")
	}
	return nil
}

// randInt128 / randInt256 fill TL integers from random.
func randInt128(random io.Reader) (tl.Int128, error) {
	var v tl.Int128
	_, err := io.ReadFull(random, v[:])
	return v, err
}

func randInt256(random io.Reader) (tl.Int256, error) {
	var v tl.Int256
	_, err := io.ReadFull(random, v[:])
	return v, err
}
