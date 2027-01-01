// SPDX-License-Identifier: AGPL-3.0-only

package remedy

func NoProvider(model, harness string) string {
	return "no model provider offers " + model + " to " + harness + ": bind it in models.catalog to a provider in models.providers in the deployment's file and restart it, or add a project model provider with paddock model-providers create"
}
