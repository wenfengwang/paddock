// SPDX-License-Identifier: Apache-2.0

package responses

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"go.paddockai.dev/harness/core"
)

type Model struct {
	baseURL     string
	headers     http.Header
	models      map[string]core.ModelInfo
	beginWithin time.Duration
}

func New(baseURL, token string, headers map[string]string, models map[string]core.ModelInfo) *Model {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "text/event-stream")
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		h.Set(name, value)
	}
	return &Model{baseURL: baseURL, headers: h, models: models, beginWithin: 5 * time.Minute}
}

var client = &http.Client{
	Transport:     &http.Transport{ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (m *Model) Stream(ctx context.Context, req core.Request, emit func(core.Delta)) (core.Response, error) {
	data, err := requestBody(req, m.models[req.Model])
	if err != nil {
		return core.Response{}, fmt.Errorf("encode model request: %w", err)
	}
	endpoint, err := url.JoinPath(m.baseURL, "/v1/responses")
	if err != nil {
		return core.Response{}, fmt.Errorf("build model endpoint: %w", err)
	}
	slow := &core.ModelError{Kind: "model_unavailable", Message: fmt.Sprintf("the model did not begin to answer within %v", m.beginWithin), Temporary: true}
	ctx, giveUp := context.WithCancelCause(ctx)
	defer giveUp(nil)
	late := time.AfterFunc(m.beginWithin, func() { giveUp(slow) })
	defer late.Stop()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return core.Response{}, fmt.Errorf("create model request: %w", err)
	}
	r.Header = m.headers.Clone()
	resp, err := client.Do(r)
	if err != nil {
		return core.Response{}, cut(ctx, "request model response: "+err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var body struct{ Error apiError }
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil || body.Error.Message == "" {
			body.Error.Message = fmt.Sprintf("model endpoint returned HTTP %d", resp.StatusCode)
		}
		failure := body.Error.failure(&resp.StatusCode)
		if resp.Header.Get("X-Should-Retry") == "false" {
			failure.Temporary = false
		}
		failure.RetryAfter, _ = time.ParseDuration(resp.Header.Get("Retry-After") + "s")
		return core.Response{}, failure
	}
	return readStream(ctx, resp.Body, late, emit)
}

func cut(ctx context.Context, message string) error {
	if slow, ok := context.Cause(ctx).(*core.ModelError); ok {
		return slow
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return &core.ModelError{Kind: "harness_failed", Message: message, Temporary: true}
}

func requestBody(req core.Request, info core.ModelInfo) ([]byte, error) {
	input := make([]any, len(req.Input))
	for i, item := range req.Input {
		input[i] = inputItem(item)
	}
	body := map[string]any{
		"model": req.Model, "input": input, "stream": true, "store": false,
		"include": []string{"reasoning.encrypted_content"},
	}
	if req.Instructions != "" {
		body["instructions"] = req.Instructions
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, tool := range req.Tools {
			tools[i] = map[string]any{"type": "function", "name": tool.Name, "description": tool.Description, "parameters": tool.Parameters, "strict": false}
		}
		body["tools"] = tools
	}
	if info.MaxOutputTokens > 0 {
		body["max_output_tokens"] = info.MaxOutputTokens
	}
	if req.Effort != "" || len(info.Efforts) > 0 {
		reasoning := map[string]string{"summary": "auto"}
		if req.Effort != "" {
			reasoning["effort"] = req.Effort
		}
		body["reasoning"] = reasoning
	}
	return json.Marshal(body)
}

func inputItem(item core.Item) any {
	if len(item.Raw) != 0 {
		return item.Raw
	}
	if call := item.Call; call != nil {
		return map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": string(call.Arguments)}
	}
	if result := item.Result; result != nil {
		return map[string]string{"type": "function_call_output", "call_id": result.CallID, "output": result.Output}
	}
	if item.Role == "assistant" {
		return map[string]string{"role": item.Role, "content": item.Text}
	}
	parts := []map[string]string{{"type": "input_text", "text": item.Text}}
	for _, image := range item.Images {
		url := "data:" + image.MediaType + ";base64," + base64.StdEncoding.EncodeToString(image.Data)
		parts = append(parts, map[string]string{"type": "input_image", "image_url": url})
	}
	return map[string]any{"role": item.Role, "content": parts}
}

type apiError struct{ Type, Code, Message string }

func (e apiError) failure(status *int) *core.ModelError {
	if e.Message == "" {
		e.Message = "model response failed"
	}
	failure := &core.ModelError{Kind: e.kind(status), Message: e.Message, HTTPStatus: status}
	lasting := []string{"insufficient_quota", "model_not_found", "context_length_exceeded"}
	failure.Temporary = (failure.Kind == "rate_limited" || failure.Kind == "model_unavailable") &&
		!slices.Contains(lasting, e.Code) && !slices.Contains(lasting, e.Type)
	return failure
}

func (e apiError) kind(status *int) string {
	if status != nil {
		switch s := *status; {
		case s == 401 || s == 403:
			return "auth_failed"
		case s == 429:
			return "rate_limited"
		case s == 413:
			return "context_too_long"
		case s == 408 || s >= 500 && s <= 599:
			return "model_unavailable"
		}
	}
	for _, code := range []string{e.Code, e.Type} {
		switch code {
		case "context_length_exceeded", "request_too_large":
			return "context_too_long"
		case "rate_limit_exceeded", "rate_limit_error", "insufficient_quota":
			return "rate_limited"
		case "authentication_error", "permission_error", "invalid_api_key":
			return "auth_failed"
		case "server_error", "overloaded_error", "model_not_found":
			return "model_unavailable"
		}
	}
	return "harness_failed"
}
