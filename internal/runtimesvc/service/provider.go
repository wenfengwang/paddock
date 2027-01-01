// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/config"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/netguard"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh"
	"github.com/wenfengwang/paddock/internal/sandboxkind"
)

type Daemons struct {
	ReleasesURL   string
	GatewayAddr   string
	ModelEndpoint string
}

type Network struct {
	Vendors  *http.Client
	Releases *http.Client
	Dial     ssh.Dial
}

// Providers opens sandbox providers. Local is the one of kind local, which only paddock server has.
type Providers struct {
	Local    sandbox.Provider
	daemons  Daemons
	releases *daemonrelease.Releases
	net      Network
}

func NewProviders(d Daemons, blocked []netip.Prefix) *Providers {
	g := netguard.New(blocked)
	return NewProvidersOn(d, Network{Vendors: g.HTTPClient(), Releases: http.DefaultClient, Dial: g.DialContext})
}

func NewProvidersOn(d Daemons, n Network) *Providers {
	return &Providers{daemons: d, releases: daemonrelease.New(d.ReleasesURL, n.Releases), net: n}
}

// Open makes the provider of a configuration, which whoever stored it has checked. It asks nobody.
func (p *Providers) Open(kind, config string) (lifecycle.Opened, error) {
	idle := sandboxkind.DefaultIdleSleepSeconds(kind)
	err := json.Unmarshal([]byte(config), &struct{ IdleSleepSeconds *int }{&idle})
	out := lifecycle.Opened{Provider: p.Local, Kind: kind, BaseImage: kind, IdleSleep: time.Duration(idle) * time.Second}
	if kind == "local" && p.Local != nil {
		return out, err
	}
	if err = cmp.Or(err, p.checkAddrs(kind)); err != nil {
		return out, err
	}
	raw := []byte(config)
	switch kind {
	case "e2b":
		c := &publicv1.E2BProviderConfigInput{}
		err = corejson.UnmarshalStored(raw, c)
		out.Provider, out.BaseImage = e2b.NewProvider(c.GetApiKey(), cmp.Or(c.GetDomain(), "e2b.app"), p.net.Vendors, p.releases), c.GetImage()
	case "instabox":
		c := &publicv1.InstaboxProviderConfigInput{}
		err = corejson.UnmarshalStored(raw, c)
		out.Provider, out.BaseImage = instabox.NewProvider(c.GetApiKey(), c.GetEndpoint(), p.net.Vendors, p.releases), c.GetImage()
	case "ssh":
		c := &publicv1.SSHProviderConfigInput{}
		if err = corejson.UnmarshalStored(raw, c); err == nil {
			out.Provider, err = ssh.New(ssh.Config{Host: c.GetHost(), Port: int(c.GetPort()), User: c.GetUser(),
				PrivateKey: c.GetPrivateKey(), HostKey: c.GetHostKey()}, p.releases, p.net.Dial)
		}
		out.BaseImage = ssh.Image
	default:
		err = fmt.Errorf("the runtime runs no deployment instance of kind %q", kind)
	}
	if err != nil {
		return out, fault("config", "config: %v", err)
	}
	return out, nil
}

// deployed checks the instances of the deployment's file. A fault of the deployment stops the start; a provider that
// refuses or does not answer is a warning.
func (p *Providers) deployed(ctx context.Context, list []config.SandboxProvider) (map[string]lifecycle.Instance, []string, error) {
	out := map[string]lifecycle.Instance{}
	var problems []error
	var warnings []string
	for i, in := range list {
		path := fmt.Sprintf("sandbox.providers[%d]", i)
		instance, err := instanceOf(in)
		var o lifecycle.Opened
		if err == nil {
			o, err = p.Open(instance.Kind, instance.Config)
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", path, err))
			continue
		}
		if err := ask(ctx, o); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s (%s): %v", path, in.Name, err))
		}
		out[in.Name] = instance
	}
	return out, warnings, errors.Join(problems...)
}

func instanceOf(in config.SandboxProvider) (lifecycle.Instance, error) {
	v := map[string]any{"apiKey": in.APIKey.Value(), "image": in.Image, "idleSleepSeconds": in.IdleSleepSeconds}
	switch in.Kind {
	case config.SandboxE2B:
		v["domain"] = in.Domain
	case config.SandboxInstaBox:
		v["endpoint"] = in.Endpoint
	}
	b, err := json.Marshal(v)
	return lifecycle.Instance{Kind: string(in.Kind), Config: string(b)}, err
}
