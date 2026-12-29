package main

import (
	"context"
	"database/sql"
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"unicode"
)

func migrateIdentities(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`CREATE TABLE people (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL COLLATE NOCASE UNIQUE);
 CREATE TABLE account_links (
 source TEXT NOT NULL, server_id TEXT NOT NULL, user_id TEXT NOT NULL,
 person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE RESTRICT,
 PRIMARY KEY(source,server_id,user_id)
 ) WITHOUT ROWID;
 CREATE INDEX events_account ON events(source,server_id,user_id,id);
 CREATE INDEX account_links_person ON account_links(person_id);
 PRAGMA user_version=3;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type Person struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type Account struct {
	Source     string `json:"source"`
	ServerID   string `json:"server_id"`
	UserID     string `json:"user_id"`
	UserName   string `json:"user_name"`
	Events     int64  `json:"events"`
	PersonID   int64  `json:"person_id,omitempty"`
	PersonName string `json:"person_name,omitempty"`
}

const accountPageSize = 50

type UsersView struct {
	People   []Person  `json:"people"`
	Accounts []Account `json:"accounts"`
	Page     int       `json:"page"`
	Previous int       `json:"previous,omitempty"`
	Next     int       `json:"next,omitempty"`
	CSRF     string    `json:"-"`
	Revision uint64    `json:"-"`
}

func userPageNumber(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 || n > 100000 {
		return 1
	}
	return n
}

func (a *App) users(ctx context.Context, page int) (UsersView, error) {
	v := UsersView{People: []Person{}, Accounts: []Account{}, Page: page}
	rows, err := a.db.QueryContext(ctx, "SELECT id,name FROM people ORDER BY name,id LIMIT 128")
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.Name); err != nil {
			rows.Close()
			return v, err
		}
		v.People = append(v.People, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return v, err
	}
	rows, err = a.db.QueryContext(ctx, `WITH observed AS (
 SELECT source,server_id,user_id,count(*) AS n,max(id) AS newest
 FROM events GROUP BY source,server_id,user_id ORDER BY source,server_id,user_id LIMIT ? OFFSET ?
 ) SELECT o.source,o.server_id,o.user_id,coalesce(json_extract(e.payload,'$.user.name'),''),o.n,
 coalesce(p.id,0),coalesce(p.name,'') FROM observed o JOIN events e ON e.id=o.newest
 LEFT JOIN account_links l ON l.source=o.source AND l.server_id=o.server_id AND l.user_id=o.user_id
 LEFT JOIN people p ON p.id=l.person_id ORDER BY o.source,o.server_id,o.user_id`, accountPageSize+1, (page-1)*accountPageSize)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var ac Account
		if err := rows.Scan(&ac.Source, &ac.ServerID, &ac.UserID, &ac.UserName, &ac.Events, &ac.PersonID, &ac.PersonName); err != nil {
			return v, err
		}
		v.Accounts = append(v.Accounts, ac)
	}
	if err = rows.Err(); err != nil {
		return v, err
	}
	if page > 1 {
		v.Previous = page - 1
	}
	if len(v.Accounts) > accountPageSize {
		v.Accounts = v.Accounts[:accountPageSize]
		v.Next = page + 1
	}
	return v, nil
}

func (a *App) usersJSON(w http.ResponseWriter, r *http.Request) {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	v, err := a.users(r.Context(), userPageNumber(r))
	if err != nil {
		code(w, 503, "storage_unavailable")
		return
	}
	jsonOut(w, 200, v)
}

var errIdentityConflict = errors.New("identity conflict")
var errIdentityInvalid = errors.New("invalid identity")

func validPersonName(name string) bool {
	return name != "" && len(name) <= 80 && strings.IndexFunc(name, unicode.IsControl) < 0
}

// One transaction per explicit admin action. Never rewrite event payloads or fingerprints.
func (a *App) changeIdentity(ctx context.Context, r *http.Request) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	name := trim(r.PostForm.Get("name"))
	id, _ := strconv.ParseInt(r.PostForm.Get("person_id"), 10, 64)
	var exists int
	var result sql.Result
	switch r.PostForm.Get("action") {
	case "create", "rename":
		if r.PostForm.Get("action") == "create" {
			id = 0
		}
		if !validPersonName(name) {
			return errIdentityInvalid
		}
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM people WHERE name=? AND id<>?)", name, id).Scan(&exists); err != nil {
			return err
		}
		if exists != 0 {
			return errIdentityConflict
		}
		if r.PostForm.Get("action") == "create" {
			result, err = tx.ExecContext(ctx, "INSERT INTO people(name) SELECT ? WHERE (SELECT count(*) FROM people)<128", name)
		} else {
			result, err = tx.ExecContext(ctx, "UPDATE people SET name=? WHERE id=?", name, id)
		}
	case "delete":
		result, err = tx.ExecContext(ctx, "DELETE FROM people WHERE id=? AND NOT EXISTS(SELECT 1 FROM account_links WHERE person_id=?)", id, id)
	case "link", "unlink":
		source, server, user := r.PostForm.Get("source"), r.PostForm.Get("server_id"), r.PostForm.Get("user_id")
		if source == "" || server == "" || user == "" || len(source) > 80 || len(server) > 256 || len(user) > maxPayload {
			return errIdentityInvalid
		}
		if r.PostForm.Get("action") == "unlink" {
			result, err = tx.ExecContext(ctx, "DELETE FROM account_links WHERE source=? AND server_id=? AND user_id=?", source, server, user)
		} else {
			if id < 1 {
				return errIdentityInvalid
			}
			result, err = tx.ExecContext(ctx, `INSERT INTO account_links(source,server_id,user_id,person_id)
 SELECT ?,?,?,? WHERE EXISTS(SELECT 1 FROM people WHERE id=?)
 AND EXISTS(SELECT 1 FROM events WHERE source=? AND server_id=? AND user_id=?)
 ON CONFLICT(source,server_id,user_id) DO UPDATE SET person_id=excluded.person_id`, source, server, user, id, id, source, server, user)
		}
	default:
		return errIdentityInvalid
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errIdentityConflict
	}
	return tx.Commit()
}

var usersPageTemplate = template.Must(template.New("users").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>WatchWeaver · Users</title><style>body{font:16px system-ui;background:#171722;color:#eee;margin:2rem}main{max-width:950px;margin:auto}a{color:#c4b5fd}form{margin:.6rem 0}article{border:1px solid #555;border-radius:8px;padding:1rem;margin:1rem 0;overflow-wrap:anywhere}input,select,button{background:#292938;color:#eee;padding:.5rem;border:1px solid #777;border-radius:4px;max-width:100%}button{background:#c4b5fd;color:#171722}small{color:#bbb}</style><main><p><a href="/">← Status</a> · <a href="/servers">Servers</a> · <a href="/diagnostics">Diagnostics</a> · <a href="/api/users?page={{.Page}}">JSON</a></p><h1>Users</h1><p>Link accounts from different servers to a person explicitly. Matching usernames are not automatically merged. Historical and future events use the current mapping; original events are unchanged.</p>
<h2>People</h2><form method="post" action="/users"><input type="hidden" name="csrf" value="{{.CSRF}}"><input type="hidden" name="revision" value="{{.Revision}}"><label>New person <input name="name" required maxlength="80"></label> <button name="action" value="create">Create</button></form>
{{range .People}}<form method="post" action="/users"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="revision" value="{{$.Revision}}"><input type="hidden" name="person_id" value="{{.ID}}"><input aria-label="Person name" name="name" required maxlength="80" value="{{.Name}}"> <button name="action" value="rename">Rename</button> <button name="action" value="delete" formnovalidate>Delete if unlinked</button></form>{{end}}
<h2>Observed accounts · page {{.Page}}</h2>{{range .Accounts}}<article><strong>{{if .UserName}}{{.UserName}}{{else}}{{.UserID}}{{end}}</strong> · {{.Events}} events<p><small>{{.Source}} / {{.ServerID}} / {{.UserID}}</small></p><p>Person: {{if .PersonName}}{{.PersonName}}{{else}}Unmapped{{end}}</p><form method="post" action="/users?page={{$.Page}}"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="revision" value="{{$.Revision}}"><input type="hidden" name="source" value="{{.Source}}"><input type="hidden" name="server_id" value="{{.ServerID}}"><input type="hidden" name="user_id" value="{{.UserID}}">{{if $.People}}<label>Link to <select name="person_id" required><option value="">Select person</option>{{$current := .PersonID}}{{range $.People}}<option value="{{.ID}}" {{if eq .ID $current}}selected{{end}}>{{.Name}}</option>{{end}}</select></label> <button name="action" value="link">Save link</button>{{end}}{{if .PersonID}} <button name="action" value="unlink" formnovalidate>Unlink</button>{{end}}</form></article>{{else}}<p>No observed accounts on this page. Accounts appear after their first accepted event.</p>{{end}}
<p>{{if .Previous}}<a href="/users?page={{.Previous}}">Previous</a> · {{end}}{{if .Next}}<a href="/users?page={{.Next}}">Next</a>{{end}}</p></main></html>`))

func (a *App) usersPage(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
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
	if r.Method == "GET" {
		v, err := a.users(r.Context(), userPageNumber(r))
		if err != nil {
			code(w, 503, "storage_unavailable")
			return
		}
		v.CSRF, v.Revision = a.csrfToken(), a.identityRevision
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = usersPageTemplate.Execute(w, v)
		return
	}
	if !tokenEqual(a.csrfToken(), r.PostForm.Get("csrf")) {
		code(w, 403, "csrf_rejected")
		return
	}
	rev, err := strconv.ParseUint(r.PostForm.Get("revision"), 10, 64)
	if err != nil || rev != a.identityRevision {
		code(w, 409, "users_changed_reload")
		return
	}
	err = a.changeIdentity(r.Context(), r)
	switch {
	case errors.Is(err, errIdentityInvalid):
		code(w, 400, "invalid_identity")
	case errors.Is(err, errIdentityConflict):
		code(w, 409, "identity_conflict")
	case err != nil:
		code(w, 503, "storage_unavailable")
	default:
		a.identityRevision++
		http.Redirect(w, r, "/users?page="+strconv.Itoa(userPageNumber(r)), http.StatusSeeOther)
	}
}
