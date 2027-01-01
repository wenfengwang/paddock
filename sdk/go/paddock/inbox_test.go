// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
)

func TestInboxEntriesAndTheirEvents(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"GET /v1/agents/agt_1/inbox":                                     {200, "page:InboxEntry/webhook.json"},
		"GET /v1/agents/agt_1/inbox?limit=1":                             {200, "page:InboxEntry/schedule.json"},
		"GET /v1/agents/agt_1/inbox/github/events":                       {200, "page:InboxEvent/done.json"},
		"GET /v1/agents/agt_1/inbox/github/events?limit=2&status=failed": {200, "page:InboxEvent/failed.json"},
	})
	inbox := c.Agent("agt_1").Inbox
	entries, err := Collect(inbox.List(t.Context(), ListOptions{}))
	if err != nil || len(entries) != 1 || entries[0].Name != "github" || entries[0].URL == nil || entries[0].FailedEvents != 1 {
		t.Fatalf("entries %+v %v", entries, err)
	}
	page, err := inbox.ListPage(t.Context(), ListOptions{Limit: 1})
	if err != nil || len(page.Data) != 1 || page.Data[0].NextRunAt == nil || page.Data[0].URL != nil {
		t.Fatalf("page %+v %v", page, err)
	}
	done, err := inbox.EventsPage(t.Context(), "github", InboxEventListOptions{})
	if err != nil || len(done.Data) != 1 || done.Data[0].Status != InboxEventStatusDone || len(done.Data[0].SessionIDs) != 1 {
		t.Fatalf("events %+v %v", done, err)
	}
	failed, err := Collect(inbox.Events(t.Context(), "github", InboxEventListOptions{Status: InboxEventStatusFailed, ListOptions: ListOptions{Limit: 2}}))
	if err != nil || len(failed) != 1 || failed[0].Number != 3 || failed[0].Error == nil {
		t.Fatalf("failed events %+v %v", failed, err)
	}
	if len(f.got) != 4 {
		t.Errorf("routes %q", f.got)
	}
}

func TestInboxRerun(t *testing.T) {
	var bodies, keys []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies, keys = append(bodies, r.URL.Path+" "+string(b)), append(keys, r.Header.Get("Idempotency-Key"))
		if len(bodies) == 3 {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[` + string(fixture(t, "InboxEvent/queued.json")) + `]}`))
	}), Options{})
	inbox := c.Agent("agt_1").Inbox
	for _, req := range []RerunInboxRequest{{}, {Event: Ptr(int64(5))}} {
		queued, err := inbox.Rerun(t.Context(), "github", req)
		if err != nil || len(queued) != 1 || queued[0].Number != 5 || queued[0].Status != InboxEventStatusQueued {
			t.Fatalf("rerun %+v %v", queued, err)
		}
	}
	var apiErr *APIError
	if queued, err := inbox.Rerun(t.Context(), "github", RerunInboxRequest{Event: Ptr(int64(9))}); !errors.As(err, &apiErr) || apiErr.Status != 404 || queued != nil {
		t.Fatalf("rerun of no event: %+v %v", queued, err)
	}
	if want := []string{
		`/v1/agents/agt_1/inbox/github/rerun {"event":null}`,
		`/v1/agents/agt_1/inbox/github/rerun {"event":5}`,
		`/v1/agents/agt_1/inbox/github/rerun {"event":9}`,
	}; !slices.Equal(bodies, want) {
		t.Errorf("bodies %q", bodies)
	}
	if slices.Contains(keys, "") {
		t.Errorf("a rerun without an Idempotency-Key: %q", keys)
	}
}
