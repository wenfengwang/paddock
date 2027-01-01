// SPDX-License-Identifier: AGPL-3.0-only

package sandboxproviders

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/apisvc/things"
	"github.com/wenfengwang/paddock/internal/platform/secretbox"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// Providers has a project's sandbox providers by id. The configuration, which holds secrets, is not in the
// message but sealed beside it.
var Providers = things.Kind[*publicv1.SandboxProvider]{Name: "sandbox provider"}

func Seal(key []byte, project, id, config string) ([]byte, error) {
	return secretbox.Seal(key, secretbox.SandboxProviderContext(project, id), config)
}

func Open(key []byte, project, id string, sealed []byte) (string, error) {
	config, err := secretbox.Open(key, secretbox.SandboxProviderContext(project, id), sealed)
	if err != nil {
		return "", fmt.Errorf("open the configuration of sandbox provider %s: %w", id, err)
	}
	return config, nil
}

// Share reads the kind and the configuration of a provider, or nothing when there is none. It waits for
// whoever is changing them.
func Share(ctx context.Context, q registry.Querier, key []byte, id string) (kind, config string, err error) {
	var project string
	var sealed []byte
	err = q.QueryRow(ctx, `SELECT project_id, doc->>'kind', sealed FROM api_things WHERE kind = $1 AND id = $2 FOR SHARE`, Providers.Name, id).Scan(&project, &kind, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read sandbox provider %s: %w", id, err)
	}
	config, err = Open(key, project, id, sealed)
	return kind, config, err
}
