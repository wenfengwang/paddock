// SPDX-License-Identifier: AGPL-3.0-only

package sandboxfake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type Fake struct {
	mu        sync.Mutex
	sandboxes map[string]*Sandbox
	served    []*grpc.Server
	ExecGate  chan struct{}
	Unblock   chan struct{}
	OnTree    func(sandboxID, call string)
}

func New() *Fake { return &Fake{sandboxes: map[string]*Sandbox{}} }

type Sandbox struct {
	f  *Fake
	id string

	mu      sync.Mutex
	files   map[string][]byte
	ptys    map[string]*pty
	holds   []string
	aborted []string
	watches map[chan *svcv1.WatchChange]bool
	srv     *grpc.Server
	conn    *grpc.ClientConn
	tree    [][]byte
	gate    <-chan struct{}
	treeErr error
	read    *svcv1.ReadTreeRequest
	header  *svcv1.WriteTreeHeader
	written []byte
}

func (s *Sandbox) SetTree(chunks [][]byte, gate <-chan struct{}, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tree, s.gate, s.treeErr = chunks, gate, err
}

func (s *Sandbox) TreeRead() *svcv1.ReadTreeRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read
}

func (s *Sandbox) TreeWritten() (*svcv1.WriteTreeHeader, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.header, s.written
}

func (s *Sandbox) onTree(call string) {
	if h := s.f.OnTree; h != nil {
		h(s.id, call)
	}
}

func (g server) ReadTree(r *svcv1.ReadTreeRequest, stream svcv1.Runtime_ReadTreeServer) error {
	g.s.mu.Lock()
	g.s.read = r
	chunks, gate, treeErr := g.s.tree, g.s.gate, g.s.treeErr
	g.s.mu.Unlock()
	g.s.onTree("ReadTree")
	for _, c := range chunks {
		if gate != nil {
			select {
			case <-stream.Context().Done():
				return stream.Context().Err()
			case <-gate:
			}
		}
		if err := stream.Send(&svcv1.TreeChunk{Data: c}); err != nil {
			return err
		}
	}
	return treeErr
}

func (g server) WriteTree(stream svcv1.Runtime_WriteTreeServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	h := first.GetHeader()
	if h == nil {
		return status.Error(codes.InvalidArgument, "the first message must be the header")
	}
	g.s.onTree("WriteTreeOpen")
	var buf bytes.Buffer
	for {
		m, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		buf.Write(m.GetData())
	}
	g.s.mu.Lock()
	g.s.header, g.s.written = h, buf.Bytes()
	g.s.mu.Unlock()
	g.s.onTree("WriteTree")
	return stream.SendAndClose(&svcv1.WriteTreeResponse{Bytes: int64(buf.Len())})
}

type pty struct {
	info     *svcv1.Pty
	open     *svcv1.OpenPtyRequest
	out      bytes.Buffer
	attached map[chan []byte]bool
	exited   chan struct{}
}

func (f *Fake) Sandbox(id string) *Sandbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sandboxes[id]
	if s == nil {
		s = &Sandbox{f: f, id: id, files: map[string][]byte{}, ptys: map[string]*pty{}, watches: map[chan *svcv1.WatchChange]bool{}}
		f.sandboxes[id] = s
	}
	return s
}

func (f *Fake) Conn(_ context.Context, id string) (grpc.ClientConnInterface, error) {
	s := f.Sandbox(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return s.conn, nil
	}
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	svcv1.RegisterRuntimeServer(srv, server{s: s})
	go srv.Serve(lis)
	conn, err := grpc.NewClient("passthrough:///sandbox", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		srv.Stop()
		return nil, err
	}
	s.srv, s.conn = srv, conn
	return conn, nil
}

func (f *Fake) Serve(id string, lis net.Listener) {
	s := f.Sandbox(id)
	srv := grpc.NewServer()
	svcv1.RegisterRuntimeServer(srv, server{s: s})
	go srv.Serve(lis)
	f.mu.Lock()
	f.served = append(f.served, srv)
	f.mu.Unlock()
}

func (f *Fake) Down(id string) {
	s := f.Sandbox(id)
	s.mu.Lock()
	srv, conn := s.srv, s.conn
	s.srv, s.conn = nil, nil
	s.mu.Unlock()
	if srv != nil {
		srv.Stop()
		conn.Close()
	}
}

func (f *Fake) Close() {
	f.mu.Lock()
	ids := make([]string, 0, len(f.sandboxes))
	for id := range f.sandboxes {
		ids = append(ids, id)
	}
	served := f.served
	f.served = nil
	f.mu.Unlock()
	for _, srv := range served {
		srv.Stop()
	}
	for _, id := range ids {
		f.Down(id)
	}
}

func (s *Sandbox) Holds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.holds...)
}

func (s *Sandbox) hold(what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holds = append(s.holds, what)
}

func (s *Sandbox) Aborted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.aborted...)
}

func (s *Sandbox) File(path string) (content []byte, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.files[path]
	return b, ok
}

func (s *Sandbox) Change(path, kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.watches {
		select {
		case ch <- &svcv1.WatchChange{Path: path, Kind: kind}:
		default:
		}
	}
}

func (s *Sandbox) Watches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.watches)
}

type server struct {
	svcv1.UnimplementedRuntimeServer
	s *Sandbox
}

func registered(ctx context.Context) error {
	return grpc.SendHeader(ctx, metadata.MD{})
}

func (g server) ListEntries(ctx context.Context, r *svcv1.ListEntriesRequest) (*svcv1.ListEntriesResponse, error) {
	g.s.hold("file ListEntries")
	if err := registered(ctx); err != nil {
		return nil, err
	}
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	dir := strings.TrimSuffix(r.GetPath(), "/") + "/"
	out := &svcv1.ListEntriesResponse{}
	for p, b := range g.s.files {
		if name, ok := strings.CutPrefix(p, dir); ok && !strings.Contains(name, "/") {
			out.Entries = append(out.Entries, &svcv1.FileEntry{Name: name, Path: p, Type: "file", Size: int64(len(b)), Mode: 0o644})
		}
	}
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Path < out.Entries[j].Path })
	var page []*svcv1.FileEntry
	for _, e := range out.Entries {
		if e.Path <= r.GetAfter() {
			continue
		}
		if r.GetLimit() > 0 && len(page) == int(r.GetLimit()) {
			out.More = true
			break
		}
		page = append(page, e)
	}
	out.Entries = page
	return out, nil
}

func (g server) ReadFile(r *svcv1.ReadFileRequest, stream svcv1.Runtime_ReadFileServer) error {
	g.s.hold("file ReadFile")
	if err := stream.SendHeader(metadata.MD{}); err != nil {
		return err
	}
	b, ok := g.s.File(r.GetPath())
	if !ok {
		return status.Errorf(codes.NotFound, "%s: no such file", r.GetPath())
	}
	return stream.Send(&svcv1.ReadFileChunk{Entry: &svcv1.FileEntry{Name: path.Base(r.GetPath()), Path: r.GetPath(), Type: "file", Size: int64(len(b)), Mode: 0o644}, Data: b})
}

func (g server) WriteFile(stream svcv1.Runtime_WriteFileServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	g.s.hold("file WriteFile")
	if err := stream.SendHeader(metadata.MD{}); err != nil {
		return err
	}
	var buf bytes.Buffer
	for {
		m, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			g.s.mu.Lock()
			g.s.aborted = append(g.s.aborted, "WriteFile")
			g.s.mu.Unlock()
			return err
		}
		buf.Write(m.GetData())
	}
	g.s.mu.Lock()
	g.s.files[first.GetHeader().GetPath()] = buf.Bytes()
	g.s.mu.Unlock()
	return stream.SendAndClose(&svcv1.WriteFileResponse{})
}

func (g server) DeletePath(ctx context.Context, r *svcv1.DeletePathRequest) (*svcv1.DeletePathResponse, error) {
	g.s.hold("file DeletePath")
	if err := registered(ctx); err != nil {
		return nil, err
	}
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if _, ok := g.s.files[r.GetPath()]; !ok {
		return nil, status.Errorf(codes.NotFound, "%s: no such file", r.GetPath())
	}
	delete(g.s.files, r.GetPath())
	return &svcv1.DeletePathResponse{}, nil
}

func (g server) Exec(r *svcv1.ExecRequest, stream svcv1.Runtime_ExecServer) error {
	g.s.hold("exec start")
	defer g.s.hold("exec end")
	if err := stream.SendHeader(metadata.MD{}); err != nil {
		return err
	}
	if gate := g.s.f.ExecGate; gate != nil {
		select {
		case <-gate:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	if len(r.GetCommand()) == 0 {
		return status.Error(codes.InvalidArgument, "no command")
	}
	start := time.Now()
	args := strings.Join(r.GetCommand()[1:], " ")
	code := int32(0)
	switch r.GetCommand()[0] {
	case "echo":
		if err := stream.Send(&svcv1.ExecFrame{Frame: &svcv1.ExecFrame_Stdout{Stdout: args + "\n"}}); err != nil {
			return err
		}
	case "fail":
		if err := stream.Send(&svcv1.ExecFrame{Frame: &svcv1.ExecFrame_Stderr{Stderr: args + "\n"}}); err != nil {
			return err
		}
		code = 1
	case "wait":
		<-stream.Context().Done()
		return stream.Context().Err()
	case "block":
		select {
		case <-g.s.f.Unblock:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	default:
		code = 127
	}
	return stream.Send(&svcv1.ExecFrame{Frame: &svcv1.ExecFrame_Exit{Exit: &svcv1.ExecExit{ExitCode: &code, DurationMs: time.Since(start).Milliseconds()}}})
}

func (g server) OpenPty(ctx context.Context, r *svcv1.OpenPtyRequest) (*svcv1.Pty, error) {
	g.s.hold("pty open")
	if err := registered(ctx); err != nil {
		return nil, err
	}
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if p := g.s.ptys[r.GetId()]; p != nil {
		if fmt.Sprint(p.open.GetCommand(), p.open.GetCols(), p.open.GetRows()) != fmt.Sprint(r.GetCommand(), r.GetCols(), r.GetRows()) {
			return nil, status.Errorf(codes.AlreadyExists, "pty %s exists with another request", r.GetId())
		}
		return p.info, nil
	}
	p := &pty{open: r, attached: map[chan []byte]bool{}, exited: make(chan struct{}),
		info: &svcv1.Pty{Id: r.GetId(), Command: r.GetCommand(), Cwd: "/home/user/workspace", Cols: r.GetCols(), Rows: r.GetRows(), State: "running", CreatedAt: timestamppb.Now()}}
	g.s.ptys[r.GetId()] = p
	return p.info, nil
}

func (g server) ListPtys(context.Context, *svcv1.ListPtysRequest) (*svcv1.ListPtysResponse, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	out := &svcv1.ListPtysResponse{}
	for _, p := range g.s.ptys {
		out.Ptys = append(out.Ptys, p.info)
	}
	sort.Slice(out.Ptys, func(i, j int) bool { return out.Ptys[i].Id < out.Ptys[j].Id })
	return out, nil
}

func (g server) GetPty(_ context.Context, r *svcv1.GetPtyRequest) (*svcv1.Pty, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	p := g.s.ptys[r.GetId()]
	if p == nil {
		return nil, status.Errorf(codes.NotFound, "no pty %s", r.GetId())
	}
	return p.info, nil
}

func (g server) ClosePty(ctx context.Context, r *svcv1.ClosePtyRequest) (*svcv1.ClosePtyResponse, error) {
	g.s.hold("pty close")
	if err := registered(ctx); err != nil {
		return nil, err
	}
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	p := g.s.ptys[r.GetId()]
	if p == nil {
		return nil, status.Errorf(codes.NotFound, "no pty %s", r.GetId())
	}
	if p.info.State == "running" {
		code := int32(0)
		p.info.State, p.info.ExitCode = "exited", &code
		close(p.exited)
	}
	return &svcv1.ClosePtyResponse{}, nil
}

func (g server) AttachPty(stream svcv1.Runtime_AttachPtyServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	g.s.mu.Lock()
	p := g.s.ptys[first.GetAttach().GetId()]
	g.s.mu.Unlock()
	if p == nil {
		return status.Errorf(codes.NotFound, "no pty %s", first.GetAttach().GetId())
	}
	g.s.hold("pty attach")
	defer g.s.hold("pty detach")
	if err := stream.SendHeader(metadata.MD{}); err != nil {
		return err
	}
	out := make(chan []byte, 64)
	g.s.mu.Lock()
	scrollback := append([]byte(nil), p.out.Bytes()...)
	p.attached[out] = true
	p.info.Attached++
	g.s.mu.Unlock()
	defer func() {
		g.s.mu.Lock()
		delete(p.attached, out)
		p.info.Attached--
		g.s.mu.Unlock()
	}()
	if len(scrollback) > 0 {
		if err := stream.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Data{Data: scrollback}}); err != nil {
			return err
		}
	}
	in := make(chan error, 1)
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				in <- err
				return
			}
			if d := m.GetData(); len(d) > 0 {
				g.s.hold("pty io")
				g.s.mu.Lock()
				p.out.Write(d)
				for ch := range p.attached {
					select {
					case ch <- append([]byte(nil), d...):
					default:
					}
				}
				g.s.mu.Unlock()
			}
		}
	}()
	for {
		select {
		case d := <-out:
			if err := stream.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Data{Data: d}}); err != nil {
				return err
			}
		case <-p.exited:
			return stream.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Exit{Exit: &svcv1.PtyExit{ExitCode: p.info.ExitCode}}})
		case err := <-in:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (g server) Watch(r *svcv1.WatchRequest, stream svcv1.Runtime_WatchServer) error {
	if !strings.HasPrefix(r.GetPath(), "/") {
		return status.Errorf(codes.InvalidArgument, "%q is not an absolute path", r.GetPath())
	}
	ch := make(chan *svcv1.WatchChange, 64)
	g.s.mu.Lock()
	g.s.watches[ch] = true
	g.s.mu.Unlock()
	defer func() {
		g.s.mu.Lock()
		delete(g.s.watches, ch)
		g.s.mu.Unlock()
	}()
	if err := stream.Send(&svcv1.WatchFrame{Frame: &svcv1.WatchFrame_Resync{Resync: &svcv1.WatchResync{}}}); err != nil {
		return err
	}
	for {
		select {
		case c := <-ch:
			if err := stream.Send(&svcv1.WatchFrame{Frame: &svcv1.WatchFrame_Change{Change: c}}); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		}
	}
}
