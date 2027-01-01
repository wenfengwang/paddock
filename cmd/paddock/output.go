// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"iter"
	"strings"
	"text/tabwriter"
	"time"
)

const timeLayout = "2006-01-02 15:04:05 -07:00"

func (a *app) time(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	if a.tz == nil {
		return t.Local().Format(timeLayout)
	}
	return t.In(a.tz).Format(timeLayout)
}

func (a *app) table(header string, rows [][]string) {
	w := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, header)
	for _, r := range rows {
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	_ = w.Flush()
}

func (a *app) fields(kv [][2]string) {
	w := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	for _, f := range kv {
		fmt.Fprintf(w, "%s:\t%s\n", f[0], f[1])
	}
	_ = w.Flush()
}

func (a *app) printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode JSON: %w", err)
	}
	_, err = fmt.Fprintf(a.stdout, "%s\n", b)
	return err
}

func report[T any](c *call, v T, err error, show func(c *call, v T)) error {
	if err != nil {
		return err
	}
	if c.json {
		return c.printJSON(v)
	}
	show(c, v)
	return nil
}

func card[T any](fields func(c *call, v T) [][2]string) func(*call, T) {
	return func(c *call, v T) { c.fields(fields(c, v)) }
}

func list[T any](none, header string, row func(c *call, v T) []string) func(*call, []T) {
	return func(c *call, all []T) {
		if len(all) == 0 {
			fmt.Fprintln(c.stdout, none)
			return
		}
		rows := make([][]string, len(all))
		for i, v := range all {
			rows[i] = row(c, v)
		}
		c.table(header, rows)
	}
}

func follow[T any](c *call, stream iter.Seq2[T, error], line func(v T) string) error {
	for v, err := range stream {
		if err != nil {
			return err
		}
		text := ""
		if c.json {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			text = string(b)
		} else if text = line(v); text == "" {
			continue
		}
		if _, err := fmt.Fprintln(c.stdout, text); err != nil {
			return err
		}
	}
	return nil
}

func collect[T any](seq iter.Seq2[T, error]) ([]T, error) {
	out := []T{}
	for v, err := range seq {
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func each[T any](all []T) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for _, v := range all {
			if !yield(v, nil) {
				return
			}
		}
	}
}

func joined[T any](all []T, text func(v T) string) string {
	parts := make([]string, len(all))
	for i, v := range all {
		parts[i] = text(v)
	}
	return strings.Join(parts, ",")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func orDash(s *string) string {
	if s == nil || *s == "" {
		return "-"
	}
	return *s
}

func optional[T ~string](s T) *T {
	if s == "" {
		return nil
	}
	return &s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
