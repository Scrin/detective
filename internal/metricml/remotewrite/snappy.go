package remotewrite

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// ErrTooLarge is a request that decodes to more than the limit it's read with.
var ErrTooLarge = errors.New("remote_write request too large")

// ErrCorrupt is a request that isn't snappy-compressed protobuf as remote_write sends it.
var ErrCorrupt = errors.New("remote_write request corrupt")

// unsnappy decodes a snappy block, as remote_write compresses its requests, refusing one that says it decodes to more
// than limit bytes before allocating anything.
func unsnappy(src []byte, limit int) ([]byte, error) {
	n, k := binary.Uvarint(src)
	switch {
	case k <= 0:
		return nil, fmt.Errorf("%w: no length", ErrCorrupt)
	case n > uint64(limit): //nolint:gosec // limit is positive
		return nil, fmt.Errorf("%w: it decodes to %d bytes, over %d", ErrTooLarge, n, limit)
	}
	dst := make([]byte, 0, n)
	for s := src[k:]; len(s) > 0; {
		tag := s[0]
		s = s[1:]
		var length, offset int
		switch tag & 3 {
		case 0: // a literal: its length, then that many bytes
			l := int(tag >> 2)
			if l >= 60 {
				w := l - 59
				if len(s) < w {
					return nil, fmt.Errorf("%w: a literal's length is cut short", ErrCorrupt)
				}
				l = 0
				for i := range w {
					l |= int(s[i]) << (8 * i)
				}
				s = s[w:]
			}
			l++
			if l <= 0 || len(s) < l || uint64(len(dst)+l) > n {
				return nil, fmt.Errorf("%w: a literal runs past its end", ErrCorrupt)
			}
			dst = append(dst, s[:l]...)
			s = s[l:]
			continue
		case 1: // a copy, 4 to 11 bytes from up to 2047 back
			if len(s) < 1 {
				return nil, fmt.Errorf("%w: a copy is cut short", ErrCorrupt)
			}
			length, offset = 4+int(tag>>2&7), int(tag&0xe0)<<3|int(s[0])
			s = s[1:]
		case 2: // a copy, up to 64 bytes from up to 65,535 back
			if len(s) < 2 {
				return nil, fmt.Errorf("%w: a copy is cut short", ErrCorrupt)
			}
			length, offset = 1+int(tag>>2), int(binary.LittleEndian.Uint16(s))
			s = s[2:]
		default: // a copy, up to 64 bytes from further back
			if len(s) < 4 {
				return nil, fmt.Errorf("%w: a copy is cut short", ErrCorrupt)
			}
			length, offset = 1+int(tag>>2), int(binary.LittleEndian.Uint32(s))
			s = s[4:]
		}
		if offset <= 0 || offset > len(dst) || uint64(len(dst)+length) > n {
			return nil, fmt.Errorf("%w: a copy reaches outside what's decoded", ErrCorrupt)
		}
		// Byte by byte, as a copy may overlap what it writes.
		from := len(dst) - offset
		for i := range length {
			dst = append(dst, dst[from+i])
		}
	}
	if uint64(len(dst)) != n {
		return nil, fmt.Errorf("%w: it decodes to %d bytes, not the %d it says", ErrCorrupt, len(dst), n)
	}
	return dst, nil
}

// snappy writes b as a snappy block of literals, uncompressed: enough for tests and tools that send requests.
func snappy(b []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(len(b)))
	for len(b) > 0 {
		n := min(len(b), 1<<16)
		var l [4]byte
		binary.LittleEndian.PutUint32(l[:], uint32(n-1)) //nolint:gosec // n is at most 1<<16
		out = append(out, 62<<2, l[0], l[1], l[2])
		out = append(out, b[:n]...)
		b = b[n:]
	}
	return out
}
