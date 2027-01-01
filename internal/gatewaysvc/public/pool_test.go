// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
)

// slow is a client that takes nothing of its answer before goOn.
type slow struct {
	*httptest.ResponseRecorder
	answered, goOn chan struct{}
}

func (s slow) Write(b []byte) (int, error) {
	close(s.answered)
	<-s.goOn
	return s.ResponseRecorder.Write(b)
}

func TestASlowReaderOfHistoryHoldsUpNobody(t *testing.T) {
	e := newEnv(t, 2)
	e.createAgent(false)
	path := "/v1/sessions/" + e.session(`{}`) + "/history"
	reader, read := slow{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}, make(chan struct{})
	go func() {
		defer close(read)
		req := httptest.NewRequestWithContext(e.ctx, "GET", path, nil)
		asKey(req)
		e.srv.Config.Handler.ServeHTTP(reader, req)
	}()
	<-reader.answered
	e.readsBeside(path, "a slow client")
	close(reader.goOn)
	if <-read; reader.Code != http.StatusOK || !strings.Contains(reader.Body.String(), `"turns"`) {
		t.Errorf("the slow client got %d %s", reader.Code, reader.Body)
	}
}

func TestAnUploadTakesNoPlaceOfHistory(t *testing.T) {
	e := newEnv(t, 2)
	e.createAgent(false)
	session, uploaded := "/v1/sessions/"+e.session(`{}`), make(chan struct{})
	body, rest := io.Pipe()
	go func() {
		defer close(uploaded)
		req := httptest.NewRequestWithContext(e.ctx, "PUT", session+"/messages/"+ids.New("msg")+"/attachments/history", body)
		asKey(req)
		e.srv.Config.Handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	if _, err := rest.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	e.readsBeside(session+"/history", "the upload of a file named history")
	rest.Close()
	<-uploaded
}

func TestHistoryLeavesAPlaceForOtherReads(t *testing.T) {
	e := newEnv(t, 8)
	e.createAgent(false)
	session := "/v1/sessions/" + e.session(`{}`)
	held, err := e.db.Pool.Begin(e.ctx)
	if err == nil {
		_, err = held.Exec(e.ctx, `LOCK TABLE gw_live`)
	}
	if err != nil {
		t.Fatal(err)
	}
	var reads sync.WaitGroup
	for range 16 {
		reads.Go(func() { e.readsBeside(session+"/history", "others of history") })
	}
	reading := `SELECT count(*)::text FROM pg_locks WHERE relation = 'gw_live'::regclass AND NOT granted`
	for deadline := time.Now().Add(time.Minute); e.row(reading) < "5" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if n := e.row(reading); n != "5" {
		t.Errorf("%s of 16 reads of history read at once, want 5", n)
	}
	e.readsBeside(session+"/threads", "16 of history")
	if err := held.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	reads.Wait()
}

func (e *env) readsBeside(path, what string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+path, nil)
	asKey(req)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != http.StatusOK {
		e.t.Errorf("a read beside %s: %v, %v", what, res, err)
	}
}

func TestConcurrentReadsAndASendFinishOnATwoConnectionPool(t *testing.T) {
	e := newEnv(t, 2)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	e.partial(s, "trn_1", ids.New("msg"), "so far")

	ctx, cancel := context.WithTimeout(e.ctx, time.Minute)
	defer cancel()
	call := func(method, path, body string) error {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+path, rd)
		if err != nil {
			return err
		}
		asKey(req)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, raw)
		}
		return nil
	}
	const readers, rounds = 8, 5
	paths := []string{"/history", "/view", "/turns/trn_1"}
	errs := make(chan error, readers*rounds*len(paths)+1)
	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			for range rounds {
				for _, p := range paths {
					errs <- call("GET", "/v1/sessions/"+s+p, "")
				}
			}
		})
	}
	wg.Go(func() {
		errs <- call("POST", "/v1/sessions/"+s+"/messages", `{"message":{"text":"hi"}}`)
	})
	start := time.Now()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("after %s: %v", time.Since(start).Round(time.Millisecond), err)
		}
	}
}
