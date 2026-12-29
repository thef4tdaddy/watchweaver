package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiagnosticsPage(t *testing.T) {
	a := app(t)
	p := "/api/v1/ingest/jellyfin/events"
	e := fixture("test")
	for _, token := range []string{push, push, "wrong"} {
		request(a, "POST", p, token, e)
	}
	e.Item.ID = "conflict"
	request(a, "POST", p, push, e)
	if w := request(a, "GET", "/diagnostics", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/diagnostics", admin, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "1 new") || !strings.Contains(w.Body.String(), "Durable totals") {
		t.Fatal(w.Code, w.Body)
	}
	s := a.pushHealth
	if s.Accepted != 1 || s.Duplicates != 1 || s.Unauthorized != 1 || s.Rejected != 1 || s.LastError != "event_conflict" {
		t.Fatal(s)
	}
	totals, err := a.serverTotals(context.Background())
	if err != nil || len(totals) != 1 || totals[0].Events != 1 || totals[0].PushFirst != 1 {
		t.Fatal(totals, err)
	}
}

func TestRemoteRecovery(t *testing.T) {
	a := app(t)
	var connections atomic.Int32
	e := fixture("replayed")
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	recovered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connections.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: hello\ndata: {\"protocol_version\":1}\n\nevent: watchweaver.event\ndata: %s\n\n", raw)
		if n == 1 {
			return
		}
		fmt.Fprint(w, "event: watchweaver.event\ndata: bad-json\n\n")
		other := fixture("filtered")
		other.User.ID = "other-user"
		filtered, _ := json.Marshal(other)
		fmt.Fprintf(w, "event: watchweaver.event\ndata: %s\n\nevent: ping\ndata: {}\n\n", filtered)
		w.(http.Flusher).Flush()
		if n == 2 {
			close(recovered)
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.runRemote(ctx, RemoteConfig{Name: "remote", URL: server.URL, APIKey: "key", ServerID: "s", UserIDs: []string{"u"}, AllowHTTP: true})
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-recovered:
	case <-time.After(10 * time.Second):
		t.Fatal("did not reconnect")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		s := a.remotes["remote"]
		a.mu.Unlock()
		if s.Accepted == 1 && s.Duplicates == 1 && s.Filtered == 1 && s.Rejected == 1 && s.Recoveries == 1 {
			if !s.PotentialGap || s.Attempts != 2 || s.Failures != 1 || s.LastError != "stream_closed" || s.LastRejection != "invalid_json" || s.LastActivity.IsZero() || !s.NextRetry.IsZero() {
				t.Fatal(s)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(s)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var n int
	if err := a.db.QueryRow("SELECT count(*) FROM events").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
