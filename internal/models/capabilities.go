// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"errors"
	"sync"

	"github.com/maximhq/bifrost/core/schemas"

	"github.com/wenfengwang/paddock/internal/modelcatalog"
)

var processCatalog struct {
	once       sync.Once
	deployment modelcatalog.Deployment
}

func bindCatalog(catalog modelcatalog.Deployment) (modelcatalog.Deployment, error) {
	processCatalog.once.Do(func() {
		processCatalog.deployment = catalog
		schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, id string) *schemas.ModelCapabilities {
			return capabilities(catalog, provider, id)
		})
	})
	if !processCatalog.deployment.Equal(catalog) {
		return modelcatalog.Deployment{}, errors.New("models: this process already serves a different model catalog")
	}
	return processCatalog.deployment, nil
}

func capabilities(catalog modelcatalog.Deployment, provider schemas.ModelProvider, id string) *schemas.ModelCapabilities {
	if provider != schemas.Gemini && provider != custom+schemas.Gemini {
		return nil
	}
	m, ok := catalog.Lookup(id)
	if !ok || m.Reasoning == nil && len(m.Efforts) == 0 {
		return nil
	}
	if len(m.Efforts) > 0 {
		m.Reasoning = schemas.Ptr(true)
	}
	caps := &schemas.ModelCapabilities{SupportsReasoning: m.Reasoning, ReasoningEffortLevels: m.Efforts}
	if m.Efforts != nil {
		caps.SupportsReasoningEffort = schemas.Ptr(len(m.Efforts) != 0)
	}
	return caps
}
