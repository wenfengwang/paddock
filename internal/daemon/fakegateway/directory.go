// SPDX-License-Identifier: AGPL-3.0-only

package fakegateway

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const packPart = 1 << 20

type directory struct {
	dir     string
	packs   [][]byte
	lines   map[string][]string
	authors map[string]string
	pushes  []*linkv1.PushCommit
	judge   func(p *linkv1.PushCommit, files map[string]string) (lines, refused []string)
	edit    func(v *linkv1.Version)
	down    error
	cut     error
}

func (g *Gateway) SetConfig(c *corev1.Config) *linkv1.AgentLive {
	return g.SetVersion(func(v *linkv1.Version) { v.Definition.Config = c })
}

func (g *Gateway) SetVersion(edit func(v *linkv1.Version)) *linkv1.AgentLive {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.setVersionLocked(edit)
}

func (g *Gateway) setVersionLocked(edit func(v *linkv1.Version)) *linkv1.AgentLive {
	v := &linkv1.Version{Definition: &linkv1.Definition{}}
	if live := g.agentLive.GetLive(); live != nil {
		v = proto.CloneOf(live)
	}
	edit(v)
	v.Commit = fmt.Sprintf("%040x", len(g.versions)+1)
	return g.liveLocked(v)
}

func (g *Gateway) liveLocked(v *linkv1.Version) *linkv1.AgentLive {
	al := proto.CloneOf(g.agentLive)
	al.Live, al.Cause = v, proto.String(ids.New("evt"))
	if good := al.GetLastGood(); good != nil && g.startsAlike(good, v) {
		al.LastGood = v
	}
	g.versions = append(g.versions, v)
	g.agentLive = al
	g.sendLiveLocked()
	return al
}

func (g *Gateway) startsAlike(a, b *linkv1.Version) bool {
	x, y := a.GetDefinition(), b.GetDefinition()
	if !proto.Equal(x.GetConfig(), y.GetConfig()) || x.GetInstructions() != y.GetInstructions() || !maps.Equal(x.GetSkillPaths(), y.GetSkillPaths()) {
		return false
	}
	d := g.directory
	if d == nil {
		return true
	}
	was, is := d.files(g, a.GetCommit()), d.files(g, b.GetCommit())
	read := append(slices.Collect(maps.Values(y.GetSkillPaths())), y.GetInstructions())
	return !slices.ContainsFunc(slices.Concat(slices.Collect(maps.Keys(was)), slices.Collect(maps.Keys(is))), func(name string) bool {
		return was[name] != is[name] && slices.ContainsFunc(read, func(p string) bool { return p != "" && (name == p || strings.HasPrefix(name, p+"/")) })
	})
}

func (g *Gateway) SetGood(commit string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.proveLocked(commit)
}

func (g *Gateway) proveLocked(commit string) {
	i := slices.IndexFunc(g.versions, func(v *linkv1.Version) bool { return v.GetCommit() == commit })
	at := slices.IndexFunc(g.versions, func(v *linkv1.Version) bool { return v.GetCommit() == g.agentLive.GetLastGood().GetCommit() })
	if i <= at {
		return
	}
	g.agentLive = proto.CloneOf(g.agentLive)
	for _, v := range g.versions[i:] {
		if g.startsAlike(g.versions[i], v) {
			g.agentLive.LastGood = v
		}
	}
	g.sendLiveLocked()
}

func (s *server) ReportVersion(_ context.Context, r *linkv1.ReportVersionRequest) (*linkv1.ReportVersionResponse, error) {
	g := s.g
	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.notify()
	if g.reportsDown != nil {
		return nil, g.reportsDown
	}
	if g.proj.sessions[r.GetSessionId()] == nil {
		g.violate("a report of version %s by the unknown session %q", r.GetCommit(), r.GetSessionId())
	}
	if !slices.ContainsFunc(g.versions, func(v *linkv1.Version) bool { return v.GetCommit() == r.GetCommit() }) {
		g.violate("a report of the unknown version %s", r.GetCommit())
		return &linkv1.ReportVersionResponse{}, nil
	}
	g.versionReports = append(g.versionReports, r)
	live, good := g.agentLive.GetLive(), g.agentLive.GetLastGood()
	switch {
	case r.GetError() == nil:
		g.proveLocked(r.GetCommit())
	case g.keepFailed || r.GetCommit() != live.GetCommit() || good == nil || good.GetCommit() == live.GetCommit():
	default:
		g.rollBackLocked(good)
	}
	return &linkv1.ReportVersionResponse{}, nil
}

func title(v *linkv1.Version) string {
	t, _, _ := strings.Cut(v.GetMessage(), "\n")
	return t
}

func (g *Gateway) rollBackLocked(good *linkv1.Version) {
	message := fmt.Sprintf("Roll back to %.7s: %s", good.GetCommit(), title(good))
	d := g.directory
	if d == nil {
		g.setVersionLocked(func(v *linkv1.Version) {
			proto.Reset(v)
			proto.Merge(v, good)
			v.Message = message
		})
		return
	}
	live := g.agentLive.GetLive().GetCommit()
	id := strings.TrimSpace(d.git(g, nil, "commit-tree", good.GetCommit()+"^{tree}", "-m", message, "-p", live))
	g.acceptLocked(id, "paddock", nil, d.pack(g, id, live))
}

func (g *Gateway) VersionReports() []*linkv1.ReportVersionRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.versionReports)
}

func (g *Gateway) FailVersionReports(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reportsDown = err
}

func (g *Gateway) KeepFailedVersions() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.keepFailed = true
}

func (g *Gateway) SetUsage(u *linkv1.AgentUsage) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.agentUsage = u
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_AgentUsage{AgentUsage: u}})
}

func (g *Gateway) SetModelEndpoints(endpoints map[string]*linkv1.ModelEndpoint) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.endpoints = endpoints
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_ModelEndpoints{ModelEndpoints: &linkv1.ModelEndpoints{Endpoints: endpoints}}})
}

func (g *Gateway) SetDirectory(files map[string]string) string {
	g.t.Helper()
	d := &directory{dir: g.t.TempDir(), lines: map[string][]string{}, authors: map[string]string{}}
	d.git(g, nil, "init", "--quiet", "--bare", "--initial-branch=main", d.dir)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.directory, g.agentLive, g.versions = d, &linkv1.AgentLive{SelfEdit: true}, nil
	id := d.commit(g, "paddock", "The first version", "", files, nil)
	g.acceptLocked(id, "paddock", nil, d.pack(g, id, ""))
	return id
}

func (g *Gateway) EditVersion(edit func(v *linkv1.Version)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.directory.edit = edit
	g.agentLive = proto.CloneOf(g.agentLive)
	g.agentLive.Live = g.directory.version(g, g.agentLive.GetLive().GetCommit())
	g.versions[len(g.versions)-1] = g.agentLive.Live
	g.sendLiveLocked()
}

func (g *Gateway) Judge(judge func(p *linkv1.PushCommit, files map[string]string) (lines, refused []string)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.directory.judge = judge
}

func (g *Gateway) Commit(message string, files map[string]string, deleted ...string) string {
	g.t.Helper()
	return g.commitBy("developer", message, files, deleted)
}

func (g *Gateway) AgentCommit(message string, files map[string]string) string {
	g.t.Helper()
	return g.commitBy("agent", message, files, nil)
}

func (g *Gateway) commitBy(author, message string, files map[string]string, deleted []string) string {
	g.t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.directory
	live := g.agentLive.GetLive().GetCommit()
	id := d.commit(g, author, message, live, files, deleted)
	g.acceptLocked(id, author, nil, d.pack(g, id, live))
	return id
}

func (g *Gateway) SetSelfEdit(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.agentLive = proto.CloneOf(g.agentLive)
	g.agentLive.SelfEdit = on
	g.sendLiveLocked()
}

func (g *Gateway) AddTemplate(name string, version int64, files map[string]string) string {
	g.t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.directory
	t := &linkv1.AgentTemplate{Name: name, Version: version, Commits: map[int64]string{}}
	parent := ""
	if old := g.agentLive.GetTemplate(); old != nil {
		t.Version = old.GetVersion()
		maps.Copy(t.Commits, old.GetCommits())
		parent = t.Commits[old.GetLatest()]
	}
	t.Latest = version
	id := d.commit(g, "paddock", fmt.Sprintf("Template %s, version %d", name, version), parent, files, nil)
	t.Commits[version] = id
	d.packs = append(d.packs, d.pack(g, id, parent))
	g.agentLive = proto.CloneOf(g.agentLive)
	g.agentLive.Template, g.agentLive.Packs = t, int64(len(d.packs))
	g.sendLiveLocked()
	return id
}

func (g *Gateway) LiveCommit() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.agentLive.GetLive().GetCommit()
}

func (g *Gateway) Author(commit string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.directory.authors[commit]
}

func (g *Gateway) Files(commit string) map[string]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.directory.files(g, commit)
}

func (g *Gateway) History() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Fields(g.directory.git(g, nil, "rev-list", "--first-parent", g.agentLive.GetLive().GetCommit()))
}

func (g *Gateway) Pushes() []*linkv1.PushCommit {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.directory.pushes)
}

func (g *Gateway) FailCalls(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.directory.down = err
}

// CutPacks ends the next GetPacks inside its first pack.
func (g *Gateway) CutPacks(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.directory.cut = err
}

// HoldLive holds back AgentLive. A Welcome still has it.
func (g *Gateway) HoldLive(hold bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.holdLive = hold
	if !hold {
		g.sendLiveLocked()
	}
}

func (g *Gateway) HoldPacks(hold bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.holdPacks = hold
	g.notify()
}

func (g *Gateway) CheckCommit(message string, files map[string]string, wait time.Duration) (string, *linkv1.Reply) {
	g.t.Helper()
	g.mu.Lock()
	d := g.directory
	live := g.agentLive.GetLive().GetCommit()
	commit := d.commit(g, "developer", message, live, files, nil)
	pack := d.pack(g, commit, live)
	id := ids.New("req")
	ch := make(chan *linkv1.Reply, 1)
	g.requests[id] = ch
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Request{Request: &linkv1.Request{
		RequestId: id, Query: linkv1.Query_QUERY_CHECK_COMMIT, Deadline: timestamppb.New(time.Now().Add(wait)),
		CheckCommit: &linkv1.CheckCommit{Commit: commit, Pack: pack}}}})
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.requests, id)
		g.mu.Unlock()
	}()
	select {
	case r := <-ch:
		return commit, r
	case <-time.After(wait):
		return commit, nil
	}
}

func (g *Gateway) sendLiveLocked() {
	g.notify()
	if g.holdLive {
		return
	}
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_AgentLive{AgentLive: g.agentLive}})
}

func (g *Gateway) acceptLocked(commit, author string, lines []string, pack []byte) {
	d := g.directory
	d.packs = append(d.packs, pack)
	d.lines[commit], d.authors[commit] = lines, author
	d.git(g, nil, "update-ref", "refs/heads/main", commit)
	g.agentLive = proto.CloneOf(g.agentLive)
	g.agentLive.Packs = int64(len(d.packs))
	g.liveLocked(d.version(g, commit))
}

func (d *directory) run(stdin []byte, args ...string) (string, error) {
	return d.runAs("paddock", stdin, args...)
}

func (d *directory) runAs(author string, stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = d.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + d.dir, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_INDEX_FILE=" + filepath.Join(d.dir, "index")}
	for _, k := range []string{"AUTHOR", "COMMITTER"} {
		cmd.Env = append(cmd.Env, "GIT_"+k+"_NAME="+author, "GIT_"+k+"_EMAIL="+author+"@paddock")
	}
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

func (d *directory) git(g *Gateway, stdin []byte, args ...string) string {
	out, err := d.run(stdin, args...)
	if err != nil {
		g.t.Errorf("fakegateway: %v", err)
	}
	return out
}

func (d *directory) commit(g *Gateway, author, message, parent string, files map[string]string, deleted []string) string {
	if parent == "" {
		d.git(g, nil, "read-tree", "--empty")
	} else {
		d.git(g, nil, "read-tree", parent)
	}
	for _, name := range deleted {
		d.git(g, []byte("0 "+strings.Repeat("0", 40)+"\t"+name+"\n"), "update-index", "--index-info")
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		content, link := strings.CutPrefix(files[name], "-> ")
		mode := "100644"
		switch {
		case link:
			mode = "120000"
		case strings.HasPrefix(content, "#!"):
			mode = "100755"
		}
		id := strings.TrimSpace(d.git(g, []byte(content), "hash-object", "-w", "--stdin"))
		d.git(g, nil, "update-index", "--add", "--cacheinfo", mode+","+id+","+name)
	}
	args := []string{"commit-tree", strings.TrimSpace(d.git(g, nil, "write-tree")), "-m", message}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	id, err := d.runAs(author, nil, args...)
	if err != nil {
		g.t.Errorf("fakegateway: %v", err)
	}
	return strings.TrimSpace(id)
}

func (d *directory) pack(g *Gateway, commit, without string) []byte {
	revs := commit + "\n"
	if without != "" {
		revs += "^" + without + "\n"
	}
	return []byte(d.git(g, []byte(revs), "pack-objects", "--revs", "--stdout", "--quiet"))
}

func (d *directory) files(g *Gateway, commit string) map[string]string {
	out := map[string]string{}
	for rec := range strings.SplitSeq(strings.TrimSuffix(d.git(g, nil, "ls-tree", "-r", "-z", commit), "\x00"), "\x00") {
		if meta, name, ok := strings.Cut(rec, "\t"); ok {
			out[name] = d.git(g, nil, "cat-file", "blob", strings.Fields(meta)[2])
		}
	}
	return out
}

func (d *directory) version(g *Gateway, commit string) *linkv1.Version {
	v := &linkv1.Version{Commit: commit, Message: strings.TrimSpace(d.git(g, nil, "log", "-1", "--format=%B", commit)), Definition: &linkv1.Definition{}}
	files := map[string][]byte{}
	for name, content := range d.files(g, commit) {
		files[name] = []byte(content)
	}
	if def, _, err := agentdir.Read(agentdir.Map(files)); err == nil {
		v.Definition = def.Definition
		for _, name := range slices.Sorted(maps.Keys(def.Inbox)) {
			v.Inbox = append(v.Inbox, &linkv1.VersionEntry{Name: name, Url: "https://paddock.test/v1/inbox/" + name})
		}
	}
	if d.edit != nil {
		d.edit(v)
	}
	return v
}

func (d *directory) descends(commit, ancestor string) bool {
	_, err := d.run(nil, "merge-base", "--is-ancestor", ancestor, commit)
	return err == nil
}

func (s *server) PushCommit(stream linkv1.DaemonGateway_PushCommitServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	push := first.GetCommit()
	if push == nil {
		return status.Error(codes.InvalidArgument, "fakegateway: the first part of PushCommit must name the commit")
	}
	var pack []byte
	for {
		m, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if m.GetCommit() != nil || len(m.GetPack()) == 0 || len(m.GetPack()) > packPart {
			return status.Error(codes.InvalidArgument, "fakegateway: a part of a pack has 1 byte to 1 MiB")
		}
		pack = append(pack, m.GetPack()...)
	}
	resp, err := s.g.push(push, pack)
	if err != nil {
		return err
	}
	return stream.SendAndClose(resp)
}

func (g *Gateway) push(push *linkv1.PushCommit, pack []byte) (*linkv1.PushCommitResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.directory
	if d == nil {
		return nil, status.Error(codes.Unimplemented, "fakegateway: no directory")
	}
	if d.down != nil {
		return nil, d.down
	}
	d.pushes = append(d.pushes, push)
	defer g.notify()
	live := g.agentLive.GetLive().GetCommit()
	if d.authors[push.GetCommit()] != "" && (push.GetCommit() == live || push.GetRewound() == "") {
		return &linkv1.PushCommitResponse{Live: true, Lines: d.lines[push.GetCommit()]}, nil
	}
	refuse := func(lines ...string) (*linkv1.PushCommitResponse, error) {
		return &linkv1.PushCommitResponse{Lines: lines}, nil
	}
	if !g.agentLive.GetSelfEdit() {
		return refuse("the developer has turned off self-changes for this agent.")
	}
	if _, err := d.run(pack, "index-pack", "--stdin", "--strict"); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	switch {
	case d.descends(push.GetCommit(), live):
	case push.GetRewound() == live:
		return refuse(live[:7] + " is live, and your history no longer has it. Run git reset --soft " + live[:7] + ", then commit again.")
	case d.authors[live] == "developer":
		return refuse(fmt.Sprintf("your copy is behind: %.7s %q went live after it, by the developer. Run git pull, then commit again; what you change of theirs is replaced for everybody.", live, title(g.agentLive.GetLive())))
	default:
		return refuse(fmt.Sprintf("your copy is behind: %.7s %q went live after it. Run git pull, then commit again.", live, title(g.agentLive.GetLive())))
	}
	if err := push.GetLoaded().GetError(); err != "" {
		return refuse(err)
	}
	var lines, refused []string
	for _, l := range push.GetLoaded().GetEntries() {
		if why := l.GetError(); why != "" {
			refused = append(refused, "inbox "+l.GetName()+": "+why)
		}
	}
	if d.judge != nil && len(refused) == 0 {
		lines, refused = d.judge(push, d.files(g, push.GetCommit()))
	}
	if len(refused) > 0 {
		return refuse(refused...)
	}
	g.acceptLocked(push.GetCommit(), "agent", lines, pack)
	return &linkv1.PushCommitResponse{Live: true, Lines: lines, Reruns: g.rerunLocked()}, nil
}

func (s *server) GetPacks(r *linkv1.GetPacksRequest, stream linkv1.DaemonGateway_GetPacksServer) error {
	s.g.mu.Lock()
	for s.g.holdPacks {
		changed := s.g.changed
		s.g.mu.Unlock()
		select {
		case <-changed:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
		s.g.mu.Lock()
	}
	d := s.g.directory
	if d == nil {
		s.g.mu.Unlock()
		return status.Error(codes.Unimplemented, "fakegateway: no directory")
	}
	packs, down, cut := slices.Clone(d.packs), d.down, d.cut
	d.cut = nil
	s.g.mu.Unlock()
	if down != nil {
		return down
	}
	for n := r.GetAfter() + 1; n <= int64(len(packs)); n++ {
		if data := packs[n-1]; cut != nil {
			return cmp.Or(stream.Send(&linkv1.PackPart{Number: n, Data: data[:len(data)/2]}), cut)
		}
		for data := packs[n-1]; ; {
			part := data[:min(len(data), packPart)]
			data = data[len(part):]
			if err := stream.Send(&linkv1.PackPart{Number: n, Data: part, Last: len(data) == 0}); err != nil {
				return err
			}
			if len(data) == 0 {
				break
			}
		}
	}
	return nil
}
