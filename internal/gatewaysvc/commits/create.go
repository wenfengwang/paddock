// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/configapi"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

var (
	byPaddock = &corev1.Actor{Kind: "system"}
	bareFiles = agentdir.Map(map[string][]byte{"AGENTS.md": {}, agentdir.FileName: []byte("instructions: AGENTS.md\n")})
)

const bareMessage = "An agent without a template"

func (s *Service) CreateAgent(ctx context.Context, r *svcv1.CreateAgentRequest) (*svcv1.CreateAgentResponse, error) {
	create := control.CreateAgent{
		AgentID: r.GetAgentId(), ProjectID: r.GetProjectId(), EventID: r.GetEventId(), Metadata: r.GetMetadata(),
		Requester: control.Requester{Actor: r.GetRequester().GetActor()}, IdleSleep: r.IdleSleepSeconds,
	}
	if err := control.CheckCreateAgent(create); err != nil {
		return nil, err
	}
	changes, err := configapi.Create(r.GetConfig())
	if err != nil {
		return nil, err
	}
	if seq, err := s.opts.Control.CreatedBy(ctx, create.AgentID, create.EventID); err != nil || seq > 0 {
		return &svcv1.CreateAgentResponse{Seq: seq}, err
	}
	first, err := s.firstCommit(ctx, create.AgentID, r.GetRelease())
	if err != nil {
		return nil, err
	}
	release := r.GetRelease()
	type step struct {
		in incoming
		c  *candidate
	}
	var steps []step
	if err := s.opts.Directory.Do(ctx, create.AgentID, func(repo *directory.Repo) error {
		nothing := &directory.Version{Definition: &linkv1.Definition{Config: &corev1.Config{}}}
		in := incoming{agentID: create.AgentID, author: directory.ByPaddock, actor: byPaddock, eventID: ids.New("evt"), make: first, asked: true}
		c, err := s.examine(ctx, repo, in, nothing)
		if err != nil {
			return err
		}
		if release != nil {
			create.TemplateVersion, c.TemplateVersion = &release.Version, release.GetVersion()
			for _, p := range c.Packs {
				if p != nil {
					p.Templates = map[int64]string{release.GetVersion(): c.CommitID}
				}
			}
		}
		steps = []step{{in, c}}
		if len(changes) == 0 {
			return nil
		}
		in = incoming{
			agentID: create.AgentID, author: directory.ByDeveloper, actor: create.Requester.Actor,
			eventID: ids.New("evt"), asked: true, sameEntries: true,
			make: s.commitOn(c.CommitID, directory.ByDeveloper, func(ctx context.Context, repo *directory.Repo) (string, string, error) {
				return editConfig(ctx, repo, c.CommitID, "config.", changes)
			}),
		}
		config, err := s.examine(ctx, repo, in, c.Version)
		if errors.Is(err, errSame) {
			return nil
		}
		steps = append(steps, step{in, config})
		return err
	}); err != nil {
		return nil, asRefused(err)
	}
	create.Commit = func(tx *eventstore.Tx) error {
		if err := directory.Create(ctx, tx, create.AgentID, release.GetName(), r.SelfEdit == nil || r.GetSelfEdit()); err != nil {
			return err
		}
		for _, st := range steps {
			if err := s.write(ctx, tx, st.in, st.c); err != nil {
				return err
			}
		}
		return nil
	}
	seq, err := s.opts.Control.CreateAgent(ctx, create)
	if err != nil {
		return nil, err
	}
	if len(steps[0].c.Definition.Inbox) > 0 {
		s.opts.Lifecycle.Wake(ctx, create.AgentID, "inbox", "")
	}
	return &svcv1.CreateAgentResponse{Seq: seq}, nil
}

type maker func(ctx context.Context, r *directory.Repo) (*directory.Commit, error)

func (s *Service) firstCommit(ctx context.Context, agentID string, release *svcv1.TemplateRelease) (maker, error) {
	if release == nil {
		return func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
			tree, err := r.Import(ctx, bareFiles)
			if err != nil {
				return nil, err
			}
			return r.Create(ctx, directory.Draft{Tree: tree, Message: bareMessage, Author: directory.ByPaddock, At: s.now()})
		}, nil
	}
	t, err := s.template(ctx, agentID, release)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) { return r.Template(ctx, *t) }, nil
}

func (s *Service) template(ctx context.Context, agentID string, r *svcv1.TemplateRelease) (*directory.Template, error) {
	at, err := corejson.ParseTime(r.GetCreatedAt())
	if err != nil {
		return nil, apierror.Invalid("release.created_at", "%s", err.Error())
	}
	stream, err := s.opts.Api.GetTemplateBundle(ctx, &svcv1.GetTemplateBundleRequest{AgentId: agentID, Digest: r.GetDigest()})
	if err != nil {
		return nil, fmt.Errorf("commits: read %s, version %d: %w", r.GetName(), r.GetVersion(), err)
	}
	var bundle bytes.Buffer
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("commits: read %s, version %d: %w", r.GetName(), r.GetVersion(), err)
		}
		bundle.Write(chunk.GetData())
	}
	files, err := agentdir.Unpack(bundle.Bytes())
	if err != nil {
		return nil, apierror.Invalid("release", "%s, version %d: %v", r.GetName(), r.GetVersion(), err)
	}
	return &directory.Template{Name: r.GetName(), Version: r.GetVersion(), Message: r.GetMessage(), At: at, Files: files}, nil
}

func (s *Service) commitOn(parent, author string, edit func(ctx context.Context, r *directory.Repo) (tree, message string, err error)) maker {
	return func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		tree, message, err := edit(ctx, r)
		if err != nil {
			return nil, err
		}
		on, err := r.Commit(ctx, parent)
		if err != nil {
			return nil, err
		}
		if tree == on.Tree {
			return nil, errSame
		}
		return r.Create(ctx, directory.Draft{Tree: tree, Parent: on.ID, Message: message, Author: author, At: s.now()})
	}
}

func (s *Service) commitOnLive(author string, edit func(ctx context.Context, r *directory.Repo) (tree, message string, err error)) maker {
	return func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		return s.commitOn(r.State.LiveCommit, author, edit)(ctx, r)
	}
}

func editConfig(ctx context.Context, r *directory.Repo, on, at string,
	changes map[string]json.RawMessage) (tree, message string, err error) {
	t, err := r.Tree(ctx, on)
	if err != nil {
		return "", "", err
	}
	d, _, err := agentdir.Read(t)
	if err != nil {
		return "", "", err
	}
	files, err := agentdir.Edit(t, d, changes)
	var bad *agentdir.InvalidChange
	switch {
	case errors.Is(err, agentdir.ErrNoEntry):
		return "", "", apierror.NotFound("%v", err)
	case errors.As(err, &bad):
		return "", "", apierror.Invalid(at+bad.Path, "%s", bad.Message)
	case err != nil:
		return "", "", err
	case len(files) == 0:
		return "", "", errSame
	}
	tree, err = r.Edit(ctx, on, files)
	return tree, "Change " + strings.Join(yamlNames(slices.Sorted(maps.Keys(changes))), ", "), err
}
