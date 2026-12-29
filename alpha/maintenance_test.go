package main

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func maintenanceForm(a *App, token, csrf, action string, cross bool) *httptest.ResponseRecorder {
	v := url.Values{"csrf": {csrf}, "action": {action}}
	r := httptest.NewRequest("POST", "/maintenance", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetBasicAuth("admin", token)
	if cross {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	}
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w
}

func awaitMaintenance(t *testing.T, m *Maintenance) MaintenanceJob {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		m.mu.Lock()
		job := m.job
		m.mu.Unlock()
		if job.State != "running" {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatal("maintenance timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMaintenancePage(t *testing.T) {
	a := app(t)
	setupSettings(t, a, []RemoteConfig{{Name: "test", URL: "https://fixture.invalid", ServerID: "s", APIKey: "secret-key"}})
	var seq int
	var name, path string
	if err := a.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	m, err := newMaintenance(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	a.maintenance = m
	t.Cleanup(m.stop)
	ctx := context.Background()
	if _, err := a.accept(ctx, fixture("before"), "push"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("INSERT INTO people(name) VALUES('Person'); INSERT INTO account_links VALUES('jellyfin','s','u',1)"); err != nil {
		t.Fatal(err)
	}
	if w := request(a, "GET", "/maintenance", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/api/maintenance", push, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/maintenance", admin, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Create backup") || strings.Contains(w.Body.String(), "secret-key") {
		t.Fatal(w.Code, w.Body)
	}
	if w := maintenanceForm(a, admin, "wrong", "backup", false); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := maintenanceForm(a, push, a.csrfToken(), "backup", false); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := maintenanceForm(a, admin, a.csrfToken(), "backup", true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := maintenanceForm(a, admin, a.csrfToken(), "delete", false); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := maintenanceForm(a, admin, a.csrfToken(), "backup", false); w.Code != 303 {
		t.Fatal(w.Code, w.Body)
	}
	job := awaitMaintenance(t, m)
	if job.State != "succeeded" || job.Backup == "" {
		t.Fatal(job)
	}
	v, err := m.view()
	if err != nil || len(v.Backups) != 1 || v.DatabaseBytes == 0 || v.BackupBytes == 0 {
		t.Fatal(v, err)
	}
	data, err := os.ReadFile(filepath.Join(m.dir, job.Backup))
	if err != nil {
		t.Fatal(err)
	}
	restore := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(restore, data, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openDB(restore)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restored := &App{db: db}
	result, err := restored.accept(ctx, fixture("before"), "sse")
	if err != nil || !result.Duplicate {
		t.Fatal(result, err)
	}
	entries, err := restored.entries(ctx)
	if err != nil || len(entries) != 1 || entries[0].PersonName != "Person" {
		t.Fatal(entries, err)
	}
	var raw string
	if err := db.QueryRow("SELECT payload FROM remote_settings WHERE id=1").Scan(&raw); err != nil || !strings.Contains(raw, "secret-key") {
		t.Fatal("remote settings lost", err)
	}
	if w := maintenanceForm(a, admin, a.csrfToken(), "check", false); w.Code != 303 {
		t.Fatal(w.Code)
	}
	if job = awaitMaintenance(t, m); job.State != "succeeded" {
		t.Fatal(job)
	}
	if w := request(a, "GET", "/readyz", "", nil); w.Code != 200 || w.Body.Len() != 0 {
		t.Fatal(w.Code)
	}
}

func TestMaintenancePrivateDirectory(t *testing.T) {
	a := app(t)
	var seq int
	var name, path string
	if err := a.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	m, err := newMaintenance(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	outside := t.TempDir()
	if err := os.Symlink(outside, m.dir); err != nil {
		t.Fatal(err)
	}
	if _, err := m.backup(context.Background()); err == nil {
		t.Fatal("followed backup directory symlink")
	}
	if err := os.Remove(m.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(m.dir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxBackups; i++ {
		f, err := os.CreateTemp(m.dir, "alpha-*.sqlite")
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	if _, err := m.backup(context.Background()); err != errBackupLimit {
		t.Fatal(err)
	}
}
