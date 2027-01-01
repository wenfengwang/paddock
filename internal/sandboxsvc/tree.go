// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/program"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

// budget is what a tree may still take of its cap.
type budget struct{ max, left int64 }

func (b *budget) take(n int64) error {
	if b.left -= n; b.left < 0 {
		return status.Errorf(codes.ResourceExhausted, "the tree is over its cap of %d bytes", b.max)
	}
	return nil
}

func (s *Service) tree(p string, maxBytes int64) (string, *budget, error) {
	if maxBytes <= 0 {
		return "", nil, status.Errorf(codes.InvalidArgument, "the tree's max_bytes %d is not positive", maxBytes)
	}
	if !filepath.IsAbs(p) {
		return "", nil, status.Errorf(codes.InvalidArgument, "the tree's path %q is not absolute", p)
	}
	return sandboxlayout.HostPath(s.cfg.Root, p), &budget{max: maxBytes, left: maxBytes}, nil
}

type sender func([]byte) error

func (f sender) Write(p []byte) (int, error) { return len(p), f(p) }

// ReadTree packs the tree itself, because the programs of the sandbox go on: libarchive's tar ends where a directory
// vanishes, and leaves out what comes after it.
func (s *Service) ReadTree(r *svcv1.ReadTreeRequest, stream grpc.ServerStreamingServer[svcv1.TreeChunk]) error {
	dir, budget, err := s.tree(r.GetPath(), r.GetMaxBytes())
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fileError(r.GetPath(), err)
	}
	defer root.Close()
	out := bufio.NewWriterSize(sender(func(b []byte) error { return stream.Send(&svcv1.TreeChunk{Data: slices.Clone(b)}) }), readChunk)
	defer out.Flush()
	w := tar.NewWriter(out)
	err = filepath.WalkDir(dir+"/", func(p string, e fs.DirEntry, err error) error {
		name, _ := filepath.Rel(dir, p)
		if name == "." {
			return err
		}
		if !slices.Contains(r.GetExclude(), name) {
			if err == nil {
				err = pack(w, budget, root, name)
			}
			if err = fileError(p, err); status.Code(err) != codes.NotFound {
				return err
			}
		}
		if e.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return fileError(r.GetPath(), err)
	}
	return w.Close()
}

// pack writes what stands under a name. It is not found if it has vanished, or is something else by now.
func pack(w *tar.Writer, b *budget, root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	h := &tar.Header{Name: name, Format: tar.FormatPAX}
	var data io.Reader
	switch info.Mode().Type() {
	case 0:
		f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.ENXIO) {
			return fs.ErrNotExist // a socket
		}
		if err != nil {
			return err
		}
		defer f.Close()
		if info, err = f.Stat(); err != nil || !info.Mode().IsRegular() {
			return err
		}
		h.Typeflag, h.Size, data = tar.TypeReg, info.Size(), io.MultiReader(f, zeros{})
	case fs.ModeDir:
		h.Typeflag = tar.TypeDir
	case fs.ModeSymlink:
		h.Typeflag = tar.TypeSymlink
		if h.Linkname, err = root.Readlink(name); errors.Is(err, syscall.EINVAL) {
			return fs.ErrNotExist // no link
		} else if err != nil {
			return err
		}
	default:
		return nil
	}
	h.Mode, h.ModTime = int64(info.Mode().Perm()), info.ModTime()
	if err := b.take(512 + h.Size); err != nil {
		return err
	}
	if err := w.WriteHeader(h); err != nil || h.Size == 0 {
		return err
	}
	_, err = io.CopyN(w, data, h.Size)
	return err
}

// zeros take the place of what a file has lost since its header was written.
type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

func (s *Service) WriteTree(stream grpc.ClientStreamingServer[svcv1.WriteTreeRequest, svcv1.WriteTreeResponse]) error {
	h, err := header(stream.Recv)
	if err != nil {
		return err
	}
	dir, budget, err := s.tree(h.GetPath(), h.GetMaxBytes())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fileError(h.GetPath(), err)
	}
	if h.GetRequireEmpty() {
		if err := s.requireEmpty(dir); err != nil {
			return fileError(h.GetPath(), err)
		}
	}
	said := &program.Tail{Limit: 2 << 10}
	unpack := program.Command(stream.Context(), "sh", "-c", `umask 0; exec tar -C "$0" -xf -`, dir)
	unpack.Env = append(os.Environ(), "LC_ALL=en_US.UTF-8") // on macOS, names that are not ASCII need it
	unpack.Stderr = said
	in, err := unpack.StdinPipe()
	if err == nil {
		err = unpack.Start()
	}
	if err != nil {
		return status.Errorf(codes.Internal, "tar: %v", err)
	}
	err = content(stream.Recv, func(b []byte) error {
		if err := budget.take(int64(len(b))); err != nil {
			return err
		}
		if _, err := in.Write(b); err != nil {
			return io.EOF // tar has ended, and says why
		}
		return nil
	})
	in.Close()
	if werr := unpack.Wait(); err == nil && werr != nil {
		err = status.Errorf(codes.Internal, "tar: %v: %s", werr, said)
	}
	if err == nil {
		err = rename(dir, h.GetRenames())
	}
	if err != nil {
		return fileError(h.GetPath(), err)
	}
	return stream.SendAndClose(&svcv1.WriteTreeResponse{Bytes: budget.max - budget.left})
}

// rename moves what is there to its new name. A link stays at the old one, for the paths that name it.
func rename(dir string, names map[string]string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for from, to := range names {
		link, err := filepath.Rel(path.Dir(from), to)
		if err == nil {
			err = root.Rename(from, to)
		}
		if err == nil {
			err = root.Symlink(link, from)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *Service) requireEmpty(dir string) error {
	return fs.WalkDir(os.DirFS(dir), ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		if e.Type().IsRegular() && !strings.Contains(name, "/") {
			ours, err := os.ReadFile(filepath.Join(s.cfg.Skel, name))
			if there, terr := os.ReadFile(filepath.Join(dir, name)); err == nil && terr == nil && bytes.Equal(there, ours) {
				return nil
			}
		}
		return status.Errorf(codes.FailedPrecondition, "the destination is not empty: %s", name)
	})
}
