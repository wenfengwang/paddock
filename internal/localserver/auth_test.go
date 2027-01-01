// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func request(t *testing.T, method, url, auth, body string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func agentToken(t *testing.T, s *server) string {
	t.Helper()
	tok, err := s.config.Keys.Token.Keys().Sign(signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: "agt_01h455vb4pex5vsknk084sn02q", Project: "prj_01h455vb4pex5vsknk084sn02q",
		IssuedAt: time.Now().Unix(), ExpiresAt: time.Now().Add(time.Hour).Unix(), TokenID: "tok_1", Author: signedtoken.Author{ID: "u1"}, Agents: []string{"agt_01h455vb4pex5vsknk084sn02q"}})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func refused(t *testing.T, body, reason string) bool {
	t.Helper()
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("not an ErrorBody: %q", body)
	}
	if reason == "" {
		return e.Error.Code == "unauthenticated" && e.Error.Reason == ""
	}
	return e.Error.Code == "unauthenticated" && (e.Error.Reason == reason || strings.HasSuffix(e.Error.Message, ": "+reason))
}

func TestEveryRequestNeedsACredential(t *testing.T) {
	s := startServer(t, pgtest.URL(t), DefaultHost)
	v1 := s.base + "/v1"
	if len(s.key) != 43 || strings.HasPrefix(s.key, "pdk_") {
		t.Fatalf("the deployment secret is %d characters", len(s.key))
	}
	agent := "agt_01h455vb4pex5vsknk084sn02q"
	routes := []struct{ method, path string }{
		{http.MethodPost, "/sessions/ses_01h455vb4pex5vsknk084sn02q/messages"},
		{http.MethodGet, "/projects/" + s.project + "/sessions"},
		{http.MethodGet, "/sessions/ses_01h455vb4pex5vsknk084sn02q"},
		{http.MethodGet, "/agents/" + agent + "/files"},
		{http.MethodPost, "/agents/" + agent + "/exec"},
		{http.MethodGet, "/projects/" + s.project + "/templates?limit=1"},
		{http.MethodPost, "/projects/" + s.project + "/agents"},
	}
	for _, rt := range routes {
		for _, tc := range []struct{ auth, want string }{
			{"", "missing"},
			{"Bearer pdk_sk_000000000000000000000000000000000000000x", ""},
			{"Bearer " + s.key + "x", ""},
			{"Basic Zm9vOmJhcg==", "malformed"},
			{"Bearer pdk_st_x.y.z", ""},
		} {
			status, _, body := request(t, rt.method, v1+rt.path, tc.auth, "{}")
			if status != http.StatusUnauthorized || !refused(t, body, tc.want) {
				t.Errorf("%s %s with %q = %d %s, want 401 %s", rt.method, rt.path, tc.auth, status, body, tc.want)
			}
		}
	}
	if status, _, body := request(t, http.MethodGet, v1+"/projects/"+s.project+"/templates?limit=1", "Bearer "+s.key, ""); status != http.StatusOK {
		t.Errorf("the deployment secret = %d %s", status, body)
	}
	status, _, body := request(t, http.MethodGet, v1+"/sessions/ses_01h455vb4pex5vsknk084sn02q", "Bearer "+agentToken(t, s), "")
	if status != http.StatusNotFound {
		t.Errorf("a token of an agent that does not exist = %d %s", status, body)
	}
	if status, _, _ := request(t, http.MethodGet, s.base+"/healthz", "", ""); status != http.StatusOK {
		t.Errorf("/healthz = %d", status)
	}
	if status, _, body := request(t, http.MethodGet, v1+"/projects", "Bearer "+s.key, ""); status != http.StatusOK || !strings.Contains(body, `"id":"`+s.project+`"`) {
		t.Errorf("the deployment secret's projects = %d %s", status, body)
	}
	if status, _, body := request(t, http.MethodPost, v1+"/projects", "Bearer "+s.key, `{"name":"x"}`); status != http.StatusOK {
		t.Errorf("the deployment secret creating a project = %d %s", status, body)
	}
}

// The daemons' port may be open to the internet, and the services ask each other for no credential.
func TestTheDaemonsPortServesOnlyTheDaemons(t *testing.T) {
	s := startServer(t, pgtest.URL(t), DefaultHost)
	conn, err := grpc.NewClient(s.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	services := []protoreflect.ServiceDescriptor{linkv1.File_paddock_link_v1_link_proto.Services().ByName("Link")}
	for _, file := range []protoreflect.FileDescriptor{svcv1.File_paddock_svc_v1_api_proto, svcv1.File_paddock_svc_v1_gateway_proto,
		svcv1.File_paddock_svc_v1_runtime_proto} {
		for i := range file.Services().Len() {
			services = append(services, file.Services().Get(i))
		}
	}
	for _, service := range services {
		for i := range service.Methods().Len() {
			method := "/" + string(service.FullName()) + "/" + string(service.Methods().Get(i).Name())
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			call, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, method)
			if err == nil {
				_ = call.SendMsg(&emptypb.Empty{})
				_ = call.CloseSend()
				err = call.RecvMsg(&emptypb.Empty{})
			}
			cancel()
			if status.Code(err) != codes.Unimplemented {
				t.Errorf("%s: %v", method, err)
			}
		}
	}
}

func TestAForeignPageCannotCallTheServer(t *testing.T) {
	s := startServer(t, pgtest.URL(t), DefaultHost)
	v1 := s.base + "/v1"
	pre, _ := http.NewRequest(http.MethodOptions, v1+"/sessions/ses_01h455vb4pex5vsknk084sn02q/messages", nil)
	pre.Header.Set("Origin", "https://example.com")
	pre.Header.Set("Access-Control-Request-Method", http.MethodPost)
	pre.Header.Set("Access-Control-Request-Headers", "content-type")
	resp, err := http.DefaultClient.Do(pre)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("preflight = %d %v", resp.StatusCode, resp.Header)
	}
	req, _ := http.NewRequest(http.MethodPost, v1+"/sessions/ses_01h455vb4pex5vsknk084sn02q/messages", strings.NewReader(`{"message":{"content":"hi"}}`))
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !refused(t, string(b), "missing") {
		t.Errorf("a POST without a credential from a foreign origin = %d %s", resp.StatusCode, b)
	}
}

func TestClosingATerminalLeavesItsAgent(t *testing.T) {
	s := startServer(t, pgtest.URL(t), DefaultHost)
	v1, auth := s.base+"/v1", "Bearer "+s.key
	status, _, body := request(t, http.MethodPost, v1+"/projects/"+s.project+"/agents", auth, "{}")
	var agent struct {
		ID string `json:"id"`
	}
	if json.Unmarshal([]byte(body), &agent) != nil || agent.ID == "" {
		t.Fatalf("create an agent = %d %s", status, body)
	}
	at := v1 + "/agents/" + agent.ID
	for _, terminal := range []string{"", ".", "..", "%2e%2e", "x/.."} {
		status, _, body := request(t, http.MethodDelete, at+"/terminals/"+terminal, auth, "")
		if status != http.StatusNotFound || !strings.Contains(body, `"code":"not_found"`) {
			t.Errorf("close the terminal %q = %d %s", terminal, status, body)
		}
	}
	if status, _, body := request(t, http.MethodGet, at, auth, ""); status != http.StatusOK {
		t.Errorf("the agent afterwards = %d %s", status, body)
	}
}
