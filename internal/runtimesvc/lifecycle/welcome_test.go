// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

// watched is a provider that says what a start is about to ask of it. An error of at is the answer then. The check of
// paddockd runs beside the upload: here the upload waits until it was asked for.
type watched struct {
	sandbox.Provider
	at      func(call string) error
	checked chan struct{}
}

func (p watched) Reboot(ctx context.Context, id string) error {
	if err := p.at("Reboot"); err != nil {
		return err
	}
	return p.Provider.Reboot(ctx, id)
}

func (p watched) Resume(ctx context.Context, id string) (sandbox.Resumed, error) {
	if err := p.at("Resume"); err != nil {
		return sandbox.Resumed{}, err
	}
	return p.Provider.Resume(ctx, id)
}

func (p watched) Check(ctx context.Context, id string) error {
	err := p.at("Check")
	p.checked <- struct{}{}
	if err != nil {
		return err
	}
	return p.Provider.Check(ctx, id)
}

func (p watched) Inject(ctx context.Context, id string, s sandbox.Secrets) (sandbox.Secrets, error) {
	<-p.checked
	if err := p.at("Inject"); err != nil {
		return s, err
	}
	return p.Provider.Inject(ctx, id, s)
}

func (p watched) Upload(ctx context.Context, id string, data []byte) (string, error) {
	if err := p.at("Upload"); err != nil {
		return "", err
	}
	return p.Provider.Upload(ctx, id, data)
}

func (p watched) RunRoot(ctx context.Context, id, script string) (sandbox.RunResult, error) {
	if err := p.at("RunRoot"); err != nil {
		return sandbox.RunResult{}, err
	}
	return p.Provider.RunRoot(ctx, id, script)
}

func (p watched) Pause(ctx context.Context, id string) error {
	if err := p.at("Pause"); err != nil {
		return err
	}
	return p.Provider.Pause(ctx, id)
}

// The gateway answers a Hello with the welcome. A daemon that is resumed gets none, and with it no work, until the files and
// the secrets of the run before have been replaced.
func TestNoWelcomeBeforeTheFilesOfTheRun(t *testing.T) {
	const failed = ", Resume refused, Check refused, Inject refused, Upload refused"
	const start = failed + ", RunRoot refused, then answered"
	asleep := all((*world).wake, (*world).sleep)
	paused := func(w *world) error {
		w.kit.e2b.Expire(w.boxes(w.agent)[0].ID)
		w.advance(10 * time.Minute)
		return nil
	}
	fails := func(*world) error { return errDown }
	for _, c := range []struct {
		name        string
		before, ask func(w *world) error
		trouble     func(w *world) error // once, at the first Upload
		want        string
	}{
		{"a first start", nothing, (*world).wake, nil, "Open answered" + start},
		{"a wake", asleep, (*world).wake, nil, "Open answered" + start},
		{"an awake agent whose sandbox the provider paused", (*world).wake, paused, nil, "Open answered" + start},
		{"one whose start fails at first", (*world).wake, paused, fails, "Open answered" + failed + ", Open refused" + start},
		{"a reboot", (*world).wake, (*world).reboot, nil, "Open answered, Reboot refused" + start},
		{"a wake that fails at first", asleep, (*world).wake, fails,
			"Open answered" + failed + ", Open refused, Pause refused, Open refused" + start},
		{"a wake whose process ends", asleep, (*world).wake, func(w *world) error {
			w.kill()
			return errCut
		}, "Open answered" + failed + ", Open refused" + start},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, newDatabase(t))
			w.close()
			var got []string
			var trouble func(w *world) error
			at := func(call string) error {
				answer := "answered"
				if _, _, err := w.svc.SandboxWelcome(t.Context(), w.agent); status.Code(err) == codes.Unavailable {
					answer = "refused"
				} else if err != nil {
					answer = err.Error()
				}
				got = append(got, call+" "+answer)
				if do := trouble; do != nil && call == "Upload" {
					trouble = nil
					return do(w)
				}
				return nil
			}
			open, checked := w.opts.Open, make(chan struct{}, 1)
			w.opts.Open = func(kind, config string) (lifecycle.Opened, error) {
				o, err := open(kind, config)
				o.Provider = watched{o.Provider, at, checked}
				return o, cmp.Or(err, at("Open"))
			}
			w.start()
			if err := w.do(c.before); err != nil {
				t.Fatal(err)
			}
			got, trouble = nil, c.trouble
			if err := w.do(c.ask); err != nil {
				t.Fatal(err)
			}
			at("then")
			if got := strings.Join(slices.Compact(got), ", "); got != c.want {
				t.Errorf("a Hello at each call:\n%s\nwant\n%s", got, c.want)
			}
			if got := w.state(w.agent); !strings.HasPrefix(got, "awake, running: ") {
				t.Errorf("then the agent is %s", got)
			}
			w.close()
		})
	}
}

// The check of paddockd ends here after the files were uploaded, once without an answer and once with a repair. Until it has
// ended well, nothing of the run may be in the sandbox, and no supervisor may start (265 section 7.3).
func TestNothingStartsBeforeTheCheckHasEndedWell(t *testing.T) {
	w := newWorld(t, newDatabase(t))
	defer w.close()
	if err := w.do(all((*world).wake, (*world).sleep, (*world).change)); err != nil {
		t.Fatal(err)
	}
	box := w.boxes(w.agent)[0]
	bin := filepath.Join(w.kit.root(box.ID), sandboxlayout.BinDir)
	paddockd := filepath.Join(bin, releasefake.Version, "paddockd")
	if err := errors.Join(os.MkdirAll(filepath.Dir(paddockd), 0o755), os.Symlink(releasefake.Version, filepath.Join(bin, "current")),
		os.WriteFile(paddockd, []byte("changed"), 0o755)); err != nil {
		t.Fatal(err)
	}
	uploaded, checks := make(chan struct{}, 9), 0
	w.trouble = func(_ context.Context, name string, do func() error) error {
		switch {
		case strings.HasSuffix(name, "/files"):
			defer func() { uploaded <- struct{}{} }()
		case strings.HasSuffix(name, " sha256sum"):
			if checks++; checks <= 2 {
				<-uploaded
			}
			if checks == 1 {
				return errDown
			}
		case strings.HasSuffix(name, "/pause") && w.current(box):
			t.Error("the files were written although the check had failed")
		}
		return do()
	}
	w.gw.logs, w.calls = nil, nil
	if err := w.do((*world).wake); err != nil {
		t.Fatal(err)
	}
	var starts []string
	for _, call := range w.calls {
		if strings.Contains(call, "/Start") || strings.HasSuffix(call, "/pause") {
			starts = append(starts, call[strings.LastIndexAny(call, " /")+1:])
		}
	}
	if got, want := strings.Join(slices.DeleteFunc(starts, func(s string) bool { return s == "install" }), ", "),
		"sha256sum, sync, pause, sha256sum, sha256sum, supervise"; got != want {
		t.Errorf("what ran in the sandbox: %s; want %s", got, want)
	}
	if b, err := os.ReadFile(paddockd); string(b) != string(releasefake.Binary) {
		t.Errorf("paddockd = %q, %v; want the release", b, err)
	}
	if got := w.state(w.agent); got != "awake, running: woke message" {
		t.Errorf("then the agent is %s", got)
	}
}
