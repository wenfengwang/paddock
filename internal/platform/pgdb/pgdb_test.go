// SPDX-License-Identifier: AGPL-3.0-only

package pgdb

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestOpenPoolRejectsBadURL(t *testing.T) {
	if _, err := OpenPool(context.Background(), "postgres://%zz"); err == nil || !strings.Contains(err.Error(), "parse database url") {
		t.Fatalf("OpenPool = %v", err)
	}
}

func TestOpenPoolFailsWithoutServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := OpenPool(ctx, "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=1"); err == nil || !strings.Contains(err.Error(), "ping postgres") {
		t.Fatalf("OpenPool = %v", err)
	}
}

func TestPoolSize(t *testing.T) {
	for url, want := range map[string]int32{
		"postgres://u:p@db:5432/paddock?sslmode=disable":                   defaultMaxConns,
		"postgres://u:p@db:5432/paddock?sslmode=disable&pool_max_conns=40": 40,
		"host=db user=u dbname=paddock pool_max_conns=3":                   3,
	} {
		cfg, err := poolConfig(url)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MaxConns != want {
			t.Errorf("%s: MaxConns %d, want %d", url, cfg.MaxConns, want)
		}
	}
	for url, want := range map[string]time.Duration{
		"postgres://u:p@db:5432/paddock":                             time.Minute,
		"postgres://u:p@db:5432/paddock?pool_max_conn_idle_time=10m": 10 * time.Minute,
	} {
		cfg, err := poolConfig(url)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MaxConnIdleTime != want {
			t.Errorf("%s: MaxConnIdleTime %s, want %s", url, cfg.MaxConnIdleTime, want)
		}
	}
}
