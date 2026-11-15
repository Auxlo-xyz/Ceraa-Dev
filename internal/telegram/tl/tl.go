// Package tl implements the small subset of the TL binary codec that Ceraa
// needs after the gotd eviction. Ported from the gotd/td/bin subset that
// internal/telegram uses, keeping the wire format byte-for-byte identical.
package tl

import (
	"encoding/binary"
	"io"
	"math/big"
	"strconv"
)

// Word is the size in bytes of the smallest serialized unit.
const Word = 4

// PreallocateLimit is a vector pre-allocation limit.
const PreallocateLimit = 1024

// Well-known TL constructor ids used by the codec helpers.
const (
	TypeVector = 0x15c4b51c
	TypeTrue   = 0x997275b5
	TypeFalse  = 0xbc799737
)

// Encoder is TL object serialization interface.
type Encoder interface {
	Encode(b *Buffer) error
}

// Decoder is TL object deserialization interface.
type Decoder interface {
	Decode(b *Buffer) error
}

// UnexpectedID is returned when an unexpected type id is encountered.
type UnexpectedID struct {
	ID uint32
}

func (u *UnexpectedID) Error() string {
	return strconv.FormatUint(uint64(u.ID), 16)
}

// NewUnexpectedID creates new UnexpectedID.
func NewUnexpectedID(id uint32) *UnexpectedID {
	return &UnexpectedID{ID: id}
}

// InvalidLengthError denotes that a length field was invalid.
type InvalidLengthError struct {
	Length int
	Where  string
}

func (i *InvalidLengthError) Error() string {
	return "invalid length " + strconv.Itoa(i.Length) + " of " + i.Where
}

// Buffer implements low level binary (de-)serialization for TL.
type Buffer struct {
	Buf []byte
}

// Encode wrapper.
func (b *Buffer) Encode(e Encoder) error { return e.Encode(b) }

// Decode wrapper.
func (b *Buffer) Decode(d Decoder) error { return d.Decode(b) }

// ResetN resets buffer and expands it to fit n bytes.
func (b *Buffer) ResetN(n int) { b.Buf = append(b.Buf[:0], make([]byte, n)...) }

// Expand expands buffer to add n bytes.
func (b *Buffer) Expand(n int) { b.Buf = append(b.Buf, make([]byte, n)...) }

// Skip moves cursor for next n bytes.
func (b *Buffer) Skip(n int) { b.Buf = b.Buf[n:] }

// Read implements io.Reader.
func (b *Buffer) Read(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(b.Buf) == 0 {
		return 0, io.EOF
	}
	n = copy(p, b.Buf)
	b.Buf = b.Buf[n:]
	return n, nil
}

// Copy returns new copy of buffer.
func (b *Buffer) Copy() []byte { return append([]byte{}, b.Buf...) }

// Raw returns internal byte slice.
func (b Buffer) Raw() []byte { return b.Buf }

// Len returns length of internal buffer.
func (b Buffer) Len() int { return len(b.Buf) }

// ResetTo sets internal buffer exactly to provided value.
func (b *Buffer) ResetTo(buf []byte) { b.Buf = buf }

// Reset buffer to zero length.
func (b *Buffer) Reset() { b.Buf = b.Buf[:0] }

// PutID serializes type definition id, like a8509bda.
func (b *Buffer) PutID(id uint32) { b.PutUint32(id) }

// Put appends raw bytes to buffer.
func (b *Buffer) Put(raw []byte) { b.Buf = append(b.Buf, raw...) }

// PutString serializes bare string.
func (b *Buffer) PutString(s string) { b.Buf = encodeString(b.Buf, s) }

// PutBytes serializes bare byte string.
func (b *Buffer) PutBytes(v []byte) { b.Buf = encodeBytes(b.Buf, v) }

// PutVectorHeader serializes vector header with provided length.
func (b *Buffer) PutVectorHeader(length int) {
	b.PutID(TypeVector)
	b.PutInt32(int32(length))
}

// PutInt serializes v as signed 32-bit integer.
func (b *Buffer) PutInt(v int) { b.PutInt32(int32(v)) }

// PutBool serializes bare boolean.
func (b *Buffer) PutBool(v bool) {
	switch v {
	case true:
		b.PutID(TypeTrue)
	case false:
		b.PutID(TypeFalse)
	}
}

// PutUint16 serializes unsigned 16-bit integer.
func (b *Buffer) PutUint16(v uint16) {
	t := make([]byte, 2)
	binary.LittleEndian.PutUint16(t, v)
	b.Buf = append(b.Buf, t...)
}

// PutInt32 serializes signed 32-bit integer.
func (b *Buffer) PutInt32(v int32) { b.PutUint32(uint32(v)) }

// PutUint32 serializes unsigned 32-bit integer.
func (b *Buffer) PutUint32(v uint32) {
	t := make([]byte, Word)
	binary.LittleEndian.PutUint32(t, v)
	b.Buf = append(b.Buf, t...)
}

// PutInt53 serializes v as signed integer.
func (b *Buffer) PutInt53(v int64) { b.PutLong(v) }

// PutLong serializes v as signed integer.
func (b *Buffer) PutLong(v int64) { b.PutUint64(uint64(v)) }

// PutUint64 serializes v as unsigned 64-bit integer.
func (b *Buffer) PutUint64(v uint64) {
	t := make([]byte, Word*2)
	binary.LittleEndian.PutUint64(t, v)
	b.Buf = append(b.Buf, t...)
}

// PutDouble serializes v as 64-bit floating point.
func (b *Buffer) PutDouble(v float64) { b.PutUint64(mathFloat64bits(v)) }

// PutInt128 serializes v as 128-bit signed integer.
func (b *Buffer) PutInt128(v Int128) { b.Buf = append(b.Buf, v[:]...) }

// PutInt256 serializes v as 256-bit signed integer.
func (b *Buffer) PutInt256(v Int256) { b.Buf = append(b.Buf, v[:]...) }

// PeekID returns next type id in Buffer, but does not consume it.
func (b *Buffer) PeekID() (uint32, error) {
	if len(b.Buf) < Word {
		return 0, io.ErrUnexpectedEOF
	}
	return binary.LittleEndian.Uint32(b.Buf), nil
}

// PeekN returns n bytes from Buffer to target, but does not consume it.
func (b *Buffer) PeekN(target []byte, n int) error {
	if len(b.Buf) < n {
		return io.ErrUnexpectedEOF
	}
	copy(target, b.Buf[:n])
	return nil
}

// ID decodes type id from Buffer.
func (b *Buffer) ID() (uint32, error) { return b.Uint32() }

// Uint32 decodes unsigned 32-bit integer from Buffer.
func (b *Buffer) Uint32() (uint32, error) {
	v, err := b.PeekID()
	if err != nil {
		return 0, err
	}
	b.Buf = b.Buf[Word:]
	return v, nil
}

// Uint decodes unsigned 32-bit integer from Buffer (alias).
func (b *Buffer) Uint() (uint32, error) { return b.Uint32() }

// Uint64 decodes 64-bit unsigned integer from Buffer.
func (b *Buffer) Uint64() (uint64, error) {
	const size = Word * 2
	if len(b.Buf) < size {
		return 0, io.ErrUnexpectedEOF
	}
	v := binary.LittleEndian.Uint64(b.Buf)
	b.Buf = b.Buf[size:]
	return v, nil
}

// Int32 decodes signed 32-bit integer from Buffer.
func (b *Buffer) Int32() (int32, error) {
	v, err := b.Uint32()
	if err != nil {
		return 0, err
	}
	return int32(v), nil
}

// ConsumeN consumes n bytes from buffer, writing them to target.
func (b *Buffer) ConsumeN(target []byte, n int) error {
	if err := b.PeekN(target, n); err != nil {
		return err
	}
	b.Buf = b.Buf[n:]
	return nil
}

// Bool decodes bare boolean from Buffer.
func (b *Buffer) Bool() (bool, error) {
	v, err := b.PeekID()
	if err != nil {
		return false, err
	}
	switch v {
	case TypeTrue:
		b.Buf = b.Buf[Word:]
		return true, nil
	case TypeFalse:
		b.Buf = b.Buf[Word:]
		return false, nil
	default:
		return false, NewUnexpectedID(v)
	}
}

// ConsumeID decodes type id from Buffer. If id differs from provided,
// the UnexpectedID error is returned and buffer is not consumed.
func (b *Buffer) ConsumeID(id uint32) error {
	v, err := b.PeekID()
	if err != nil {
		return err
	}
	if v != id {
		return NewUnexpectedID(v)
	}
	b.Buf = b.Buf[Word:]
	return nil
}

// VectorHeader decodes vector length from Buffer.
func (b *Buffer) VectorHeader() (int, error) {
	if err := b.ConsumeID(TypeVector); err != nil {
		return 0, err
	}
	n, err := b.Int()
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, &InvalidLengthError{Length: n, Where: "vector"}
	}
	return n, nil
}

// String decodes string from Buffer.
func (b *Buffer) String() (string, error) {
	n, v, err := decodeString(b.Buf)
	if err != nil {
		return "", err
	}
	if len(b.Buf) < n {
		return "", io.ErrUnexpectedEOF
	}
	b.Buf = b.Buf[n:]
	return v, nil
}

// Bytes decodes byte slice from Buffer.
func (b *Buffer) Bytes() ([]byte, error) {
	n, v, err := decodeBytes(b.Buf)
	if err != nil {
		return nil, err
	}
	if len(b.Buf) < n {
		return nil, io.ErrUnexpectedEOF
	}
	b.Buf = b.Buf[n:]
	return append([]byte(nil), v...), nil
}

// Int decodes integer from Buffer.
func (b *Buffer) Int() (int, error) {
	v, err := b.Int32()
	if err != nil {
		return 0, err
	}
	return int(v), nil
}

// Double decodes 64-bit floating point from Buffer.
func (b *Buffer) Double() (float64, error) {
	v, err := b.Long()
	if err != nil {
		return 0, err
	}
	return mathFloat64frombits(uint64(v)), nil
}

// Int53 decodes 53-bit signed integer from Buffer.
func (b *Buffer) Int53() (int64, error) { return b.Long() }

// Long decodes 64-bit signed integer from Buffer.
func (b *Buffer) Long() (int64, error) {
	v, err := b.Uint64()
	if err != nil {
		return 0, err
	}
	return int64(v), nil
}

// Int128 decodes 128-bit signed integer from Buffer.
func (b *Buffer) Int128() (Int128, error) {
	v := Int128{}
	if len(b.Buf) < len(v) {
		return Int128{}, io.ErrUnexpectedEOF
	}
	copy(v[:len(v)], b.Buf[:len(v)])
	b.Buf = b.Buf[len(v):]
	return v, nil
}

// Int256 decodes 256-bit signed integer from Buffer.
func (b *Buffer) Int256() (Int256, error) {
	v := Int256{}
	if len(b.Buf) < len(v) {
		return Int256{}, io.ErrUnexpectedEOF
	}
	copy(v[:len(v)], b.Buf[:len(v)])
	b.Buf = b.Buf[len(v):]
	return v, nil
}

// Fields represent a bitfield value that compactly encodes information
// about provided conditional fields.
type Fields uint32

// Zero returns true, if all bits are equal to zero.
func (f Fields) Zero() bool { return f == 0 }

// String implement fmt.Stringer
func (f Fields) String() string { return strconv.FormatUint(uint64(f), 2) }

// Decode implements Decoder.
func (f *Fields) Decode(b *Buffer) error {
	v, err := b.Int32()
	if err != nil {
		return err
	}
	*f = Fields(v)
	return nil
}

// Encode implements Encoder.
func (f Fields) Encode(b *Buffer) error {
	b.PutUint32(uint32(f))
	return nil
}

// Has reports whether field with index n was set.
func (f Fields) Has(n int) bool { return f&(1<<n) != 0 }

// Unset unsets field with index n.
func (f *Fields) Unset(n int) { *f &= ^(1 << n) }

// Set sets field with index n.
func (f *Fields) Set(n int) { *f |= 1 << n }

// Int128 represents signed 128-bit integer.
type Int128 [16]byte

// Decode implements Decoder.
func (i *Int128) Decode(buf *Buffer) error {
	v, err := buf.Int128()
	if err != nil {
		return err
	}
	*i = v
	return nil
}

// Encode implements Encoder.
func (i Int128) Encode(b *Buffer) error {
	b.PutInt128(i)
	return nil
}

// BigInt returns corresponding big.Int value.
func (i Int128) BigInt() *big.Int { return big.NewInt(0).SetBytes(i[:]) }

// Int256 represents signed 256-bit integer.
type Int256 [32]byte

// Decode implements Decoder.
func (i *Int256) Decode(buf *Buffer) error {
	v, err := buf.Int256()
	if err != nil {
		return err
	}
	*i = v
	return nil
}

// Encode implements Encoder.
func (i Int256) Encode(b *Buffer) error {
	b.PutInt256(i)
	return nil
}

// BigInt returns corresponding big.Int value.
func (i Int256) BigInt() *big.Int { return big.NewInt(0).SetBytes(i[:]) }
