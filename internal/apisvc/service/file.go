// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/host"
)

// Part is the api in a process. plugin decides who may do what. ready runs once, when the api's tables are there and
// before it serves.
func Part(plugin authz.Plugin, ready func(ctx context.Context, pool *pgxpool.Pool) error) host.Part {
	return host.Part{Name: Name, Build: func(ctx context.Context, d host.Deps) (host.Service, error) {
		f := d.File
		s, err := New(ctx, Options{DB: d.Pool, Gateway: d.Gateway, Runtime: d.Runtime, Log: d.Log,
			TokenKeys: f.Keys.Token.Keys(), SecretKey: f.Keys.Encryption.Bytes(),
			Plugin: plugin, DeploymentModels: modelcatalog.FromFile(f.Models)})
		if err != nil {
			return nil, err
		}
		return s, ready(ctx, d.Pool)
	}}
}
