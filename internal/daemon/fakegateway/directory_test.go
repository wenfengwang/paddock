// SPDX-License-Identifier: AGPL-3.0-only

package fakegateway_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type clone struct {
	t   *testing.T
	gw  linkv1.DaemonGatewayClient
	dir string
}

func (c clone) raw(stdin []byte, args ...string) []byte {
	c.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		c.t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func (c clone) git(stdin []byte, args ...string) string {
	c.t.Helper()
	return strings.TrimSpace(string(c.raw(stdin, args...)))
}

func (c clone) fetch(after int64) (numbers []int64) {
	c.t.Helper()
	stream, err := c.gw.GetPacks(context.Background(), &linkv1.GetPacksRequest{After: after})
	if err != nil {
		c.t.Fatal(err)
	}
	var pack []byte
	for {
		p, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return numbers
		}
		if err != nil {
			c.t.Fatal(err)
		}
		if pack = append(pack, p.GetData()...); p.GetLast() {
			c.git(pack, "index-pack", "--stdin", "--strict")
			numbers, pack = append(numbers, p.GetNumber()), nil
		}
	}
}

func (c clone) commit(parent, content string) string {
	tree := c.git([]byte("100644 blob "+c.git([]byte(content), "hash-object", "-w", "--stdin")+"\tAGENTS.md\n"), "mktree")
	return c.git(nil, "-c", "user.name=agent", "-c", "user.email=agent@paddock", "commit-tree", tree, "-p", parent, "-m", content)
}

func (c clone) push(commit, since string, edit func(*linkv1.PushCommit)) (*linkv1.PushCommitResponse, error) {
	c.t.Helper()
	p := &linkv1.PushCommit{Commit: commit, SessionId: "ses_1"}
	if edit != nil {
		edit(p)
	}
	stream, err := c.gw.PushCommit(context.Background())
	if err != nil {
		c.t.Fatal(err)
	}
	pack := c.raw([]byte(commit+"\n^"+since+"\n"), "pack-objects", "--revs", "--stdout", "--quiet")
	_ = stream.Send(&linkv1.PushCommitRequest{Part: &linkv1.PushCommitRequest_Commit{Commit: p}})
	_ = stream.Send(&linkv1.PushCommitRequest{Part: &linkv1.PushCommitRequest_Pack{Pack: pack}})
	return stream.CloseAndRecv()
}

func TestTheDirectoryDecidesAsTheGatewayDoes(t *testing.T) {
	g := fakegateway.New(t, "agt_1")
	first := g.SetDirectory(map[string]string{"AGENTS.md": "one\n", "paddock.yaml": "instructions: AGENTS.md\n"})
	c := clone{t: t, gw: g.Client(), dir: t.TempDir()}
	c.git(nil, "init", "--quiet", "--bare")
	if got := c.fetch(0); !slices.Equal(got, []int64{1}) {
		t.Fatalf("packs %v", got)
	}
	want := func(what string, resp *linkv1.PushCommitResponse, err error, live bool, lines ...string) {
		t.Helper()
		if err != nil || resp.GetLive() != live || !slices.Equal(resp.GetLines(), lines) {
			t.Errorf("%s: %v %v, want live=%v %q", what, resp, err, live, lines)
		}
	}
	g.Judge(func(*linkv1.PushCommit, map[string]string) ([]string, []string) { return []string{"a line"}, nil })
	second := c.commit(first, "two\n")
	resp, err := c.push(second, first, nil)
	want("a commit on the live version", resp, err, true, "a line")
	if g.LiveCommit() != second || g.Author(second) != "agent" || g.Files(second)["AGENTS.md"] != "two\n" {
		t.Errorf("live is %s by %s", g.LiveCommit(), g.Author(second))
	}
	third := g.Commit("by the developer", map[string]string{"AGENTS.md": "three\n"})
	resp, err = c.push(second, first, nil)
	want("a commit that was live", resp, err, true, "a line")
	behind := "your copy is behind: " + third[:7] + ` "by the developer" went live after it, by the developer. ` +
		"Run git pull, then commit again; what you change of theirs is replaced for everybody."
	lost := third[:7] + " is live, and your history no longer has it. Run git reset --soft " + third[:7] + ", then commit again."
	resp, err = c.push(second, first, func(p *linkv1.PushCommit) { p.Rewound = third })
	want("a commit that was live, from a history that lost the live version", resp, err, false, lost)
	aside := c.commit(second, "aside\n")
	resp, err = c.push(aside, second, nil)
	want("a commit beside the live version", resp, err, false, behind)
	resp, err = c.push(aside, second, func(p *linkv1.PushCommit) { p.Rewound = second })
	want("a history that lost the version before", resp, err, false, behind)
	resp, err = c.push(aside, second, func(p *linkv1.PushCommit) { p.Rewound = third })
	want("a history that lost the live version", resp, err, false, lost)
	if got := c.fetch(1); !slices.Equal(got, []int64{2, 3}) {
		t.Errorf("packs after the first: %v", got)
	}
	fourth := c.commit(third, "four\n")
	resp, err = c.push(fourth, third, func(p *linkv1.PushCommit) { p.Loaded = &linkv1.LoadedEntries{Error: "no space left on device"} })
	want("functions that cannot be loaded", resp, err, false, "no space left on device")
	g.SetSelfEdit(false)
	resp, err = c.push(fourth, third, nil)
	want("self-changes off", resp, err, false, "the developer has turned off self-changes for this agent.")
	g.FailCalls(status.Error(codes.Unavailable, "down"))
	if _, err := c.push(fourth, third, nil); status.Code(err) != codes.Unavailable {
		t.Errorf("while the gateway is down: %v", err)
	}
	if g.LiveCommit() != third {
		t.Errorf("live is %s", g.LiveCommit())
	}
}
