// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package sandboxsvc

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type watcher struct{}

func newWatcher(string) (*watcher, error) {
	return nil, status.Error(codes.Unimplemented, "watch: file watch needs Linux")
}

func (*watcher) close() {}

func (*watcher) next() ([]change, error) { return nil, nil }
