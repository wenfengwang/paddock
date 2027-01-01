// SPDX-License-Identifier: AGPL-3.0-only

package paging

import (
	"encoding/base64"
	"encoding/json"
	"time"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

type TimeID struct {
	T time.Time `json:"t"`
	I string    `json:"i"`
}

type Key struct {
	K string `json:"k"`
}

func Encode(v any) *publicv1.Cursor {
	b, _ := json.Marshal(v)
	return &publicv1.Cursor{Value: base64.RawURLEncoding.EncodeToString(b)}
}

func Trim[T, C any](rows []T, limit int, cursor func(T) C) ([]T, *publicv1.Cursor) {
	if len(rows) <= limit {
		return rows, nil
	}
	rows = rows[:limit]
	return rows, Encode(cursor(rows[limit-1]))
}
