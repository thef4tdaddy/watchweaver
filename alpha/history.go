package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const historyLimit = 50

type HistoryFilter struct {
	Search    string `json:"q"`
	Server    string `json:"server"`
	User      string `json:"user"`
	Person    string `json:"person"`
	Media     string `json:"media"`
	Transport string `json:"transport"`
	From      string `json:"from"`
	Through   string `json:"through"`
	Before    int64  `json:"before,omitempty"`
	After     int64  `json:"after,omitempty"`
}

type HistoryEntry struct {
	Entry
	Source     string `json:"source"`
	Series     string `json:"series,omitempty"`
	EventType  string `json:"event_type"`
	ReceivedAt string `json:"received_at"`
}

type HistoryView struct {
	Filter HistoryFilter  `json:"filter"`
	Events []HistoryEntry `json:"events"`
	Newer  string         `json:"newer,omitempty"`
	Older  string         `json:"older,omitempty"`
	First  string         `json:"first"`
	People []Person       `json:"-"`
}

var errHistoryFilter = errors.New("invalid history filter")

func parseHistoryFilter(r *http.Request) (HistoryFilter, error) {
	q := r.URL.Query()
	f := HistoryFilter{
		Search: trim(q.Get("q")), Server: trim(q.Get("server")), User: trim(q.Get("user")),
		Person: q.Get("person"), Media: q.Get("media"), Transport: q.Get("transport"),
		From: q.Get("from"), Through: q.Get("through"),
	}
	if len(f.Search) > 256 || len(f.Server) > 256 || len(f.User) > 256 {
		return f, errHistoryFilter
	}
	if f.Media != "" && f.Media != "movie" && f.Media != "episode" {
		return f, errHistoryFilter
	}
	if f.Transport != "" && f.Transport != "push" && f.Transport != "sse" {
		return f, errHistoryFilter
	}
	if f.Person != "" && f.Person != "unmapped" {
		if id, err := strconv.ParseInt(f.Person, 10, 64); err != nil || id < 1 {
			return f, errHistoryFilter
		}
	}
	for _, value := range []string{f.From, f.Through} {
		if value != "" {
			if t, err := time.Parse(time.DateOnly, value); err != nil || t.Year() < 1 || t.Year() > 9998 {
				return f, errHistoryFilter
			}
		}
	}
	if f.From != "" && f.Through != "" && f.From > f.Through {
		return f, errHistoryFilter
	}
	for key, dest := range map[string]*int64{"before": &f.Before, "after": &f.After} {
		if v := q.Get(key); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 1 {
				return f, errHistoryFilter
			}
			*dest = n
		}
	}
	if f.Before != 0 && f.After != 0 {
		return f, errHistoryFilter
	}
	return f, nil
}

func (f HistoryFilter) query() url.Values {
	q := url.Values{}
	for k, v := range map[string]string{"q": f.Search, "server": f.Server, "user": f.User, "person": f.Person, "media": f.Media, "transport": f.Transport, "from": f.From, "through": f.Through} {
		if v != "" {
			q.Set(k, v)
		}
	}
	return q
}

func (f HistoryFilter) link(key string, id int64) string {
	q := f.query()
	if id > 0 {
		q.Set(key, strconv.FormatInt(id, 10))
	}
	if len(q) == 0 {
		return "/history"
	}
	return "/history?" + q.Encode()
}

func (a *App) history(ctx context.Context, f HistoryFilter) (HistoryView, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	v := HistoryView{Filter: f, Events: []HistoryEntry{}, First: f.link("", 0)}
	var clauses []string
	var args []any
	add := func(s string, value ...any) {
		clauses = append(clauses, s)
		args = append(args, value...)
	}
	if f.Search != "" {
		add("(instr(lower(e.title),lower(?))>0 OR instr(lower(coalesce(json_extract(e.payload,'$.item.series_title'),'')),lower(?))>0)", f.Search, f.Search)
	}
	if f.Server != "" {
		add("e.server_id=?", f.Server)
	}
	if f.User != "" {
		add("e.user_id=?", f.User)
	}
	if f.Person == "unmapped" {
		add("l.person_id IS NULL")
	} else if f.Person != "" {
		id, _ := strconv.ParseInt(f.Person, 10, 64)
		add("l.person_id=?", id)
	}
	if f.Media != "" {
		add("e.media_type=?", f.Media)
	}
	if f.Transport != "" {
		add("e.transport=?", f.Transport)
	}
	if f.From != "" {
		add("e.occurred_at>=?", f.From)
	}
	if f.Through != "" {
		t, _ := time.Parse(time.DateOnly, f.Through)
		add("e.occurred_at<?", t.AddDate(0, 0, 1).Format(time.DateOnly))
	}
	order := "DESC"
	if f.Before != 0 {
		add("e.id<?", f.Before)
	}
	if f.After != 0 {
		add("e.id>?", f.After)
		order = "ASC"
	}
	query := `SELECT e.id,e.server_id,e.title,e.media_type,e.occurred_at,e.transport,e.event_id,e.user_id,
 coalesce(p.id,0),coalesce(p.name,''),e.source,coalesce(json_extract(e.payload,'$.item.series_title'),''),
 coalesce(json_extract(e.payload,'$.event_type'),''),e.received_at
 FROM events e LEFT JOIN account_links l ON l.source=e.source AND l.server_id=e.server_id AND l.user_id=e.user_id LEFT JOIN people p ON p.id=l.person_id`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY e.id " + order + " LIMIT ?"
	args = append(args, historyLimit+1)
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var e HistoryEntry
		if err := rows.Scan(&e.ID, &e.Server, &e.Title, &e.Type, &e.Occurred, &e.Transport, &e.EventID, &e.UserID, &e.PersonID, &e.PersonName, &e.Source, &e.Series, &e.EventType, &e.ReceivedAt); err != nil {
			rows.Close()
			return v, err
		}
		v.Events = append(v.Events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return v, err
	}
	more := len(v.Events) > historyLimit
	if more {
		v.Events = v.Events[:historyLimit]
	}
	if f.After != 0 {
		for i, j := 0, len(v.Events)-1; i < j; i, j = i+1, j-1 {
			v.Events[i], v.Events[j] = v.Events[j], v.Events[i]
		}
	}
	if len(v.Events) > 0 {
		if f.Before != 0 || (f.After != 0 && more) {
			v.Newer = f.link("after", v.Events[0].ID)
		}
		if f.After != 0 || (f.After == 0 && more) {
			v.Older = f.link("before", v.Events[len(v.Events)-1].ID)
		}
	}
	return v, nil
}

func (a *App) historyJSON(w http.ResponseWriter, r *http.Request) {
	f, err := parseHistoryFilter(r)
	if err != nil {
		code(w, 400, "invalid_history_filter")
		return
	}
	v, err := a.history(r.Context(), f)
	if err != nil {
		code(w, 503, "history_unavailable")
		return
	}
	// Same filter encoding and cursor, but link to JSON instead of HTML.
	v.First = "/api" + v.First
	if v.Newer != "" {
		v.Newer = "/api" + v.Newer
	}
	if v.Older != "" {
		v.Older = "/api" + v.Older
	}
	jsonOut(w, 200, v)
}

const historyStyle = `<style>body{font:16px system-ui;background:#171722;color:#eee;margin:2rem}main{max-width:1200px;margin:auto}a{color:#c4b5fd}section{overflow:auto}table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:.6rem;border-bottom:1px solid #555;overflow-wrap:anywhere}td{max-width:240px}form{display:flex;flex-wrap:wrap;gap:.8rem;align-items:end;padding:1rem;border:1px solid #555;border-radius:8px}label{display:grid;gap:.25rem}input,select,button{background:#292938;color:#eee;padding:.5rem;border:1px solid #777;border-radius:4px;max-width:100%}button{background:#c4b5fd;color:#171722}small{color:#bbb}pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#242432;padding:1rem;border-radius:8px}</style>`

var historyTemplate = template.Must(template.New("history").Funcs(template.FuncMap{"idstr": func(id int64) string { return strconv.FormatInt(id, 10) }}).Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>WatchWeaver · History</title>` + historyStyle + `<main><p><a href="/">← Status</a> · <a href="/users">Users</a> · <a href="/diagnostics">Diagnostics</a></p><h1>Watch history</h1>
<form action="/history" method="get"><label>Title or series<input name="q" maxlength="256" value="{{.Filter.Search}}"></label><label>Server ID<input name="server" maxlength="256" value="{{.Filter.Server}}"></label><label>Account ID<input name="user" maxlength="256" value="{{.Filter.User}}"></label>
<label>Person<select name="person"><option value="">All</option><option value="unmapped" {{if eq .Filter.Person "unmapped"}}selected{{end}}>Unmapped</option>{{$person := .Filter.Person}}{{range .People}}<option value="{{.ID}}" {{if eq $person (idstr .ID)}}selected{{end}}>{{.Name}}</option>{{end}}</select></label>
<label>Media<select name="media"><option value="">All</option><option value="movie" {{if eq .Filter.Media "movie"}}selected{{end}}>Movie</option><option value="episode" {{if eq .Filter.Media "episode"}}selected{{end}}>Episode</option></select></label>
<label>Transport<select name="transport"><option value="">All</option><option value="push" {{if eq .Filter.Transport "push"}}selected{{end}}>Push</option><option value="sse" {{if eq .Filter.Transport "sse"}}selected{{end}}>SSE</option></select></label>
<label>From (UTC)<input type="date" name="from" value="{{.Filter.From}}"></label><label>Through (UTC)<input type="date" name="through" value="{{.Filter.Through}}"></label><button>Filter</button><a href="/history">Clear</a></form>
<p>Newest received first · up to 50 per page</p><section><table><tr><th>Title / series</th><th>Person or account</th><th>Server</th><th>Occurred UTC</th><th>Transport</th></tr>{{range .Events}}<tr><td><a href="/history/{{.ID}}">{{.Title}}</a>{{if .Series}}<p><small>{{.Series}}</small></p>{{end}}</td><td>{{if .PersonName}}{{.PersonName}}{{else}}{{.UserID}} (unmapped){{end}}</td><td>{{.Server}}</td><td>{{.Occurred}}</td><td>{{.Transport}}</td></tr>{{else}}<tr><td colspan="5">No matching events.</td></tr>{{end}}</table></section>
<p><a href="{{.First}}">Newest</a>{{if .Newer}} · <a href="{{.Newer}}">Newer</a>{{end}}{{if .Older}} · <a href="{{.Older}}">Older</a>{{end}}</p></main></html>`))

func (a *App) historyPage(w http.ResponseWriter, r *http.Request) {
	f, err := parseHistoryFilter(r)
	if err != nil {
		code(w, 400, "invalid_history_filter")
		return
	}
	v, err := a.history(r.Context(), f)
	if err != nil {
		code(w, 503, "history_unavailable")
		return
	}
	rows, err := a.db.QueryContext(r.Context(), "SELECT id,name FROM people ORDER BY name,id LIMIT 128")
	if err != nil {
		code(w, 503, "history_unavailable")
		return
	}
	defer rows.Close()
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.Name); err != nil {
			code(w, 503, "history_unavailable")
			return
		}
		v.People = append(v.People, p)
	}
	if rows.Err() != nil {
		code(w, 503, "history_unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = historyTemplate.Execute(w, v)
}

var eventDetailTemplate = template.Must(template.New("detail").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>WatchWeaver · Event</title>` + historyStyle + `<main><p><a href="/history">← History</a> · <a href="/api/events/{{.ID}}">Original JSON</a></p><h1>{{.Title}}</h1><p>Recorded event #{{.ID}} · {{.Transport}} · {{.Received}}</p><p>Person: {{if .Person}}{{.Person}}{{else}}Unmapped{{end}}</p><h2>Original event</h2><pre>{{.Payload}}</pre></main></html>`))

func (a *App) historyDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/history/"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	var title, transport, received, person, payload string
	err = a.db.QueryRowContext(r.Context(), `SELECT e.title,e.transport,e.received_at,coalesce(p.name,''),e.payload FROM events e
 LEFT JOIN account_links l ON l.source=e.source AND l.server_id=e.server_id AND l.user_id=e.user_id LEFT JOIN people p ON p.id=l.person_id WHERE e.id=?`, id).Scan(&title, &transport, &received, &person, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		code(w, 503, "history_unavailable")
		return
	}
	var pretty bytes.Buffer
	// Indent the original JSON without changing numeric precision or rendering HTML.
	if json.Indent(&pretty, []byte(payload), "", "  ") == nil {
		payload = pretty.String()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = eventDetailTemplate.Execute(w, map[string]any{"ID": id, "Title": title, "Transport": transport, "Received": received, "Person": person, "Payload": payload})
}
