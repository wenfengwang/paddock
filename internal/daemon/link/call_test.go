// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
)

func TestCall(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []codes.Code
		stops   bool
		want    codes.Code
	}{
		"answered at once":          {answers: []codes.Code{codes.OK}, want: codes.OK},
		"answered at the third try": {answers: []codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.OK}, want: codes.OK},
		"refused":                   {answers: []codes.Code{codes.Unavailable, codes.InvalidArgument}, want: codes.InvalidArgument},
		"stopped":                   {answers: []codes.Code{codes.Unavailable, codes.Internal}, stops: true, want: codes.Internal},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			c := clock.NewFake(time.Unix(0, 0))
			over := make(chan struct{})
			defer close(over)
			go func() {
				for {
					select {
					case <-over:
						return
					case <-time.After(time.Millisecond):
						c.Advance(lastRepeat)
					}
				}
			}()
			calls := 0
			err := Call(ctx, c, func(context.Context) error {
				code := tc.answers[calls]
				if calls++; calls == len(tc.answers) && tc.stops {
					stop()
				}
				return status.Error(code, "")
			})
			if status.Code(err) != tc.want || calls != len(tc.answers) {
				t.Errorf("%v after %d calls", err, calls)
			}
		})
	}
}
