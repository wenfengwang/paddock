// SPDX-License-Identifier: AGPL-3.0-only

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// Answer is what a provider said instead of doing what it was asked for. Again says that another try may do, whatever
// the status is.
type Answer struct {
	Op      string
	Status  int
	Code    string
	Message string
	Again   bool
}

func (a *Answer) Error() string {
	return fmt.Sprintf("%s: answered %d %s", a.Op, a.Status, strings.TrimSpace(a.Code+" "+a.Message))
}

func (a *Answer) sorted() error {
	switch {
	case a.Again, a.Status/100 != 4, slices.Contains([]int{http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests}, a.Status):
		return a
	case a.Status == http.StatusNotFound:
		return fmt.Errorf("%w: %w", ErrNotFound, a)
	}
	refused := &Refused{Reason: fmt.Sprintf("the sandbox provider answered %d %s", a.Status, http.StatusText(a.Status)), Err: a}
	if a.Status == http.StatusUnauthorized || a.Status == http.StatusForbidden {
		refused.Field = "apiKey"
	}
	return refused
}

// HTTP is a provider's interface over HTTP. Read takes the code and the message out of an answer that is not 2xx.
type HTTP struct {
	Name   string
	Client *http.Client
	Read   func(a *Answer, header http.Header, body []byte)
}

func (h HTTP) Send(ctx context.Context, op, method, url string, header map[string]string, in any) (*http.Response, error) {
	op = h.Name + " " + op
	body, raw := in.([]byte)
	if in != nil && !raw {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := h.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	a := &Answer{Op: op, Status: resp.StatusCode, Message: strings.TrimSpace(string(text))}
	h.Read(a, resp.Header, text)
	return nil, a.sorted()
}

func (h HTTP) JSON(ctx context.Context, op, method, url string, header map[string]string, in, out any) (http.Header, error) {
	resp, err := h.Send(ctx, op, method, url, header, in)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if out == nil {
		return resp.Header, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("%s %s: decode: %w", h.Name, op, err)
	}
	return resp.Header, nil
}
