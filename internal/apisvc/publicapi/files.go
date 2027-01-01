// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	"github.com/wenfengwang/paddock/internal/platform/sandboxfile"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

const (
	workspace     = "/home/user/workspace"
	maxPathBytes  = 4096
	maxWriteBytes = 100 << 20
)

// parsePath makes a path of the sandbox absolute. A relative one is under the workspace.
func parsePath(field, p string, needed bool) (string, error) {
	if !utf8.ValidString(p) || strings.ContainsRune(p, 0) || len(p) > maxPathBytes {
		return "", apierror.Invalid(field, "a path is UTF-8 without NUL, at most %d bytes", maxPathBytes)
	}
	in := workspace
	rest, absolute := strings.CutPrefix(p, "/")
	if absolute {
		in = "/"
	}
	for _, seg := range strings.Split(rest, "/") {
		if (seg == "" && rest != "") || seg == ".." {
			return "", apierror.Invalid(field, "a path has no empty segment, no .. and no trailing slash")
		}
	}
	abs := path.Join(in, rest)
	if needed && abs == workspace && !absolute {
		return "", apierror.Invalid(field, "a path names a file under the workspace")
	}
	return abs, nil
}

func fileEntry(e *svcv1.FileEntry) *publicv1.FileEntry {
	out := &publicv1.FileEntry{Path: e.GetPath(), Type: e.GetType(), Size: e.GetSize(), Mode: fmt.Sprintf("%04o", e.GetMode()&0o7777),
		ModifiedAt: corejson.FormatTime(time.Unix(e.GetModTime().GetSeconds(), int64(e.GetModTime().GetNanos())))}
	switch out.Type {
	case "file", "directory":
	case "symlink":
		out.Target = proto.String(e.GetTarget())
		if t := e.GetTargetType(); t == "file" || t == "directory" || t == "other" {
			out.TargetType = &t
		}
	default:
		out.Type = "other"
	}
	return out
}

func (s *Service) fileError(ctx context.Context, agentID, what string, err error) error {
	e := s.sandboxError(ctx, agentID, "path", what, err)
	if status.Code(err) == codes.FailedPrecondition && route.AsError(e).Status == http.StatusBadRequest {
		return apierror.Conflict("file_type", "%s", status.Convert(err).Message())
	}
	return e
}

func (s *Service) ListFiles(ctx context.Context, in *publicv1.ListFilesRequest) (*publicv1.FileEntryPage, error) {
	dir, err := parsePath("path", in.GetPath(), false)
	if err != nil {
		return nil, err
	}
	after, err := route.After(in.GetCursor(), paging.Key{})
	if err != nil {
		return nil, err
	}
	depth := int32(1)
	if in.GetRecursive() {
		depth = math.MaxInt32
	}
	list, err := s.Runtime.ListEntries(ctx, &svcv1.ListEntriesRequest{AgentId: in.GetAgentId(), Path: dir, Depth: depth, After: after.K, Limit: in.GetLimit()})
	if err != nil {
		return nil, s.fileError(ctx, in.GetAgentId(), "no directory "+dir, err)
	}
	page := &publicv1.FileEntryPage{Data: []*publicv1.FileEntry{}}
	for _, e := range list.GetEntries() {
		page.Data = append(page.Data, fileEntry(e))
	}
	if n := len(page.Data); list.GetMore() && n > 0 {
		page.NextCursor = paging.Encode(paging.Key{K: list.GetEntries()[n-1].GetPath()})
	}
	return page, nil
}

func (s *Service) ReadFile(ctx context.Context, in *publicv1.ReadFileRequest) (*httpbody.HttpBody, error) {
	file, err := parsePath("path", in.GetPath(), true)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := s.Runtime.ReadFile(ctx, &svcv1.ReadFileRequest{AgentId: in.GetAgentId(), Path: file})
	var first *svcv1.ReadFileChunk
	if err == nil {
		first, err = stream.Recv()
	}
	if err != nil {
		return nil, s.fileError(ctx, in.GetAgentId(), "no file "+file, err)
	}
	return route.Of(ctx).Content("application/octet-stream", first.GetEntry().GetSize(), func(w io.Writer, offset, length int64) error {
		content := io.MultiReader(bytes.NewReader(first.GetData()), route.Chunks(func() ([]byte, error) {
			c, err := stream.Recv()
			return c.GetData(), err
		}))
		if _, err := io.CopyN(io.Discard, content, offset); err != nil {
			return err
		}
		_, err := io.CopyN(w, content, length)
		return err
	})
}

func (s *Service) WriteFile(ctx context.Context, in *publicv1.WriteFileRequest) (*publicv1.FileEntry, error) {
	file, err := parsePath("path", in.GetPath(), true)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	to := &svcv1.WriteFileHeader{AgentId: in.GetAgentId(), Path: file}
	out, err := sandboxfile.Send(ctx, s.Runtime, to, route.Of(ctx).Body(maxWriteBytes), func(err error) error {
		return s.fileError(ctx, in.GetAgentId(), "no directory for "+file, err)
	})
	if err == nil {
		err = out.Close()
	}
	if err != nil {
		return nil, err
	}
	dir := path.Dir(file)
	list, err := s.Runtime.ListEntries(ctx, &svcv1.ListEntriesRequest{AgentId: in.GetAgentId(), Path: dir, Depth: 1})
	if err != nil {
		return nil, s.fileError(ctx, in.GetAgentId(), "no directory "+dir, err)
	}
	for _, e := range list.GetEntries() {
		if path.Base(e.GetPath()) == path.Base(file) {
			return fileEntry(e), nil
		}
	}
	return nil, apierror.NotFound("no file %s after the write", file)
}

func (s *Service) DeleteFile(ctx context.Context, in *publicv1.DeleteFileRequest) (*emptypb.Empty, error) {
	file, err := parsePath("path", in.GetPath(), true)
	if err != nil {
		return nil, err
	}
	if !in.GetRecursive() {
		list, err := s.Runtime.ListEntries(ctx, &svcv1.ListEntriesRequest{AgentId: in.GetAgentId(), Path: file, Depth: 1})
		switch {
		case status.Code(err) == codes.FailedPrecondition:
		case err != nil:
			return nil, s.fileError(ctx, in.GetAgentId(), "no file "+file, err)
		case len(list.GetEntries()) > 0:
			return nil, apierror.Conflict("not_empty", "%s is a directory that is not empty; delete it with recursive=true", file)
		}
	}
	if _, err := s.Runtime.DeletePath(ctx, &svcv1.DeletePathRequest{AgentId: in.GetAgentId(), Path: file}); err != nil {
		return nil, s.fileError(ctx, in.GetAgentId(), "no file "+file, err)
	}
	return &emptypb.Empty{}, nil
}
