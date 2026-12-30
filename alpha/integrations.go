package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type integrationConfig struct {
	ID              int64
	Source          string
	Name            string
	URL             string
	APIKey          string
	AllowHTTP       bool
	IntervalMinutes int
}

func migrateIntegrations(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`CREATE TABLE integrations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		source TEXT NOT NULL CHECK(source IN ('kavita','audiobookshelf')),
		name TEXT NOT NULL, url TEXT NOT NULL, api_key TEXT NOT NULL,
		allow_http INTEGER NOT NULL CHECK(allow_http IN (0,1)),
		interval_minutes INTEGER NOT NULL CHECK(interval_minutes IN (0,15,30,60,360,1440)),
		UNIQUE(source,name)
	); PRAGMA user_version=4;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func validateIntegration(c integrationConfig) error {
	if c.Source != "kavita" && c.Source != "audiobookshelf" {
		return errors.New("invalid source")
	}
	switch c.IntervalMinutes {
	case 0, 15, 30, 60, 360, 1440:
	default:
		return errors.New("invalid interval")
	}
	return validateRemotes([]RemoteConfig{{Name: c.Name, URL: c.URL, APIKey: c.APIKey, ServerID: "integration", AllowHTTP: c.AllowHTTP}})
}

func (a *App) integrations(ctx context.Context) ([]integrationConfig, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT id,source,name,url,api_key,allow_http,interval_minutes FROM integrations ORDER BY source,name LIMIT 32")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []integrationConfig
	for rows.Next() {
		var c integrationConfig
		if err := rows.Scan(&c.ID, &c.Source, &c.Name, &c.URL, &c.APIKey, &c.AllowHTTP, &c.IntervalMinutes); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Only runs after an authenticated, CSRF-protected manual test. No redirects,
// proxy, persistent sockets, payload logging or background network activity.
func probeIntegration(ctx context.Context, c integrationConfig) string {
	if validateIntegration(c) != nil {
		return "invalid_configuration"
	}
	endpoint := strings.TrimRight(c.URL, "/")
	if c.Source == "kavita" {
		now := time.Now().UTC()
		start := now.AddDate(0, 0, -1).Format("2006-01-02")
		end := now.Format("2006-01-02")
		endpoint += "/api/Stats/reading-history?PageNumber=1&PageSize=1&TimeZoneId=UTC&StartDate=" + start + "&EndDate=" + end
	} else {
		endpoint += "/api/me"
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "invalid_configuration"
	}
	req.Header.Set("Accept", "application/json")
	if c.Source == "kavita" {
		req.Header.Set("X-Api-Key", c.APIKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DisableKeepAlives = true
	transport.MaxResponseHeaderBytes = 32 << 10
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return "network_or_timeout"
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 200:
	case 401, 403:
		return "authentication_failed"
	case 404:
		return "endpoint_missing_or_unsupported_version"
	default:
		return "http_error"
	}
	const responseLimit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, responseLimit+1))
	if err != nil || len(b) > responseLimit {
		return "invalid_response"
	}
	if c.Source == "kavita" {
		var sessions []json.RawMessage
		if json.Unmarshal(b, &sessions) != nil || sessions == nil {
			return "invalid_response"
		}
	} else {
		var user struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(b, &user) != nil || user.ID == "" {
			return "invalid_response"
		}
	}
	return "connection_verified"
}

type integrationView struct {
	ID              int64
	Source          string
	Name            string
	URL             string
	AllowHTTP       bool
	IntervalMinutes int
}

type integrationsView struct {
	CSRF     string
	Revision uint64
	Servers  []integrationView
	Result   string
}

var integrationPage = template.Must(template.New("integrations").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>WatchWeaver · Integrations</title>
<style>body{font:16px system-ui;background:#171722;color:#eee;margin:2rem}main{max-width:780px;margin:auto}a{color:#c4b5fd}form{border:1px solid #555;border-radius:8px;padding:1rem;margin:1rem 0}label{display:block;margin:.7rem 0}input:not([type=checkbox]),select{display:block;box-sizing:border-box;width:100%;padding:.5rem;background:#242432;color:#fff;border:1px solid #777;border-radius:4px}button{padding:.6rem .9rem;margin:.2rem .5rem .2rem 0;background:#c4b5fd;color:#171722;border:0;border-radius:4px}small{color:#bbb}</style>
<main><p><a href="/">← Status and events</a> · <a href="/servers">Jellyfin servers</a></p><h1>Integrations</h1><p>Configure Kavita and Audiobookshelf connections. Activity ingestion and automatic sync are not yet available; saved intervals are preferences for future sync. No background requests run.</p>
{{if .Result}}<p role="status">Connection test: {{.Result}}</p>{{end}}
{{define "interval"}}<label>Future sync interval<select name="interval_minutes"><option value="0" {{if eq . 0}}selected{{end}}>Manual only</option><option value="15" {{if eq . 15}}selected{{end}}>15 minutes</option><option value="30" {{if eq . 30}}selected{{end}}>30 minutes</option><option value="60" {{if eq . 60}}selected{{end}}>1 hour</option><option value="360" {{if eq . 360}}selected{{end}}>6 hours</option><option value="1440" {{if eq . 1440}}selected{{end}}>24 hours</option></select></label>{{end}}
{{range .Servers}}<form action="/integrations" method="post" autocomplete="off"><h2>{{.Name}} <small>{{.Source}}</small></h2><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="revision" value="{{$.Revision}}"><input type="hidden" name="id" value="{{.ID}}"><input type="hidden" name="source" value="{{.Source}}">
<label>Name<input name="name" required maxlength="80" value="{{.Name}}"></label><label>Base URL<input name="url" type="url" required maxlength="2048" value="{{.URL}}"></label><label>API key (blank keeps saved key if URL is unchanged)<input type="password" name="api_key" maxlength="1024" autocomplete="new-password"></label><label><input type="checkbox" name="allow_http" value="1" {{if .AllowHTTP}}checked{{end}}> Allow unencrypted HTTP on trusted LAN</label>
{{template "interval" .IntervalMinutes}}<button name="action" value="save">Save</button><button name="action" value="test" formnovalidate>Test saved connection</button><button name="action" value="delete" formnovalidate>Remove connection</button></form>{{else}}<p>No connections configured.</p>{{end}}
<form action="/integrations" method="post" autocomplete="off"><h2>Add integration</h2><input type="hidden" name="csrf" value="{{.CSRF}}"><input type="hidden" name="revision" value="{{.Revision}}"><label>Source<select name="source"><option value="kavita">Kavita</option><option value="audiobookshelf">Audiobookshelf</option></select></label><label>Name<input name="name" required maxlength="80"></label><label>Base URL<input name="url" type="url" required maxlength="2048"></label><label>API key<input name="api_key" type="password" required maxlength="1024" autocomplete="new-password"></label><label><input type="checkbox" name="allow_http" value="1"> Allow unencrypted HTTP on trusted LAN</label>{{template "interval" 60}}<button name="action" value="save">Add integration</button></form></main></html>`))

func (a *App) integrationsPage(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if r.ParseForm() != nil {
			code(w, 400, "invalid_form")
			return
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			code(w, 403, "csrf_rejected")
			return
		}
	}
	a.settingsMu.Lock()
	var test *integrationConfig
	defer func() {
		a.settingsMu.Unlock()
		if test != nil {
			result := probeIntegration(r.Context(), *test)
			a.integrationProbe.Store(false)
			http.Redirect(w, r, "/integrations?result="+result, http.StatusSeeOther)
		}
	}()
	if a.workerContext == nil || a.workerContext.Err() != nil {
		code(w, 503, "settings_unavailable")
		return
	}
	if r.Method == "POST" {
		if !tokenEqual(a.csrfToken(), r.PostForm.Get("csrf")) {
			code(w, 403, "csrf_rejected")
			return
		}
		rev, err := strconv.ParseUint(r.PostForm.Get("revision"), 10, 64)
		if err != nil || rev != a.settingsRevision {
			code(w, 409, "settings_changed_reload")
			return
		}
	}
	items, err := a.integrations(r.Context())
	if err != nil {
		code(w, 503, "storage_unavailable")
		return
	}
	if r.Method == "GET" {
		v := integrationsView{CSRF: a.csrfToken(), Revision: a.settingsRevision}
		switch result := r.URL.Query().Get("result"); result {
		case "connection_verified", "invalid_configuration", "network_or_timeout", "authentication_failed", "endpoint_missing_or_unsupported_version", "http_error", "invalid_response":
			v.Result = strings.ReplaceAll(result, "_", " ")
		}
		for _, c := range items {
			v.Servers = append(v.Servers, integrationView{c.ID, c.Source, c.Name, c.URL, c.AllowHTTP, c.IntervalMinutes})
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = integrationPage.Execute(w, v)
		return
	}
	var old *integrationConfig
	if raw := r.PostForm.Get("id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err == nil {
			for i := range items {
				if items[i].ID == id {
					old = &items[i]
					break
				}
			}
		}
		if old == nil {
			code(w, 409, "settings_changed_reload")
			return
		}
	}
	switch r.PostForm.Get("action") {
	case "test":
		if old == nil {
			code(w, 400, "unknown_integration")
			return
		}
		if !a.integrationProbe.CompareAndSwap(false, true) {
			code(w, 429, "connection_test_in_progress")
			return
		}
		test = old
		return
	case "delete":
		if old == nil {
			code(w, 400, "unknown_integration")
			return
		}
		_, err = a.db.ExecContext(r.Context(), "DELETE FROM integrations WHERE id=?", old.ID)
	case "save":
		interval, parseErr := strconv.Atoi(r.PostForm.Get("interval_minutes"))
		c := integrationConfig{Source: r.PostForm.Get("source"), Name: trim(r.PostForm.Get("name")), URL: trim(r.PostForm.Get("url")), APIKey: trim(r.PostForm.Get("api_key")), AllowHTTP: r.PostForm.Get("allow_http") == "1", IntervalMinutes: interval}
		if old != nil {
			if c.Source != old.Source {
				code(w, 400, "source_cannot_change")
				return
			}
			if c.APIKey == "" && c.URL == old.URL {
				c.APIKey = old.APIKey
			}
		}
		if parseErr != nil || validateIntegration(c) != nil || (old == nil && len(items) >= 32) {
			code(w, 400, "invalid_integration_configuration")
			return
		}
		for _, item := range items {
			if item.Source == c.Source && item.Name == c.Name && (old == nil || item.ID != old.ID) {
				code(w, 409, "integration_name_in_use")
				return
			}
		}
		if old == nil {
			_, err = a.db.ExecContext(r.Context(), "INSERT INTO integrations(source,name,url,api_key,allow_http,interval_minutes) VALUES(?,?,?,?,?,?)", c.Source, c.Name, c.URL, c.APIKey, c.AllowHTTP, c.IntervalMinutes)
		} else {
			_, err = a.db.ExecContext(r.Context(), "UPDATE integrations SET name=?,url=?,api_key=?,allow_http=?,interval_minutes=? WHERE id=?", c.Name, c.URL, c.APIKey, c.AllowHTTP, c.IntervalMinutes, old.ID)
		}
	default:
		code(w, 400, "invalid_action")
		return
	}
	if err != nil {
		code(w, 503, "storage_unavailable")
		return
	}
	a.settingsRevision++
	http.Redirect(w, r, "/integrations", http.StatusSeeOther)
}
