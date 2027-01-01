// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var fixtureTypes = map[string]func() any{
	"Agent":                        func() any { return new(Agent) },
	"AgentCommit":                  func() any { return new(AgentCommit) },
	"AgentCommitDetail":            func() any { return new(AgentCommitDetail) },
	"UsageRows":                    func() any { return new(UsageRows) },
	"AgentHarnesses":               func() any { return new(AgentHarnesses) },
	"AgentSecretInput":             func() any { return new(AgentSecretInput) },
	"AgentWatchFrame":              func() any { return new(AgentWatchFrame) },
	"SessionsWatchFrame":           func() any { return new(SessionsWatchFrame) },
	"AnswerRequest":                func() any { return new(AnswerRequest) },
	"ClientToken":                  func() any { return new(ClientToken) },
	"ConfigLayers":                 func() any { return new(ConfigLayers) },
	"ConfigPatch":                  func() any { return new(ConfigPatch) },
	"ControlRequest":               func() any { return new(ControlRequest) },
	"CreateAgentRequest":           func() any { return new(CreateAgentRequest) },
	"CreateClientTokenRequest":     func() any { return new(CreateClientTokenRequest) },
	"CreateCommitRequest":          func() any { return new(CreateCommitRequest) },
	"CreateModelProviderRequest":   func() any { return new(CreateModelProviderRequest) },
	"CreateSandboxProviderRequest": func() any { return new(CreateSandboxProviderRequest) },
	"CreateSessionRequest":         func() any { return new(CreateSessionRequest) },
	"CreateSessionResult":          func() any { return new(CreateSessionResult) },
	"EnabledOnlyEntry":             func() any { return new(EnabledOnlyEntry) },
	"ErrorResponse":                func() any { return new(ErrorResponse) },
	"Event":                        func() any { return new(Event) },
	"InboxEntry":                   func() any { return new(InboxEntry) },
	"InboxEvent":                   func() any { return new(InboxEvent) },
	"Item":                         func() any { return new(Item) },
	"LayerConfig":                  func() any { return new(LayerConfig) },
	"LiveFacts":                    func() any { return new(LiveFacts) },
	"SessionLive":                  func() any { return new(SessionLive) },
	"MCPServerInput":               func() any { return new(MCPServerInput) },
	"Marker":                       func() any { return new(Marker) },
	"MarketplaceInput":             func() any { return new(MarketplaceInput) },
	"Message":                      func() any { return new(Message) },
	"MessageCreatedData":           func() any { return new(MessageCreatedData) },
	"MessagePartialData":           func() any { return new(MessagePartialData) },
	"Model":                        func() any { return new(Model) },
	"ModelProvider":                func() any { return new(ModelProvider) },
	"PendingQuestion":              func() any { return new(PendingQuestion) },
	"PluginInput":                  func() any { return new(PluginInput) },
	"Project":                      func() any { return new(Project) },
	"ProviderTest":                 func() any { return new(ProviderTest) },
	"RerunInboxRequest":            func() any { return new(RerunInboxRequest) },
	"SandboxProvider":              func() any { return new(SandboxProvider) },
	"SecretInfo":                   func() any { return new(SecretInfo) },
	"SendReceipt":                  func() any { return new(SendReceipt) },
	"Session":                      func() any { return new(Session) },
	"SessionMessage":               func() any { return new(SessionMessage) },
	"SessionRunEndedData":          func() any { return new(SessionRunEndedData) },
	"SessionSnapshot":              func() any { return new(SessionSnapshot) },
	"SessionSummary":               func() any { return new(SessionSummary) },
	"SessionWatchFrame":            func() any { return new(SessionWatchFrame) },
	"SkillInput":                   func() any { return new(SkillInput) },
	"StopRequest":                  func() any { return new(StopRequest) },
	"Task":                         func() any { return new(Task) },
	"Template":                     func() any { return new(Template) },
	"TemplateVersion":              func() any { return new(TemplateVersion) },
	"TestProviderRequest":          func() any { return new(TestProviderRequest) },
	"Thread":                       func() any { return new(Thread) },
	"Turn":                         func() any { return new(Turn) },
	"TurnPage":                     func() any { return new(TurnPage) },
	"UpdateAgentRequest":           func() any { return new(UpdateAgentRequest) },
	"UpdateModelProviderRequest":   func() any { return new(UpdateModelProviderRequest) },
	"UpdateProjectRequest":         func() any { return new(UpdateProjectRequest) },
	"UpdateSandboxProviderRequest": func() any { return new(UpdateSandboxProviderRequest) },
}

func TestGoldenFixtures(t *testing.T) {
	files, err := filepath.Glob("../../../api/fixtures/*/*.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no fixtures under api/fixtures")
	}
	for _, file := range files {
		typ := filepath.Base(filepath.Dir(file))
		name := typ + "/" + filepath.Base(file)
		t.Run(name, func(t *testing.T) {
			newValue, ok := fixtureTypes[typ]
			if !ok {
				t.Fatalf("no Go type for fixtures of %s; add it to fixtureTypes", typ)
			}
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			v := newValue()
			dec := json.NewDecoder(bytes.NewReader(want))
			dec.DisallowUnknownFields()
			if err := dec.Decode(v); err != nil {
				t.Fatalf("decode as %T: %v", v, err)
			}
			got := encode(t, v)
			if got = append(got, '\n'); !bytes.Equal(got, want) {
				t.Errorf("%T:\n got %s\nwant %s", v, got, want)
			}
			unknown := strings.HasPrefix(filepath.Base(file), "unknown-")
			if u, ok := reflect.ValueOf(v).Elem().Interface().(configUnion); ok {
				checkConfig(t, u, unknown)
			}
			switch v := v.(type) {
			case *Event:
				checkData(t, v.Decode, v.Data, unknown)
			case *Marker:
				checkData(t, v.DecodeData, v.Data, unknown)
			case *Item:
				if v.Message == nil {
					checkData(t, v.DecodeData, v.Data, unknown)
				}
			case *Message:
				if (v.Unknown != nil) != unknown {
					t.Errorf("Unknown = %s", v.Unknown)
				}
			default:
				if f := reflect.ValueOf(v).Elem().FieldByName("Unknown"); f.IsValid() {
					checkTagged(t, reflect.ValueOf(v).Elem(), want, unknown)
				}
			}
		})
	}
}

func checkData(t *testing.T, decode func() (any, error), data json.RawMessage, unknown bool) {
	t.Helper()
	d, err := decode()
	if err != nil {
		t.Fatal(err)
	}
	if _, isUnknown := d.(UnknownData); isUnknown != unknown {
		t.Fatalf("%s decoded as %T", data, d)
	}
	if unknown {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	typed := reflect.New(reflect.TypeOf(d).Elem()).Interface()
	if err := dec.Decode(typed); err != nil {
		t.Fatalf("decode data as %T: %v", typed, err)
	}
	if got := encode(t, typed); !bytes.Equal(got, data) {
		t.Errorf("%T:\n got %s\nwant %s", typed, got, data)
	}
}

type configUnion interface {
	DecodeConfig() (any, error)
}

func checkConfig(t *testing.T, u configUnion, unknown bool) {
	t.Helper()
	d, err := u.DecodeConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, isRaw := d.(json.RawMessage); isRaw != unknown {
		t.Fatalf("config decoded as %T", d)
	}
	if unknown {
		return
	}
	raw := reflect.ValueOf(u).FieldByName("Config").Interface().(json.RawMessage)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	typed := reflect.New(reflect.TypeOf(d).Elem()).Interface()
	if err := dec.Decode(typed); err != nil {
		t.Fatalf("decode config as %T: %v", typed, err)
	}
	if got := encode(t, typed); !bytes.Equal(got, raw) {
		t.Errorf("%T:\n got %s\nwant %s", typed, got, raw)
	}
}

func checkTagged(t *testing.T, u reflect.Value, want []byte, unknown bool) {
	t.Helper()
	set := 0
	for i := range u.NumField() {
		if !u.Field(i).IsNil() {
			set++
		}
	}
	if set != 1 {
		t.Fatalf("%s has %d fields set, want one", u.Type(), set)
	}
	raw := u.FieldByName("Unknown").Interface().(json.RawMessage)
	if (raw != nil) != unknown {
		t.Fatalf("%s.Unknown = %s", u.Type(), raw)
	}
	if unknown && !bytes.Equal(append(raw, '\n'), want) {
		t.Errorf("%s.Unknown = %s, want %s", u.Type(), raw, want)
	}
}
