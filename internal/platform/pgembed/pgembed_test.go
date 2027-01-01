// SPDX-License-Identifier: AGPL-3.0-only

package pgembed

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/pgdb"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func cachedArchive(t *testing.T) string {
	t.Helper()
	pgtest.URL(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	arch := map[string]string{"arm64": "arm64v8", "amd64": "amd64"}[runtime.GOARCH]
	matches, _ := filepath.Glob(filepath.Join(home, ".embedded-postgres-go", "embedded-postgres-binaries-"+runtime.GOOS+"-"+arch+"-*.txz"))
	if len(matches) == 0 {
		t.Skip("no cached PostgreSQL binaries")
	}
	txz := matches[0]
	jar := filepath.Join(t.TempDir(), "postgres.jar")
	out, err := os.Create(jar)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(out)
	w, err := zw.Create("postgres-" + runtime.GOOS + ".txz")
	if err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(txz)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if _, err := io.Copy(w, in); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	out.Close()
	return jar
}

func TestPinnedReleaseCoversEveryPlatform(t *testing.T) {
	for _, p := range []string{"darwin/arm64", "darwin/amd64", "linux/amd64", "linux/arm64"} {
		a, ok := Pinned.Archives[p]
		if !ok || !strings.HasPrefix(a.URL, "https://") || len(a.SHA256) != 64 || !strings.Contains(a.URL, Pinned.Version) {
			t.Errorf("%s: %+v", p, a)
		}
	}
}

func TestDownloadTriesAgainOnlyWhenItCanHelp(t *testing.T) {
	pauses := downloadPauses
	downloadPauses = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { downloadPauses = pauses })
	for _, c := range []struct {
		answers []int
		calls   int
		want    string
	}{
		{[]int{429, 503, 200}, 3, ""},
		{[]int{429, 429, 429, 200}, 3, "429"},
		{[]int{404, 200}, 1, "404"},
	} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.answers[calls])
			calls++
		}))
		_, err := download(context.Background(), srv.URL)
		srv.Close()
		if calls != c.calls || (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %d calls, %v", c.answers, calls, err)
		}
	}
}

func TestEmbeddedPostgres(t *testing.T) {
	jar, err := os.ReadFile(cachedArchive(t))
	if err != nil {
		t.Fatal(err)
	}
	maven := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(jar) }))
	t.Cleanup(maven.Close)
	platform := runtime.GOOS + "/" + runtime.GOARCH
	home := t.TempDir()
	newServer := func(sum string, port int) *Server {
		s := &Server{
			Dir:      filepath.Join(home, "postgres"),
			Release:  Release{Version: "test", Archives: map[string]Archive{platform: {URL: maven.URL, SHA256: sum}}},
			Port:     port,
			Password: "secret pass/word",
			LogPath:  filepath.Join(home, "logs", "postgres.log"),
		}
		t.Cleanup(func() {
			if err := s.Stop(); err != nil {
				t.Errorf("stop postgres: %v", err)
			}
		})
		return s
	}
	postmaster := func(s *Server) int {
		b, err := os.ReadFile(filepath.Join(s.DataDir(), "postmaster.pid"))
		if err != nil {
			t.Fatal(err)
		}
		line, _, _ := strings.Cut(string(b), "\n")
		pid, err := strconv.Atoi(line)
		if err != nil {
			t.Fatal(err)
		}
		return pid
	}
	ctx := context.Background()

	bad := newServer(strings.Repeat("0", 64), 0)
	if err := bad.Install(ctx); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("Install with a wrong digest = %v", err)
	}
	if _, err := os.Stat(bad.bin("postgres")); err == nil {
		t.Fatal("an archive with a wrong digest was installed")
	}

	port := porttest.Port(t)
	s := newServer(fmt.Sprintf("%x", sha256.Sum256(jar)), port)
	if err := os.MkdirAll(filepath.Join(s.DataDir()+".init", "half"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Install(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	db, err := pgdb.OpenPool(ctx, s.URL())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "CREATE TABLE kept (id int)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	if s.Running() {
		t.Fatal("running after Stop")
	}

	stranger := exec.Command("sleep", "60")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- stranger.Wait() }()
	t.Cleanup(func() { stranger.Process.Kill() })
	stale := fmt.Sprintf("%d\n%s\n1\n%d\n", stranger.Process.Pid, s.DataDir(), port)
	if err := os.WriteFile(filepath.Join(s.DataDir(), "postmaster.pid"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	again := newServer("never read", port)
	if err := again.Install(ctx); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if err := again.Start(); err != nil {
		t.Fatalf("start with the number of another process in postmaster.pid: %v", err)
	}
	select {
	case err := <-ended:
		t.Fatalf("the process whose number postmaster.pid held ended: %v", err)
	default:
	}
	db, err = pgdb.OpenPool(ctx, again.URL())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "SELECT * FROM kept"); err != nil {
		t.Fatalf("the data did not survive a restart: %v", err)
	}
	db.Close()

	leftover := postmaster(again)
	next := newServer("never read", port)
	if err := next.Start(); err != nil {
		t.Fatalf("start over a leftover postmaster: %v", err)
	}
	if err := syscall.Kill(leftover, 0); err != syscall.ESRCH {
		t.Fatalf("the leftover postmaster still runs: %v", err)
	}
	if !next.Running() {
		t.Fatal("not running")
	}
	if err := syscall.Kill(postmaster(next), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := next.Start(); err != nil {
		t.Fatalf("start after a postmaster was killed: %v", err)
	}
	if err := next.Stop(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, "logs", "postgres.log")); len(b) == 0 {
		t.Fatal("no PostgreSQL log")
	}
}
