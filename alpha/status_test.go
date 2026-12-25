package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestStatusPage(t *testing.T) {
	a := app(t)
	if w := request(a, "GET", "/", push, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("push credential exposed status page: %d", w.Code)
	}
	if w := request(a, "GET", "/", admin, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "No events received.") {
		t.Fatalf("empty status: %d %s", w.Code, w.Body)
	}
	e := fixture("status-page")
	e.Item.Title = "<script>alert(1)</script>"
	if w := request(a, "POST", "/api/v1/ingest/jellyfin/events", push, e); w.Code != http.StatusAccepted {
		t.Fatalf("seed event: %d %s", w.Code, w.Body)
	}
	w := request(a, "GET", "/", admin, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "text/html") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status response: %d %v", w.Code, w.Header())
	}
	body := w.Body.String()
	if strings.Contains(body, e.Item.Title) || !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") || !strings.Contains(body, "/api/events/1") {
		t.Fatalf("unexpected rendered event: %s", body)
	}
}
