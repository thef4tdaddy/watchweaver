package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"unicode"
)

type remoteWorker struct {
	config RemoteConfig
	cancel context.CancelFunc
	done   chan struct{}
}

func validateRemotes(rs []RemoteConfig) error {
	if len(rs) > 32 {
		return errors.New("at most 32 remotes")
	}
	seen := map[string]bool{}
	for _, r := range rs {
		if r.Name == "" || len(r.Name) > 80 || r.Name != trim(r.Name) || strings.IndexFunc(r.Name, unicode.IsControl) >= 0 || seen[r.Name] {
			return errors.New("unique, nonempty server names required")
		}
		seen[r.Name] = true
		if r.APIKey == "" || len(r.APIKey) > 1024 || strings.IndexFunc(r.APIKey, unicode.IsSpace) >= 0 || strings.IndexFunc(r.APIKey, unicode.IsControl) >= 0 || r.ServerID == "" || r.ServerID != trim(r.ServerID) || len(r.ServerID) > 256 || strings.IndexFunc(r.ServerID, unicode.IsControl) >= 0 || len(r.URL) > 2048 || len(r.UserIDs) > 128 {
			return errors.New("invalid server credentials or identifiers")
		}
		for _, id := range r.UserIDs {
			if id == "" || len(id) > 256 || id != trim(id) || strings.IndexFunc(id, unicode.IsControl) >= 0 {
				return errors.New("invalid user ID")
			}
		}
		if _, err := remoteURL(r); err != nil {
			return errors.New("invalid URL; HTTPS required unless HTTP explicitly enabled")
		}
	}
	return nil
}

func (a *App) startSettings(ctx context.Context, seed []RemoteConfig) error {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	var raw string
	err := a.db.QueryRowContext(ctx, "SELECT payload FROM remote_settings WHERE id=1").Scan(&raw)
	var rs []RemoteConfig
	if errors.Is(err, sql.ErrNoRows) {
		rs = seed
		if err = validateRemotes(rs); err != nil {
			return err
		}
		b, e := json.Marshal(rs)
		if e != nil {
			return e
		}
		if _, err = a.db.ExecContext(ctx, "INSERT INTO remote_settings(id,payload) VALUES(1,?)", string(b)); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if err = json.Unmarshal([]byte(raw), &rs); err != nil {
		return err
	}
	if err = validateRemotes(rs); err != nil {
		return err
	}
	a.workers = map[string]remoteWorker{}
	a.workerContext = ctx
	var secret [32]byte
	if _, err = rand.Read(secret[:]); err != nil {
		return err
	}
	a.settingsCSRF = hex.EncodeToString(secret[:])
	a.settingsRevision = 1
	a.identityRevision = 1
	a.reconcileRemotes(rs)
	return nil
}

// Caller holds settingsMu. Old workers are joined before replacing their status.
func (a *App) reconcileRemotes(rs []RemoteConfig) {
	desired := map[string]RemoteConfig{}
	for _, r := range rs {
		desired[r.Name] = r
	}
	for name, w := range a.workers {
		if r, ok := desired[name]; ok && reflect.DeepEqual(r, w.config) {
			continue
		}
		w.cancel()
		<-w.done
		delete(a.workers, name)
		a.mu.Lock()
		delete(a.remotes, name)
		a.mu.Unlock()
	}
	a.mu.Lock()
	a.config.Remotes = rs
	a.mu.Unlock()
	if a.workerContext.Err() != nil {
		return
	}
	for _, r := range rs {
		if _, ok := a.workers[r.Name]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(a.workerContext)
		w := remoteWorker{r, cancel, make(chan struct{})}
		a.workers[r.Name] = w
		a.mu.Lock()
		a.remotes[r.Name] = RemoteStatus{Name: r.Name, State: "connecting"}
		a.mu.Unlock()
		run := a.remoteRunner
		if run == nil {
			run = a.runRemote
		}
		go func() { defer close(w.done); run(ctx, r) }()
	}
}
func (a *App) stopSettings() {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	for _, w := range a.workers {
		w.cancel()
	}
	for _, w := range a.workers {
		<-w.done
	}
	a.workers = nil
}

func (a *App) csrfToken() string { return a.settingsCSRF }

type serverView struct {
	Name, URL, ServerID, UserIDs, State string
	AllowHTTP                           bool
}
type settingsView struct {
	CSRF     string
	Revision uint64
	Servers  []serverView
	Push     bool
}

var settingsPage = template.Must(template.New("servers").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>WatchWeaver · Servers</title>
<style>body{font:16px system-ui;background:#171722;color:#eee;margin:2rem}main{max-width:780px;margin:auto}a{color:#c4b5fd}form{border:1px solid #555;border-radius:8px;padding:1rem;margin:1rem 0}label{display:block;margin:.7rem 0}input:not([type=checkbox]){display:block;box-sizing:border-box;width:100%;padding:.5rem;background:#242432;color:#fff;border:1px solid #777;border-radius:4px}button{padding:.6rem .9rem;margin-right:.5rem;background:#c4b5fd;color:#171722;border:0;border-radius:4px}small{color:#bbb}</style>
<main><p><a href="/">← Status and events</a> · <a href="/integrations">Kavita &amp; Audiobookshelf</a></p><h1>Jellyfin servers</h1><p>Push receiver: {{if .Push}}enabled{{else}}disabled{{end}} · <code>/api/v1/ingest/jellyfin/events</code></p><p>Outbound SSE connections. Changes take effect without restarting; deleting a connection does not delete its events.</p>
{{range .Servers}}<form method="post" action="/servers" autocomplete="off"><h2>{{.Name}} <small>{{.State}}</small></h2>
<input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="revision" value="{{$.Revision}}"><input type="hidden" name="original" value="{{.Name}}">
<label>Name<input name="name" required maxlength="80" value="{{.Name}}"></label>
<label>Jellyfin base URL<input name="url" type="url" required maxlength="2048" value="{{.URL}}"></label>
<label>API key (leave blank to keep existing; required if URL changes)<input name="api_key" type="password" maxlength="1024" autocomplete="new-password"></label>
<label>Jellyfin server ID<input name="server_id" required maxlength="256" value="{{.ServerID}}"></label>
<label>Optional user IDs, comma separated<input name="user_ids" value="{{.UserIDs}}"></label>
<label><input type="checkbox" name="allow_http" value="1" {{if .AllowHTTP}}checked{{end}}> Allow unencrypted HTTP on trusted LAN</label>
<button name="action" value="save">Save</button><button name="action" value="delete" formnovalidate>Remove connection</button></form>{{else}}<p>No outbound servers configured.</p>{{end}}
<form method="post" action="/servers" autocomplete="off"><h2>Add server</h2><input type="hidden" name="csrf" value="{{.CSRF}}"><input type="hidden" name="revision" value="{{.Revision}}">
<label>Name<input name="name" required maxlength="80"></label><label>Jellyfin base URL<input name="url" type="url" required maxlength="2048" placeholder="https://jellyfin.example"></label><label>API key<input name="api_key" type="password" required maxlength="1024" autocomplete="new-password"></label><label>Jellyfin server ID<input name="server_id" required maxlength="256"></label><label>Optional user IDs, comma separated<input name="user_ids"></label><label><input type="checkbox" name="allow_http" value="1"> Allow unencrypted HTTP on trusted LAN</label><button name="action" value="save">Add server</button></form></main></html>`))

func (a *App) serversPage(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := r.ParseForm(); err != nil {
			code(w, 400, "invalid_form")
			return
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			code(w, 403, "csrf_rejected")
			return
		}
	}
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	if a.workerContext == nil || a.workerContext.Err() != nil {
		code(w, 503, "settings_unavailable")
		return
	}
	if r.Method == "GET" {
		v := settingsView{CSRF: a.csrfToken(), Revision: a.settingsRevision, Push: a.config.PushToken != ""}
		a.mu.Lock()
		for _, s := range a.config.Remotes {
			v.Servers = append(v.Servers, serverView{s.Name, s.URL, s.ServerID, strings.Join(s.UserIDs, ", "), a.remotes[s.Name].State, s.AllowHTTP})
		}
		a.mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = settingsPage.Execute(w, v)
		return
	}
	if !tokenEqual(a.csrfToken(), r.PostForm.Get("csrf")) {
		code(w, 403, "csrf_rejected")
		return
	}
	rev, err := strconv.ParseUint(r.PostForm.Get("revision"), 10, 64)
	if err != nil || rev != a.settingsRevision {
		code(w, 409, "settings_changed_reload")
		return
	}
	rs := append([]RemoteConfig(nil), a.config.Remotes...)
	original := r.PostForm.Get("original")
	index := -1
	for i, s := range rs {
		if s.Name == original {
			index = i
			break
		}
	}
	if original != "" && index < 0 {
		code(w, 409, "settings_changed_reload")
		return
	}
	switch r.PostForm.Get("action") {
	case "delete":
		if index < 0 {
			code(w, 400, "unknown_server")
			return
		}
		rs = append(rs[:index], rs[index+1:]...)
	case "save":
		s := RemoteConfig{Name: trim(r.PostForm.Get("name")), URL: trim(r.PostForm.Get("url")), APIKey: trim(r.PostForm.Get("api_key")), ServerID: trim(r.PostForm.Get("server_id")), AllowHTTP: r.PostForm.Get("allow_http") == "1"}
		for _, id := range strings.Split(r.PostForm.Get("user_ids"), ",") {
			if id = trim(id); id != "" {
				s.UserIDs = append(s.UserIDs, id)
			}
		}
		if index >= 0 {
			if s.APIKey == "" && s.URL == rs[index].URL {
				s.APIKey = rs[index].APIKey
			}
			rs[index] = s
		} else {
			rs = append(rs, s)
		}
	default:
		code(w, 400, "invalid_action")
		return
	}
	if err = validateRemotes(rs); err != nil {
		code(w, 400, "invalid_server_configuration")
		return
	}
	raw, err := json.Marshal(rs)
	if err != nil {
		code(w, 503, "storage_unavailable")
		return
	}
	result, err := a.db.ExecContext(r.Context(), "UPDATE remote_settings SET payload=? WHERE id=1", string(raw))
	if err != nil {
		code(w, 503, "storage_unavailable")
		return
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		code(w, 503, "storage_unavailable")
		return
	}
	a.settingsRevision++
	a.reconcileRemotes(rs)
	http.Redirect(w, r, "/servers", http.StatusSeeOther)
}
