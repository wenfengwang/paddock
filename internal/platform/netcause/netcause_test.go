// SPDX-License-Identifier: AGPL-3.0-only

package netcause

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

func TestOf(t *testing.T) {
	peer := &net.TCPAddr{IP: net.ParseIP("10.0.0.7"), Port: 22}
	op := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Addr: peer, Err: err} }
	for _, c := range []struct {
		err  error
		want string
	}{
		{op(&net.DNSError{Err: "no such host", Name: "machine.example.com", Server: "10.96.0.10:53", IsNotFound: true}), NotFound},
		{&url.Error{Op: "Get", URL: "https://x.example.com", Err: op(&net.DNSError{Err: "i/o timeout", Name: "x.example.com", Server: "10.96.0.10:53", IsTimeout: true})}, NotFound},
		{op(os.NewSyscallError("connect", syscall.ECONNREFUSED)), Refused},
		{fmt.Errorf("ssh: dial: %w", op(os.ErrDeadlineExceeded)), NoAnswer},
		{fmt.Errorf("check: %w", context.DeadlineExceeded), NoAnswer},
		{op(os.NewSyscallError("read", syscall.ECONNRESET)), Closed},
		{fmt.Errorf("read the answer: %w", io.ErrUnexpectedEOF), Closed},
		{op(os.NewSyscallError("connect", syscall.EHOSTUNREACH)), Unreachable},
		{op(os.NewSyscallError("connect", syscall.ENETUNREACH)), Unreachable},
		{&url.Error{Op: "Get", URL: "https://x.example.com", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}, Untrusted},
		{errors.New("dial tcp 10.0.0.7:22: connect: connection refused"), Failed},
	} {
		if got := Of(c.err); got != c.want {
			t.Errorf("Of(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
