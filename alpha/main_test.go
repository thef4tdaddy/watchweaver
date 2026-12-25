package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const push = "test-push-secret-012345678901234567890"
const admin = "test-admin-secret-01234567890123456789"

func fixture(id string) Event {
	return Event{SchemaVersion: 1, EventID: id, EventType: "played", OccurredAt: "2026-09-03T16:00:00Z", Server: Server{ID: "s", Version: "10.11.0"}, Plugin: Plugin{Version: "0.1.0", TargetABI: "10.11.0.0"}, User: User{ID: "u"}, Item: Item{ID: "i", Type: "movie", Title: "Movie"}, Playback: Playback{Played: true}}
}
func app(t testing.TB) *App {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "alpha.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &App{db: db, config: Config{PushToken: push, AdminToken: admin}, remotes: map[string]RemoteStatus{}}
}
func request(a *App, method, path, token string, e any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(e)
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+token)
	if v, ok := e.(Event); ok {
		r.Header.Set("Idempotency-Key", v.EventID)
	}
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w
}
func TestPushContract(t *testing.T) {
	a := app(t)
	p := "/api/v1/ingest/jellyfin/events"
	e := fixture("one")
	for _, x := range []struct {
		method, token string
		event         any
		want          int
	}{{"HEAD", push, nil, 204}, {"HEAD", admin, nil, 401}, {"POST", "wrong", e, 401}, {"POST", push, e, 202}, {"POST", push, e, 200}, {"POST", push, fixture("two"), 202}} {
		if w := request(a, x.method, p, x.token, x.event); w.Code != x.want {
			t.Fatalf("got %d want %d: %s", w.Code, x.want, w.Body)
		}
	}
	e.Item.ID = "other"
	if w := request(a, "POST", p, push, e); w.Code != 409 {
		t.Fatal(w.Code)
	}
	e = fixture("one")
	e.Server.ID = "other"
	if w := request(a, "POST", p, push, e); w.Code != 202 {
		t.Fatal(w.Code)
	}
	e = fixture("bad")
	e.Playback.Played = false
	if w := request(a, "POST", p, push, e); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/api/events", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/api/events", admin, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Movie") {
		t.Fatal(w.Code, w.Body)
	}
	if w := request(a, "GET", "/api/events/1", admin, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "event_id") {
		t.Fatal(w.Code, w.Body)
	}
	if w := request(a, "GET", "/api/events/1", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	var n int
	if err := a.db.QueryRow("SELECT count(*) FROM events").Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}
func TestEpisodeValidationAndBounds(t *testing.T) {
	a := app(t)
	p := "/api/v1/ingest/jellyfin/events"
	e := fixture("episode")
	e.Item.Type = "episode"
	if w := request(a, "POST", p, push, e); w.Code != 400 {
		t.Fatal(w.Code)
	}
	n := 1
	e.Item.SeriesTitle = "Show"
	e.Item.SeriesID = "series"
	e.Item.SeasonID = "season"
	e.Item.SeasonNumber = &n
	e.Item.EpisodeNumber = &n
	if w := request(a, "POST", p, push, e); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	b, _ := json.Marshal(e)
	r := httptest.NewRequest("POST", p, strings.NewReader(string(b)+strings.Repeat(" ", maxPayload)))
	r.Header.Set("Authorization", "Bearer "+push)
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatal(w.Code)
	}
	r = httptest.NewRequest("POST", p, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+push)
	r.Header.Set("Idempotency-Key", "different")
	w = httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}
func TestRestartAndLegacyGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alpha.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: db}
	if _, err = a.accept(context.Background(), fixture("one"), "push"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a.db = db
	got, err := a.accept(context.Background(), fixture("one"), "sse")
	if err != nil || !got.Duplicate {
		t.Fatal(got, err)
	}
	old := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = legacy.Exec("CREATE TABLE legacy(x)"); err != nil {
		t.Fatal(err)
	}
	legacy.Close()
	if v, err := openDB(old); err == nil {
		v.Close()
		t.Fatal("legacy opened")
	}
}
func TestSSEAndPushDeduplicate(t *testing.T) {
	a := app(t)
	e := fixture("one")
	_, err := a.accept(context.Background(), e, "push")
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/watchweaver/events" || r.Header.Get("X-Emby-Token") != "key" {
			t.Error("unexpected protocol")
		}
		var w strings.Builder
		fmt.Fprint(&w, "event: hello\ndata: {\"protocol_version\":1}\n\nevent: ping\ndata: {}\n\n")
		for _, v := range []Event{e, fixture("two"), func() Event { x := fixture("wrong"); x.Server.ID = "wrong"; return x }()} {
			b, _ := json.Marshal(v)
			fmt.Fprintf(&w, "event: watchweaver.event\ndata: %s\n\n", b)
		}
		return streamResponse(io.NopCloser(strings.NewReader(w.String()))), nil
	})}
	r := RemoteConfig{Name: "test", URL: "https://fixture.invalid", APIKey: "key", ServerID: "s"}
	err = a.consume(context.Background(), client, r, time.Second)
	if err == nil || err.Error() != "stream_closed" {
		t.Fatal(err)
	}
	s := a.remotes["test"]
	if s.Received != 2 || s.Rejected != 1 {
		t.Fatal(s)
	}
	var n int
	if err = a.db.QueryRow("SELECT count(*) FROM events").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
func TestSSEFrameLimits(t *testing.T) {
	received := 0
	f := func(string, []byte) error { received++; return nil }
	if err := parseSSE(strings.NewReader("event: watchweaver.event\ndata: {}\n"), f); err != nil || received != 0 {
		t.Fatal(err, received)
	}
	if err := parseSSE(strings.NewReader(strings.Repeat("data: "+strings.Repeat("a", 1000)+"\n", 100)+"\n"), f); err == nil {
		t.Fatal("oversize accepted")
	}
}
func TestConcurrentSources(t *testing.T) {
	a := app(t)
	results := make(chan error, 20)
	for i := 0; i < 20; i++ {
		go func(i int) {
			e := fixture("one")
			e.Server.ID = fmt.Sprint(i % 2)
			_, err := a.accept(context.Background(), e, "sse")
			results <- err
		}(i)
	}
	for i := 0; i < 20; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := a.db.QueryRow("SELECT count(*) FROM events").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
func TestStaleStream(t *testing.T) {
	a := app(t)
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		reader, writer := io.Pipe()
		go func() {
			defer writer.Close()
			_, _ = io.WriteString(writer, "event: hello\ndata: {\"protocol_version\":1}\n\n")
			<-r.Context().Done()
		}()
		return streamResponse(reader), nil
	})}
	err := a.consume(context.Background(), client, RemoteConfig{Name: "stale", URL: "https://fixture.invalid", APIKey: "key", ServerID: "s"}, 50*time.Millisecond)
	if err == nil || err.Error() != "stream_timeout_or_cancelled" {
		t.Fatal(err)
	}
}
func BenchmarkIngest(b *testing.B) {
	a := app(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.accept(context.Background(), fixture(fmt.Sprint(i)), "push"); err != nil {
			b.Fatal(err)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func streamResponse(body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body}
}
