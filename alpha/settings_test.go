package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func setupSettings(t *testing.T, a *App, seed []RemoteConfig) {
	t.Helper()
	a.remoteRunner = func(ctx context.Context, r RemoteConfig) { <-ctx.Done() }
	if err := a.startSettings(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.stopSettings)
}
func form(a *App, token string, values url.Values, cross bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/servers", strings.NewReader(values.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetBasicAuth("admin", token)
	if cross {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	}
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w
}
func values(a *App, name string) url.Values {
	return url.Values{"csrf": {a.csrfToken()}, "revision": {strconv.FormatUint(a.settingsRevision, 10)}, "action": {"save"}, "name": {name}, "url": {"https://jellyfin.invalid"}, "api_key": {"private-key-" + name}, "server_id": {"s-" + name}}
}
func TestServerSettingsPage(t *testing.T) {
	a := app(t)
	setupSettings(t, a, nil)
	if w := request(a, "GET", "/servers", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/servers", admin, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Add server") || w.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatal(w.Code, w.Body)
	}
	v := values(a, "Cerebro")
	v.Set("csrf", "wrong")
	if w := form(a, admin, v, false); w.Code != 403 {
		t.Fatal(w.Code)
	}
	v.Set("csrf", a.csrfToken())
	if w := form(a, push, v, false); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := form(a, admin, v, true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := form(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	if w := form(a, admin, v, false); w.Code != 409 {
		t.Fatal(w.Code)
	}
	if w := form(a, admin, values(a, "Zen"), false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	if len(a.workers) != 2 {
		t.Fatal(len(a.workers))
	}
	w := request(a, "GET", "/servers", admin, nil)
	if !strings.Contains(w.Body.String(), "Cerebro") || !strings.Contains(w.Body.String(), "Zen") || strings.Contains(w.Body.String(), "private-key") || strings.Contains(w.Body.String(), admin) {
		t.Fatal("server page missing names or leaked secrets")
	}
	w = request(a, "GET", "/api/status", admin, nil)
	if strings.Contains(w.Body.String(), "private-key") || strings.Contains(w.Body.String(), "jellyfin.invalid") {
		t.Fatal("status leaked config")
	}
	old := a.workers["Cerebro"]
	other := a.workers["Zen"]
	v = values(a, "Cerebro")
	v.Set("original", "Cerebro")
	v.Set("api_key", "")
	v.Set("url", "https://changed.invalid")
	if w := form(a, admin, v, false); w.Code != 400 {
		t.Fatal(w.Code)
	}
	v.Set("url", "https://jellyfin.invalid")
	v.Set("user_ids", "u1, u2")
	if w := form(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	select {
	case <-old.done:
	default:
		t.Fatal("replaced worker still running")
	}
	if a.workers["Zen"].done != other.done || a.workers["Cerebro"].config.APIKey != "private-key-Cerebro" {
		t.Fatal("unrelated worker restarted or key lost")
	}
	if _, err := a.accept(context.Background(), fixture("kept"), "push"); err != nil {
		t.Fatal(err)
	}
	v = values(a, "Cerebro")
	v.Set("original", "Cerebro")
	v.Set("action", "delete")
	if w := form(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code)
	}
	if _, ok := a.workers["Cerebro"]; ok {
		t.Fatal("worker not removed")
	}
	if _, ok := a.remotes["Cerebro"]; ok {
		t.Fatal("stale status")
	}
	if es, err := a.entries(context.Background()); err != nil || len(es) != 1 {
		t.Fatal(es, err)
	}
}
func TestServerSettingsPersistenceAndMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alpha.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, config: Config{AdminToken: admin}, remotes: map[string]RemoteStatus{}}
	// Simulate a genuine alpha.1 schema containing one accepted event.
	if _, err = db.Exec("DROP TABLE integrations; DROP TABLE account_links; DROP TABLE people; DROP INDEX events_account; DROP TABLE remote_settings; PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.accept(context.Background(), fixture("before"), "push"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	a.db = db
	a.remoteRunner = func(ctx context.Context, r RemoteConfig) { <-ctx.Done() }
	seed := []RemoteConfig{{Name: "legacy-seed", URL: "https://seed.invalid", APIKey: "seed-key", ServerID: "s"}}
	if err = a.startSettings(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	v := values(a, "legacy-seed")
	v.Set("original", "legacy-seed")
	v.Set("action", "delete")
	if w := form(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code)
	}
	v = values(a, "new")
	if w := form(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code)
	}
	oldCSRF := a.csrfToken()
	a.stopSettings()
	db.Close()
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a.db = db
	if err = a.startSettings(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	defer a.stopSettings()
	if len(a.workers) != 1 || a.workers["new"].config.APIKey != "private-key-new" || a.csrfToken() == oldCSRF {
		t.Fatal("settings did not persist or stale CSRF reused")
	}
	if got, err := a.accept(context.Background(), fixture("before"), "sse"); err != nil || !got.Duplicate {
		t.Fatal(got, err)
	}
}
func TestRemoteValidation(t *testing.T) {
	for _, u := range []string{"http://nas.local", "https://user:password@host", "https://host?", "https://host?secret=x", "https://host#fragment", "file:///tmp/db", "https://"} {
		if err := validateRemotes([]RemoteConfig{{Name: "server", URL: u, APIKey: "key", ServerID: "s"}}); err == nil {
			t.Fatal("accepted", u)
		}
	}
	if err := validateRemotes([]RemoteConfig{{Name: "server", URL: "http://nas.local:8096/jellyfin", APIKey: "key", ServerID: "s", AllowHTTP: true}}); err != nil {
		t.Fatal(err)
	}
}
func TestPrivateDatabaseAndDurability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "literal?#.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	db.SetConnMaxLifetime(time.Nanosecond)
	var synchronous int
	if err = db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil || synchronous != 2 {
		t.Fatal(synchronous, err)
	}
	db.Close()
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if d, err := openDB(path); err == nil {
		d.Close()
		t.Fatal("opened nonprivate database")
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	link := path + ".link"
	if err = os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if d, err := openDB(link); err == nil {
		d.Close()
		t.Fatal("opened symlink")
	}
	// Failed write must not receive a success acknowledgement.
	a := app(t)
	if _, err = a.db.Exec("DROP TABLE events"); err != nil {
		t.Fatal(err)
	}
	if w := request(a, "POST", "/api/v1/ingest/jellyfin/events", push, fixture("failed")); w.Code != http.StatusServiceUnavailable {
		t.Fatal(w.Code)
	}
	a.inFlight.Store(32)
	if w := request(a, "POST", "/api/v1/ingest/jellyfin/events", push, fixture("busy")); w.Code != 429 || w.Header().Get("Retry-After") != "1" {
		t.Fatal(w.Code)
	}
}
func TestLegacyPrivateDatabaseRefused(t *testing.T) {
	p := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE legacy(id)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err = os.Chmod(p, 0600); err != nil {
		t.Fatal(err)
	}
	if d, err := openDB(p); err == nil {
		d.Close()
		t.Fatal("legacy database accepted")
	}
	d, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var version int
	if err = d.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatal(version, err)
	}
}
