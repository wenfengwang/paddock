// SPDX-License-Identifier: AGPL-3.0-only

package vendors

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/platform/netcause"
)

var tryTimeout = 10 * time.Second

// oneToken is a request for one token of the model *.
var oneToken = map[Kind]struct{ path, body string }{
	Anthropic: {"/v1/messages", `{"model":"*","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`},
	OpenAI:    {"/v1/responses", `{"model":"*","input":"x","max_output_tokens":16}`},
	Gemini: {
		"/v1beta/models/*:generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"maxOutputTokens":1}}`,
	},
}

// A Fault is why a trial failed. Its text names neither the key nor an address.
type Fault struct {
	Status int  // what the vendor answered; 0 without an answer
	Key    bool // it does not accept the key
	Model  bool // it does not know the model
	Text   string
	Cause  error // why there was no answer; it may name addresses
}

var NoModel = &Fault{Text: "the key is checked with a one-token request; name its model in testModel or models"}

// Try finds out whether a vendor takes a provider's key. It asks for the
// vendor's models and returns their ids. Where no list is served, it asks
// model, or else the provider's first, for one token and returns nil.
func Try(ctx context.Context, transport http.RoundTripper, p *Provider, model string) ([]string, *Fault) {
	ctx, cancel := context.WithTimeout(ctx, tryTimeout)
	defer cancel()
	if p.Kind != Gemini {
		ids, fault := p.list(ctx, transport)
		noList := fault != nil && (fault.Status == http.StatusNotFound || fault.Status == http.StatusMethodNotAllowed)
		if p.BaseURL == "" || !noList {
			return ids, fault
		}
	}
	if model == "" && len(p.Models) > 0 {
		model = p.Models[0]
	}
	if model == "" {
		return nil, NoModel
	}
	req := oneToken[p.Kind]
	path := strings.Replace(req.path, "*", url.PathEscape(model), 1)
	_, fault := p.ask(ctx, transport, http.MethodPost, path, strings.Replace(req.body, "*", model, 1))
	if fault != nil && !fault.Key && (fault.Status == http.StatusBadRequest || fault.Status == http.StatusNotFound) {
		fault.Model, fault.Text = true, "model "+model+": "+fault.Text
	}
	return nil, fault
}

func (p *Provider) list(ctx context.Context, transport http.RoundTripper) ([]string, *Fault) {
	ids, query := []string{}, ""
	if p.Kind == Anthropic {
		query = "?limit=1000"
	}
	for range 50 {
		raw, fault := p.ask(ctx, transport, http.MethodGet, "/v1/models"+query, "")
		if fault != nil {
			return nil, fault
		}
		page := gjson.ParseBytes(raw)
		if !gjson.ValidBytes(raw) || !page.IsObject() {
			return nil, &Fault{Status: http.StatusOK, Text: "the provider's answer is not a list of models"}
		}
		for _, id := range page.Get("data.#.id").Array() {
			ids = append(ids, id.String())
		}
		last := page.Get("last_id").String()
		if p.Kind != Anthropic || last == "" || !page.Get("has_more").Bool() {
			break
		}
		query = "?limit=1000&after_id=" + url.QueryEscape(last)
	}
	return ids, nil
}

func (p *Provider) ask(ctx context.Context, transport http.RoundTripper, method, path, body string) ([]byte, *Fault) {
	status, raw, err := p.send(ctx, transport, method, path, body)
	if err != nil {
		text := netcause.Of(err)
		switch {
		case errors.Is(err, ErrPrivate):
			text = ErrPrivate.Error()
		case text == netcause.NoAnswer:
			text = "the provider did not answer within 10 seconds"
		}
		return nil, &Fault{Text: text, Cause: err}
	}
	if status/100 == 2 {
		return raw, nil
	}
	said := cmp.Or(
		gjson.GetBytes(raw, "error.message").String(),
		gjson.GetBytes(raw, "message").String(),
		string(raw),
	)
	said = strings.ReplaceAll(strings.TrimSpace(strings.ToValidUTF8(said, "")), p.APIKey, "[key]")
	return nil, &Fault{
		Status: status,
		Key: status == http.StatusUnauthorized || status == http.StatusForbidden ||
			gjson.GetBytes(raw, `error.details.#(reason=="API_KEY_INVALID")`).Exists(),
		Text: strings.TrimSuffix(fmt.Sprintf("the provider answered %d: %.400s", status, said), ": "),
	}
}

func (p *Provider) send(ctx context.Context, transport http.RoundTripper, method, path, body string) (int, []byte, error) {
	base, err := p.Base()
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, base.String()+path, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	p.SetKey(req.Header)
	req.Header.Set("Content-Type", "application/json")
	if p.Kind == Anthropic {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	res, err := transport.RoundTrip(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	return res.StatusCode, raw, err
}
