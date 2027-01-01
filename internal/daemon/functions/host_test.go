// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const patience = time.Minute

type gateway struct {
	mu       sync.Mutex
	cond     *sync.Cond
	finished []*linkv1.FinishInboxRunRequest
	reported []*linkv1.ReportInboxEntriesRequest
	finish   func(*linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error)
	report   func(*linkv1.ReportInboxEntriesRequest) error
}

func (g *gateway) FinishInboxRun(_ context.Context, in *linkv1.FinishInboxRunRequest, _ ...grpc.CallOption) (*linkv1.FinishInboxRunResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.cond.Broadcast()
	g.finished = append(g.finished, in)
	if g.finish != nil {
		return g.finish(in)
	}
	res := &linkv1.FinishInboxRunResponse{}
	for _, m := range in.GetMessages() {
		res.Deliveries = append(res.Deliveries, &linkv1.InboxDelivery{SessionId: "ses_" + m.GetSession()})
	}
	return res, nil
}

func (g *gateway) ReportInboxEntries(_ context.Context, in *linkv1.ReportInboxEntriesRequest, _ ...grpc.CallOption) (*linkv1.ReportInboxEntriesResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.cond.Broadcast()
	g.reported = append(g.reported, in)
	if g.report != nil {
		return nil, g.report(in)
	}
	return &linkv1.ReportInboxEntriesResponse{}, nil
}

func (g *gateway) reports() []*linkv1.ReportInboxEntriesRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.reported)
}

func (g *gateway) wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	stop := time.AfterFunc(patience, g.cond.Broadcast)
	defer stop.Stop()
	start := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for !ok() {
		if time.Since(start) > patience {
			t.Fatalf("no %s after %s", what, patience)
		}
		g.cond.Wait()
	}
}

type sandbox struct {
	*Host
	t     *testing.T
	gw    *gateway
	root  string
	clock clock.Clock
	user  *account.User

	history []string
}

func newSandbox(t *testing.T, env ...string) *sandbox {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatal("these tests run inbox functions and need Node 22: ", err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &sandbox{t: t, root: root, gw: &gateway{}, user: account.Current()}
	s.gw.cond = sync.NewCond(&s.gw.mu)
	if err := os.MkdirAll(filepath.Join(root, "home", ".paddock"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.start(env...)
	return s
}

func (s *sandbox) restart(c clock.Clock) {
	s.Close()
	s.clock = c
	s.start()
}

func (s *sandbox) start(env ...string) {
	s.Host = New(Options{
		Gateway: s.gw,
		User:    s.user,
		Home:    filepath.Join(s.root, "home"),
		Dir:     filepath.Join(s.root, "functions"),
		State:   filepath.Join(s.root, "inbox"),
		Clock:   s.clock,
		Env:     append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(s.root, "home")}, env...),
		Secrets: filepath.Join(s.root, "secrets.json"),
		Log:     slog.New(slog.NewTextHandler(testLog{s.t}, nil)),
	})
	s.t.Cleanup(s.Host.Close)
}

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func (s *sandbox) export(commit string, files map[string]string) string {
	s.t.Helper()
	dir := filepath.Join(s.root, "live", commit)
	for p, text := range files {
		file := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			s.t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			s.t.Fatal(err)
		}
	}
	return dir
}

func inboxOf(files map[string]string) map[string]string {
	entries := map[string]string{}
	for p := range files {
		if file, ok := strings.CutPrefix(p, "inbox/"); ok && !strings.Contains(file, "/") {
			entries[strings.TrimSuffix(file, filepath.Ext(file))] = p
		}
	}
	return entries
}

func (s *sandbox) use(commit string, files map[string]string, change ...func(*linkv1.Version)) *linkv1.Version {
	s.t.Helper()
	v := &linkv1.Version{Commit: commit, Definition: &linkv1.Definition{Config: &corev1.Config{}, Inbox: inboxOf(files)}}
	for name := range v.Definition.Inbox {
		v.Inbox = append(v.Inbox, &linkv1.VersionEntry{Name: name, Url: "https://paddock.example/v1/inbox/" + name, Digest: "known", Connected: true})
	}
	for _, f := range change {
		f(v)
	}
	s.Use(v, s.export(commit, files), s.since(commit))
	return v
}

// since is what the history of commit has: it, and all that were used or replaced before it.
func (s *sandbox) since(commit string) func(context.Context, string) bool {
	if !slices.Contains(s.history, commit) {
		s.history = append(s.history, commit)
	}
	history := slices.Clone(s.history)
	return func(_ context.Context, c string) bool { return slices.Contains(history, c) }
}

func post(name string, number int64, body string, headers ...string) *linkv1.InboxEvent {
	ev := &linkv1.InboxEvent{Ref: &linkv1.InboxRunRef{Name: name, Number: number, Run: 1}, Commit: first, ReceivedAt: "2027-01-08T14:00:31.000Z"}
	req := &linkv1.InboxRequest{Method: "POST", Url: "https://paddock.example/v1/inbox/" + name + "/hook?a=1", Body: []byte(body)}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Headers = append(req.Headers, &linkv1.HttpHeader{Name: headers[i], Value: headers[i+1]})
	}
	ev.Input = &linkv1.InboxEvent_Request{Request: req}
	return ev
}

const (
	first  = "63ee660b1f0c3c5fd6a2ad1c42ab7e8d3f9a2b11"
	second = "d1330415b7e09f3b9f3ff0c1d2e4a5b6c7d8e9f0"

	// replaced is live only until the version after it, which comes before the sandbox has taken it into use.
	replaced = "0a91c2d3e4f5061728394a5b6c7d8e9f00112233"
)

func (s *sandbox) run(ev *linkv1.InboxEvent) *linkv1.FinishInboxRunRequest {
	s.t.Helper()
	s.Run(ev)
	res := s.finished(ev.GetRef())
	within(s.t, "end of "+ev.GetRef().String(), func() bool {
		return !s.Busy() || !slices.ContainsFunc(s.Runs(), func(ref *linkv1.InboxRunRef) bool { return keyOf(ref) == keyOf(ev.GetRef()) })
	})
	return res
}

func (s *sandbox) finished(ref *linkv1.InboxRunRef) *linkv1.FinishInboxRunRequest {
	s.t.Helper()
	var out *linkv1.FinishInboxRunRequest
	s.gw.wait(s.t, "result of "+ref.String(), func() bool {
		for _, f := range s.gw.finished {
			if keyOf(f.GetRef()) == keyOf(ref) {
				out = f
			}
		}
		return out != nil
	})
	return out
}

func (s *sandbox) one(code string, ev *linkv1.InboxEvent) *linkv1.FinishInboxRunRequest {
	s.t.Helper()
	s.use(first, map[string]string{"inbox/github.ts": code})
	return s.run(ev)
}

// noted waits until the states that came are written down.
func (s *sandbox) noted() {
	s.mu.Lock()
	written := s.written
	s.mu.Unlock()
	<-written
}

func (s *sandbox) record(name string, number int64) *record {
	s.t.Helper()
	s.noted()
	file := fmt.Sprintf("%06d.json", number)
	b, err := os.ReadFile(filepath.Join(s.root, "home", ".paddock", "status", "inbox", name, file))
	if err != nil {
		s.t.Fatal(err)
	}
	rec := &record{}
	if err := json.Unmarshal(b, rec); err != nil {
		s.t.Fatalf("%s: %v", b, err)
	}
	return rec
}
