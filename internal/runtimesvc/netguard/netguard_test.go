// SPDX-License-Identifier: AGPL-3.0-only

package netguard_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/netcause/leaktest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/netguard"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

var private = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7", "::1/128", "127.0.0.0/8"}

func guard(list ...string) *netguard.Guard {
	var p []netip.Prefix
	for _, s := range list {
		p = append(p, netip.MustParsePrefix(s))
	}
	return netguard.New(p)
}

func TestBlocks(t *testing.T) {
	open, closed := netguard.New(nil), guard(private...)
	always := []string{"169.254.169.254", "169.254.0.1", "fe80::1", "fe80::1%eth0", "::ffff:169.254.169.254",
		"fd00:ec2::254", "fd20:ce::254", "100.100.100.200", "0.0.0.0", "0.1.2.3", "::"}
	listed := []string{"127.0.0.1", "127.1.2.3", "::1", "::ffff:127.0.0.1", "10.1.2.3", "172.16.0.1", "172.31.255.255",
		"192.168.1.1", "100.64.0.1", "fd12:3456::1", "fc00::1"}
	public := []string{"8.8.8.8", "1.1.1.1", "172.32.0.1", "100.128.0.1", "2001:4860:4860::8888", "::ffff:8.8.8.8"}
	check := func(g *netguard.Guard, addrs []string, want bool) {
		t.Helper()
		for _, a := range addrs {
			if got := g.Blocks(netip.MustParseAddr(a)); got != want {
				t.Errorf("%s: blocked %v, want %v", a, got, want)
			}
		}
	}
	check(open, always, true)
	check(closed, always, true)
	check(open, listed, false)
	check(closed, listed, true)
	check(open, public, false)
	check(closed, public, false)
}

func listen(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("listen on %s: %v", addr, err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return ln
}

func TestDial(t *testing.T) {
	ctx := context.Background()
	ln := listen(t, "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	gone := listen(t, "127.0.0.1:0")
	_, gonePort, _ := net.SplitHostPort(gone.Addr().String())
	gone.Close()

	c, err := netguard.New(nil).DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("loopback when only the always-blocked ranges are: %v", err)
	}
	c.Close()

	g := guard(private...)
	var msgs []string
	for _, addr := range []string{"127.0.0.1:" + port, "127.0.0.1:" + gonePort, "localhost:" + port, "[::1]:" + port,
		"169.254.169.254:80", "metadata.google.internal:80", "Metadata.Google.Internal.:80", "metadata:80"} {
		c, err := g.DialContext(ctx, "tcp", addr)
		if err == nil {
			c.Close()
			t.Fatalf("%s was dialed", addr)
		}
		if !errors.Is(err, netguard.ErrBlocked) || sandbox.Reason(err) == "" {
			t.Fatalf("%s: %v", addr, err)
		}
		leaktest.NoForeignAddresses(t, err.Error())
		msgs = append(msgs, err.Error())
	}
	if open, shut := msgs[0], strings.ReplaceAll(msgs[1], gonePort, port); open != shut {
		t.Fatalf("a listening port and a closed one differ:\n%s\n%s", open, shut)
	}
}

func TestHTTPClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	if resp, err := guard().HTTPClient().Get(srv.URL); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	_, err := guard("127.0.0.0/8").HTTPClient().Get(srv.URL)
	if !errors.Is(err, netguard.ErrBlocked) || sandbox.Reason(err) == "" {
		t.Fatalf("a blocked request: %v", err)
	}

	other := listen(t, "127.0.0.2:0")
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+other.Addr().String()+"/", http.StatusFound)
	}))
	defer redirect.Close()
	_, err = guard("127.0.0.2/32").HTTPClient().Get(redirect.URL)
	if !errors.Is(err, netguard.ErrBlocked) || sandbox.Reason(err) == "" {
		t.Fatalf("a redirect to a blocked address: %v", err)
	}
}
