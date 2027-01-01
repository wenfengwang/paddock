// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/statusdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	keepRecords     = 1000
	keepRecordBytes = 200 << 20
	keepRemoved     = 30 * 24 * time.Hour
)

// records keeps status/inbox for the agent. A record is read, changed and written in one step. While its event runs it is
// in going as well, so that it is whole when its file could not be written or the agent has removed it.
type records struct {
	dir  string
	user *account.User
	log  *slog.Logger
	now  func() time.Time

	mu     sync.Mutex
	mended bool
	going  map[string]*record
}

type input struct {
	request *linkv1.InboxRequest
	tick    *tick
}

func newRecords(o Options) *records {
	return &records{dir: filepath.Join(o.Home, statusdir.Dir, "inbox"), user: o.User, log: o.Log, now: o.Clock.Now, going: map[string]*record{}}
}

// do runs f, which reads and writes records. No run depends on its record, so what fails is only told.
func (r *records) do(f func() error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.user.Do(func() error {
		err := errors.Join(statusdir.MakeDir(filepath.Dir(r.dir)), statusdir.MakeDir(r.dir))
		if !r.mended {
			r.mended = true
			err = errors.Join(err, r.mend())
		}
		return errors.Join(err, f())
	}); err != nil {
		r.log.Warn("inbox: status/inbox is incomplete", "err", err)
	}
}

// mend tells of the runs that were going when paddockd stopped. Their events run again, but for questions: nobody waits
// for the answer any more.
func (r *records) mend() error {
	files, err := fs.Glob(os.DirFS(r.dir), "*/*.json")
	for _, file := range files {
		file = filepath.Join(r.dir, strings.TrimSuffix(file, ".json"))
		if statusOf(file) != statusRunning {
			continue
		}
		if rec := readRecord(file); rec != nil {
			rec.cut()
			err = errors.Join(err, rec.save())
		}
	}
	return err
}

var statusLine = regexp.MustCompile(`"status": "(\w+)"`)

// statusOf reads the head of a record. What follows can be megabytes.
func statusOf(file string) string {
	f, err := os.Open(file + ".json")
	if err != nil {
		return ""
	}
	defer f.Close()
	b := make([]byte, 128)
	n, _ := f.Read(b)
	if m := statusLine.FindSubmatch(b[:n]); m != nil {
		return string(m[1])
	}
	return ""
}

func readRecord(file string) *record {
	rec := &record{file: file}
	if b, err := os.ReadFile(file + ".json"); err != nil || json.Unmarshal(b, rec) != nil {
		return nil
	}
	return rec
}

func (r *records) record(name string, number int64) *record {
	file := filepath.Join(r.dir, name, fmt.Sprintf("%06d", number))
	if rec := r.going[file]; rec != nil {
		return rec
	}
	if rec := readRecord(file); rec != nil {
		return rec
	}
	return &record{Number: number, Runs: []*recordRun{}, file: file}
}

func (r *record) save() error {
	if len(r.body) > 0 {
		if err := statusdir.Replace(r.file+".body", r.body); err != nil {
			return err
		}
		r.body = nil
	}
	return statusdir.Replace(r.file+".json", statusdir.Encode(r))
}

// begin writes down that a run starts, and answers what its function gets. An event that was finished comes without its
// input when it runs again, and takes it from its record.
func (r *records) begin(ev *linkv1.InboxEvent, commit, at string) (rec *record, run *recordRun, in *input) {
	r.do(func() error {
		rec = r.record(ev.GetRef().GetName(), ev.GetRef().GetNumber())
		r.going[rec.file] = rec
		in = rec.input(ev, at)
		run = rec.start(commit, at)
		return rec.save()
	})
	return rec, run, in
}

func (r *records) end(rec *record, run *recordRun, fin *linkv1.FinishInboxRunRequest, output string, fail *failure) {
	r.do(func() error {
		run.end(fin, output)
		rec.conclude(run, fail)
		return rec.save()
	})
}

func (r *records) answered(rec *record, run *recordRun, sent []*linkv1.InboxDelivery, fail *failure) {
	r.do(func() error {
		run.delivered(sent)
		if rec.conclude(run, fail) {
			delete(r.going, rec.file)
		}
		return errors.Join(rec.save(), r.prune(filepath.Dir(rec.file)))
	})
}

// state writes what the gateway says of the entries and of events that do not run here, and removes what is not listed.
func (r *records) state(st *linkv1.InboxState, listed map[string]bool) {
	r.do(func() (err error) {
		for _, e := range st.GetEntries() {
			listed[e.GetName()] = true
			err = errors.Join(err, statusdir.Replace(filepath.Join(r.dir, e.GetName()+".json"), statusdir.Encode(entryRecord{Name: e.GetName(),
				File: e.GetFile(), Status: e.GetStatus(), URL: e.Url, NextRunAt: e.NextRunAt, Commit: e.GetCommit(),
				QueuedEvents: e.GetQueuedEvents(), FailedEvents: e.GetFailedEvents(), Error: e.Error})))
		}
		changed := map[string]bool{}
		for _, e := range st.GetEvents() {
			rec := r.record(e.GetName(), e.GetNumber())
			if r.going[rec.file] != nil {
				continue
			}
			rec.Status, rec.Reason, rec.ReceivedAt = e.GetStatus(), e.GetReason(), cmp.Or(rec.ReceivedAt, e.GetReceivedAt())
			if rec.Request == nil {
				rec.Request = requested(e.GetRequest())
			}
			err, changed[filepath.Dir(rec.file)] = errors.Join(err, rec.save()), true
		}
		for dir := range changed {
			err = errors.Join(err, r.prune(dir))
		}
		return errors.Join(err, r.tidy(listed))
	})
}

func (r *records) tidy(listed map[string]bool) (err error) {
	all, _ := os.ReadDir(r.dir)
	for _, f := range all {
		name, isEntry := strings.CutSuffix(f.Name(), ".json")
		dir := filepath.Join(r.dir, name)
		switch {
		case listed[name]:
		case isEntry:
			os.Chtimes(dir, r.now(), r.now())
			err = errors.Join(err, os.Remove(dir+".json"))
		case f.IsDir():
			if fi, infoErr := f.Info(); infoErr == nil && r.now().Sub(fi.ModTime()) > keepRemoved {
				err = errors.Join(err, os.RemoveAll(dir))
			}
		}
	}
	return err
}

// prune keeps the latest records of an entry. Those that are finished go first, and an event that runs keeps its own.
func (r *records) prune(dir string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	sizes, total := map[string]int64{}, int64(0)
	for _, f := range files {
		number, _, _ := strings.Cut(f.Name(), ".")
		if fi, err := f.Info(); err == nil && number != "" {
			sizes[number] += fi.Size()
			total += fi.Size()
		}
	}
	for _, unfinished := range []bool{false, true} {
		for _, n := range slices.SortedFunc(maps.Keys(sizes), func(a, b string) int { return cmp.Or(len(a)-len(b), strings.Compare(a, b)) }) {
			if len(sizes) <= keepRecords && total <= keepRecordBytes {
				return nil
			}
			file := filepath.Join(dir, n)
			if st := statusOf(file); r.going[file] != nil || !unfinished && st != statusDone && st != statusDropped {
				continue
			}
			for _, ext := range []string{".json", ".body"} {
				if err := os.Remove(file + ext); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			total -= sizes[n]
			delete(sizes, n)
		}
	}
	return nil
}
