// SPDX-License-Identifier: AGPL-3.0-only

package host

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/server"
)

const (
	serviceHeader     = "X-Paddock-Service"
	combinedService   = "paddock"
	healthTimeout     = 2 * time.Second
	maxLoggedClient   = 256
	inboxPath         = "/v1/inbox/"
	corsAllowMethods  = "GET, POST, PUT, PATCH, DELETE, OPTIONS"
	corsAllowHeaders  = "Authorization, Content-Type, Idempotency-Key, Paddock-Client, Range, Last-Event-ID"
	corsExposeHeaders = "Request-Id, Retry-After, Idempotent-Replayed, Content-Range, Content-Disposition, Accept-Ranges"
)

type Router interface {
	Handle(pattern string, h http.Handler)
}

type check struct {
	name string
	fn   func(context.Context) error
}

// web is the HTTP side of a process. order has the services with a health check.
type web struct {
	mux    *http.ServeMux
	nonce  string
	checks map[string][]check
	order  []string
}

type router struct {
	mux     *http.ServeMux
	service string
	log     *slog.Logger
}

func (rt router) Handle(pattern string, h http.Handler) {
	rt.mux.Handle(pattern, logged(rt.log, withHeader(rt.service, h)))
}

func (b *web) health(service string) func(string, func(context.Context) error) {
	return func(name string, fn func(context.Context) error) {
		if b.checks[service] == nil {
			b.order = append(b.order, service)
		}
		b.checks[service] = append(b.checks[service], check{name, fn})
	}
}

func (b *web) handler() http.Handler {
	own := combinedService
	if len(b.order) == 1 {
		own = b.order[0]
	}
	none := withHeader(own, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", ids.New("req"))
		apierror.Write(w, apierror.NotFound("no operation matches %s %s", r.Method, r.URL.Path))
	}))
	b.mux.Handle("/", none)
	b.mux.Handle("GET /healthz", withHeader(own, b.healthz(own, b.order)))
	for _, name := range b.order {
		b.mux.Handle("GET /healthz/"+name, withHeader(name, b.healthz(name, []string{name})))
	}
	return b.inbox(cors(server.Exact(b.mux, none)))
}

func (b *web) healthz(service string, names []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
		defer cancel()
		results := map[string]string{}
		body, code := map[string]any{"service": service, "status": "ok", "checks": results}, http.StatusOK
		for _, name := range names {
			for _, c := range b.checks[name] {
				key := c.name
				if len(names) > 1 {
					key = name + "." + c.name
				}
				results[key] = "ok"
				if err := c.fn(ctx); err != nil {
					results[key] = err.Error()
					body["status"], code = "unavailable", http.StatusServiceUnavailable
				}
			}
		}
		if b.nonce != "" {
			body["nonce"] = b.nonce
		}
		writeJSON(w, code, body)
	})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// inbox hands on what a sender posts to an address of an agent (351 §6.4) as it came: the path may hold anything, and
// an OPTIONS is the agent's to answer.
func (b *web) inbox(rest http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, inboxPath) {
			rest.ServeHTTP(w, r)
			return
		}
		h, _ := b.mux.Handler(&http.Request{Method: http.MethodPost, Host: r.Host, URL: &url.URL{Path: inboxPath}})
		h.ServeHTTP(w, r)
	})
}

func withHeader(service string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(serviceHeader, service)
		h.ServeHTTP(w, r)
	})
}

func logged(log *slog.Logger, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(rec, r)
		client := r.Header.Get("Paddock-Client")
		if len(client) > maxLoggedClient {
			client = client[:maxLoggedClient]
		}
		path := r.URL.Path
		if strings.HasPrefix(path, inboxPath) {
			path = inboxPath + "…"
		}
		log.InfoContext(r.Context(), "http request",
			"method", r.Method, "path", path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(), "client", client)
	})
}

func cors(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1" && !strings.HasPrefix(r.URL.Path, "/v1/") {
			h.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", corsExposeHeaders)
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", corsAllowMethods)
			w.Header().Set("Access-Control-Allow-Headers", corsAllowHeaders)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() { _ = http.NewResponseController(r.ResponseWriter).Flush() }

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
