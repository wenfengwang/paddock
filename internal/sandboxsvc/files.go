// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const readChunk = 64 << 10

var (
	errNotAbsolute  = errors.New("not absolute")
	errOutside      = errors.New("resolves outside the computer")
	errRoot         = errors.New("the root cannot be removed")
	errNotFile      = errors.New("not_a_file")
	errNotDirectory = errors.New("not_a_directory")
)

func fileError(p string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	code, reason := codes.Internal, ""
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP),
		strings.HasSuffix(err.Error(), "too many links"), strings.HasSuffix(err.Error(), "path escapes from parent"):
		code, reason = codes.NotFound, "not_found: "
	case errors.Is(err, fs.ErrPermission), errors.Is(err, errOutside), errors.Is(err, errRoot):
		code, reason = codes.PermissionDenied, "not_permitted: "
	case errors.Is(err, errNotAbsolute), errors.Is(err, syscall.ENAMETOOLONG):
		code, reason = codes.InvalidArgument, "invalid: "
	case errors.Is(err, errNotFile), errors.Is(err, errNotDirectory):
		code = codes.FailedPrecondition
	case errors.Is(err, syscall.EISDIR), errors.Is(err, fs.ErrExist):
		return status.Errorf(codes.FailedPrecondition, "%s: directory", p)
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		full, derr := status.Newf(codes.ResourceExhausted, "%s: no_space: %v", p, err).WithDetails(&errdetails.ErrorInfo{Reason: sandboxerr.ReasonNoSpace})
		if derr == nil {
			return full.Err()
		}
	}
	return status.Errorf(code, "%s: %s%v", p, reason, err)
}

// locate finds a sandbox path on the machine. Shown is how the sandbox spells it.
func (s *Service) locate(p string) (shown, host string, err error) {
	if !filepath.IsAbs(p) {
		return p, "", errNotAbsolute
	}
	host = sandboxlayout.HostPath(s.cfg.Root, p)
	return s.inside(host), host, nil
}

// follow resolves the links of a path on the machine. None leads out of the sandbox's directory.
func (s *Service) follow(host string) (string, error) {
	real, err := sandboxlayout.RealPath(host)
	if err != nil {
		return "", err
	}
	if _, ok := sandboxlayout.Within(s.root, real); !ok {
		return "", errOutside
	}
	return real, nil
}

func (s *Service) find(p string) (shown, host string, err error) {
	if shown, host, err = s.locate(p); err == nil {
		host, err = s.follow(host)
	}
	if fi, no := os.Stat(host); no == nil && !fi.IsDir() && strings.HasPrefix(host, "/proc/") {
		err = errNotFile // the environment of a process has the secrets
	}
	return shown, host, err
}

func fileType(m fs.FileMode) string {
	switch m.Type() {
	case 0:
		return "file"
	case fs.ModeDir:
		return "directory"
	case fs.ModeSymlink:
		return "symlink"
	}
	return "other"
}

// entry describes a file. A link has the size, the time and the mode of the file that it leads to.
func (s *Service) entry(host, shown string, fi fs.FileInfo) *svcv1.FileEntry {
	e := &svcv1.FileEntry{Name: path.Base(shown), Path: shown, Type: fileType(fi.Mode())}
	if e.Type == "symlink" {
		target, _ := os.Readlink(host)
		e.Target = &target
		if to, err := s.follow(host); err == nil {
			if at, err := os.Stat(to); err == nil {
				fi = at
				kind := fileType(fi.Mode())
				e.TargetType = &kind
			}
		}
	}
	if fi.Mode().IsRegular() {
		e.Size = fi.Size()
	}
	e.ModTime = timestamppb.New(fi.ModTime())
	e.Mode = uint32(fi.Sys().(*syscall.Stat_t).Mode) & 0o7777
	return e
}

type lister struct {
	s     *Service
	after string
	limit int
	page  *svcv1.ListEntriesResponse
}

// list adds the entries in the byte order of their paths, so what is in a directory comes where its name with a slash
// would be. It ends with fs.SkipAll when the page is full.
func (l *lister) list(host, shown string, depth int) error {
	entries, err := os.ReadDir(host)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		if e.IsDir() && depth > 1 {
			names = append(names, e.Name()+"/")
		}
	}
	slices.Sort(names)
	for _, name := range names {
		h, p := filepath.Join(host, name), path.Join(shown, name)
		if strings.HasSuffix(name, "/") {
			if p+"/" < l.after && !strings.HasPrefix(l.after, p+"/") {
				continue
			}
			if err := l.list(h, p, depth-1); status.Code(fileError(p, err)) == codes.Internal {
				return err
			}
			continue
		}
		fi, err := os.Lstat(h)
		if err != nil || p <= l.after {
			continue
		}
		if len(l.page.Entries) == l.limit {
			l.page.More = true
			return fs.SkipAll
		}
		l.page.Entries = append(l.page.Entries, l.s.entry(h, p, fi))
	}
	return nil
}

func (s *Service) ListEntries(ctx context.Context, r *svcv1.ListEntriesRequest) (*svcv1.ListEntriesResponse, error) {
	s.hold(ctx, true)
	p, host, err := s.find(r.GetPath())
	if err != nil {
		return nil, fileError(p, err)
	}
	if fi, err := os.Stat(host); err == nil && !fi.IsDir() {
		return nil, fileError(p, errNotDirectory)
	}
	l := lister{s: s, after: r.GetAfter(), limit: int(r.GetLimit()), page: &svcv1.ListEntriesResponse{}}
	if l.limit <= 0 {
		l.limit = math.MaxInt
	}
	if err := l.list(host, p, int(r.GetDepth())); err != nil && err != fs.SkipAll {
		return nil, fileError(p, err)
	}
	return l.page, nil
}

func (s *Service) ReadFile(r *svcv1.ReadFileRequest, stream grpc.ServerStreamingServer[svcv1.ReadFileChunk]) error {
	s.hold(stream.Context(), true)
	p, host, err := s.find(r.GetPath())
	if err != nil {
		return fileError(p, err)
	}
	fi, err := os.Stat(host)
	switch {
	case err != nil:
		return fileError(p, err)
	case fi.IsDir():
		return fileError(p, syscall.EISDIR)
	case !fi.Mode().IsRegular():
		return fileError(p, errNotFile)
	}
	f, err := os.OpenFile(host, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fileError(p, err)
	}
	defer f.Close()
	c, buf := &svcv1.ReadFileChunk{Entry: s.entry(host, p, fi)}, make([]byte, readChunk)
	for {
		n, err := f.Read(buf)
		c.Data = slices.Clone(buf[:n])
		if n > 0 || c.Entry != nil {
			if err := stream.Send(c); err != nil {
				return err
			}
			c = &svcv1.ReadFileChunk{}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fileError(p, err)
		}
	}
}

// upload is a stream that brings a header first and then content.
type upload[H any] interface {
	GetHeader() *H
	GetData() []byte
}

func header[M upload[H], H any](recv func() (M, error)) (*H, error) {
	first, err := recv()
	if err != nil {
		return nil, err
	}
	if h := first.GetHeader(); h != nil {
		return h, nil
	}
	return nil, status.Error(codes.InvalidArgument, "the first message is the header")
}

// content hands on the content up to its end, or until take has enough and says io.EOF.
func content[M upload[H], H any](recv func() (M, error), take func([]byte) error) error {
	for {
		m, err := recv()
		if err == nil && m.GetHeader() != nil {
			err = status.Error(codes.InvalidArgument, "a second header")
		}
		if err == nil {
			err = take(m.GetData())
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (s *Service) WriteFile(stream grpc.ClientStreamingServer[svcv1.WriteFileRequest, svcv1.WriteFileResponse]) error {
	h, err := header(stream.Recv)
	if err != nil {
		return err
	}
	s.hold(stream.Context(), true)
	p, host, err := s.find(h.GetPath())
	if err == nil {
		err = os.MkdirAll(filepath.Dir(host), 0o755)
	}
	if err != nil {
		return fileError(p, err)
	}
	var f *os.File
	if h.GetWhole() {
		f, err = s.unfinished(filepath.Dir(host))
	} else {
		f, err = os.OpenFile(host, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o644)
	}
	if err != nil {
		return fileError(p, err)
	}
	if err = f.Chmod(0o644); err == nil {
		err = content(stream.Recv, func(b []byte) error {
			_, err := f.Write(b)
			return err
		})
	}
	err = errors.Join(err, f.Close())
	if h.GetWhole() {
		defer os.Remove(f.Name())
		if err == nil {
			err = os.Rename(f.Name(), host)
		}
	}
	if err != nil {
		return fileError(p, err)
	}
	return stream.SendAndClose(&svcv1.WriteFileResponse{})
}

// unfinished is a new file for one that is to appear in dir whole. It lies beside dir, named by dir and by this
// process, and what a process that was killed has left there goes.
func (s *Service) unfinished(dir string) (*os.File, error) {
	beside, name := filepath.Dir(dir), "."+filepath.Base(dir)+"-"
	entries, err := os.ReadDir(beside)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if by, ok := strings.CutPrefix(e.Name(), name); ok && !strings.HasPrefix(by, s.start) {
			_ = os.Remove(filepath.Join(beside, e.Name()))
		}
	}
	return os.CreateTemp(beside, name+s.start+"-*")
}

func (s *Service) DeletePath(ctx context.Context, r *svcv1.DeletePathRequest) (*svcv1.DeletePathResponse, error) {
	s.hold(ctx, true)
	p, host, err := s.locate(r.GetPath())
	if p == "/" {
		err = errRoot
	}
	if err == nil {
		var dir string
		dir, err = s.follow(filepath.Dir(host))
		host = filepath.Join(dir, filepath.Base(host))
	}
	if err == nil {
		_, err = os.Lstat(host)
	}
	if err == nil {
		err = os.RemoveAll(host)
	}
	if err != nil {
		return nil, fileError(p, err)
	}
	return &svcv1.DeletePathResponse{}, nil
}
