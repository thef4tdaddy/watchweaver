package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

const version = "0.2.0-alpha.7"
const maxPayload = 64 << 10
const applicationID = 0x57574131

type Config struct {
	AdminToken string         `json:"admin_token"`
	PushToken  string         `json:"push_token"`
	Remotes    []RemoteConfig `json:"remotes"`
}
type RemoteConfig struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	APIKey    string   `json:"api_key"`
	ServerID  string   `json:"server_id"`
	UserIDs   []string `json:"user_ids"`
	AllowHTTP bool     `json:"allow_http"`
}
type RemoteStatus struct {
	Name      string    `json:"name"`
	State     string    `json:"state"`
	LastEvent time.Time `json:"last_event,omitempty"`
	Received  int64     `json:"received"`
	Rejected  int64     `json:"rejected"`
	ConnectionHealth
}
type App struct {
	db               *sql.DB
	config           Config
	mu               sync.Mutex
	remotes          map[string]RemoteStatus
	lastProbe        time.Time
	pushHealth       PushHealth
	identityRevision uint64
	inFlight         atomic.Int32
	settingsMu       sync.Mutex
	settingsRevision uint64
	settingsCSRF     string
	workers          map[string]remoteWorker
	workerContext    context.Context
	remoteRunner     func(context.Context, RemoteConfig)
	maintenance      *Maintenance
	integrationProbe atomic.Bool
}

func openDB(path string) (*sql.DB, error) {
	// Resolve a literal filesystem path, not a caller-supplied SQLite URI.
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("alpha database must be a private regular file (0600)")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// A new alpha-specific file is required. Never migrate or initialize a legacy DB.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	fresh := err == nil
	if fresh {
		if err = f.Close(); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout%285000%29&_pragma=synchronous%28FULL%29&_pragma=foreign_keys%281%29"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(err error) (*sql.DB, error) { db.Close(); return nil, err }
	var id int
	if err = db.QueryRow("PRAGMA application_id").Scan(&id); err != nil {
		return fail(err)
	}
	if !fresh && id != applicationID {
		return fail(errors.New("refusing non-alpha database; use a new path"))
	}
	if fresh {
		tx, err := db.Begin()
		if err != nil {
			return fail(err)
		}
		_, err = tx.Exec(`CREATE TABLE events (
   id INTEGER PRIMARY KEY, source TEXT NOT NULL, server_id TEXT NOT NULL,
   event_id TEXT NOT NULL, fingerprint TEXT NOT NULL, user_id TEXT NOT NULL,
   media_type TEXT NOT NULL, item_id TEXT NOT NULL, title TEXT NOT NULL,
   occurred_at TEXT NOT NULL, received_at TEXT NOT NULL, transport TEXT NOT NULL,
   payload TEXT NOT NULL, UNIQUE(source,server_id,event_id)
  ); PRAGMA application_id=1465336113; PRAGMA user_version=1;`)
		if err != nil {
			tx.Rollback()
			return fail(err)
		}
		if err = tx.Commit(); err != nil {
			return fail(err)
		}
	}
	var schema int
	if err = db.QueryRow("PRAGMA user_version").Scan(&schema); err != nil || (schema < 1 || schema > 4) {
		return fail(errors.New("unsupported alpha database schema"))
	}
	if schema == 1 {
		tx, err := db.Begin()
		if err != nil {
			return fail(err)
		}
		if _, err = tx.Exec("CREATE TABLE remote_settings (id INTEGER PRIMARY KEY CHECK(id=1), payload TEXT NOT NULL); PRAGMA user_version=2"); err != nil {
			tx.Rollback()
			return fail(err)
		}
		if err = tx.Commit(); err != nil {
			return fail(err)
		}
	}
	if schema < 3 {
		if err = migrateIdentities(db); err != nil {
			return fail(err)
		}
	}
	if schema < 4 {
		if err = migrateIntegrations(db); err != nil {
			return fail(err)
		}
	}
	var mode string
	if err = db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		return fail(errors.New("alpha database requires WAL"))
	}
	if _, err = db.Exec("PRAGMA wal_autocheckpoint=1000"); err != nil {
		return fail(err)
	}
	return db, nil
}

func (a *App) accept(ctx context.Context, e Event, transport string) (Result, error) {
	if err := validate(e); err != nil {
		return Result{}, err
	}
	fp, err := eventFingerprint(e)
	if err != nil {
		return Result{}, err
	}
	data, err := json.Marshal(e)
	if err != nil {
		return Result{}, err
	}
	at, _ := time.Parse(time.RFC3339Nano, e.OccurredAt)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback()
	var id int64
	var existing string
	err = tx.QueryRowContext(ctx, "SELECT id,fingerprint FROM events WHERE source='jellyfin' AND server_id=? AND event_id=?", trim(e.Server.ID), trim(e.EventID)).Scan(&id, &existing)
	if err == nil {
		if existing != fp {
			return Result{}, ErrEventConflict
		}
		return Result{WatchEventID: id, Duplicate: true, ProtocolVersion: 1}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Result{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO events(source,server_id,event_id,fingerprint,user_id,media_type,item_id,title,occurred_at,received_at,transport,payload)
 VALUES('jellyfin',?,?,?,?,?,?,?,?,?,?,?)`, trim(e.Server.ID), trim(e.EventID), fp, trim(e.User.ID), e.Item.Type, trim(e.Item.ID), e.Item.Title, at.UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano), transport, string(data))
	if err != nil {
		return Result{}, err
	}
	id, err = res.LastInsertId()
	if err != nil {
		return Result{}, err
	}
	if err = tx.Commit(); err != nil {
		return Result{}, err
	}
	return Result{WatchEventID: id, ProtocolVersion: 1}, nil
}
func tokenEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}
func bearer(r *http.Request) string {
	p := strings.Fields(r.Header.Get("Authorization"))
	if len(p) == 2 && strings.EqualFold(p[0], "Bearer") {
		return p[1]
	}
	return ""
}
func jsonOut(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func code(w http.ResponseWriter, status int, s string) {
	jsonOut(w, status, map[string]string{"code": s})
}
func (a *App) ingest(w http.ResponseWriter, r *http.Request) {
	// Plugin's browser-based connection test uses CORS; no cookie credentials.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Jellyfin-Server-Version, X-WatchWeaver-Plugin-Version")
	w.Header().Set("Access-Control-Allow-Methods", "HEAD, POST, OPTIONS")
	if r.Method == "OPTIONS" {
		w.WriteHeader(204)
		return
	}
	if r.Method != "HEAD" && r.Method != "POST" {
		w.Header().Set("Allow", "HEAD, POST, OPTIONS")
		code(w, 405, "method_not_allowed")
		return
	}
	if !tokenEqual(a.config.PushToken, bearer(r)) {
		a.pushOutcome("invalid_token")
		code(w, 401, "invalid_token")
		return
	}
	if r.Method == "HEAD" {
		a.mu.Lock()
		a.lastProbe = time.Now().UTC()
		a.mu.Unlock()
		w.Header().Set("X-WatchWeaver-Protocol-Version", "1")
		w.WriteHeader(204)
		return
	}
	if a.inFlight.Add(1) > 32 {
		a.inFlight.Add(-1)
		w.Header().Set("Retry-After", "1")
		a.pushOutcome("ingest_busy")
		code(w, 429, "ingest_busy")
		return
	}
	defer a.inFlight.Add(-1)
	r.Body = http.MaxBytesReader(w, r.Body, maxPayload)
	dec := json.NewDecoder(r.Body)
	var e Event
	if err := dec.Decode(&e); err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			a.pushOutcome("payload_too_large")
			code(w, 413, "payload_too_large")
		} else {
			a.pushOutcome("invalid_json")
			code(w, 400, "invalid_json")
		}
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			a.pushOutcome("payload_too_large")
			code(w, 413, "payload_too_large")
		} else {
			a.pushOutcome("invalid_json")
			code(w, 400, "invalid_json")
		}
		return
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" && key != e.EventID {
		a.pushOutcome("idempotency_key_mismatch")
		code(w, 400, "idempotency_key_mismatch")
		return
	}
	result, err := a.accept(r.Context(), e, "push")
	switch {
	case errors.Is(err, ErrInvalidEvent):
		a.pushOutcome("invalid_event")
		code(w, 400, "invalid_event")
	case errors.Is(err, ErrEventConflict):
		a.pushOutcome("event_conflict")
		code(w, 409, "event_conflict")
	case err != nil:
		a.pushOutcome("storage_unavailable")
		code(w, 503, "storage_unavailable")
	default:
		status := 202
		if result.Duplicate {
			status = 200
			a.pushOutcome("duplicate")
		} else {
			a.pushOutcome("accepted")
		}
		jsonOut(w, status, result)
	}
}
func (a *App) admin(next http.HandlerFunc, allowPost ...bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		u, p, ok := r.BasicAuth()
		if !((ok && u == "admin" && tokenEqual(a.config.AdminToken, p)) || tokenEqual(a.config.AdminToken, bearer(r))) {
			w.Header().Set("WWW-Authenticate", `Basic realm="WatchWeaver Alpha"`)
			code(w, 401, "authentication_required")
			return
		}
		if r.Method != "GET" && !(r.Method == "POST" && len(allowPost) > 0 && allowPost[0]) {
			code(w, 405, "method_not_allowed")
			return
		}
		next(w, r)
	}
}

type Entry struct {
	ID         int64  `json:"id"`
	Server     string `json:"server_id"`
	Title      string `json:"title"`
	Type       string `json:"type"`
	Occurred   string `json:"occurred_at"`
	Transport  string `json:"transport"`
	EventID    string `json:"event_id"`
	UserID     string `json:"user_id"`
	PersonID   int64  `json:"person_id,omitempty"`
	PersonName string `json:"person_name,omitempty"`
}

func (a *App) entries(ctx context.Context) ([]Entry, error) {
	return a.recentEntries(ctx, 100)
}

func (a *App) recentEntries(ctx context.Context, limit int) ([]Entry, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT e.id,e.server_id,e.title,e.media_type,e.occurred_at,e.transport,e.event_id,e.user_id,coalesce(p.id,0),coalesce(p.name,'') FROM events e LEFT JOIN account_links l ON l.source=e.source AND l.server_id=e.server_id AND l.user_id=e.user_id LEFT JOIN people p ON p.id=l.person_id ORDER BY e.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		if err = rows.Scan(&e.ID, &e.Server, &e.Title, &e.Type, &e.Occurred, &e.Transport, &e.EventID, &e.UserID, &e.PersonID, &e.PersonName); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
func (a *App) status(ctx context.Context) (map[string]any, error) {
	var count int64
	if err := a.db.QueryRowContext(ctx, "SELECT count(*) FROM events").Scan(&count); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rs := make([]RemoteStatus, 0, len(a.config.Remotes))
	for _, r := range a.config.Remotes {
		rs = append(rs, a.remotes[r.Name])
	}
	return map[string]any{"version": version, "events": count, "push_enabled": a.config.PushToken != "", "last_probe": a.lastProbe, "remotes": rs, "push": a.pushHealth}, nil
}

var page = template.Must(template.New("status").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>WatchWeaver Alpha</title><style>body{font:16px system-ui;background:#171722;color:#eee;margin:2rem}table{border-collapse:collapse;width:100%}td,th{padding:.5rem;text-align:left;border-bottom:1px solid #555}a{color:#c4b5fd}small{color:#bbb}main{max-width:1100px;margin:auto}section{overflow:auto}</style><main><h1>WatchWeaver <small>{{.Status.version}}</small></h1><p>{{.Status.events}} recorded events · Push enabled: {{.Status.push_enabled}}</p>{{range .Status.remotes}}<p>{{.Name}}: {{.State}} · {{.Received}} received · {{.Rejected}} rejected</p>{{end}}<p><a href="/servers">Servers</a> · <a href="/integrations">Integrations</a> · <a href="/diagnostics">Diagnostics</a> · <a href="/users">Users</a> · <a href="/history">History</a> · <a href="/maintenance">Maintenance</a> · <a href="/">Refresh</a> · <a href="/api/status">Status JSON</a></p><section><h2>Latest 10 events</h2><table><tr><th>Title</th><th>Type</th><th>Server ID</th><th>Occurred UTC</th><th>Transport</th><th>User</th></tr>{{range .Entries}}<tr><td><a href="/api/events/{{.ID}}">{{.Title}}</a></td><td>{{.Type}}</td><td>{{.Server}}</td><td>{{.Occurred}}</td><td>{{.Transport}}</td><td>{{if .PersonName}}{{.PersonName}}{{else}}{{.UserID}} (unmapped){{end}}</td></tr>{{else}}<tr><td colspan="6">No events received.</td></tr>{{end}}</table></section></main></html>`))

func (a *App) handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("/api/v1/ingest/jellyfin/events", a.ingest)
	m.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	m.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if a.db.PingContext(ctx) != nil {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
	})
	m.HandleFunc("/servers", a.admin(a.serversPage, true))
	m.HandleFunc("/integrations", a.admin(a.integrationsPage, true))
	m.HandleFunc("/diagnostics", a.admin(a.diagnosticsPage))
	m.HandleFunc("/api/diagnostics", a.admin(a.diagnosticsJSON))
	m.HandleFunc("/users", a.admin(a.usersPage, true))
	m.HandleFunc("/api/users", a.admin(a.usersJSON))
	m.HandleFunc("/history", a.admin(a.historyPage))
	m.HandleFunc("/history/", a.admin(a.historyDetail))
	m.HandleFunc("/api/history", a.admin(a.historyJSON))
	m.HandleFunc("/maintenance", a.admin(a.maintenancePage, true))
	m.HandleFunc("/api/maintenance", a.admin(a.maintenanceJSON))
	m.HandleFunc("/api/status", a.admin(func(w http.ResponseWriter, r *http.Request) {
		v, err := a.status(r.Context())
		if err != nil {
			code(w, 503, "storage_unavailable")
			return
		}
		jsonOut(w, 200, v)
	}))
	m.HandleFunc("/api/events", a.admin(func(w http.ResponseWriter, r *http.Request) {
		v, err := a.entries(r.Context())
		if err != nil {
			code(w, 503, "storage_unavailable")
			return
		}
		jsonOut(w, 200, v)
	}))
	m.HandleFunc("/api/events/", a.admin(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/events/"), 10, 64)
		if err != nil || id < 1 {
			http.NotFound(w, r)
			return
		}
		var payload string
		if err = a.db.QueryRowContext(r.Context(), "SELECT payload FROM events WHERE id=?", id).Scan(&payload); errors.Is(err, sql.ErrNoRows) {
			http.NotFound(w, r)
			return
		} else if err != nil {
			code(w, 503, "storage_unavailable")
			return
		}
		jsonOut(w, 200, json.RawMessage(payload))
	}))
	m.HandleFunc("/", a.admin(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		s, err := a.status(r.Context())
		if err != nil {
			code(w, 503, "storage_unavailable")
			return
		}
		e, err := a.recentEntries(r.Context(), 10)
		if err != nil {
			code(w, 503, "storage_unavailable")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = page.Execute(w, map[string]any{"Status": s, "Entries": e})
	}))
	return m
}
func loadConfig() (Config, error) {
	var c Config
	path := os.Getenv("WATCHWEAVER_ALPHA_CONFIG")
	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return c, err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return c, errors.New("invalid config file")
		}
		d := json.NewDecoder(io.LimitReader(f, (1<<20)+1))
		d.DisallowUnknownFields()
		if err = d.Decode(&c); err != nil {
			return c, err
		}
		if d.Decode(new(any)) != io.EOF {
			return c, errors.New("trailing config data")
		}
	}
	if x := os.Getenv("WATCHWEAVER_ALPHA_ADMIN_TOKEN"); x != "" {
		c.AdminToken = x
	}
	if x := os.Getenv("WATCHWEAVER_ALPHA_PUSH_TOKEN"); x != "" {
		c.PushToken = x
	}
	if len(c.AdminToken) < 32 || (c.PushToken != "" && (len(c.PushToken) < 32 || tokenEqual(c.AdminToken, c.PushToken))) {
		return c, errors.New("use separate tokens of at least 32 characters")
	}
	if err := validateRemotes(c.Remotes); err != nil {
		return c, err
	}
	return c, nil
}
func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func main() {
	c, err := loadConfig()
	if err != nil {
		log.Fatal("invalid alpha configuration (check documentation)")
	}
	dbPath := env("WATCHWEAVER_ALPHA_DATABASE", "watchweaver-alpha.db")
	db, err := openDB(dbPath)
	if err != nil {
		log.Fatal("cannot open alpha database (use new dedicated file)")
	}
	defer db.Close()
	a := &App{db: db, config: c, remotes: map[string]RemoteStatus{}}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a.maintenance, err = newMaintenance(ctx, dbPath)
	if err != nil {
		log.Fatal("cannot initialize alpha maintenance")
	}
	if err := a.startSettings(ctx, c.Remotes); err != nil {
		log.Fatal("cannot load alpha remote settings")
	}
	srv := &http.Server{Addr: env("WATCHWEAVER_ALPHA_LISTEN", "127.0.0.1:8080"), Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	log.Printf("WatchWeaver %s ingestion core starting", version)
	select {
	case <-ctx.Done():
	case err = <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Print("HTTP listener stopped unexpectedly")
		}
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	_ = srv.Close()
	a.stopSettings()
	a.maintenance.stop()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "listener failed")
		os.Exit(1)
	}
}
