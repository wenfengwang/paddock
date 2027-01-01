// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/types"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	ToolServerName = "paddock"
	SendWait       = 5 * time.Minute
	maxMCPBody     = 1 << 20
)

var mcpVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

func ToolToken(key []byte, sessionID string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("paddock-mcp-v2\x00" + sessionID))
	return hex.EncodeToString(m.Sum(nil))
}

type toolServer struct {
	base string
	key  []byte
}

func (d *Daemon) toolServerFor(sessionID string) *adapter.ToolServer {
	return &adapter.ToolServer{Name: ToolServerName, URL: d.tools.base + "/mcp/" + sessionID, Token: ToolToken(d.tools.key, sessionID)}
}

func (d *Daemon) serveTools(ctx context.Context, ln net.Listener) {
	srv := &http.Server{Handler: http.HandlerFunc(d.serveTool), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	d.bg.Add(1)
	go func() {
		defer d.bg.Done()
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		srv.Close()
	}()
	d.bg.Add(1)
	go func() {
		defer d.bg.Done()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			d.log.Error("daemon: the tool server stopped", "err", err)
		}
	}()
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (d *Daemon) serveTool(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, "/models/"); ok {
		sessionID, _, _ := strings.Cut(rest, "/")
		d.serveModels(w, r, sessionID)
		return
	}
	d.serveMCP(w, r)
}

func (d *Daemon) authorized(w http.ResponseWriter, r *http.Request, sessionID string) bool {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if sessionID == "" || !hmac.Equal([]byte(token), []byte(ToolToken(d.tools.key, sessionID))) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func (d *Daemon) serveMCP(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := strings.CutPrefix(r.URL.Path, "/mcp/")
	if !ok || sessionID == "" || strings.Contains(sessionID, "/") {
		http.NotFound(w, r)
		return
	}
	if !d.authorized(w, r, sessionID) {
		return
	}
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
		return
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBody+1))
	if err != nil || len(body) > maxMCPBody {
		http.Error(w, "the request body is too large", http.StatusRequestEntityTooLarge)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPC(w, json.RawMessage("null"), nil, &rpcError{Code: -32700, Message: "parse error"})
		return
	}
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := mcpVersions[0]
		for _, v := range mcpVersions {
			if v == p.ProtocolVersion {
				version = v
			}
		}
		writeRPC(w, req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": ToolServerName, "version": d.cfg.Version},
		}, nil)
	case "ping":
		writeRPC(w, req.ID, map[string]any{}, nil)
	case "tools/list":
		var list []any
		for _, t := range agentTools {
			list = append(list, map[string]any{"name": t.name, "description": t.description, "inputSchema": t.schema})
		}
		writeRPC(w, req.ID, map[string]any{"tools": list}, nil)
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		err := json.Unmarshal(req.Params, &p)
		i := slices.IndexFunc(agentTools, func(t agentTool) bool { return t.name == p.Name })
		if err != nil || i < 0 {
			writeRPC(w, req.ID, nil, &rpcError{Code: -32602, Message: "unknown tool; the paddock server has session_send and inbox_rerun"})
			return
		}
		writeRPC(w, req.ID, agentTools[i].call(d, r.Context(), sessionID, p.Arguments), nil)
	default:
		writeRPC(w, req.ID, nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method})
	}
}

func (d *Daemon) modelEndpoint(e *linkv1.ModelEndpoint, sessionID string) *adapter.ModelEndpoint {
	m := &adapter.ModelEndpoint{
		BaseURL:           d.tools.base + "/models/" + sessionID,
		Token:             ToolToken(d.tools.key, sessionID),
		ProviderProtocols: maps.Clone(e.GetProviderProtocols()),
		Session:           sessionID,
	}
	if strings.HasSuffix(e.GetBaseUrl(), "/") {
		m.BaseURL += "/"
	}
	for name, pm := range e.GetModels() {
		if m.Models == nil {
			m.Models = map[string]adapter.ModelInfo{}
		}
		p := adapter.ModelInfo{Protocol: pm.GetProtocol(), Fast: pm.GetFast(),
			ContextWindow: pm.GetContextWindow(), MaxInputTokens: pm.GetMaxInputTokens(), MaxOutputTokens: pm.GetMaxOutputTokens()}
		for _, effort := range pm.GetEfforts() {
			p.Efforts = append(p.Efforts, types.Effort(effort))
		}
		m.Models[name] = p
	}
	return m
}

func (d *Daemon) serveModels(w http.ResponseWriter, r *http.Request, sessionID string) {
	if !d.authorized(w, r, sessionID) {
		return
	}
	var base string
	var transport *http.Transport
	d.post(func() {
		transport = d.models
		if s := d.sessions[sessionID]; s != nil {
			base = d.endpoints[s.state.GetHarness()].GetBaseUrl()
		}
	})
	if transport == nil {
		http.Error(w, errStopping.Error(), http.StatusServiceUnavailable)
		return
	}
	target, err := url.Parse(base)
	if err != nil || target.Host == "" {
		http.Error(w, "the session has no model endpoint", http.StatusNotFound)
		return
	}
	_ = http.NewResponseController(w).EnableFullDuplex()
	prefix := "/models/" + sessionID
	defer d.post(func() {
		if transport != d.models {
			transport.CloseIdleConnections()
		}
	})
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host, p.Out.Host = target.Scheme, target.Host, ""
			p.Out.URL.Path = strings.TrimSuffix(target.Path, "/") + strings.TrimPrefix(p.In.URL.Path, prefix)
			p.Out.URL.RawPath = strings.TrimSuffix(target.EscapedPath(), "/") + strings.TrimPrefix(p.In.URL.EscapedPath(), prefix)
			p.Out.Header.Del("X-Api-Key")
			p.Out.Header.Set("Authorization", "Bearer "+d.cfg.ModelCredential.Token())
		},
		ModifyResponse: func(r *http.Response) error {
			if r.StatusCode >= 300 && r.StatusCode < 400 && r.Header.Get("Location") != "" {
				return errors.New("the model endpoint redirected the request")
			}
			return nil
		},
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(d.log.Handler(), slog.LevelWarn),
	}
	proxy.ServeHTTP(w, r)
}

var errStopping = errors.New("the daemon is stopping")

func writeRPC(w http.ResponseWriter, id json.RawMessage, result any, rerr *rpcError) {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		msg["error"] = rerr
	} else {
		msg["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(msg)
}

func toolText(text string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
}

func toolRefusal(why string) map[string]any {
	res := toolText(why)
	res["isError"] = true
	return res
}

func toolArguments(raw json.RawMessage, args any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(args)
}

func (d *Daemon) openTurn(sessionID string) (turn *string, err error) {
	err = errStopping
	d.post(func() {
		s := d.sessions[sessionID]
		if s == nil {
			err = fmt.Errorf("this daemon does not run the session %s", sessionID)
			return
		}
		if t := s.main(); t != nil {
			turn = &t.id
		}
		err = nil
	})
	return turn, err
}
