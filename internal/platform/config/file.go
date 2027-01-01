// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"encoding/json"
	"log/slog"
	"net/netip"

	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

// File is a deployment's paddock-server.yaml (design/spec/675), checked and
// with every default the schema states filled in. gateway.instance_addr is
// computed at start: it is empty when the file leaves it out, and the binary
// that reads it computes it.
type File struct {
	Deployment Deployment `json:"deployment"`
	Database   Database   `json:"database"`
	Keys       Keys       `json:"keys"`
	API        API        `json:"api"`
	Gateway    Gateway    `json:"gateway"`
	Runtime    Runtime    `json:"runtime"`
	Models     Models     `json:"models"`
	Sandbox    Sandbox    `json:"sandbox"`
	Server     Server     `json:"server"`
}

type Deployment struct {
	Name      string     `json:"name"`
	PublicURL string     `json:"public_url"`
	LogLevel  slog.Level `json:"log_level"`
}

type Database struct {
	URL      Secret   `json:"url"`
	Embedded Embedded `json:"embedded"`
}

type Embedded struct {
	Port     int    `json:"port"`
	Password Secret `json:"password"`
}

type Keys struct {
	Token            KeyList       `json:"token"`
	Runtime          KeyList       `json:"runtime"`
	RuntimePublic    PublicKeyList `json:"runtime_public"`
	Encryption       EncryptionKey `json:"encryption"`
	DeploymentSecret Secret        `json:"deployment_secret"`
}

type API struct {
	Listen       ServiceListen `json:"listen"`
	InternalAddr string        `json:"internal_addr"`
}

type ServiceListen struct {
	HTTP string `json:"http"`
	GRPC string `json:"grpc"`
}

type GatewayListen struct {
	HTTP   string `json:"http"`
	GRPC   string `json:"grpc"`
	Daemon string `json:"daemon"`
}

type Gateway struct {
	Listen               GatewayListen `json:"listen"`
	InternalAddr         string        `json:"internal_addr"`
	PublicAddr           string        `json:"public_addr"`
	InstanceAddr         string        `json:"instance_addr"`
	DaemonReleaseVersion string        `json:"daemon_release_version"`
}

type Runtime struct {
	Listen               ServiceListen  `json:"listen"`
	InternalAddr         string         `json:"internal_addr"`
	DaemonReleasesURL    string         `json:"daemon_releases_url"`
	ProviderBlockedCIDRs []netip.Prefix `json:"provider_blocked_cidrs"`
}

type Models struct {
	Listen          string          `json:"listen"`
	ShutdownSeconds int             `json:"shutdown_seconds"`
	PublicURL       string          `json:"public_url"`
	Providers       []ModelProvider `json:"providers"`
	Catalog         []Model         `json:"catalog"`
}

// ModelProviderKind is the vendor protocol of a model provider (675 §5.2).
type ModelProviderKind string

const (
	ModelAnthropic ModelProviderKind = "anthropic"
	ModelOpenAI    ModelProviderKind = "openai"
	ModelGemini    ModelProviderKind = "gemini"
)

type Model struct {
	ID                          string   `json:"id"`
	Provider                    string   `json:"provider"`
	ContextWindow               int64    `json:"context_window"`
	MaxInputTokens              int64    `json:"max_input_tokens"`
	MaxOutputTokens             int64    `json:"max_output_tokens"`
	NonStreamingMaxOutputTokens int64    `json:"non_streaming_max_output_tokens"`
	Reasoning                   *bool    `json:"reasoning"`
	Efforts                     []string `json:"efforts"`
	DefaultEffort               string   `json:"default_effort"`
	Speeds                      []string `json:"speeds"`
}

type ModelProvider struct {
	// Name is 1 to 32 of [a-z0-9-], unique within models.providers.
	Name string            `json:"name"`
	Kind ModelProviderKind `json:"kind"`
	// APIKey is the vendor's API key.
	APIKey Secret `json:"api_key"`
	// BaseURL is the vendor's origin URL: the kind's official address
	// unless the file sets one. It never ends in / or /v1.
	BaseURL string `json:"base_url"`
}

type Sandbox struct {
	Providers []SandboxProvider `json:"providers"`
}

// Default is the instance with default: true, the one an agent that names
// no instance is created on; false when no instance has it.
func (s Sandbox) Default() (SandboxProvider, bool) {
	for _, p := range s.Providers {
		if p.Default {
			return p, true
		}
	}
	return SandboxProvider{}, false
}

// SandboxProviderKind is the backend of a sandbox provider instance. A
// deployment instance is never of kind ssh (675 §5.3).
type SandboxProviderKind string

const (
	SandboxE2B      SandboxProviderKind = "e2b"
	SandboxInstaBox SandboxProviderKind = "instabox"
	SandboxLocal    SandboxProviderKind = "local"
)

// Remote reports whether sandboxes of the kind run on another machine.
func (k SandboxProviderKind) Remote() bool { return k == SandboxE2B || k == SandboxInstaBox }

// SandboxProvider is an instance of the deployment, offered to every project
// (675 §5.3). The fields that its kind does not have are empty.
type SandboxProvider struct {
	Name             string              `json:"name"`
	Kind             SandboxProviderKind `json:"kind"`
	Default          bool                `json:"default"`
	IdleSleepSeconds int                 `json:"idle_sleep_seconds"`
	APIKey           Secret              `json:"api_key"`
	Domain           string              `json:"domain"`
	Endpoint         string              `json:"endpoint"`
	Image            string              `json:"image"`
}

type Server struct {
	Listen ServerListen `json:"listen"`
}

type ServerListen struct {
	HTTP string `json:"http"`
	GRPC string `json:"grpc"`
}

// KeyList is keys.token or keys.runtime: the newest key's seed first, then
// the public keys of previous keys (675 §3.2). It never prints its seed.
type KeyList struct {
	hidden
	keys signedtoken.Keys
}

// Keys returns the signing key and every public key verifiers accept.
func (k KeyList) Keys() signedtoken.Keys { return k.keys }

// Verifier returns the public keys only, for a service that verifies.
func (k KeyList) Verifier() signedtoken.Verifier { return k.keys.Verifier }

func (k *KeyList) UnmarshalJSON(b []byte) error {
	var list []string
	err := json.Unmarshal(b, &list)
	if err == nil {
		k.keys, err = signedtoken.ParseKeys(list...)
	}
	return err
}

// RuntimeVerifier returns the public keys of the runtime's machine
// credentials: keys.runtime_public, or those derived from keys.runtime.
func (k Keys) RuntimeVerifier() signedtoken.Verifier {
	if !k.RuntimePublic.v.Empty() {
		return k.RuntimePublic.v
	}
	return k.Runtime.Verifier()
}

// PublicKeyList is keys.runtime_public: the public keys of keys.runtime, in
// the same order (675 §3.2).
type PublicKeyList struct {
	v signedtoken.Verifier
}

func (k *PublicKeyList) UnmarshalJSON(b []byte) error {
	var list []string
	err := json.Unmarshal(b, &list)
	if err == nil {
		k.v, err = signedtoken.ParsePublicKeys(list...)
	}
	return err
}

// EncryptionKey is keys.encryption, the AES-256-GCM key that seals data at
// rest (675 §8.1). It never prints its value.
type EncryptionKey struct {
	hidden
	b []byte
}

// Bytes returns the 32-byte key.
func (k EncryptionKey) Bytes() []byte { return k.b }

func (k *EncryptionKey) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &k.b) }
