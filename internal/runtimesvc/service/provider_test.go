// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
)

var testDaemons = Daemons{ReleasesURL: "https://paddock.example/releases/paddockd",
	GatewayAddr: "gateway.example.com:443", ModelEndpoint: "https://models.example.com"}

func TestOpenAnInstance(t *testing.T) {
	c := NewProviders(testDaemons, nil)
	b, err := c.Open("e2b", `{"apiKey":"k","image":"tpl","idleSleepSeconds":1800}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Provider.(*e2b.Provider); !ok || b.BaseImage != "tpl" || b.IdleSleep != 30*time.Minute {
		t.Fatalf("e2b kind built %T from %q, idle sleep %v", b.Provider, b.BaseImage, b.IdleSleep)
	}
	b, err = c.Open("instabox", `{"apiKey":"k","endpoint":"https://instabox.example","image":"snap"}`)
	if err != nil {
		t.Fatal(err)
	}
	if ip, ok := b.Provider.(*instabox.Provider); !ok || ip.Releases == nil || b.BaseImage != "snap" || b.IdleSleep != 10*time.Minute {
		t.Fatalf("instabox kind built %T %+v", b.Provider, b)
	}
	hostKey, _ := sshtest.NewKey(t)
	_, userKey := sshtest.NewKey(t)
	machine, _ := json.Marshal(map[string]any{"host": "machine.example", "user": "paddock", "privateKey": string(userKey),
		"hostKey": string(gossh.MarshalAuthorizedKey(hostKey.PublicKey()))})
	b, err = c.Open("ssh", string(machine))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Provider.(*ssh.Provider); !ok || b.BaseImage != ssh.Image || b.IdleSleep != 0 {
		t.Fatalf("ssh kind built %T %+v", b.Provider, b)
	}
	b, err = c.Open("ssh", strings.Replace(string(machine), `"user":"paddock"`, `"user":"paddock","idleSleepSeconds":600`, 1))
	if err != nil || b.IdleSleep != 10*time.Minute {
		t.Fatalf("ssh with its own idle sleep: %v, idle sleep %v", err, b.IdleSleep)
	}
	if _, err := NewProviders(Daemons{}, nil).Open("ssh", string(machine)); err == nil {
		t.Error("ssh was opened without daemon releases")
	}
	for _, bad := range []struct{ kind, config string }{
		{"local", `{}`},
		{"ssh", `{"host":"h"}`},
		{"e2b", `{"apiKey":"k","image":1}`},
		{"e2b", `{"apiKey":"k","image":"tpl"} {}`},
		{"instabox", `not json`},
	} {
		if _, err := c.Open(bad.kind, bad.config); err == nil {
			t.Errorf("%s %s was accepted", bad.kind, bad.config)
		}
	}
	if b, err := c.Open("e2b", `{"apiKey":"k","image":"tpl","idleSleepSeconds":0,"addedLater":null}`); err != nil || b.IdleSleep != 0 {
		t.Fatalf("idleSleepSeconds 0: %v, idle sleep %v", err, b.IdleSleep)
	}
}

func TestInstanceOnABlockedAddress(t *testing.T) {
	s := sshtest.Start(t)
	host, port := s.Endpoint()
	closed := porttest.Port(t)
	machine := func(port int) string {
		b, _ := json.Marshal(map[string]any{"host": host, "port": port, "user": "root", "privateKey": s.UserKey(),
			"hostKey": s.AuthorizedHostKey()})
		return string(b)
	}
	get := func(c *Providers, port int) error {
		t.Helper()
		b, err := c.Open("ssh", machine(port))
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		_, err = b.KeepAlive(context.Background(), "ssh-00000000000000000000000000000000")
		return err
	}
	if err := get(NewProviders(testDaemons, nil), port); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("the machine on loopback with loopback allowed: %v", err)
	}
	c := NewProviders(testDaemons, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")})
	open, shut := get(c, port), get(c, closed)
	for _, err := range []error{open, shut} {
		if sandbox.Reason(err) != "the deployment blocks connections to this address" || errors.Is(err, sandbox.ErrNotFound) {
			t.Fatalf("the machine on loopback with loopback blocked: %v", err)
		}
	}
	if a, b := open.Error(), strings.ReplaceAll(shut.Error(), strconv.Itoa(closed), strconv.Itoa(port)); a != b {
		t.Fatalf("a listening port and a closed one differ:\n%s\n%s", a, b)
	}
}
