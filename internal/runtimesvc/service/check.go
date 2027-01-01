// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/netcause"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

var checkTimeout = 15 * time.Second

const (
	keyGatewayAddr   = "gateway.public_addr"
	keyModelEndpoint = "models.public_url"
	keyReleasesURL   = daemonrelease.URLKey
)

func fault(field, format string, args ...any) error {
	return &sandbox.Refused{Field: field, Reason: fmt.Sprintf(format, args...)}
}

// Check opens a provider and asks it whether it takes what it is configured with.
func (p *Providers) Check(ctx context.Context, kind, config string) error {
	o, err := p.Open(kind, config)
	if err != nil {
		return err
	}
	return ask(ctx, o)
}

// nobody is metadata that no sandbox has: a provider that lists none took the key.
var nobody = map[string]string{sandboxlayout.AgentIDMetadata: "none"}

// address is the field of a configuration that says where the provider is.
var address = map[string]string{"e2b": "config.domain", "instabox": "config.endpoint", "ssh": "config.host"}

func ask(ctx context.Context, o lifecycle.Opened) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	defer o.Close()
	var err error
	if machine, ok := o.Provider.(*ssh.Provider); ok {
		err = machine.Probe(ctx)
	} else {
		_, err = o.List(ctx, nobody)
	}
	if err == nil {
		return nil
	}
	slog.WarnContext(ctx, "sandbox provider check", "kind", o.Kind, "error", err)
	field, words := address[o.Kind], netcause.Of(err)
	if a, ok := errors.AsType[*sandbox.Answer](err); ok {
		words = fmt.Sprintf("the sandbox provider answered %d", a.Status)
	}
	if refused, ok := errors.AsType[*sandbox.Refused](err); ok {
		if words = refused.Reason; refused.Field != "" {
			field = "config." + refused.Field
		}
	} else if !errors.Is(err, sandbox.ErrNotFound) {
		return status.Errorf(codes.FailedPrecondition, "%s: %s", field, words)
	}
	return fault(field, "%s: %s", field, words)
}

func (p *Providers) checkAddrs(kind string) error {
	gateway := p.daemons.GatewayAddr
	host, _, err := net.SplitHostPort(gateway)
	if err != nil || host == "" {
		return fault(keyGatewayAddr, "%s must be the host:port at which a sandbox of kind %s reaches the gateway, not %q", keyGatewayAddr, kind, gateway)
	}
	if loopback(host) {
		return fault(keyGatewayAddr, "%s is %s, a loopback address that a sandbox of kind %s cannot reach", keyGatewayAddr, gateway, kind)
	}
	u, err := url.Parse(p.daemons.ModelEndpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fault(keyModelEndpoint, "%s must be the URL at which a sandbox of kind %s reaches the model endpoint, not %q", keyModelEndpoint, kind, p.daemons.ModelEndpoint)
	}
	if loopback(u.Hostname()) {
		return fault(keyModelEndpoint, "%s is %s, a loopback address that a sandbox of kind %s cannot reach", keyModelEndpoint, p.daemons.ModelEndpoint, kind)
	}
	if kind == "e2b" {
		if err := e2b.CheckDaemonAddr(gateway); err != nil {
			return fault(keyGatewayAddr, "%s: %v", keyGatewayAddr, err)
		}
	}
	if p.daemons.ReleasesURL == "" {
		return fault(keyReleasesURL, "%s is not set; an instance of kind %s installs paddockd from it", keyReleasesURL, kind)
	}
	return nil
}

func loopback(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && (a.Unmap().IsLoopback() || a.IsUnspecified())
}
