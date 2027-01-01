// SPDX-License-Identifier: AGPL-3.0-only

package route

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// Newest is before every row of a list that goes from the newest to the oldest.
var Newest = paging.TimeID{T: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)}

// After is the position that a cursor holds, or first without one.
func After[C any](c *publicv1.Cursor, first C) (C, error) {
	if c == nil {
		return first, nil
	}
	var at C
	in := json.NewDecoder(base64.NewDecoder(base64.RawURLEncoding, strings.NewReader(c.GetValue())))
	in.DisallowUnknownFields()
	if in.Decode(&at) != nil {
		return at, apierror.Invalid("cursor", "the cursor is not one this list gave")
	}
	return at, nil
}

type Querier interface {
	Query(ctx context.Context, query string, args ...any) (pgx.Rows, error)
}

// Page reads a page of a list. The last argument of the query is its limit, and at is the position of a row
// for the cursor.
func Page[T, C any](ctx context.Context, q Querier, limit int32, scan pgx.RowToFunc[T], at func(T) C,
	query string, args ...any) ([]T, *publicv1.Cursor, error) {
	rows, err := q.Query(ctx, query, append(args, limit+1)...)
	if err != nil {
		return nil, nil, err
	}
	all, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return nil, nil, err
	}
	page, next := paging.Trim(all, int(limit), at)
	return page, next, nil
}
