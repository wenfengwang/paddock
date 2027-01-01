// SPDX-License-Identifier: AGPL-3.0-only

// Package vendors is the way to a model's vendor. The model endpoint and the
// api share it.
package vendors

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/blockedaddr"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/secretbox"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const (
	Anthropic = config.ProtocolAnthropic
	OpenAI    = config.ProtocolOpenAI
)

var protocols = map[string]struct{ base, header, scheme string }{
	Anthropic: {base: "https://api.anthropic.com", header: "X-Api-Key"},
	OpenAI:    {base: "https://api.openai.com", header: "Authorization", scheme: "Bearer "},
}

// A Provider without a project is one of the deployment.
type Provider struct {
	Project   string
	Name      string
	Protocols []string
	BaseURL   string
	APIKey    string
	Models    []string
	Status    string
}

// Deployed is a provider of the deployment's file.
func Deployed(p config.ModelProvider) *Provider {
	return &Provider{Name: p.Name, Protocols: p.Protocols, BaseURL: p.BaseURL, APIKey: p.APIKey.Value()}
}

// Opened is a project's provider as it is called: with its key.
func Opened(encryptionKey []byte, project string, row *publicv1.ModelProvider, sealed []byte) (*Provider, error) {
	key, err := secretbox.Open(encryptionKey, project+"/"+row.GetName(), sealed)
	if err != nil {
		return nil, fmt.Errorf("open the key of model provider %s: %w", row.GetName(), err)
	}
	p := &Provider{
		Project:   project,
		Name:      row.GetName(),
		Protocols: row.GetProtocols(),
		BaseURL:   row.GetBaseUrl(),
		APIKey:    key,
		Status:    row.GetStatus(),
	}
	for _, m := range row.GetModels() {
		p.Models = append(p.Models, m.GetId())
	}
	return p, nil
}

func (p *Provider) Base() (*url.URL, error) {
	for _, name := range p.Protocols {
		if _, ok := protocols[name]; !ok {
			return nil, fmt.Errorf("unknown protocol %q", name)
		}
	}
	raw := p.BaseURL
	if raw == "" {
		if len(p.Protocols) != 1 {
			return nil, errors.New("a provider of more than one protocol needs a base URL")
		}
		raw = protocols[p.Protocols[0]].base
	}
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("base URL %q is not an http or https URL", raw)
	}
	return u, nil
}

func (p *Provider) SetKey(h http.Header, protocol string) {
	h.Set(protocols[protocol].header, protocols[protocol].scheme+p.APIKey)
}

// DeploymentTransport reaches the operator's network, where a gateway may be.
func DeploymentTransport() http.RoundTripper { return transport(unblocked) }

// ProjectTransport keeps a project's base URL out of the deployment's network.
func ProjectTransport() http.RoundTripper { return transport(publicOrLoopback) }

func transport(allowed func(netip.Addr) error) http.RoundTripper {
	dialer := net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 3},
		Control: func(_, address string, _ syscall.RawConn) error {
			at, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			return allowed(destination(at.Addr()))
		},
	}
	return &http.Transport{DialContext: dialer.DialContext, DisableCompression: true, MaxIdleConnsPerHost: 256, IdleConnTimeout: 30 * time.Second}
}

var (
	ErrPrivate = errors.New("a connection to a private or link-local address is not allowed")
	ErrBlocked = errors.New("a connection to a link-local or metadata address is not allowed")
)

// Refused is why no connection was tried, or nil for another error.
func Refused(err error) error {
	for _, refusal := range []error{ErrPrivate, ErrBlocked} {
		if errors.Is(err, refusal) {
			return refusal
		}
	}
	return nil
}

// embedded says which bytes of an IPv6 address are an IPv4 address.
var embedded = map[netip.Prefix][4]int{
	netip.MustParsePrefix("2002::/16"):      {2, 3, 4, 5},
	netip.MustParsePrefix("64:ff9b::/96"):   {12, 13, 14, 15},
	netip.MustParsePrefix("64:ff9b:1::/48"): {6, 7, 9, 10},
}

var teredo = netip.MustParsePrefix("2001::/32")

func destination(ip netip.Addr) netip.Addr {
	ip = ip.WithZone("").Unmap()
	for prefix, at := range embedded {
		if prefix.Contains(ip) {
			b := ip.As16()
			return netip.AddrFrom4([4]byte{b[at[0]], b[at[1]], b[at[2]], b[at[3]]})
		}
	}
	return ip
}

func unblocked(ip netip.Addr) error {
	if teredo.Contains(ip) || slices.ContainsFunc(blockedaddr.Always, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		return ErrBlocked
	}
	return nil
}

func publicOrLoopback(ip netip.Addr) error {
	if ip.IsPrivate() || unblocked(ip) != nil {
		return ErrPrivate
	}
	return nil
}
