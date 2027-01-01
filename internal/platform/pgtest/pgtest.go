// SPDX-License-Identifier: AGPL-3.0-only

package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/platform/pgdb"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
)

const (
	user     = "paddock"
	password = "paddock"
	version  = embeddedpostgres.V17
)

var (
	mu      sync.Mutex
	inMain  bool
	started bool
	srv     *embeddedpostgres.EmbeddedPostgres
	baseURL *url.URL
	admin   *pgxpool.Pool
	dir     string
	logFile *os.File
	failure error
)

func Main(m *testing.M) { os.Exit(Run(m)) }

func Run(m *testing.M) int {
	mu.Lock()
	inMain = true
	mu.Unlock()
	defer stop()
	return m.Run()
}

func stop() {
	mu.Lock()
	defer mu.Unlock()
	if admin != nil {
		admin.Close()
		admin = nil
	}
	if srv != nil {
		if err := srv.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "pgtest: stop postgres: %v\n", err)
		}
		srv = nil
	}
	if logFile != nil {
		logFile.Close()
		logFile = nil
	}
	if dir != "" {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(os.Stderr, "pgtest: clean up postgres: %v\n", err)
		}
		dir = ""
	}
}

func start() error {
	if started {
		return failure
	}
	started = true
	failure = boot()
	return failure
}

func boot() error {
	var err error
	dir, err = os.MkdirTemp("", "pgtest-")
	if err != nil {
		return fmt.Errorf("pgtest: temp dir: %w", err)
	}
	logFile, err = os.Create(filepath.Join(dir, "postgres.log"))
	if err != nil {
		return fmt.Errorf("pgtest: log file: %w", err)
	}
	cache, err := prepareCache(logFile)
	if err != nil {
		return err
	}
	data := filepath.Join(dir, "data")
	if err := copyDir(filepath.Join(cache, "template"), data); err != nil {
		return fmt.Errorf("pgtest: copy the template data directory: %w", err)
	}
	port, release, err := porttest.Lease()
	if err != nil {
		return err
	}
	defer release()
	srv = embeddedpostgres.NewDatabase(config(port, filepath.Join(cache, "binaries"), filepath.Join(dir, "runtime"), data, logFile))
	if err := srv.Start(); err != nil {
		srv = nil
		return fmt.Errorf("pgtest: start embedded postgres (log in %s): %w", logFile.Name(), err)
	}
	baseURL = &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     fmt.Sprintf("127.0.0.1:%d", port),
		Path:     "/postgres",
		RawQuery: "sslmode=disable",
	}
	admin, err = pgdb.OpenPool(context.Background(), baseURL.String())
	if err != nil {
		return fmt.Errorf("pgtest: open admin database: %w", err)
	}
	return nil
}

func config(port int, binaries, runtime, data string, log *os.File) embeddedpostgres.Config {
	return embeddedpostgres.DefaultConfig().
		Version(version).
		Port(uint32(port)).
		Username(user).
		Password(password).
		Database("postgres").
		BinariesPath(binaries).
		RuntimePath(runtime).
		DataPath(data).
		Encoding("UTF8").
		Logger(log).
		StartTimeout(60 * time.Second).
		StartParameters(map[string]string{
			"fsync":              "off",
			"synchronous_commit": "off",
			"full_page_writes":   "off",
			"max_connections":    "500",
			"listen_addresses":   "127.0.0.1",
		})
}

func prepareCache(log *os.File) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("pgtest: cache dir: %w", err)
	}
	cache := filepath.Join(base, "paddock", "pgtest", string(version))
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		return "", fmt.Errorf("pgtest: cache dir: %w", err)
	}
	lock, err := os.OpenFile(cache+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return "", fmt.Errorf("pgtest: cache lock: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return "", fmt.Errorf("pgtest: take cache lock: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if _, err := os.Stat(filepath.Join(cache, "complete")); err == nil {
		return cache, nil
	}
	if err := os.RemoveAll(cache); err != nil {
		return "", fmt.Errorf("pgtest: clear cache: %w", err)
	}
	port, release, err := porttest.Lease()
	if err != nil {
		return "", err
	}
	defer release()
	runtime, err := os.MkdirTemp("", "pgtest-init-")
	if err != nil {
		return "", fmt.Errorf("pgtest: temp dir: %w", err)
	}
	defer os.RemoveAll(runtime)
	tmpl := embeddedpostgres.NewDatabase(config(port, filepath.Join(cache, "binaries"), runtime, filepath.Join(cache, "template"), log))
	if err := tmpl.Start(); err != nil {
		return "", fmt.Errorf("pgtest: initialize the template cluster (log in %s): %w", log.Name(), err)
	}
	if err := tmpl.Stop(); err != nil {
		return "", fmt.Errorf("pgtest: stop the template cluster: %w", err)
	}
	for _, f := range []string{"postmaster.opts", "postmaster.pid"} {
		os.Remove(filepath.Join(cache, "template", f))
	}
	if err := os.WriteFile(filepath.Join(cache, "complete"), nil, 0o644); err != nil {
		return "", fmt.Errorf("pgtest: mark cache complete: %w", err)
	}
	return cache, nil
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

func URL(t testing.TB) string {
	t.Helper()
	mu.Lock()
	if !inMain {
		mu.Unlock()
		t.Fatal("pgtest: the package's TestMain must call pgtest.Main(m)")
	}
	if err := start(); err != nil {
		mu.Unlock()
		t.Fatal(err)
	}
	db := admin
	base := *baseURL
	mu.Unlock()
	b := make([]byte, 8)
	rand.Read(b)
	name := "t_" + hex.EncodeToString(b)
	if _, err := db.Exec(context.Background(), "CREATE DATABASE "+name); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("pgtest: drop database %s: %v", name, err)
		}
	})
	base.Path = "/" + name
	return base.String()
}

func Pool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	pool, err := pgdb.OpenPool(context.Background(), URL(t))
	if err != nil {
		t.Fatalf("pgtest: open: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}
