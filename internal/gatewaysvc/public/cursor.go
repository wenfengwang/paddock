// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"strings"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

// place is what a Cursor (view.proto) holds, a stable core contract: where in an agent's log a list or a watch goes on, and
// of which one it is, so that no other takes it. Clients give it back as it is. Only a Position compares.
type place struct {
	Of string `json:"of"`
	At int64  `json:"at"`
}

func Cursor(at int64, of ...string) *publicv1.Cursor {
	return paging.Encode(place{strings.Join(of, " "), at})
}

// goesOn is where a cursor goes on, or first without one.
func goesOn(c *publicv1.Cursor, first int64, of ...string) (int64, error) {
	want := strings.Join(of, " ")
	p, err := route.After(c, place{want, first})
	if err == nil && p.Of != want {
		err = notOfThisList()
	}
	return p.At, err
}

func notOfThisList() error { return apierror.Invalid("cursor", "not a cursor of this list") }

// resume is where a watch goes on, or first without a cursor.
func resume(since *publicv1.Cursor, first, head int64, of ...string) (int64, error) {
	at, err := goesOn(since, first, of...)
	if err != nil || at > head {
		return 0, apierror.Invalid("since", "not a cursor of this watch")
	}
	return at, nil
}
