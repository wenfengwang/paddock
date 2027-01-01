// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/agentdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	pushesDir   = "paddock"
	requestFile = ".json"
	answerFile  = ".answer"
	keptFile    = "kept.json"
	abandoned   = time.Hour

	offlineWait   = 10 * time.Second
	applyWait     = 15 * time.Second
	sendTimeout   = time.Minute
	answerWithin  = 110 * time.Second
	answerAtLeast = 45 * time.Second
	afterLoading  = 35 * time.Second

	maxPackBytes = 32 << 20
	partSize     = 1 << 20

	isLive         = "Live: "
	notLiveYet     = "Not live yet: cannot reach Paddock. It will be pushed again when the connection is back."
	nothingChanged = "Nothing changed. What was running keeps running."
	behind         = "your copy is behind. Run git pull, then commit again."
	tooLarge       = "this commit adds more than 25 MiB, the most one may add. git diff --stat origin/main shows what is large. " +
		"Keep large files outside ~/.paddock. Run git reset --soft $(git merge-base origin/main HEAD), then commit again without them."
)

// request is what a hook asks: a file in the working copy's repository, answered by another one with the text to print.
type request struct {
	Commit    string `json:"commit"`
	Old       string `json:"old"`
	SessionID string `json:"session_id"`
	OnMain    bool   `json:"on_main,omitempty"` // main had the commit when paddockd kept the push
	asked     time.Time
}

// pushes answers the hooks that wait, then sends the push that was kept.
func (d *Directory) pushes(ctx context.Context) {
	for _, id := range d.waiting() {
		if ctx.Err() == nil {
			d.answer(ctx, id)
		}
	}
	if d.unsent != nil && ctx.Err() == nil && !d.sendAt.waits() && d.host.Connected() && d.live.Load() != nil {
		d.resend(ctx)
	}
	d.sending.Store(d.unsent != nil && !d.sendAt.waits())
}

func (d *Directory) waiting() (ids []string) {
	dir := filepath.Join(d.copy.gitDir(), pushesDir)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		id, isRequest := strings.CutSuffix(e.Name(), requestFile)
		if isRequest && !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == id+answerFile }) {
			ids = append(ids, id)
		} else if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > abandoned {
			d.o.User.Do(func() error { return os.RemoveAll(filepath.Join(dir, e.Name())) })
		}
	}
	return ids
}

func (d *Directory) request(id string) (r request, err error) {
	name := filepath.Join(d.copy.gitDir(), pushesDir, id+requestFile)
	info, err := os.Lstat(name)
	if err != nil {
		return r, err
	}
	b, err := d.copy.read(name)
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err == nil && (!fullID.MatchString(r.Commit) || !fullID.MatchString(r.Old) || len(r.SessionID) > 64) {
		err = fmt.Errorf("the push %s is malformed", id)
	}
	r.asked = info.ModTime()
	return r, err
}

func (d *Directory) answer(ctx context.Context, id string) {
	r, err := d.request(id)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var lines []string
	if err != nil {
		lines = refusal("Paddock cannot read the push: " + oneLine(err))
	} else {
		d.o.step("asked")
		within, cancel := context.WithTimeout(ctx, min(answerWithin, max(answerAtLeast, answerWithin-time.Since(r.asked))))
		defer cancel()
		resp, err := d.judge(within, r)
		if err == nil {
			d.dropUnsent()
			lines = d.outcome(within, r, resp)
		} else if ctx.Err() == nil {
			d.o.Log.Warn("directory: a push is kept", "commit", r.Commit, "err", err)
			d.keep(ctx, r)
			lines = []string{notLiveYet}
		}
	}
	if ctx.Err() != nil {
		return
	}
	d.o.step("judged")
	if err := d.o.User.Do(func() error {
		return replaceFile(filepath.Join(d.copy.gitDir(), pushesDir, id+answerFile), strings.Join(lines, "\n")+"\n", 0o644)
	}); err != nil {
		d.o.Log.Error("directory: answering a push", "err", err)
		return
	}
	d.o.step("answered")
	d.Tidy()
}

func (d *Directory) loadUnsent() {
	b, _ := os.ReadFile(d.store.path(keptFile))
	var r request
	if json.Unmarshal(b, &r) == nil && fullID.MatchString(r.Commit) {
		d.unsent = &r
	}
}

func (d *Directory) keep(ctx context.Context, r request) {
	d.dropUnsent()
	r.OnMain, _ = d.copy.contains(ctx, r.Commit)
	d.unsent = &r
	d.sendAt.failed()
	b, err := json.Marshal(r)
	if err := errors.Join(err, replaceFile(d.store.path(keptFile), string(b), 0o600)); err != nil {
		d.o.Log.Error("directory: keeping a push", "err", err)
	}
}

// dropUnsent ends the push that was kept, whatever became of it.
func (d *Directory) dropUnsent() {
	if d.unsent == nil {
		return
	}
	d.unsent, d.sendAt = nil, retry{}
	if err := os.Remove(d.store.path(keptFile)); err != nil {
		d.o.Log.Warn("directory: a push that was kept", "err", err)
	}
	d.host.Decided()
}

func (d *Directory) resend(ctx context.Context) {
	r := *d.unsent
	if has, err := d.copy.contains(ctx, r.Commit); r.OnMain && err == nil && !has {
		d.dropUnsent()
		return
	}
	within, cancel := context.WithTimeout(ctx, answerWithin)
	defer cancel()
	resp, err := d.judge(within, r)
	if err == nil {
		d.dropUnsent()
		d.o.Log.Info("directory: a push that was kept is decided", "commit", r.Commit, "live", resp.GetLive())
		d.Tidy()
	} else if ctx.Err() == nil {
		d.o.Log.Warn("directory: a push is still kept", "commit", r.Commit, "err", err)
		d.sendAt.failed()
	}
}

func refusal(reasons ...string) []string {
	var out []string
	for _, r := range reasons {
		out = append(out, "Rejected: "+r)
	}
	return append(out, nothingChanged)
}

func leftBehind(live string) string {
	return short(live) + " is live, and your history no longer has it. Run git reset --soft " + short(live) + ", then commit again."
}

func (d *Directory) rewound(ctx context.Context, commit string) string {
	live, err := d.newestLive(ctx, d.copyReader())
	if err != nil || !d.copy.rewound(ctx, commit, live) {
		return ""
	}
	return live
}

func (d *Directory) reachable(ctx context.Context) bool {
	for {
		if d.host.Connected() && d.live.Load() != nil {
			return true
		}
		if time.Since(d.online) > offlineWait || !sleep(ctx, pollEvery) {
			return false
		}
	}
}

// judge decides a push. An error means that it is not decided.
func (d *Directory) judge(ctx context.Context, r request) (*linkv1.PushCommitResponse, error) {
	d.sending.Store(true)
	refused := func(reason string) (*linkv1.PushCommitResponse, error) {
		return &linkv1.PushCommitResponse{Lines: []string{reason}}, nil
	}
	if !d.reachable(ctx) {
		return nil, errors.New("no connection")
	}
	live, g := d.live.Load().GetLive().GetCommit(), d.store.git
	known, err := g.has(ctx, live, r.Commit)
	if err != nil {
		return nil, err
	}
	push := &linkv1.PushCommit{Commit: r.Commit, SessionId: r.SessionID}
	var pack []byte
	if known {
		if forward, err := g.has(ctx, r.Commit, r.Old); err != nil {
			return nil, err
		} else if !forward {
			if lost := d.rewound(ctx, r.Commit); lost != "" {
				return refused(leftBehind(lost))
			}
			return refused(behind)
		}
	} else {
		objects := d.copyReader().output(ctx, strings.NewReader(r.Commit+"\n^"+live+"\n"), "pack-objects", "--revs", "--stdout", "--quiet")
		pack, err = io.ReadAll(io.LimitReader(objects, maxPackBytes+1))
		objects.Close()
		if len(pack) > maxPackBytes {
			return refused(tooLarge)
		}
		if err == nil {
			err = d.store.with(ctx, pack, func(g git) {
				d.o.step("taken")
				end, _ := ctx.Deadline()
				loading, cancel := context.WithDeadline(ctx, end.Add(-afterLoading))
				defer cancel()
				push.Loaded = d.load(loading, g, r.Commit)
			})
		}
		if saidNo(err) {
			return refused("Paddock cannot read the commit: " + oneLine(err))
		}
		if err != nil {
			return nil, err
		}
		push.Rewound = d.rewound(ctx, r.Commit)
	}
	d.o.step("loaded")
	resp, err := d.send(ctx, push, pack)
	if status.Code(err) == codes.InvalidArgument {
		return refused("Paddock cannot read the commit: " + status.Convert(err).Message())
	}
	if err != nil {
		return nil, err
	}
	d.o.step("decided")
	if resp.GetLive() {
		d.accepted = r.Commit
	}
	return resp, nil
}

// outcome says what the agent is to read of a decision, once that holds here: the version is in use, or git pull has what
// a refusal speaks of.
func (d *Directory) outcome(ctx context.Context, r request, resp *linkv1.PushCommitResponse) []string {
	lines := resp.GetLines()
	if !resp.GetLive() {
		if err := d.store.receive(ctx, false); err != nil {
			d.o.Log.Warn("directory: catching up", "err", err)
		}
		last := d.store.last()
		d.await(ctx, func(al *linkv1.AgentLive) bool { return al.GetPacks() >= last })
		return refusal(lines...)
	}
	if d.await(ctx, func(al *linkv1.AgentLive) bool {
		has, err := d.store.git.has(ctx, al.GetLive().GetCommit(), r.Commit)
		return err == nil && has
	}) && d.o.Functions != nil {
		lines = append(lines, d.o.Functions.Settle(ctx, r.Commit, resp.GetReruns())...)
	}
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return append([]string{isLive + short(r.Commit)}, lines...)
}

// await waits for a version to be in use that is enough.
func (d *Directory) await(ctx context.Context, enough func(*linkv1.AgentLive) bool) bool {
	ctx, cancel := context.WithTimeout(ctx, d.o.applyWait)
	defer cancel()
	for seen := (*linkv1.AgentLive)(nil); ; {
		if al := d.live.Load(); al != seen {
			if seen = al; enough(al) {
				return true
			}
		}
		if !sleep(ctx, 10*time.Millisecond) {
			return false
		}
	}
}

func (d *Directory) send(ctx context.Context, push *linkv1.PushCommit, pack []byte) (*linkv1.PushCommitResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	stream, err := d.o.Gateway.PushCommit(ctx)
	if err != nil {
		return nil, err
	}
	err = stream.Send(&linkv1.PushCommitRequest{Part: &linkv1.PushCommitRequest_Commit{Commit: push}})
	for part := range slices.Chunk(pack, partSize) {
		if err == nil {
			err = stream.Send(&linkv1.PushCommitRequest{Part: &linkv1.PushCommitRequest_Pack{Pack: part}})
		}
	}
	return stream.CloseAndRecv() // it has the reason why a part could not be sent
}

func (d *Directory) load(ctx context.Context, g git, commit string) *linkv1.LoadedEntries {
	dir, err := export(ctx, g, commit, d.exports())
	if err != nil {
		return &linkv1.LoadedEntries{Error: oneLine(err)}
	}
	defer func() {
		if err := removeAll(dir); err != nil {
			d.o.Log.Warn("directory: a checked version", "err", err)
		}
	}()
	tree, err := agentdir.Dir(dir)
	var def *agentdir.Definition
	if err == nil {
		def, _, err = agentdir.Read(tree)
	}
	if err != nil {
		return &linkv1.LoadedEntries{Error: oneLine(err)}
	}
	if d.o.Functions == nil || len(def.GetInbox()) == 0 {
		return &linkv1.LoadedEntries{}
	}
	return d.o.Functions.Load(ctx, tree, def.Definition)
}

// Check loads the functions of a commit that the developer is about to make.
func (d *Directory) Check(ctx context.Context, commit string, pack []byte) (loaded *linkv1.LoadedEntries, err error) {
	if !fullID.MatchString(commit) {
		return nil, fmt.Errorf("%q is not a commit", commit)
	}
	if !d.await(ctx, func(*linkv1.AgentLive) bool { return true }) {
		return nil, errors.New("the live version is not here yet")
	}
	load := func(g git) { loaded = d.load(ctx, g, commit) }
	if err = d.store.with(ctx, pack, load); err != nil {
		if err = d.store.receive(ctx, false); err == nil {
			err = d.store.with(ctx, pack, load)
		}
	}
	return loaded, err
}
