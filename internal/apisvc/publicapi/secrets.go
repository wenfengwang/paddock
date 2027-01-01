// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/apisvc/things"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	"github.com/wenfengwang/paddock/internal/platform/secretbox"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

const (
	maxEgressHosts       = 10
	maxEgressHeaders     = 20
	maxEgressHeaderValue = 2048
	maxEgressHeaderName  = 64
)

var (
	headerNameRE = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
	secretNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// AgentSecrets is the secrets of an agent. What is sealed beside one is its value.
func AgentSecrets(agentID string) things.Kind[*publicv1.SecretInfo] {
	return things.Kind[*publicv1.SecretInfo]{Name: "secret", Agent: agentID}
}

// Secret is a secret of an agent with its value.
type Secret struct {
	*publicv1.SecretInfo
	Value string
}

// secretInput checks a secret. Its fields are named after the prefix.
func (s *Service) secretInput(field, prefix, name string, in *publicv1.AgentSecretInput) (out Secret, err error) {
	if !secretNameRE.MatchString(name) || len(name) > 128 {
		return out, apierror.Invalid(field, "a secret name is a variable name of at most 128 bytes, got %q", name)
	}
	if err := checkSecretValue(prefix+"value", in.GetValue()); err != nil {
		return out, err
	}
	out = Secret{&publicv1.SecretInfo{Name: name, SetAt: corejson.FormatTime(s.now()), Hosts: in.Hosts}, in.GetValue()}
	if in.Hosts == nil {
		return out, nil
	}
	if len(in.GetHosts().GetValues()) == 0 {
		return out, apierror.Invalid(prefix+"hosts",
			"hosts is left out for a plain variable, or names at least one host")
	}
	if strings.ContainsAny(out.Value, "\r\n") {
		return out, apierror.Invalid(prefix+"value", "a secret bound to hosts holds no CR or LF")
	}
	seen := map[string]bool{}
	for i, h := range in.GetHosts().GetValues() {
		f := fmt.Sprintf("%shosts[%d]", prefix, i)
		host := secretenv.SecretHost{Host: h.GetHost(), Header: h.GetHeader(), Auth: h.GetAuth(),
			Username: h.GetUsername()}
		binding := host.Host + "\x00" + strings.ToLower(host.HeaderName())
		switch {
		case len(host.Host) > maxHostBytes || !publicHostRE.MatchString(host.Host):
			return out, apierror.Invalid(f+".host", "a lowercase DNS host name, with no scheme, port, path or wildcard")
		case !headerNameRE.MatchString(host.HeaderName()) || len(host.HeaderName()) > maxEgressHeaderName:
			return out, apierror.Invalid(f+".header", "a header name of at most %d characters", maxEgressHeaderName)
		case !slices.Contains([]string{secretenv.AuthBearer, secretenv.AuthBasic, secretenv.AuthRaw}, host.AuthKind()):
			return out, apierror.Invalid(f+".auth", "want bearer, basic or raw, got %q", host.Auth)
		case host.AuthKind() == secretenv.AuthBasic && host.Username == "":
			return out, apierror.Invalid(f+".username", "basic needs a username")
		case host.AuthKind() != secretenv.AuthBasic && host.Username != "":
			return out, apierror.Invalid(f+".username", "a username goes only with basic")
		case seen[binding]:
			return out, apierror.Invalid(f, "the secret binds %s to %s twice", host.HeaderName(), host.Host)
		case len(host.HeaderValue(out.Value)) > maxEgressHeaderValue:
			return out, apierror.Invalid(f, "the %s header for %s would be more than %d characters", host.HeaderName(),
				host.Host, maxEgressHeaderValue)
		}
		seen[binding] = true
		for _, given := range []**string{&h.Header, &h.Auth, &h.Username} {
			if *given != nil && **given == "" {
				*given = nil
			}
		}
	}
	return out, nil
}

func (s *Service) secretInputs(in map[string]*publicv1.AgentSecretInput) (out []Secret, err error) {
	for _, name := range sortedKeys(in) {
		field := "secrets." + name
		sec, err := s.secretInput(field, field+".", name, in[name])
		if err != nil {
			return nil, err
		}
		out = append(out, sec)
	}
	return out, nil
}

func checkSecretValue(field, v string) error {
	switch {
	case v == "" || len(v) > maxSecretBytes:
		return apierror.Invalid(field, "a value is 1 byte to %d KiB", maxSecretBytes>>10)
	case !utf8.ValidString(v) || strings.ContainsRune(v, 0):
		return apierror.Invalid(field, "a value is UTF-8 without NUL")
	}
	return nil
}

// checkBound checks what the changed secrets bind, together with those that the agent has.
func (s *Service) checkBound(ctx context.Context, q registry.Querier, project, agentID, field string,
	changed []Secret) error {
	if !slices.ContainsFunc(changed, func(x Secret) bool { return x.Hosts != nil }) {
		return nil
	}
	has, _, err := AgentSecrets(agentID).List(ctx, q, project, "", 0)
	if err != nil {
		return err
	}
	all := map[string]*publicv1.SecretInfo{}
	for _, x := range has {
		all[x.GetName()] = x
	}
	for _, x := range changed {
		all[x.GetName()] = x.SecretInfo
	}
	reserved, err := s.Runtime.GetReservedHosts(ctx, &svcv1.GetReservedHostsRequest{})
	if err != nil {
		return err
	}
	own, theirs, headers := map[string]bool{}, map[string]bool{}, 0
	for _, h := range reserved.GetHosts() {
		own[h] = true
	}
	for _, n := range sortedKeys(all) {
		for _, h := range all[n].GetHosts().GetValues() {
			if own[h.GetHost()] {
				return apierror.Invalid(field, "%s carries paddock's own credentials; no secret may be bound to it",
					h.GetHost())
			}
			theirs[h.GetHost()] = true
			headers++
		}
	}
	if n := len(theirs) + len(own); n > maxEgressHosts {
		return apierror.Invalid(field, "the secrets bind %d hosts; with paddock's own %d, a sandbox has at most %d",
			len(theirs), len(own), maxEgressHosts)
	}
	if headers > maxEgressHeaders {
		return apierror.Invalid(field, "the secrets bind %d headers, more than %d", headers, maxEgressHeaders)
	}
	return nil
}

func (s *Service) putSecrets(ctx context.Context, q registry.Querier, project, agentID string, secrets []Secret) error {
	for _, x := range secrets {
		name := x.GetName()
		sealed, err := secretbox.Seal(s.SecretKey, secretbox.AgentSecretContext(project, agentID, name), x.Value)
		if err != nil {
			return fmt.Errorf("seal secret %s: %w", name, err)
		}
		if err := AgentSecrets(agentID).Put(ctx, q, project, name, x.SecretInfo, sealed); err != nil {
			return err
		}
	}
	return nil
}

// Secrets reads the secrets of an agent with their values.
func (s *Service) Secrets(ctx context.Context, q registry.Querier, project, agentID string) ([]Secret, error) {
	list, sealed, err := AgentSecrets(agentID).List(ctx, q, project, "", 0)
	if err != nil {
		return nil, err
	}
	out := make([]Secret, len(list))
	for i, x := range list {
		value, err := secretbox.Open(s.SecretKey, secretbox.AgentSecretContext(project, agentID, x.GetName()), sealed[i])
		if err != nil {
			return nil, fmt.Errorf("open secret %s of %s: %w", x.GetName(), agentID, err)
		}
		out[i] = Secret{x, value}
	}
	return out, nil
}

func requireSecrets(v *storedVersion, given []Secret) error {
	var missing []string
	for _, s := range v.secrets {
		if !slices.ContainsFunc(given, func(x Secret) bool { return x.GetName() == s.GetName() }) {
			missing = append(missing, s.GetName())
		}
	}
	if missing == nil {
		return nil
	}
	e := apierror.Invalid("secrets", "%s@%d lists secrets that need a value: %s", v.name, v.version,
		strings.Join(missing, ", "))
	e.Details.Missing = missing
	return e
}

func (s *Service) ListAgentSecrets(ctx context.Context,
	in *publicv1.ListAgentSecretsRequest) (*publicv1.SecretInfoPage, error) {
	after, err := route.After(in.GetCursor(), paging.Key{})
	if err != nil {
		return nil, err
	}
	list, _, err := AgentSecrets(in.GetAgentId()).List(ctx, s.DB, route.Of(ctx).Project, after.K, in.GetLimit()+1)
	data, next := paging.Trim(list, int(in.GetLimit()), func(x *publicv1.SecretInfo) paging.Key { return paging.Key{K: x.GetName()} })
	return &publicv1.SecretInfoPage{Data: data, NextCursor: next}, err
}

// secretsChanged has the sandbox read the agent's secrets again.
func (s *Service) secretsChanged(ctx context.Context, agentID string) error {
	return route.Of(ctx).Outside(ctx, func() error {
		_, err := s.Runtime.SetSandboxSecrets(ctx, &svcv1.SetSandboxSecretsRequest{AgentId: agentID})
		return fromStatus(err, "agentId", "no agent "+agentID)
	})
}

func (s *Service) SetAgentSecret(ctx context.Context,
	in *publicv1.SetAgentSecretRequest) (*publicv1.SecretInfo, error) {
	c, id := route.Of(ctx), in.GetAgentId()
	sec, err := s.secretInput("secret", "", in.GetSecret(), in.GetBody())
	if err != nil {
		return nil, err
	}
	if _, err := registry.Live(ctx, c.Tx, id, registry.ForUpdate); err != nil {
		return nil, err
	}
	if err := s.checkBound(ctx, c.Tx, c.Project, id, "hosts", []Secret{sec}); err != nil {
		return nil, err
	}
	if err := s.putSecrets(ctx, c.Tx, c.Project, id, []Secret{sec}); err != nil {
		return nil, err
	}
	return sec.SecretInfo, s.secretsChanged(ctx, id)
}

func (s *Service) DeleteAgentSecret(ctx context.Context,
	in *publicv1.DeleteAgentSecretRequest) (*emptypb.Empty, error) {
	c, id, name := route.Of(ctx), in.GetAgentId(), in.GetSecret()
	if _, err := registry.Live(ctx, c.Tx, id, registry.ForUpdate); err != nil {
		return nil, err
	}
	if _, _, err := AgentSecrets(id).Get(ctx, c.Tx, c.Project, name, registry.Plain); err != nil && !c.Resumed {
		return nil, err
	}
	if err := AgentSecrets(id).Delete(ctx, c.Tx, c.Project, name); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, s.secretsChanged(ctx, id)
}
