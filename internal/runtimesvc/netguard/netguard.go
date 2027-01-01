// SPDX-License-Identifier: AGPL-3.0-only

package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"syscall"

	"github.com/wenfengwang/paddock/internal/platform/blockedaddr"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

var metadataNames = []string{"metadata", "metadata.google.internal"}

var ErrBlocked error = &sandbox.Refused{Reason: "the deployment blocks connections to this address"}

type Guard struct {
	blocked []netip.Prefix
}

func New(blocked []netip.Prefix) *Guard {
	return &Guard{blocked: append(slices.Clone(blockedaddr.Always), blocked...)}
}

func (g *Guard) Blocks(a netip.Addr) bool {
	a = a.WithZone("").Unmap()
	for _, p := range g.blocked {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func (g *Guard) control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || g.Blocks(ap.Addr()) {
		return ErrBlocked
	}
	return nil
}

func (g *Guard) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err == nil && slices.Contains(metadataNames, strings.TrimSuffix(strings.ToLower(host), ".")) {
		return nil, ErrBlocked
	}
	d := net.Dialer{Control: g.control}
	c, err := d.DialContext(ctx, network, addr)
	if errors.Is(err, ErrBlocked) {
		return nil, ErrBlocked
	}
	return c, err
}

func (g *Guard) HTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = g.DialContext
	return &http.Client{Transport: t}
}
