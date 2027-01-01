// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const Name = "models"

func Start(ctx context.Context, c Config) (*Handler, error) {
	catalog, err := bindCatalog(modelcatalog.FromFile(c.Models))
	if err != nil {
		return nil, err
	}
	return newHandler(ctx, c, catalog)
}

func FileConfig(d host.Deps) Config {
	store := Store{DB: d.Pool, EncryptionKey: d.File.Keys.Encryption.Bytes()}
	return Config{
		Models:      d.File.Models,
		RuntimeKeys: d.File.Keys.RuntimeVerifier(),
		AgentLive:   store.AgentLive,
		AllowModel: func(ctx context.Context, agentID string, details map[string]string) (bool, string, error) {
			ask := &svcv1.AllowUseRequest{Action: string(authz.ModelsUse), AgentId: agentID, Details: details}
			r, err := d.Api.AllowUse(ctx, ask)
			return r.GetAllowed(), r.GetReason(), err
		},
		Projects: store,
		Record:   (&usage.Store{DB: d.Pool, Now: time.Now}).RecordModelCall,
		Log:      d.Log,
	}
}

// Part is the model endpoint in a process, at the paths below prefix.
func Part(prefix string) host.Part {
	return host.Part{Name: Name, Build: func(ctx context.Context, d host.Deps) (host.Service, error) {
		h, err := Start(context.WithoutCancel(ctx), FileConfig(d))
		return part{h, prefix}, err
	}}
}

type part struct {
	*Handler
	prefix string
}

func (p part) Register(s *host.Servers) {
	s.HTTP.Handle(cmp.Or(p.prefix, "/v1")+"/", http.StripPrefix(p.prefix, p.Handler))
}

func (part) Start(context.Context) error { return nil }

func (p part) Stop(context.Context) error {
	p.Close()
	return nil
}

func Serve(ctx context.Context, f *config.File, log *slog.Logger) error {
	return host.Run(ctx, host.Options{File: f, Role: config.RoleModels, Parts: []host.Part{Part("")}, Log: log,
		HTTP: f.Models.Listen, Shutdown: time.Duration(f.Models.ShutdownSeconds) * time.Second, Finish: "model"})
}
