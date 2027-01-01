// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

const vendorSilence = 600 * time.Second

var errVendorSilent = errors.New("request timed out")

var ownHeaders = []string{
	"Authorization", "X-Api-Key", "X-Goog-Api-Key", usage.SessionHeader, "Accept-Encoding", "Connection", "Upgrade", "Te",
}

// forward is the only way to a vendor: for a request in the vendor's own
// protocol, and for those that Bifrost makes of a translated call.
func (h *Handler) forward(w http.ResponseWriter, r *http.Request, c *call, body []byte) {
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	defer context.AfterFunc(c.ctx, func() { cancel(c.ctx.Err()) })()
	silence := time.AfterFunc(vendorSilence, func() { cancel(errVendorSilent) })
	defer silence.Stop()
	c.meter.begin()
	proxy := httputil.ReverseProxy{
		Transport:     h.vendors,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(c.vendor)
			for _, name := range ownHeaders {
				p.Out.Header.Del(name)
			}
			c.provider.SetKey(p.Out.Header)
			p.Out.ContentLength = int64(len(body))
			p.Out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
			p.Out.Body, _ = p.Out.GetBody()
			// With this key, empty and then not sent, the transport repeats a
			// request that met a connection which the vendor was closing.
			p.Out.Header["X-Idempotency-Key"] = p.Out.Header.Values("X-Idempotency-Key")
		},
		ModifyResponse: func(res *http.Response) error {
			c.meter.answered(res)
			if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
				res.Header.Set(shouldRetryHeader, "false")
			}
			if c.stream && res.StatusCode/100 == 2 {
				res.Body = metered{res.Body, &c.meter, silence}
				return nil
			}
			answer, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				return err
			}
			res.Body = io.NopCloser(bytes.NewReader(answer))
			c.meter.whole(answer)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			status, said := http.StatusBadGateway, "failed to execute HTTP request to provider API"
			if errors.Is(err, vendors.ErrPrivate) {
				said = vendors.ErrPrivate.Error()
			}
			if context.Cause(ctx) == errVendorSilent {
				status, said = http.StatusGatewayTimeout, errVendorSilent.Error()
			}
			if r.Context().Err() == nil {
				h.Log.Warn("model provider not reached", "call_id", c.ID, "provider", c.Provider, "error", err)
			}
			refuse(status, "model provider %s could not be reached: %s", c.Provider, said).write(w, c.provider.Kind)
		},
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

type metered struct {
	io.ReadCloser
	meter   *meter
	silence *time.Timer
}

func (b metered) Read(p []byte) (int, error) {
	if b.meter.over() {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p)
	b.silence.Reset(vendorSilence)
	b.meter.stream(p[:n], err)
	return n, err
}

// A translator is Bifrost as a client of this endpoint: what it makes of a
// request comes to a loopback address, from where forward takes it on. The key
// it sends only names the call; it never gets a vendor's.
type translator struct {
	client *bifrost.Bifrost
	server *http.Server

	mu    sync.Mutex
	calls map[string]*call
}

func newTranslator(ctx context.Context, h *Handler) (*translator, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("models: listen for translated calls: %w", err)
	}
	t := &translator{calls: map[string]*call{}}
	t.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := t.enter(r.Header)
		if c == nil {
			http.Error(w, "no such call", http.StatusUnauthorized)
			return
		}
		defer c.hops.Done()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		h.forward(w, r, c, c.afterTranslation(body))
	})}
	go t.server.Serve(l)
	t.client, err = bifrost.Init(ctx, schemas.BifrostConfig{Account: account("http://" + l.Addr().String()), Logger: bifrost.NewDefaultLogger(schemas.LogLevelWarn)})
	if err != nil {
		t.server.Close()
		return nil, fmt.Errorf("models: start bifrost: %w", err)
	}
	return t, nil
}

func (t *translator) close() {
	t.client.Shutdown()
	t.server.Close()
}

// admit gives a call the key that names it until done, which waits for the
// requests sent with it.
func (t *translator) admit(c *call) (key schemas.Key, done func()) {
	secret := rand.Text()
	ctx, cancel := context.WithCancel(c.ctx)
	c.ctx = ctx
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls[secret] = c
	return schemas.Key{ID: c.ID, Value: *schemas.NewSecretVar(secret), Models: schemas.WhiteList{"*"}, Weight: 1}, func() {
		t.mu.Lock()
		delete(t.calls, secret)
		t.mu.Unlock()
		cancel()
		c.hops.Wait()
	}
}

func (t *translator) enter(header http.Header) *call {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, name := range ownHeaders {
		if c := t.calls[strings.TrimPrefix(header.Get(name), "Bearer ")]; c != nil {
			c.hops.Add(1)
			return c
		}
	}
	return nil
}

// custom begins the names that the vendors have for Bifrost. Under its own
// names it would use what only a vendor's official address is sure to offer.
const custom = "paddock-"

// An account is the loopback address, for Bifrost the address of every vendor.
type account string

func (account) GetConfiguredProviders() ([]schemas.ModelProvider, error) {
	return []schemas.ModelProvider{custom + schemas.Anthropic, custom + schemas.OpenAI, custom + schemas.Gemini}, nil
}

func (account) GetKeysForProvider(context.Context, schemas.ModelProvider) ([]schemas.Key, error) {
	return nil, errors.New("a translated call brings its own key")
}

func (a account) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	vendor := schemas.ModelProvider(strings.TrimPrefix(string(p), custom))
	c := &schemas.ProviderConfig{
		NetworkConfig:            schemas.DefaultNetworkConfig,
		ConcurrencyAndBufferSize: schemas.ConcurrencyAndBufferSize{Concurrency: 1024, BufferSize: 4096},
		CustomProviderConfig:     &schemas.CustomProviderConfig{BaseProviderType: vendor},
		OpenAIConfig:             &schemas.OpenAIConfig{DisableStore: true},
	}
	c.NetworkConfig.BaseURL = string(a)
	if vendor == schemas.Gemini {
		c.NetworkConfig.BaseURL += "/v1beta"
	}
	c.NetworkConfig.MaxRetries = 0
	c.NetworkConfig.DefaultRequestTimeoutInSeconds = 2 * int(vendorSilence.Seconds())
	c.NetworkConfig.StreamIdleTimeoutInSeconds = 2 * int(vendorSilence.Seconds())
	return c, nil
}
