// SPDX-License-Identifier: Apache-2.0

// Package sse reads server-sent events.
package sse

import (
	"bufio"
	"bytes"
	"io"
	"iter"
)

// Data yields the data of each event in r, at most limit bytes at a time,
// and last the error that ended the stream, if any.
func Data(r io.Reader, limit int) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		s := bufio.NewScanner(r)
		s.Buffer(nil, limit)
		var data []byte
		for s.Scan() {
			line := s.Bytes()
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(append(data, value...), '\n')
			}
			if len(data) > limit {
				yield(nil, bufio.ErrTooLong)
				return
			}
			if len(line) == 0 && len(bytes.TrimSpace(data)) != 0 {
				if !yield(data, nil) {
					return
				}
				data = data[:0]
			}
		}
		if err := s.Err(); err != nil {
			yield(nil, err)
		}
	}
}
