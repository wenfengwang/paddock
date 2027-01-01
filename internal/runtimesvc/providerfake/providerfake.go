// SPDX-License-Identifier: AGPL-3.0-only

package providerfake

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox/instaboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/service"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
)

var Daemons = service.Daemons{ReleasesURL: releasefake.Base, GatewayAddr: "gateway.example.com:443",
	ModelEndpoint: "https://models.example.com"}

type Vendors struct {
	E2B      *e2bfake.Fake
	InstaBox *instaboxfake.Fake
	SSH      *sshtest.Server
}

func Start(t testing.TB) *Vendors {
	t.Helper()
	v := &Vendors{E2B: e2bfake.New(), InstaBox: instaboxfake.New(), SSH: sshtest.Start(t)}
	t.Cleanup(v.E2B.Close)
	t.Cleanup(v.InstaBox.Close)
	v.InstaBox.AnyKey = true
	v.SSH.AcceptAnyKey()
	v.SSH.InstallDaemon(t)
	return v
}

func (v *Vendors) Network() service.Network {
	return service.Network{
		Vendors:  &http.Client{Transport: route{v}},
		Releases: releasefake.Client(),
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, v.SSH.Addr)
		},
	}
}

func (v *Vendors) Providers() *service.Providers { return service.NewProvidersOn(Daemons, v.Network()) }

type route struct{ v *Vendors }

func (r route) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasPrefix(req.URL.Path, "/v1/") {
		return r.v.InstaBox.RoundTrip(req)
	}
	return r.v.E2B.RoundTrip(req)
}
