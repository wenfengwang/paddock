// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

type ProjectProviders interface {
	Provider(ctx context.Context, project, name string) (*vendors.Provider, error)
	SetStatus(ctx context.Context, project, name, status, lastError string) error
}

type Config struct {
	Models      config.Models
	RuntimeKeys signedtoken.Verifier
	AgentLive   func(ctx context.Context, agentID string) (bool, error)
	AllowModel  func(ctx context.Context, agentID string, details map[string]string) (allowed bool, reason string, err error)
	Projects    ProjectProviders
	Record      func(ctx context.Context, c usage.ModelCall) error
	Log         *slog.Logger
}

const (
	maxBody           = 64 << 20
	recordTimeout     = 30 * time.Second
	statusFailing     = "failing"
	statusOK          = "ok"
	shouldRetryHeader = "X-Should-Retry"
	countTokensPath   = "/v1/messages/count_tokens"
)

var routes = map[string]string{"/v1/messages": vendors.Anthropic, countTokensPath: vendors.Anthropic, "/v1/responses": vendors.OpenAI}

type Handler struct {
	Config
	catalog           modelcatalog.Deployment
	deployment        map[string]*vendors.Provider
	deploymentVendors http.RoundTripper
	projectVendors    http.RoundTripper
	life              context.Context
	end               context.CancelFunc
}

func newHandler(ctx context.Context, c Config) (*Handler, error) {
	if c.AgentLive == nil || c.AllowModel == nil || c.Projects == nil || c.Record == nil {
		return nil, errors.New("models: AgentLive, AllowModel, Projects and Record are required")
	}
	c.Log = cmp.Or(c.Log, slog.Default())
	h := &Handler{Config: c, catalog: modelcatalog.FromFile(c.Models), deployment: map[string]*vendors.Provider{},
		deploymentVendors: vendors.DeploymentTransport(), projectVendors: vendors.ProjectTransport()}
	h.life, h.end = context.WithCancel(ctx)
	for _, p := range c.Models.Providers {
		vendor := vendors.Deployed(p)
		if _, err := vendor.Base(); err != nil {
			return nil, fmt.Errorf("models: provider %s: %w", p.Name, err)
		}
		h.deployment[p.Name] = vendor
	}
	return h, nil
}

// Close comes after the server has stopped. A record that still cannot be
// written is then given up.
func (h *Handler) Close() { h.end() }

type countTokensWriter struct{ http.ResponseWriter }

func (w countTokensWriter) WriteHeader(status int) {
	if status >= http.StatusBadRequest {
		w.Header().Set(shouldRetryHeader, "false")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	protocol := routes[r.URL.Path]
	if protocol == "" || r.Method != http.MethodPost {
		refuse(http.StatusNotFound, "the model endpoint serves no %s %s", r.Method, r.URL.Path).write(w, protocol)
		return
	}
	if r.URL.Path == countTokensPath {
		w = countTokensWriter{w}
	}
	c, refused := h.open(r, protocol)
	if refused != nil {
		refused.write(w, protocol)
		return
	}
	defer h.finish(w, c)
	h.forward(w, r, c, rewrite(c.body, c.Model, c.Scope == usage.ScopeProject))
}

type call struct {
	usage.ModelCall
	ctx      context.Context
	start    time.Time
	path     string
	body     []byte
	stream   bool
	provider *vendors.Provider
	vendor   *url.URL
	status   int
	answer   vendors.Answer
}

var badCredential = refuse(http.StatusUnauthorized, "the bearer is not a valid model credential")

func (h *Handler) open(r *http.Request, protocol string) (*call, *failure) {
	ctx := r.Context()
	c := &call{ctx: ctx, start: time.Now(), path: r.URL.Path, answer: vendors.Answer{Protocol: protocol}}
	bearer := cmp.Or(signedtoken.Bearer(r.Header.Get("Authorization")), strings.TrimSpace(r.Header.Get("X-Api-Key")))
	claims, err := h.RuntimeKeys.Verify(bearer, signedtoken.AudienceModels, c.start)
	if err != nil || claims.Project == "" {
		return nil, badCredential
	}
	live, err := h.AgentLive(ctx, claims.Subject)
	if err != nil {
		h.Log.ErrorContext(ctx, "model credential check failed", "agent_id", claims.Subject, "error", err)
		return nil, refuse(http.StatusServiceUnavailable, "the model credential cannot be checked; retry")
	}
	if !live {
		return nil, badCredential
	}
	if c.body, err = io.ReadAll(io.LimitReader(r.Body, maxBody+1)); err != nil || len(c.body) > maxBody {
		return nil, refuse(http.StatusBadRequest, "the request body cannot be read")
	}
	c.ModelCall = usage.ModelCall{ID: ids.New(usage.CallIDPrefix), Project: claims.Project, Agent: claims.Subject, Session: r.Header.Get(usage.SessionHeader)}
	asked := gjson.GetBytes(c.body, "model").String()
	if refused := h.route(c, asked); refused != nil {
		return nil, refused
	}
	c.stream = gjson.GetBytes(c.body, "stream").Bool()
	var valid bool
	if c.Mode, valid = requestedMode(protocol, c.body); !valid {
		return nil, refuse(http.StatusBadRequest, "unsupported or ambiguous model speed")
	}
	allowed, reason, err := h.AllowModel(ctx, c.Agent, map[string]string{"provider": c.Provider, "scope": c.Scope, "model": c.Model, "mode": c.Mode})
	if err != nil {
		h.Log.WarnContext(ctx, "models.use could not be asked; allowing", "agent_id", c.Agent, "model", asked, "error", err)
	} else if !allowed {
		return nil, refuse(http.StatusForbidden, "%s", cmp.Or(reason, "the deployment refused this model call"))
	}
	return c, nil
}

func (h *Handler) route(c *call, asked string) *failure {
	if asked == "" {
		return refuse(http.StatusBadRequest, "the request names no model")
	}
	c.Scope, c.Model = usage.ScopeDeployment, asked
	if name, model, scoped := strings.Cut(asked, "/"); scoped {
		p, err := h.Projects.Provider(c.ctx, c.Project, name)
		if err != nil {
			h.Log.ErrorContext(c.ctx, "project model provider not read", "project_id", c.Project, "provider", name, "error", err)
			return refuse(http.StatusServiceUnavailable, "the model provider cannot be read; retry")
		}
		if p != nil && slices.Contains(p.Models, model) {
			c.Scope, c.Model, c.provider = usage.ScopeProject, model, p
		}
	} else if name, ok := h.catalog.Route(asked); ok {
		c.provider = h.deployment[name]
	}
	if c.provider == nil {
		return refuse(http.StatusBadRequest, "no model provider offers %s", asked)
	}
	c.Provider = c.provider.Name
	if protocol := c.answer.Protocol; !slices.Contains(c.provider.Protocols, protocol) {
		return refuse(http.StatusBadRequest, "%s cannot be called with the %s protocol: its provider serves only %s", asked, protocol, strings.Join(c.provider.Protocols, ", "))
	}
	var err error
	if c.vendor, err = c.provider.Base(); err != nil {
		h.Log.ErrorContext(c.ctx, "model provider has no usable address", "project_id", c.Project, "provider", c.Provider, "error", err)
		return refuse(http.StatusBadGateway, "model provider %s cannot be used", c.Provider)
	}
	return nil
}

// finish runs within the request, after the answer: who stops the server waits
// for its requests, and so for their records.
func (h *Handler) finish(w http.ResponseWriter, c *call) {
	interrupted := errors.Is(context.Cause(c.ctx), http.ErrServerClosed)
	if interrupted {
		h.Log.Error("model response interrupted by shutdown", "call_id", c.ID, "stream", c.stream)
		defer panic(http.ErrAbortHandler)
	} else {
		_ = http.NewResponseController(w).Flush()
	}
	a, p := &c.answer, c.provider
	accepted := c.status/100 == 2
	ctx, cancel := context.WithTimeout(h.life, recordTimeout)
	defer cancel()
	c.OK = accepted && !a.Failed && (a.Ended || a.Closed) && !interrupted
	if c.path != countTokensPath {
		c.At = time.Now()
		c.DurationMs = c.At.Sub(c.start).Milliseconds()
		c.Usage, c.ReportKind, c.ServedSpeed = a.Tokens, cmp.Or(a.Report, usage.ReportMissing), a.Speed
		usage.Retry(ctx, h.Log, c.ID, func(ctx context.Context) error { return h.Record(ctx, c.ModelCall) })
	}
	rejected := c.status == http.StatusUnauthorized || c.status == http.StatusForbidden
	switch {
	case p.Project == "":
	case rejected && p.Status != statusFailing:
		h.setStatus(ctx, p, statusFailing, fmt.Sprintf("the provider rejected the key: it answered %d", c.status))
	case p.Status == statusFailing && accepted:
		h.setStatus(ctx, p, statusOK, "")
	}
}

func (h *Handler) setStatus(ctx context.Context, p *vendors.Provider, status, lastError string) {
	if err := h.Projects.SetStatus(ctx, p.Project, p.Name, status, lastError); err != nil {
		h.Log.Error("model provider status not written", "project_id", p.Project, "provider", p.Name, "status", status, "error", err)
	}
}

func requestedMode(protocol string, body []byte) (mode string, valid bool) {
	field := "service_tier"
	if protocol == vendors.Anthropic {
		field = "speed"
	}
	asked, ok := vendors.Single(gjson.ParseBytes(body), field)
	if ok && (asked.Type == gjson.Null || protocol == vendors.OpenAI && (asked.Str == "auto" || asked.Str == "flex")) {
		return "", true
	}
	speed := vendors.Speed(protocol, asked, ok)
	return strings.TrimPrefix(speed, "standard"), speed != ""
}
