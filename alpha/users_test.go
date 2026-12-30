package main

import (
	"context"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func identityForm(a *App, token string, v url.Values, cross bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/users", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetBasicAuth("admin", token)
	if cross {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	}
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w
}

func identityValues(a *App, action string) url.Values {
	return url.Values{"csrf": {a.csrfToken()}, "revision": {strconv.FormatUint(a.identityRevision, 10)}, "action": {action}}
}

func TestUsersPage(t *testing.T) {
	a := app(t)
	setupSettings(t, a, nil)
	ctx := context.Background()
	e := fixture("same-id")
	e.User.Name = "same-name"
	for _, server := range []string{"cerebro", "zen", "family"} {
		e.Server.ID = server
		if _, err := a.accept(ctx, e, "push"); err != nil {
			t.Fatal(err)
		}
	}
	if w := request(a, "GET", "/users", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/api/users", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	v := identityValues(a, "create")
	v.Set("name", "Ed")
	if w := identityForm(a, push, v, false); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := identityForm(a, admin, v, true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	v.Set("csrf", "wrong")
	if w := identityForm(a, admin, v, false); w.Code != 403 {
		t.Fatal(w.Code)
	}
	v.Set("csrf", a.csrfToken())
	if w := identityForm(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	if w := identityForm(a, admin, v, false); w.Code != 409 {
		t.Fatal(w.Code)
	}
	view, err := a.users(ctx, 1)
	if err != nil || len(view.People) != 1 || len(view.Accounts) != 3 {
		t.Fatal(view, err)
	}
	for _, ac := range view.Accounts {
		if ac.PersonID != 0 {
			t.Fatal("automatically merged", ac)
		}
	}
	id := strconv.FormatInt(view.People[0].ID, 10)
	for _, server := range []string{"cerebro", "zen", "unknown"} {
		v := identityValues(a, "link")
		v.Set("source", "jellyfin")
		v.Set("server_id", server)
		v.Set("user_id", "u")
		v.Set("person_id", id)
		want := 303
		if server == "unknown" {
			want = 409
		}
		if w := identityForm(a, admin, v, false); w.Code != want {
			t.Fatal(w.Code, w.Body)
		}
	}
	view, err = a.users(ctx, 1)
	if err != nil || view.Accounts[0].PersonName != "Ed" || view.Accounts[1].PersonID != 0 || view.Accounts[2].PersonName != "Ed" {
		t.Fatal(view, err)
	}
	if w := request(a, "GET", "/users", admin, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Unmapped") || !strings.Contains(w.Body.String(), "Ed") {
		t.Fatal(w.Code, w.Body)
	}
	entries, err := a.entries(ctx)
	if err != nil || len(entries) != 3 || entries[0].PersonID != 0 || entries[1].PersonName != "Ed" || entries[2].PersonName != "Ed" {
		t.Fatal(entries, err)
	}
	v = identityValues(a, "delete")
	v.Set("person_id", id)
	if w := identityForm(a, admin, v, false); w.Code != 409 {
		t.Fatal(w.Code)
	}
	v = identityValues(a, "unlink")
	v.Set("source", "jellyfin")
	v.Set("server_id", "zen")
	v.Set("user_id", "u")
	if w := identityForm(a, admin, v, false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	entries, err = a.entries(ctx)
	if err != nil || entries[1].PersonID != 0 || entries[2].PersonName != "Ed" {
		t.Fatal(entries, err)
	}
}

func TestIdentityMigrationAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alpha.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := &App{db: db}
	if _, err = db.Exec("DROP TABLE integrations; DROP TABLE account_links; DROP TABLE people; DROP INDEX events_account; PRAGMA user_version=2"); err != nil {
		t.Fatal(err)
	}
	if _, err = a.accept(ctx, fixture("before"), "push"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO people(name) VALUES('Person'); INSERT INTO account_links VALUES('jellyfin','s','u',1)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a.db = db
	result, err := a.accept(ctx, fixture("before"), "sse")
	if err != nil || !result.Duplicate {
		t.Fatal(result, err)
	}
	if _, err = a.accept(ctx, fixture("after"), "sse"); err != nil {
		t.Fatal(err)
	}
	es, err := a.entries(ctx)
	if err != nil || len(es) != 2 || es[0].PersonName != "Person" || es[1].PersonName != "Person" {
		t.Fatal(es, err)
	}
	if _, err = db.Exec("DELETE FROM people WHERE id=1"); err == nil {
		t.Fatal("foreign key not enforced")
	}
}
