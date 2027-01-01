// SPDX-License-Identifier: AGPL-3.0-only

package hosttest

import (
	"net/http"
	"testing"
)

const (
	AllowMethods  = "GET, POST, PUT, PATCH, DELETE, OPTIONS"
	AllowHeaders  = "Authorization, Content-Type, Idempotency-Key, Paddock-Client, Range, Last-Event-ID"
	ExposeHeaders = "Request-Id, Retry-After, Idempotent-Replayed, Content-Range, Content-Disposition, Accept-Ranges"
)

func CheckCORS(t *testing.T, url string) {
	t.Helper()
	pre, err := http.NewRequest(http.MethodOptions, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	pre.Header.Set("Origin", "https://any-origin.example")
	pre.Header.Set("Access-Control-Request-Method", http.MethodPost)
	pre.Header.Set("Access-Control-Request-Headers", "authorization,content-type,idempotency-key,paddock-client,range,last-event-id")
	resp, err := http.DefaultClient.Do(pre)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	h := resp.Header
	if resp.StatusCode != http.StatusNoContent || h.Get("Access-Control-Allow-Origin") != "*" ||
		h.Get("Access-Control-Allow-Methods") != AllowMethods || h.Get("Access-Control-Allow-Headers") != AllowHeaders ||
		h.Get("Access-Control-Expose-Headers") != ExposeHeaders || h.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("preflight of %s = %d %v", url, resp.StatusCode, h)
	}
	get, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	get.Header.Set("Origin", "https://any-origin.example")
	resp, err = http.DefaultClient.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" || resp.Header.Get("Access-Control-Expose-Headers") != ExposeHeaders {
		t.Fatalf("GET %s = %d %v", url, resp.StatusCode, resp.Header)
	}
}
