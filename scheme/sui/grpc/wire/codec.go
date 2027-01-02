// Package wire implements the subset of Sui RPC v2 used by the facilitator.
package wire

//go:generate go run generate.go

import (
	"encoding/binary"
	"errors"
	"math/bits"
	"time"
)

func (t *Timestamp) AsTime() time.Time {
	return time.Unix(t.Seconds, int64(t.Nanos)).UTC()
}

func varintSize(n uint64) int { return (bits.Len64(n|1) + 6) / 7 }

func bytesSize(n int) int { return varintSize(uint64(n)) + n }

func appendInt(dst []byte, tag, n uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(dst, tag), n)
}

var errInvalid = errors.New("invalid Sui protobuf message")

type decoder []byte

func (d *decoder) varint() (uint64, error) {
	v, n := binary.Uvarint(*d)
	if n <= 0 {
		return 0, errInvalid
	}
	*d = (*d)[n:]
	return v, nil
}

func (d *decoder) tag() (uint64, error) {
	tag, err := d.varint()
	if err != nil || tag < 8 || tag > 1<<32-1 {
		return 0, errInvalid
	}
	return tag, nil
}

func (d *decoder) bytes() ([]byte, error) {
	n, err := d.varint()
	if err != nil || n > uint64(len(*d)) {
		return nil, errInvalid
	}
	v := (*d)[:n:n]
	*d = (*d)[n:]
	return v, nil
}

// The projected messages are acyclic. Only unknown legacy groups can recurse
// arbitrarily, so cap their depth and require matching end tags.
func (d *decoder) skip(tag uint64, depth int) error {
	switch tag & 7 {
	case 0:
		_, err := d.varint()
		return err
	case 1, 5:
		n := 8
		if tag&7 == 5 {
			n = 4
		}
		if len(*d) < n {
			return errInvalid
		}
		*d = (*d)[n:]
		return nil
	case 2:
		_, err := d.bytes()
		return err
	case 3:
		if depth >= 64 {
			return errInvalid
		}
		for {
			next, err := d.tag()
			if err != nil || next == tag+1 {
				return err
			}
			if err := d.skip(next, depth+1); err != nil {
				return err
			}
		}
	default:
		return errInvalid
	}
}
