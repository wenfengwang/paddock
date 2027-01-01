// SPDX-License-Identifier: AGPL-3.0-only

// Package rows keeps Go structs as the rows of a table. Every field is a column, named like the field in lower case with
// underscores: NextRunAt is next_run_at. A field that is a struct, a map or a message is jsonb, a message in the form of
// corejson.
package rows

import (
	"context"
	"database/sql/driver"
	"fmt"
	"reflect"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
)

type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Table is a table whose rows are Ts. Its first Key columns are its primary key.
type Table[T any] struct {
	Name string
	Key  int
	// Touch says what else a write does to a row that is there already, for columns that are no fields.
	Touch string
	// Sums says that every column after the key is a number, and that a write adds to the row that is there already.
	Sums bool
}

func (t Table[T]) columns() []string {
	of := reflect.TypeFor[T]()
	out := make([]string, of.NumField())
	for i := range out {
		name := of.Field(i).Name
		var b strings.Builder
		for j, r := range name {
			if j > 0 && unicode.IsUpper(r) && !unicode.IsUpper(rune(name[j-1])) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		}
		out[i] = b.String()
	}
	return out
}

// Read returns the rows that rest selects, which is what follows WHERE.
func (t Table[T]) Read(ctx context.Context, q Querier, rest string, args ...any) ([]*T, error) {
	found, err := q.Query(ctx, "SELECT "+strings.Join(t.columns(), ", ")+" FROM "+t.Name+" WHERE "+rest, args...)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", t.Name, err)
	}
	list, err := pgx.CollectRows(found, func(row pgx.CollectableRow) (*T, error) {
		read := new(T)
		return read, row.Scan(fields(read, func(f reflect.Value) any { return f.Addr().Interface() })...)
	})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", t.Name, err)
	}
	return list, nil
}

// Write adds to a batch what stores the rows, each in the place of the one that has its key.
func (t Table[T]) Write(batch *pgx.Batch, list ...*T) {
	columns := t.columns()
	places, sets := make([]string, len(columns)), []string{}
	for i, c := range columns {
		places[i] = fmt.Sprintf("$%d", i+1)
		if i >= t.Key {
			set := c + " = excluded." + c
			if t.Sums {
				set += " + " + t.Name + "." + c
			}
			sets = append(sets, set)
		}
	}
	if t.Touch != "" {
		sets = append(sets, t.Touch)
	}
	sql := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)\nON CONFLICT (%s) DO UPDATE SET %s", t.Name,
		strings.Join(columns, ", "), strings.Join(places, ", "), strings.Join(columns[:t.Key], ", "), strings.Join(sets, ", "))
	for _, row := range list {
		batch.Queue(sql, fields(row, reflect.Value.Interface)...).Fn = func(r pgx.BatchResults) error {
			if _, err := r.Exec(); err != nil {
				return fmt.Errorf("write %s: %w", t.Name, err)
			}
			return nil
		}
	}
}

func fields(row any, as func(reflect.Value) any) []any {
	of := reflect.ValueOf(row).Elem()
	out := make([]any, of.NumField())
	for i := range out {
		if _, ok := of.Field(i).Interface().(proto.Message); ok {
			out[i] = &message{of.Field(i)}
		} else {
			out[i] = as(of.Field(i))
		}
	}
	return out
}

type message struct{ field reflect.Value }

func (m *message) Value() (driver.Value, error) {
	if m.field.IsNil() {
		return nil, nil
	}
	return corejson.Column{Message: m.field.Interface().(proto.Message)}.Value()
}

func (m *message) ScanBytes(raw []byte) error {
	if raw == nil {
		return nil
	}
	m.field.Set(reflect.New(m.field.Type().Elem()))
	return corejson.Column{Message: m.field.Interface().(proto.Message)}.ScanBytes(raw)
}

type key [4]any

func (t Table[T]) key(row *T) (k key) {
	for i := range t.Key {
		k[i] = reflect.ValueOf(row).Elem().Field(i).Interface()
	}
	return k
}

// Set holds the rows that a transaction reads to change them, and knows those that it did change. What a field points to
// counts as changed when the field points to something else, so it is replaced and never changed in place.
type Set[T comparable] struct {
	Table[T]
	held map[key]*T
	was  map[*T]T
	// order is the order in which rows came in, so that they are always written in the same one.
	order []*T
}

func NewSet[T comparable](t Table[T]) *Set[T] {
	return &Set[T]{Table: t, held: map[key]*T{}, was: map[*T]T{}}
}

// Read returns the rows that rest selects. A row that the set holds already comes as it is in the set.
func (s *Set[T]) Read(ctx context.Context, q Querier, rest string, args ...any) ([]*T, error) {
	list, err := s.Table.Read(ctx, q, rest, args...)
	for i, row := range list {
		if held := s.held[s.key(row)]; held != nil {
			list[i] = held
			continue
		}
		s.Add(row)
		s.was[row] = *row
	}
	return list, err
}

// Add puts a new row into the set.
func (s *Set[T]) Add(row *T) {
	s.held[s.key(row)] = row
	s.order = append(s.order, row)
}

// Changed returns the rows that are new or differ from what was read.
func (s *Set[T]) Changed() []*T {
	var out []*T
	for _, row := range s.order {
		if was, read := s.was[row]; !read || was != *row {
			out = append(out, row)
		}
	}
	return out
}
