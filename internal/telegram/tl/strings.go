package tl

import (
	"io"
	"math"
)

// TL string/bytes serialization.
//
// If L <= 253, the serialization contains one byte with the value of L,
// then L bytes of the string followed by 0 to 3 characters containing 0,
// such that the overall length of the value be divisible by 4.
//
// If L >= 254, the serialization contains byte 254, followed by 3 bytes
// with the string length L, followed by L bytes of the string, further
// followed by 0 to 3 null padding bytes.

const (
	maxSmallStringLength = 253
	firstLongStringByte  = 254
)

// mathFloat64bits / mathFloat64frombits avoid importing math twice in this
// package while keeping the helpers local.
func mathFloat64bits(v float64) uint64 {
	return math.Float64bits(v)
}

func mathFloat64frombits(v uint64) float64 {
	return math.Float64frombits(v)
}

func nearestPaddedValueLength(l int) int {
	n := (l / Word) * Word
	if n < l {
		n += Word
	}
	return n
}

func encodeString(b []byte, v string) []byte {
	l := len(v)
	if l <= maxSmallStringLength {
		b = append(b, byte(l))
		b = append(b, v...)
		currentLen := l + 1
		b = append(b, make([]byte, nearestPaddedValueLength(currentLen)-currentLen)...)
		return b
	}

	b = append(b, firstLongStringByte, byte(l), byte(l>>8), byte(l>>16))
	b = append(b, v...)
	currentLen := l + 4
	b = append(b, make([]byte, nearestPaddedValueLength(currentLen)-currentLen)...)
	return b
}

func encodeBytes(b []byte, v []byte) []byte {
	l := len(v)
	if l <= maxSmallStringLength {
		b = append(b, byte(l))
		b = append(b, v...)
		currentLen := l + 1
		b = append(b, make([]byte, nearestPaddedValueLength(currentLen)-currentLen)...)
		return b
	}

	b = append(b, firstLongStringByte, byte(l), byte(l>>8), byte(l>>16))
	b = append(b, v...)
	currentLen := l + 4
	b = append(b, make([]byte, nearestPaddedValueLength(currentLen)-currentLen)...)
	return b
}

func decodeString(buf []byte) (n int, s string, err error) {
	return decodeBytesString(buf, true)
}

func decodeBytes(buf []byte) (n int, v []byte, err error) {
	return decodeBytesBuf(buf)
}

func decodeBytesString(buf []byte, asString bool) (int, string, error) {
	if len(buf) < 1 {
		return 0, "", io.ErrUnexpectedEOF
	}
	l := int(buf[0])
	from := 1
	if l == firstLongStringByte {
		if len(buf) < 4 {
			return 0, "", io.ErrUnexpectedEOF
		}
		l = int(buf[1]) | int(buf[2])<<8 | int(buf[3])<<16
		from = 4
	} else if l > maxSmallStringLength {
		// 255 is not a valid string length.
		return 0, "", &InvalidLengthError{Length: l, Where: "string"}
	}

	end := from + l
	if l < 0 || end < from || end > len(buf) {
		return 0, "", io.ErrUnexpectedEOF
	}

	if from+l > len(buf) {
		return 0, "", io.ErrUnexpectedEOF
	}
	return nearestPaddedValueLength(from + l), string(buf[from : from+l]), nil
}

func decodeBytesBuf(buf []byte) (int, []byte, error) {
	if len(buf) < 1 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	l := int(buf[0])
	from := 1
	if l == firstLongStringByte {
		if len(buf) < 4 {
			return 0, nil, io.ErrUnexpectedEOF
		}
		l = int(buf[1]) | int(buf[2])<<8 | int(buf[3])<<16
		from = 4
	} else if l > maxSmallStringLength {
		return 0, nil, &InvalidLengthError{Length: l, Where: "bytes"}
	}

	if from+l > len(buf) {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return nearestPaddedValueLength(from + l), buf[from : from+l], nil
}
