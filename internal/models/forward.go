// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"time"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

const vendorSilence = 600 * time.Second

var errVendorSilent = errors.New("request timed out")

var ownHeaders = []string{
	"Authorization", "X-Api-Key", usage.SessionHeader, "Accept-Encoding", "Connection", "Upgrade", "Te",
}

func (h *Handler) forward(w http.ResponseWriter, r *http.Request, c *call, body []byte) {
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	silence := time.AfterFunc(vendorSilence, func() { cancel(errVendorSilent) })
	defer silence.Stop()
	transport := h.deploymentVendors
	if c.provider.Project != "" {
		transport = h.projectVendors
	}
	proxy := httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(c.vendor)
			for _, name := range ownHeaders {
				p.Out.Header.Del(name)
			}
			c.provider.SetKey(p.Out.Header, c.answer.Protocol)
			p.Out.ContentLength = int64(len(body))
			p.Out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
			p.Out.Body, _ = p.Out.GetBody()
			// With this key, empty and then not sent, the transport repeats a
			// request that met a connection which the vendor was closing.
			p.Out.Header["X-Idempotency-Key"] = p.Out.Header.Values("X-Idempotency-Key")
		},
		ModifyResponse: func(res *http.Response) error {
			c.status = res.StatusCode
			if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
				res.Header.Set(shouldRetryHeader, "false")
			}
			if c.stream && res.StatusCode/100 == 2 {
				res.Body = metered{res.Body, &c.answer, silence}
				return nil
			}
			answer, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				return err
			}
			res.Body = io.NopCloser(bytes.NewReader(answer))
			c.answer.Whole(answer)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			status, said := http.StatusBadGateway, "failed to execute HTTP request to provider API"
			if refused := vendors.Refused(err); refused != nil {
				said = refused.Error()
			}
			if context.Cause(ctx) == errVendorSilent {
				status, said = http.StatusGatewayTimeout, errVendorSilent.Error()
			}
			if r.Context().Err() == nil {
				h.Log.Warn("model provider not reached", "call_id", c.ID, "provider", c.Provider, "error", err)
			}
			refuse(status, "model provider %s could not be reached: %s", c.Provider, said).write(w, c.answer.Protocol)
		},
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

type metered struct {
	io.ReadCloser
	answer  *vendors.Answer
	silence *time.Timer
}

func (b metered) Read(p []byte) (int, error) {
	if b.answer.Over() {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p)
	b.silence.Reset(vendorSilence)
	b.answer.Stream(p[:n], err == io.EOF)
	return n, err
}
