// SPDX-License-Identifier: AGPL-3.0-only

package ssh

import (
	"testing"

	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
)

type testServer struct{ *sshtest.Server }

func startServer(t *testing.T) *testServer { return &testServer{sshtest.Start(t)} }

func (s *testServer) config(user string) Config {
	host, port := s.Endpoint()
	return Config{Host: host, Port: port, User: user, PrivateKey: s.UserKey(), HostKey: s.AuthorizedHostKey()}
}
