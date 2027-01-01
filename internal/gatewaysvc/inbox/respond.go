// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var ownHeaders = []string{"Content-Length", "Content-Type", "X-Content-Type-Options", "Set-Cookie", "Set-Cookie2", "Refresh", "Clear-Site-Data",
	"Strict-Transport-Security", "Alt-Svc", "Nel", "Report-To", "Reporting-Endpoints", "Service-Worker-Allowed"}

func writeResponse(w http.ResponseWriter, resp *linkv1.InboxResponse) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	if resp == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	given := http.Header{}
	for _, f := range resp.GetHeaders() {
		given.Add(f.GetName(), bytesOf(f.GetValue()))
	}
	skip := ofConnection(given)
	for _, name := range ownHeaders {
		skip[name] = true
	}
	for name, values := range given {
		if !skip[name] {
			h[name] = values
		}
	}
	status := int(resp.GetStatus())
	if status == http.StatusNoContent || status == http.StatusNotModified {
		w.WriteHeader(status)
		return
	}
	if t := given.Get("Content-Type"); t != "" || len(resp.GetBody()) > 0 {
		h.Set("Content-Type", harmless(t))
	}
	h.Set("Content-Length", strconv.Itoa(len(resp.GetBody())))
	w.WriteHeader(status)
	_, _ = w.Write(resp.GetBody())
}

func bytesOf(characters string) string {
	out := make([]byte, 0, len(characters))
	for _, r := range characters {
		if r > 0xff {
			r = '?'
		}
		out = append(out, byte(r))
	}
	return string(out)
}

func harmless(contentType string) string {
	if contentType == "" {
		return "application/octet-stream"
	}
	t, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "text/plain"
	}
	kind, sub, _ := strings.Cut(t, "/")
	renders := strings.HasSuffix(sub, "+xml") || kind == "multipart" || kind == "message"
	switch t {
	case "text/html", "text/xml", "text/xsl", "application/xml", "application/pdf":
		renders = true
	}
	if !renders {
		return contentType
	}
	if charset := params["charset"]; charset != "" {
		if plain := mime.FormatMediaType("text/plain", map[string]string{"charset": charset}); plain != "" {
			return plain
		}
	}
	return "text/plain"
}

func unsendable(resp *linkv1.InboxResponse) string {
	if resp == nil {
		return ""
	}
	switch status := resp.GetStatus(); {
	case status < 200 || status > 599:
		return fmt.Sprintf("the function's response has the status %d; a status is 200 to 599", status)
	case status >= 300 && status < 400 && status != http.StatusNotModified:
		return fmt.Sprintf("the function's response is a redirect (%d), which is not passed on. Return the content or another status", status)
	case len(resp.GetBody()) > maxResponse:
		return fmt.Sprintf("the function's response has %d bytes; at most %d are allowed", len(resp.GetBody()), maxResponse)
	}
	return ""
}
