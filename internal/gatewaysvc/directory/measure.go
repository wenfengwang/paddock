// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bufio"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	objectsLimit  = 100_000
	inflatedLimit = 256 << 20
)

var errTooLarge = errors.New("the pack is too large")

const (
	packedOffsetDelta = 6
	packedRefDelta    = 7
)

func measure(r *bufio.Reader) (objects int, size int64, err error) {
	var head [12]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, 0, fmt.Errorf("the pack has no header: %w", err)
	}
	version := binary.BigEndian.Uint32(head[4:])
	if string(head[:4]) != "PACK" || version != 2 && version != 3 {
		return 0, 0, errors.New("this is not a pack")
	}
	count := binary.BigEndian.Uint32(head[8:])
	if count > objectsLimit {
		return 0, 0, errTooLarge
	}
	var inflate io.ReadCloser
	for range count {
		n, err := measureObject(r, &inflate)
		if err != nil {
			return 0, 0, err
		}
		if size += n; size > inflatedLimit {
			return 0, 0, errTooLarge
		}
	}
	return int(count), size, nil
}

func measureObject(r *bufio.Reader, inflate *io.ReadCloser) (int64, error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, fmt.Errorf("the pack ends early: %w", err)
	}
	kind := b >> 4 & 7
	size := int64(b & 15)
	if b&0x80 != 0 {
		rest, err := binary.ReadUvarint(r)
		if err != nil {
			return 0, fmt.Errorf("an object has no size: %w", err)
		}
		if rest > addLimit {
			return 0, errTooLarge
		}
		size |= int64(rest) << 4
	}
	switch kind {
	case packedOffsetDelta:
		for b = 0x80; b&0x80 != 0; {
			if b, err = r.ReadByte(); err != nil {
				return 0, fmt.Errorf("the pack ends early: %w", err)
			}
		}
	case packedRefDelta:
		if _, err := r.Discard(20); err != nil {
			return 0, fmt.Errorf("the pack ends early: %w", err)
		}
	}
	if size > addLimit {
		return 0, errTooLarge
	}
	if *inflate == nil {
		*inflate, err = zlib.NewReader(r)
	} else {
		err = (*inflate).(zlib.Resetter).Reset(r, nil)
	}
	if err != nil {
		return 0, fmt.Errorf("an object does not inflate: %w", err)
	}
	start := &keeper{limit: 2 * binary.MaxVarintLen64}
	n, err := io.Copy(start, io.LimitReader(*inflate, size+1))
	if err != nil {
		return 0, fmt.Errorf("an object does not inflate: %w", err)
	}
	if n != size {
		return 0, errors.New("an object does not have the size it says")
	}
	if kind != packedOffsetDelta && kind != packedRefDelta {
		return size, nil
	}
	_, base := binary.Uvarint(start.buf.Bytes())
	if base <= 0 {
		return 0, errors.New("a delta has no size")
	}
	result, n2 := binary.Uvarint(start.buf.Bytes()[base:])
	if n2 <= 0 {
		return 0, errors.New("a delta has no size")
	}
	if result > addLimit {
		return 0, errTooLarge
	}
	return size + int64(result), nil
}
