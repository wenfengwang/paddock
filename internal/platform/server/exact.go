// SPDX-License-Identifier: AGPL-3.0-only

package server

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Exact serves mux but for its redirects: other answers a path with a segment that is empty, "." or "..", and one
// that lacks the last slash of a pattern. A client follows a redirect with the method that it came with, so that
// DELETE …/terminals/.. would delete the agent.
func Exact(mux *http.ServeMux, other http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		_, pattern := mux.Handler(r)
		if unclean(path) || strings.Count(path, "/") < strings.Count(pattern, "/") {
			other.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func unclean(path string) bool {
	segments := strings.Split(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/"), "/")
	return slices.ContainsFunc(segments, func(s string) bool {
		s, err := url.PathUnescape(s)
		return err != nil || s == "" || s == "." || s == ".."
	})
}
