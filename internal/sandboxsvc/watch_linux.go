// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	watchMask = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB |
		unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_ONLYDIR

	coalesce = 100 * time.Millisecond
)

type watcher struct {
	f    *os.File
	fd   int
	root string
	dirs map[int]string
}

func newWatcher(root string) (*watcher, error) {
	fi, err := os.Stat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, status.Errorf(codes.NotFound, "watch: %s does not exist", root)
	case err != nil:
		return nil, status.Errorf(codes.PermissionDenied, "watch: %v", err)
	case !fi.IsDir():
		return nil, status.Errorf(codes.FailedPrecondition, "watch: %s is not a directory", root)
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "watch: %v", err)
	}
	w := &watcher{f: os.NewFile(uintptr(fd), "inotify"), fd: fd, root: root, dirs: map[int]string{}}
	if err := w.add(root, nil); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *watcher) close() { w.f.Close() }

// add watches a directory and all below it, and tells what is there already.
func (w *watcher) add(dir string, found func(path string)) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p != dir && found != nil {
			found(p)
		}
		if !d.IsDir() {
			return nil
		}
		wd, err := unix.InotifyAddWatch(w.fd, p, watchMask)
		switch {
		case errors.Is(err, unix.ENOSPC):
			return status.Errorf(codes.ResourceExhausted, "watch: no inotify watch is left for %s (fs.inotify.max_user_watches)", p)
		case err != nil:
			return fs.SkipDir
		}
		w.dirs[wd] = p
		return nil
	})
}

// next waits for a change, and answers it with those of the next 100 ms, one for each path.
func (w *watcher) next() (news []change, err error) {
	at := map[string]int{}
	note := func(path, kind, to string) {
		i, noted := at[path]
		if !noted {
			i, news = len(news), append(news, change{})
			at[path] = i
		}
		if news[i].kind != "created" || kind != "modified" {
			news[i] = change{path, kind, to}
		}
	}
	created := func(path string) { note(path, "created", "") }
	moved, lost := map[uint32]string{}, false
	w.f.SetReadDeadline(time.Time{})
	for buf, first := make([]byte, 64<<10), true; ; first = false {
		n, err := w.f.Read(buf)
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded) && lost:
			return []change{{}}, w.add(w.root, nil) // with the directories that were made meanwhile
		case errors.Is(err, os.ErrDeadlineExceeded):
			return news, nil
		case err != nil:
			return nil, status.Errorf(codes.Internal, "watch: %v", err)
		case first:
			w.f.SetReadDeadline(time.Now().Add(coalesce))
		}
		for b := buf[:n]; len(b) > 0; {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&b[0]))
			end := unix.SizeofInotifyEvent + int(ev.Len)
			name := strings.TrimRight(string(b[unix.SizeofInotifyEvent:end]), "\x00")
			b = b[end:]
			dir, known := w.dirs[int(ev.Wd)]
			is := func(kind uint32) bool { return ev.Mask&kind != 0 }
			if is(unix.IN_IGNORED) {
				delete(w.dirs, int(ev.Wd))
			}
			if lost = lost || is(unix.IN_Q_OVERFLOW); !known || name == "" {
				continue
			}
			p := filepath.Join(dir, name)
			switch from := moved[ev.Cookie]; {
			case is(unix.IN_CREATE):
				created(p)
				err = w.add(p, created)
			case is(unix.IN_MOVED_TO) && from != "":
				note(from, "moved", p)
				err = w.add(p, nil)
			case is(unix.IN_MOVED_TO):
				created(p)
				err = w.add(p, nil)
			case is(unix.IN_MOVED_FROM):
				moved[ev.Cookie] = p
				note(p, "deleted", "")
			case is(unix.IN_DELETE):
				note(p, "deleted", "")
			default:
				note(p, "modified", "")
			}
			if err != nil {
				return nil, err
			}
		}
	}
}
