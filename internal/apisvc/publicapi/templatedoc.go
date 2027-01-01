// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"strings"
	"unicode/utf8"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const (
	maxMessageBytes = 16 << 10
	maxSecretBytes  = 16 << 10
)

func versionMessage(given string) (*string, error) {
	text := strings.TrimSpace(given)
	switch {
	case len(given) > maxMessageBytes:
		return nil, apierror.Invalid("message", "the message is %d bytes, more than %d", len(given), maxMessageBytes)
	case !utf8.ValidString(text) || strings.ContainsRune(text, 0):
		return nil, apierror.Invalid("message", "the message is not UTF-8 text")
	case text == "":
		return nil, nil
	}
	return &text, nil
}

func uploadedVersion(name string, bundle []byte, given string) (*storedVersion, error) {
	message, err := versionMessage(given)
	if err != nil {
		return nil, err
	}
	if len(bundle) > agentdir.MaxArchive {
		return nil, apierror.TooLarge("the bundle is more than %d bytes", agentdir.MaxArchive)
	}
	tree, err := agentdir.Unpack(bundle)
	if err != nil {
		return nil, apierror.Invalid("bundle", "%v", err)
	}
	d, problems, err := agentdir.Read(tree)
	if err != nil {
		return nil, err
	}
	if len(problems) == 0 && d.Name != "" && d.Name != name {
		return nil, apierror.Invalid("name", "the bundle's paddock.yaml names template %s, not %s", d.Name, name)
	}
	more, err := agentdir.CheckTemplate(tree, d)
	if err != nil {
		return nil, err
	}
	if problems = append(problems, more...); len(problems) > 0 {
		return nil, apierror.Invalid("bundle", "%s", strings.Join(problems, "\n"))
	}
	v := &storedVersion{name: name, harness: d.Harness, model: d.Config.GetModel(), smallModel: d.Config.GetSmallModel(),
		message: message, secrets: []*publicv1.TemplateSecret{}, bundle: bundle}
	if d.Description != "" {
		v.description = &d.Description
	}
	for _, s := range d.Secrets {
		secret := &publicv1.TemplateSecret{Name: s.GetName()}
		if s.GetDescription() != "" {
			secret.Description = &s.Description
		}
		v.secrets = append(v.secrets, secret)
	}
	v.digest, err = agentdir.Digest(tree)
	return v, err
}
