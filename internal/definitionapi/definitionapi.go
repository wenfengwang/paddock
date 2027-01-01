// SPDX-License-Identifier: AGPL-3.0-only

package definitionapi

import (
	"context"
	"io"

	"google.golang.org/genproto/googleapis/api/httpbody"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func Files(t agentdir.Tree, cursor *publicv1.Cursor, limit int32) (*publicv1.DefinitionFilePage, error) {
	after, err := route.After(cursor, paging.Key{})
	if err != nil {
		return nil, err
	}
	files, err := agentdir.Files(t)
	if err != nil {
		return nil, err
	}
	page := &publicv1.DefinitionFilePage{}
	for _, f := range files {
		if f.Path > after.K {
			page.Data = append(page.Data, &publicv1.DefinitionFile{Path: f.Path, Size: f.Size})
		}
	}
	page.Data, page.NextCursor = paging.Trim(page.Data, int(limit),
		func(f *publicv1.DefinitionFile) paging.Key { return paging.Key{K: f.GetPath()} })
	return page, nil
}

func File(t agentdir.Tree, path string) ([]byte, error) {
	content, ok, err := agentdir.Open(t, path)
	if err == nil && !ok {
		err = apierror.NotFound("this version has no file %s", path)
	}
	return content, err
}

func Content(ctx context.Context, file []byte) (*httpbody.HttpBody, error) {
	return route.Of(ctx).Content("application/octet-stream", int64(len(file)), func(w io.Writer, offset, length int64) error {
		_, err := w.Write(file[offset : offset+length])
		return err
	})
}
