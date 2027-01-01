// SPDX-License-Identifier: AGPL-3.0-only

package porttest

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"syscall"
	"testing"
)

type Listeners map[string]net.Listener

func (ls Listeners) Bind(t testing.TB, host string) string {
	t.Helper()
	ln, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	addr := ln.Addr().String()
	ls[addr] = ln
	return addr
}

func (ls Listeners) Listen(network, addr string) (net.Listener, error) {
	ln := ls[addr]
	if network != "tcp" || ln == nil {
		return nil, fmt.Errorf("no listener reserved for %s %s", network, addr)
	}
	delete(ls, addr)
	return ln, nil
}

// Processes that only accept a TCP port number cannot inherit the listener.
// Lease the matching UDP port across fixtures, below the ephemeral range so
// a concurrent bind to :0 does not take the TCP port during startup.
func Lease() (int, func(), error) {
	const first, size = 20000, 10000
	start := rand.IntN(size)
	for i := range size {
		port := first + (start+i)%size
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		lease, err := net.ListenPacket("udp4", addr)
		if err == nil {
			var ln net.Listener
			ln, err = net.Listen("tcp4", addr)
			if err == nil {
				ln.Close()
				return port, func() { lease.Close() }, nil
			}
			lease.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return 0, nil, fmt.Errorf("lease %s: %w", addr, err)
		}
	}
	return 0, nil, errors.New("no loopback ports available for a child process")
}

func Addr(t testing.TB) string {
	t.Helper()
	return fmt.Sprintf("127.0.0.1:%d", Port(t))
}

func Port(t testing.TB) int {
	t.Helper()
	port, release, err := Lease()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return port
}
