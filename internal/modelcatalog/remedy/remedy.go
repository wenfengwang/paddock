// SPDX-License-Identifier: AGPL-3.0-only

package remedy

func NoProvider(model string) string {
	return "no model provider offers " + model + ": bind it in models.catalog to a provider in models.providers in the deployment's file and restart it, or add a project model provider with paddock model-providers create"
}
