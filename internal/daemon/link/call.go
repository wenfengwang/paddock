// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
)

const (
	callLimit   = 10 * time.Second
	firstRepeat = 250 * time.Millisecond
	lastRepeat  = 5 * time.Second
)

func Call(ctx context.Context, c clock.Clock, call func(context.Context) error) error {
	for wait := firstRepeat; ; wait = min(2*wait, lastRepeat) {
		once, cancel := context.WithTimeout(ctx, callLimit)
		err := call(once)
		cancel()
		if err == nil || ctx.Err() != nil || answered(err) || !clock.Sleep(ctx, c, wait) {
			return err
		}
	}
}

func answered(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.NotFound, codes.AlreadyExists, codes.PermissionDenied, codes.FailedPrecondition, codes.OutOfRange, codes.Unimplemented:
		return true
	}
	return false
}
