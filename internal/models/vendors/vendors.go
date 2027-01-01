// SPDX-License-Identifier: AGPL-3.0-only

// Package vendors is the way to a model's vendor. It stands apart from the
// model endpoint because the api uses it too, and a deployment's own api
// program would otherwise be built with Bifrost and its replaced modules.
package vendors

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/secretbox"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

type Kind string

const (
	Anthropic Kind = "anthropic"
	OpenAI    Kind = "openai"
	Gemini    Kind = "gemini"
)

var kinds = map[Kind]struct{ base, header, scheme string }{
	Anthropic: {base: "https://api.anthropic.com", header: "X-Api-Key"},
	OpenAI:    {base: "https://api.openai.com", header: "Authorization", scheme: "Bearer "},
	Gemini:    {base: "https://generativelanguage.googleapis.com", header: "X-Goog-Api-Key"},
}

// A Provider without a project is one of the deployment.
type Provider struct {
	Project string
	Name    string
	Kind    Kind
	BaseURL string
	APIKey  string
	Models  []string
	Status  string
}

// Opened is a project's provider as it is called: with its key.
func Opened(encryptionKey []byte, project string, row *publicv1.ModelProvider, sealed []byte) (*Provider, error) {
	key, err := secretbox.Open(encryptionKey, project+"/"+row.GetName(), sealed)
	if err != nil {
		return nil, fmt.Errorf("open the key of model provider %s: %w", row.GetName(), err)
	}
	p := &Provider{
		Project: project,
		Name:    row.GetName(),
		Kind:    Kind(row.GetKind()),
		BaseURL: row.GetBaseUrl(),
		APIKey:  key,
		Status:  row.GetStatus(),
	}
	for _, m := range row.GetModels() {
		p.Models = append(p.Models, m.GetId())
	}
	return p, nil
}

func (p *Provider) Base() (*url.URL, error) {
	kind, ok := kinds[p.Kind]
	if !ok {
		return nil, fmt.Errorf("unknown kind %q", p.Kind)
	}
	raw := cmp.Or(p.BaseURL, kind.base)
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("base URL %q is not an http or https URL", raw)
	}
	return u, nil
}

func (p *Provider) SetKey(h http.Header) {
	kind := kinds[p.Kind]
	h.Set(kind.header, kind.scheme+p.APIKey)
}

func Transport() http.RoundTripper {
	dialer := net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 3},
		Control:         publicOrLoopback,
	}
	return &http.Transport{DialContext: dialer.DialContext, DisableCompression: true, MaxIdleConnsPerHost: 256, IdleConnTimeout: 30 * time.Second}
}

var ErrPrivate = errors.New("a connection to a private or link-local address is not allowed")

// embedded says which bytes of an IPv6 address are an IPv4 address.
var embedded = map[netip.Prefix][4]int{
	netip.MustParsePrefix("2002::/16"):      {2, 3, 4, 5},
	netip.MustParsePrefix("64:ff9b::/96"):   {12, 13, 14, 15},
	netip.MustParsePrefix("64:ff9b:1::/48"): {6, 7, 9, 10},
}

var teredo = netip.MustParsePrefix("2001::/32")

// publicOrLoopback keeps a project's base URL out of the deployment's network.
func publicOrLoopback(_, address string, _ syscall.RawConn) error {
	at, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := at.Addr().WithZone("").Unmap()
	for prefix, at := range embedded {
		if prefix.Contains(ip) {
			b := ip.As16()
			ip = netip.AddrFrom4([4]byte{b[at[0]], b[at[1]], b[at[2]], b[at[3]]})
			break
		}
	}
	if ip.IsUnspecified() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || teredo.Contains(ip) {
		return ErrPrivate
	}
	return nil
}
