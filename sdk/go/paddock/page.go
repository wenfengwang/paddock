// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"fmt"
	"iter"
	"net/url"
)

// ListOptions selects one page of a list. Limit is 50 when zero, at most
// 200; Cursor is the previous page's NextCursor, empty for the first page.
type ListOptions struct {
	Limit  int
	Cursor Cursor
}

func (o ListOptions) query() url.Values {
	q := url.Values{}
	addQuery(q, "limit", max(o.Limit, 0))
	addQuery(q, "cursor", o.Cursor)
	return q
}

func addQuery[T comparable](q url.Values, name string, value T) {
	var zero T
	if value != zero {
		q.Set(name, fmt.Sprint(value))
	}
}

func addEach[T any](q url.Values, name string, values []T) {
	for _, v := range values {
		q.Add(name, fmt.Sprint(v))
	}
}

func all[T any](cursor Cursor, page func(Cursor) ([]T, *Cursor, error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for {
			items, next, err := page(cursor)
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, it := range items {
				if !yield(it, nil) {
					return
				}
			}
			if next == nil || *next == "" {
				return
			}
			cursor = *next
		}
	}
}

// Collect reads every item of a list, every page of it, into one slice. It
// stops at the first error and returns it with no items.
func Collect[T any](seq iter.Seq2[T, error]) ([]T, error) {
	var items []T
	for it, err := range seq {
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, nil
}
