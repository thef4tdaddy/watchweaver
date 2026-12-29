package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestHistoryPage(t *testing.T) {
	a := app(t)
	ctx := context.Background()
	for i := 1; i <= 103; i++ {
		e := fixture(fmt.Sprint(i))
		e.Item.Title = fmt.Sprintf("Film %d", i)
		if _, err := a.accept(ctx, e, "push"); err != nil {
			t.Fatal(err)
		}
	}
	if w := request(a, "GET", "/history", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	get := func(path string) HistoryView {
		t.Helper()
		w := request(a, "GET", path, admin, nil)
		var v HistoryView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatal(w.Code, w.Body)
		}
		return v
	}
	p1 := get("/api/history")
	if len(p1.Events) != 50 || p1.Events[0].ID != 103 || p1.Events[49].ID != 54 || p1.Older == "" || p1.Newer != "" {
		t.Fatal("bad first page")
	}
	// New ingestion must not shift the older-page cursor.
	if _, err := a.accept(ctx, fixture("new"), "sse"); err != nil {
		t.Fatal(err)
	}
	p2 := get(p1.Older)
	if len(p2.Events) != 50 || p2.Events[0].ID != 53 || p2.Events[49].ID != 4 {
		t.Fatal("bad second page")
	}
	p3 := get(p2.Older)
	if len(p3.Events) != 3 || p3.Events[0].ID != 3 || p3.Older != "" {
		t.Fatal("bad final page")
	}
	back := get(p3.Newer)
	if len(back.Events) != 50 || back.Events[0].ID != 53 || back.Events[49].ID != 4 {
		t.Fatal("bad newer cursor")
	}
	v := get("/api/history?q=Film+12&server=s&user=u&media=movie&transport=push&from=2026-09-03&through=2026-09-03&person=unmapped")
	if len(v.Events) != 1 || v.Events[0].ID != 12 {
		t.Fatal("filters did not match", v)
	}
	if v := get("/api/history?q=%25"); len(v.Events) != 0 {
		t.Fatal("search treated wildcard as pattern")
	}
	for _, q := range []string{"before=0", "before=1&after=2", "person=unknown", "transport=other", "from=2026-09-04&through=2026-09-03", "through=2026-02-30"} {
		if w := request(a, "GET", "/api/history?"+q, admin, nil); w.Code != 400 {
			t.Fatal(q, w.Code)
		}
	}
	if w := request(a, "GET", "/history?q=Film+12", admin, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "/history/12") {
		t.Fatal(w.Code, w.Body)
	}
	if w := request(a, "GET", "/history/999", admin, nil); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/history/12", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/", admin, nil); w.Code != 200 || strings.Contains(w.Body.String(), "Film 12</a>") || !strings.Contains(w.Body.String(), "Latest 10 events") {
		t.Fatal("dashboard not bounded", w.Code)
	}
	if w := request(a, "GET", "/api/events", admin, nil); w.Code != 200 {
		t.Fatal("legacy events API broken")
	}
}

func TestHistorySeriesAndIdentity(t *testing.T) {
	a := app(t)
	ctx := context.Background()
	e := fixture("episode")
	e.Item.Type = "episode"
	e.Item.Title = "<script>alert(1)</script>"
	e.Item.SeriesTitle = "Example Series"
	e.Item.SeriesID, e.Item.SeasonID = "series", "season"
	n := 1
	e.Item.SeasonNumber, e.Item.EpisodeNumber = &n, &n
	if _, err := a.accept(ctx, e, "sse"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("INSERT INTO people(name) VALUES('Person'); INSERT INTO account_links VALUES('jellyfin','s','u',1)"); err != nil {
		t.Fatal(err)
	}
	f := HistoryFilter{Search: "example series", Person: "1", Media: "episode"}
	v, err := a.history(ctx, f)
	if err != nil || len(v.Events) != 1 || v.Events[0].PersonName != "Person" || v.Events[0].Series != "Example Series" {
		t.Fatal(v, err)
	}
	for _, path := range []string{"/history?q=" + url.QueryEscape(e.Item.Title), "/history/1"} {
		w := request(a, "GET", path, admin, nil)
		if w.Code != 200 || strings.Contains(w.Body.String(), e.Item.Title) || !strings.Contains(w.Body.String(), "&lt;script&gt;") {
			t.Fatal("unsafe or missing HTML", w.Code, w.Body)
		}
	}
}
