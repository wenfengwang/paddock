// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"fmt"

	"go.paddockai.dev/agentsdk/internal/fakeharness"
)

type DeltaCodec interface {
	Streams(lines []fakeharness.TrafficLine) []string
	Text(line []byte) string
	SetText(line []byte, text string) ([]byte, error)
}

func ScrubStreams(lines []fakeharness.TrafficLine, codec DeltaCodec, s *Scrubber) ([]fakeharness.TrafficLine, error) {
	streams := codec.Streams(lines)
	text := map[string]string{}
	for i, l := range lines {
		if streams[i] != "" {
			text[streams[i]] += codec.Text(l.Line)
		}
	}
	out := make([]fakeharness.TrafficLine, 0, len(lines))
	merged := map[string]bool{}
	for i, l := range lines {
		stream := streams[i]
		if stream == "" {
			out = append(out, l)
			continue
		}
		scrubbed := string(s.Scrub([]byte(text[stream])))
		if scrubbed == text[stream] {
			out = append(out, l)
			continue
		}
		if merged[stream] {
			continue
		}
		merged[stream] = true
		line, err := codec.SetText(l.Line, scrubbed)
		if err != nil {
			return nil, fmt.Errorf("testenv: rewrite delta of stream %s: %w", stream, err)
		}
		l.Line = line
		out = append(out, l)
	}
	return out, nil
}
