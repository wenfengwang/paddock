// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/genproto/googleapis/api/httpbody"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/definitionapi"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/commits"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func agentCommit(v *directory.Version) *publicv1.AgentCommit {
	out := &publicv1.AgentCommit{Id: v.CommitID, Message: v.Message, CreatedAt: corejson.FormatTime(v.AcceptedAt),
		Author: &corev1.CommitAuthor{Kind: v.Author}, Files: v.Files, Status: v.Status}
	if v.SessionID != "" {
		out.Author.SessionId = &v.SessionID
	}
	return out
}

func (s *Server) ListCommits(ctx context.Context, in *publicv1.ListCommitsRequest) (*publicv1.AgentCommitPage, error) {
	before, err := route.After(in.GetCursor(), number{})
	if err != nil {
		return nil, err
	}
	limit := int(in.GetLimit())
	versions, err := s.Commits.List(ctx, in.GetAgentId(), before.N, limit+1)
	if err != nil {
		return nil, err
	}
	page := &publicv1.AgentCommitPage{}
	versions, page.NextCursor = paging.Trim(versions, limit,
		func(v *directory.Version) number { return number{v.Number} })
	for _, v := range versions {
		page.Data = append(page.Data, agentCommit(v))
	}
	return page, nil
}

func (s *Server) GetCommit(ctx context.Context, in *publicv1.GetCommitRequest) (*publicv1.AgentCommitDetail, error) {
	v, err := s.Commits.Find(ctx, in.GetAgentId(), "commit", in.GetCommit())
	if err != nil {
		return nil, err
	}
	diff, truncated, err := s.Commits.Diff(ctx, in.GetAgentId(), v)
	if err != nil {
		return nil, err
	}
	c := agentCommit(v)
	return &publicv1.AgentCommitDetail{Id: c.Id, Message: c.Message, CreatedAt: c.CreatedAt, Author: c.Author,
		Files: c.Files, Status: c.Status, Diff: diff, DiffTruncated: truncated}, nil
}

func (s *Server) ListDefinitionFiles(ctx context.Context,
	in *publicv1.ListDefinitionFilesRequest) (page *publicv1.DefinitionFilePage, err error) {
	err = s.Commits.ReadLive(ctx, in.GetAgentId(), func(t agentdir.Tree) error {
		page, err = definitionapi.Files(t, in.GetCursor(), in.GetLimit())
		return err
	})
	return page, err
}

func (s *Server) ReadDefinitionFile(ctx context.Context,
	in *publicv1.ReadDefinitionFileRequest) (*httpbody.HttpBody, error) {
	var content []byte
	if err := s.Commits.ReadLive(ctx, in.GetAgentId(), func(t agentdir.Tree) (err error) {
		content, err = definitionapi.File(t, in.GetPath())
		return err
	}); err != nil {
		return nil, err
	}
	return definitionapi.Content(ctx, content)
}

func (s *Server) CreateCommit(ctx context.Context,
	in *publicv1.CreateCommitAgentRequest) (*publicv1.AgentCommit, error) {
	c, b := route.Of(ctx), in.GetBody()
	files := make(map[string][]byte, len(b.GetFiles()))
	for path, content := range b.GetFiles() {
		files[path] = nil
		if content != nil && content.Value != nil {
			files[path] = []byte(content.GetValue())
		}
	}
	var made *directory.Version
	if err := c.Outside(ctx, func() (err error) {
		made, err = s.Commits.Commit(ctx, commits.Commit{AgentID: c.Agent, EventID: c.NewID("evt"),
			Message: b.GetMessage(), Files: files, Revert: b.GetRevert(), Parent: b.GetParent(),
			Requester: control.Requester{Actor: c.Actor}})
		return err
	}); err != nil {
		return nil, err
	}
	return agentCommit(made), nil
}
