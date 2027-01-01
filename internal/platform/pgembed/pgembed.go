// SPDX-License-Identifier: AGPL-3.0-only

package pgembed

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/xi2/xz"

	"github.com/wenfengwang/paddock/internal/proctree"
)

const (
	User         = "paddock"
	Database     = "paddock"
	DefaultPort  = 15432
	startTimeout = 60 * time.Second
	StopTimeout  = 30 * time.Second
)

type Archive struct {
	URL    string
	SHA256 string
}

type Release struct {
	Version  string
	Archives map[string]Archive
}

const zonky = "https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-"

var Pinned = Release{
	Version: "17.6",
	Archives: map[string]Archive{
		"darwin/arm64": {zonky + "darwin-arm64v8/17.6.0/embedded-postgres-binaries-darwin-arm64v8-17.6.0.jar",
			"e87ee36767dee4f00f829d7a52e4a216e2fdebe5934c5683730940aabe570721"},
		"darwin/amd64": {zonky + "darwin-amd64/17.6.0/embedded-postgres-binaries-darwin-amd64-17.6.0.jar",
			"f1d6d39896ca48e65d6dbcb492d809df0d4952c65299de8af6e08d2208eae3e0"},
		"linux/amd64": {zonky + "linux-amd64/17.6.0/embedded-postgres-binaries-linux-amd64-17.6.0.jar",
			"23da5a044b4fb7a5a081a45008c95749c873305328d73f86aefd56922ce1d29d"},
		"linux/arm64": {zonky + "linux-arm64v8/17.6.0/embedded-postgres-binaries-linux-arm64v8-17.6.0.jar",
			"84427ea54a5238247924ef3b0f940e7d027e58760f19d7325242e50d22fa014a"},
	},
}

type Server struct {
	Dir      string
	Release  Release
	Port     int
	Password string
	LogPath  string
}

func (s *Server) bin(name string) string {
	return filepath.Join(s.Dir, s.Release.Version, "bin", name)
}

func (s *Server) DataDir() string { return filepath.Join(s.Dir, "data") }

func (s *Server) Addr() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port)) }

func (s *Server) URL() string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(User, s.Password), Host: s.Addr(), Path: "/" + Database, RawQuery: "sslmode=disable"}
	return u.String()
}

// Install puts the release's programs and an empty database in place, as far as they are not there.
func (s *Server) Install(ctx context.Context) error {
	if err := s.unpack(ctx); err != nil {
		return err
	}
	return s.init(ctx)
}

func (s *Server) unpack(ctx context.Context) error {
	if _, err := os.Stat(s.bin("postgres")); err == nil {
		return nil
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	a, ok := s.Release.Archives[platform]
	if !ok {
		return fmt.Errorf("no PostgreSQL %s build is pinned for %s", s.Release.Version, platform)
	}
	archive, err := download(ctx, a.URL)
	if err != nil {
		return fmt.Errorf("download PostgreSQL from %s: %w", a.URL, err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(archive)); got != a.SHA256 {
		return fmt.Errorf("the PostgreSQL archive from %s has SHA-256 %s, want %s", a.URL, got, a.SHA256)
	}
	staging := filepath.Join(s.Dir, ".install")
	defer os.RemoveAll(staging)
	err = errors.Join(os.RemoveAll(staging), os.MkdirAll(staging, 0o755))
	if err == nil {
		err = extract(ctx, archive, staging)
	}
	if err == nil {
		err = os.Rename(staging, filepath.Join(s.Dir, s.Release.Version))
	}
	if err != nil {
		return fmt.Errorf("install PostgreSQL: %w", err)
	}
	return nil
}

var downloadPauses = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second}

func download(ctx context.Context, src string) ([]byte, error) {
	for try := 0; ; try++ {
		data, again, err := fetch(ctx, src)
		if err == nil || !again || try == len(downloadPauses) {
			return data, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), err)
		case <-time.After(downloadPauses[try]):
		}
	}
}

func fetch(ctx context.Context, src string) (data []byte, again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500, fmt.Errorf("status %s", resp.Status)
	}
	data, err = io.ReadAll(resp.Body)
	return data, err != nil && ctx.Err() == nil, err
}

func extract(ctx context.Context, archive []byte, dir string) error {
	jar, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return fmt.Errorf("open the archive: %w", err)
	}
	names, _ := fs.Glob(jar, "*.txz")
	if len(names) == 0 {
		return errors.New("the archive holds no .txz")
	}
	packed, err := jar.Open(names[0])
	if err != nil {
		return fmt.Errorf("open %s: %w", names[0], err)
	}
	defer packed.Close()
	files, err := xz.NewReader(packed, 0)
	if err != nil {
		return fmt.Errorf("decompress %s: %w", names[0], err)
	}
	tar := exec.CommandContext(ctx, "tar", "-x", "-f", "-", "-C", dir)
	tar.Stdin = files
	if out, err := tar.CombinedOutput(); err != nil {
		return fmt.Errorf("unpack %s: %w: %s", names[0], err, out)
	}
	return nil
}

// run runs a program of the release, which writes what it says into the log.
func (s *Server) run(cmd *exec.Cmd) error {
	if err := os.MkdirAll(filepath.Dir(s.LogPath), 0o755); err != nil {
		return fmt.Errorf("create the PostgreSQL log directory: %w", err)
	}
	log, err := os.OpenFile(s.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open the PostgreSQL log: %w", err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s (log in %s): %w", filepath.Base(cmd.Path), s.LogPath, err)
	}
	return nil
}

func (s *Server) init(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(s.DataDir(), "PG_VERSION")); err == nil {
		return nil
	}
	staging := s.DataDir() + ".init"
	initdb := exec.CommandContext(ctx, s.bin("initdb"), "-D", staging, "-U", User, "--pwfile=/dev/stdin", "-A", "scram-sha-256", "-E", "UTF8", "--locale=C")
	initdb.Stdin = strings.NewReader(s.Password + "\n")
	create := exec.CommandContext(ctx, s.bin("postgres"), "--single", "-D", staging, "-c", "exit_on_error=on", "postgres")
	create.Stdin = strings.NewReader("CREATE DATABASE " + Database + " ENCODING 'UTF8'\n")
	err := os.RemoveAll(staging)
	if err == nil {
		err = s.run(initdb)
	}
	if err == nil {
		err = s.run(create)
	}
	if err == nil {
		err = os.Rename(staging, s.DataDir())
	}
	if err != nil {
		return fmt.Errorf("initialize PostgreSQL: %w", err)
	}
	return nil
}

func (s *Server) lockFile() string { return filepath.Join(s.Dir, "postgres.lock") }

// Running says whether a process of a PostgreSQL that Start started is left: each of them holds the lock file.
func (s *Server) Running() bool {
	_, held := proctree.Holder(s.lockFile())
	return held
}

// lock waits until no such process is left.
func (s *Server) lock() (*os.File, error) {
	f, err := os.OpenFile(s.lockFile(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (s *Server) Start() error {
	_ = s.Stop()
	lock, err := s.lock()
	if err != nil {
		return fmt.Errorf("start postgres: %w", err)
	}
	defer lock.Close()
	if err := os.Remove(filepath.Join(s.DataDir(), "postmaster.pid")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("start postgres: %w", err)
	}
	start := s.ctl("start", startTimeout, "-l", s.LogPath,
		"-o", fmt.Sprintf("-p %d -c listen_addresses=127.0.0.1 -c unix_socket_directories= -c max_connections=200", s.Port))
	start.ExtraFiles = []*os.File{lock}
	if err := s.run(start); err != nil {
		lock.Close()
		_ = s.Stop()
		return fmt.Errorf("start postgres: %w", err)
	}
	return nil
}

func (s *Server) Stop() error {
	if !s.Running() {
		return nil
	}
	err := s.run(s.ctl("stop", StopTimeout, "-m", "fast"))
	if err != nil {
		_ = s.run(s.ctl("stop", StopTimeout, "-m", "immediate"))
		err = fmt.Errorf("postgres did not stop within %s and was killed", StopTimeout)
	}
	if lock, lerr := s.lock(); lerr == nil {
		lock.Close()
	}
	return err
}

func (s *Server) ctl(action string, limit time.Duration, args ...string) *exec.Cmd {
	cmd := exec.Command(s.bin("pg_ctl"), append([]string{action, "-w", "-t", fmt.Sprint(limit.Seconds()), "-D", s.DataDir()}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}
