package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func integrationForm(a *App, token string, v url.Values, cross bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/integrations", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetBasicAuth("admin", token)
	if cross {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	}
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w
}

func integrationValues(a *App, source, name, endpoint string) url.Values {
	return url.Values{"csrf": {a.csrfToken()}, "revision": {strconv.FormatUint(a.settingsRevision, 10)}, "action": {"save"}, "source": {source}, "name": {name}, "url": {endpoint}, "api_key": {"private-integration-key"}, "interval_minutes": {"60"}, "allow_http": {"1"}}
}

func TestIntegrationsPage(t *testing.T) {
	a := app(t)
	setupSettings(t, a, nil)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/api/Stats/reading-history":
			if r.Header.Get("X-Api-Key") != "private-integration-key" || r.URL.Query().Get("PageSize") != "1" {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte("[]"))
		case "/api/me":
			if r.Header.Get("Authorization") != "Bearer private-integration-key" {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte(`{"id":"user"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	if w := request(a, "GET", "/integrations", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	v := integrationValues(a, "kavita", "Comics", server.URL)
	if w := integrationForm(a, admin, v, true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	v.Set("csrf", "wrong")
	if w := integrationForm(a, admin, v, false); w.Code != 403 {
		t.Fatal(w.Code)
	}
	v.Set("csrf", a.csrfToken())
	if w := integrationForm(a, push, v, false); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := integrationForm(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	if w := integrationForm(a, admin, v, false); w.Code != 409 {
		t.Fatal(w.Code)
	}
	v = integrationValues(a, "audiobookshelf", "Audio", server.URL)
	if w := integrationForm(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	if requests.Load() != 0 || len(a.workers) != 0 {
		t.Fatal("settings unexpectedly started network activity")
	}
	w := request(a, "GET", "/integrations", admin, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Comics") || !strings.Contains(w.Body.String(), "Audio") || strings.Contains(w.Body.String(), "private-integration-key") || !strings.Contains(w.Body.String(), "Add integration") {
		t.Fatal(w.Code, "settings page missing content or leaked key")
	}
	items, err := a.integrations(context.Background())
	if err != nil || len(items) != 2 {
		t.Fatal(err, len(items))
	}
	for _, c := range items {
		v = integrationValues(a, c.Source, c.Name, c.URL)
		v.Set("id", strconv.FormatInt(c.ID, 10))
		v.Set("action", "test")
		v.Set("url", "https://unsaved.example")
		if w := integrationForm(a, admin, v, false); w.Code != 303 || w.Header().Get("Location") != "/integrations?result=connection_verified" {
			t.Fatal(w.Code, w.Header().Get("Location"))
		}
	}
	if requests.Load() != 2 {
		t.Fatal(requests.Load())
	}
	c := items[0]
	v = integrationValues(a, c.Source, c.Name, c.URL)
	v.Set("id", strconv.FormatInt(c.ID, 10))
	v.Set("api_key", "")
	v.Set("url", "https://changed.invalid")
	if w := integrationForm(a, admin, v, false); w.Code != 400 {
		t.Fatal(w.Code)
	}
	v.Set("url", c.URL)
	v.Set("interval_minutes", "0")
	if w := integrationForm(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	items, err = a.integrations(context.Background())
	if err != nil || items[0].APIKey != c.APIKey || items[0].IntervalMinutes != 0 {
		t.Fatal("key or preference lost")
	}
	v.Set("revision", strconv.FormatUint(a.settingsRevision, 10))
	v.Set("action", "delete")
	if w := integrationForm(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code)
	}
	items, err = a.integrations(context.Background())
	if err != nil || len(items) != 1 {
		t.Fatal("delete failed")
	}
}

func TestIntegrationMigrationAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alpha.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, config: Config{AdminToken: admin}, remotes: map[string]RemoteStatus{}}
	if _, err := db.Exec("DROP TABLE integrations; PRAGMA user_version=3"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.accept(context.Background(), fixture("preserved"), "push"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	a.db = db
	if err := a.startSettings(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	v := integrationValues(a, "kavita", "Cerebro", "https://kavita.invalid")
	if w := integrationForm(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code)
	}
	a.stopSettings()
	db.Close()
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a.db = db
	items, err := a.integrations(context.Background())
	if err != nil || len(items) != 1 || items[0].APIKey != "private-integration-key" || items[0].IntervalMinutes != 60 {
		t.Fatal("settings did not survive restart")
	}
	if result, err := a.accept(context.Background(), fixture("preserved"), "sse"); err != nil || !result.Duplicate {
		t.Fatal(result, err)
	}
}

func TestIntegrationProbeDoesNotFollowRedirects(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirect.Close()
	c := integrationConfig{Source: "audiobookshelf", Name: "Audio", URL: redirect.URL, APIKey: "key", AllowHTTP: true, IntervalMinutes: 60}
	if result := probeIntegration(context.Background(), c); result != "http_error" || leaked.Load() {
		t.Fatal(result, leaked.Load())
	}
	c.AllowHTTP = false
	if result := probeIntegration(context.Background(), c); result != "invalid_configuration" {
		t.Fatal(result)
	}
}
