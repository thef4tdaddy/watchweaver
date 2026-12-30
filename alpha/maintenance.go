package main

import (
	"context"
	"database/sql"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxBackups = 20

var errMaintenanceBusy = errors.New("maintenance already running")
var errMaintenanceStopped = errors.New("maintenance stopped")
var errBackupLimit = errors.New("backup limit")
var errIntegrity = errors.New("integrity check failed")

type MaintenanceJob struct {
	Action   string    `json:"action,omitempty"`
	State    string    `json:"state"`
	Code     string    `json:"code,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Backup   string    `json:"backup,omitempty"`
}

type BackupInfo struct {
	Name     string    `json:"name"`
	Bytes    int64     `json:"bytes"`
	Modified time.Time `json:"modified"`
}

type MaintenanceView struct {
	DatabaseBytes int64          `json:"database_bytes"`
	WALBytes      int64          `json:"wal_bytes"`
	SHMBytes      int64          `json:"shm_bytes"`
	BackupBytes   int64          `json:"backup_bytes"`
	Backups       []BackupInfo   `json:"backups"`
	BackupLimit   int            `json:"backup_limit"`
	Job           MaintenanceJob `json:"job"`
	CSRF          string         `json:"-"`
}

type Maintenance struct {
	path   string
	dir    string
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	wg     sync.WaitGroup
	job    MaintenanceJob
}

func newMaintenance(parent context.Context, path string) (*Maintenance, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	return &Maintenance{path: path, dir: path + ".backups", ctx: ctx, cancel: cancel, job: MaintenanceJob{State: "idle"}}, nil
}

func (m *Maintenance) stop() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *Maintenance) start(action string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return errMaintenanceStopped
	}
	if m.job.State == "running" {
		return errMaintenanceBusy
	}
	m.job = MaintenanceJob{Action: action, State: "running", Started: time.Now().UTC()}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 15*time.Minute)
		defer cancel()
		var name string
		var err error
		switch action {
		case "backup":
			name, err = m.backup(ctx)
		case "check":
			err = checkFile(ctx, m.path, true)
		default:
			err = errors.New("unknown maintenance action")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.job.Finished = time.Now().UTC()
		m.job.Backup = name
		m.job.State = "succeeded"
		if err != nil {
			m.job.State = "failed"
			switch {
			case ctx.Err() != nil:
				m.job.Code = "cancelled_or_timed_out"
			case errors.Is(err, errBackupLimit):
				m.job.Code = "backup_limit"
			case errors.Is(err, errIntegrity):
				m.job.Code = "integrity_failed"
			default:
				m.job.Code = "maintenance_failed"
			}
		}
	}()
	return nil
}

func privateDirectory(dir string, create bool) error {
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("backup directory must be private and not a symlink")
	}
	return nil
}

func (m *Maintenance) backups() ([]BackupInfo, error) {
	out := []BackupInfo{}
	if err := privateDirectory(m.dir, false); errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return nil, err
	}
	d, err := os.Open(m.dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	// Bound work even if the operator has filled the directory with unrelated files.
	items, err := d.ReadDir(201)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(items) > 200 {
		return nil, errors.New("backup directory has too many entries")
	}
	for _, item := range items {
		if !strings.HasPrefix(item.Name(), "alpha-") || !strings.HasSuffix(item.Name(), ".sqlite") {
			continue
		}
		info, err := item.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("invalid backup file")
		}
		out = append(out, BackupInfo{Name: item.Name(), Bytes: info.Size(), Modified: info.ModTime().UTC()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

func fileBytes(path string) (int64, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("nonregular database file")
	}
	return info.Size(), nil
}

func (m *Maintenance) view() (MaintenanceView, error) {
	m.mu.Lock()
	job := m.job
	m.mu.Unlock()
	v := MaintenanceView{Job: job, BackupLimit: maxBackups}
	var err error
	if v.DatabaseBytes, err = fileBytes(m.path); err != nil {
		return v, err
	}
	if v.WALBytes, err = fileBytes(m.path + "-wal"); err != nil {
		return v, err
	}
	if v.SHMBytes, err = fileBytes(m.path + "-shm"); err != nil {
		return v, err
	}
	if v.Backups, err = m.backups(); err != nil {
		return v, err
	}
	for _, b := range v.Backups {
		v.BackupBytes += b.Bytes
	}
	return v, nil
}

// Separate, read-only connection prevents expensive maintenance from monopolizing
// the process's single writer. SQLite takes a consistent WAL snapshot.
func readAlpha(ctx context.Context, path string) (*sql.DB, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("not a private alpha database")
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout%285000%29"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var id, schema int
	if err = db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err == nil {
		err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema)
	}
	if err != nil || id != applicationID || (schema != 3 && schema != 4) {
		db.Close()
		return nil, errors.New("not a supported alpha database")
	}
	return db, nil
}

func checkFile(ctx context.Context, path string, full bool) error {
	db, err := readAlpha(ctx, path)
	if err != nil {
		return err
	}
	defer db.Close()
	statement := "PRAGMA quick_check(1)"
	if full {
		statement = "PRAGMA integrity_check(1)"
	}
	var result string
	if err := db.QueryRowContext(ctx, statement).Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errIntegrity
	}
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return errIntegrity
	}
	return rows.Err()
}

func (m *Maintenance) backup(ctx context.Context) (string, error) {
	if err := privateDirectory(m.dir, true); err != nil {
		return "", err
	}
	files, err := m.backups()
	if err != nil {
		return "", err
	}
	if len(files) >= maxBackups {
		return "", errBackupLimit
	}
	db, err := readAlpha(ctx, m.path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	tmp, err := os.CreateTemp(m.dir, ".partial-"+time.Now().UTC().Format("20060102T150405Z")+"-")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	defer os.Remove(path)
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return "", err
	}
	if err := checkFile(ctx, path, false); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	err = f.Sync()
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name := "alpha-" + strings.TrimPrefix(filepath.Base(path), ".partial-") + ".sqlite"
	// Publish atomically without overwriting any existing snapshot.
	if err := os.Link(path, filepath.Join(m.dir, name)); err != nil {
		return "", err
	}
	d, err := os.Open(m.dir)
	if err != nil {
		return name, err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return name, err
	}
	return name, nil
}

func (a *App) maintenanceJSON(w http.ResponseWriter, r *http.Request) {
	if a.maintenance == nil {
		code(w, 503, "maintenance_unavailable")
		return
	}
	v, err := a.maintenance.view()
	if err != nil {
		code(w, 503, "maintenance_unavailable")
		return
	}
	jsonOut(w, 200, v)
}

var maintenanceTemplate = template.Must(template.New("maintenance").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>WatchWeaver · Maintenance</title>` + historyStyle + `<main><p><a href="/">← Status</a> · <a href="/history">History</a> · <a href="/api/maintenance">JSON</a></p><h1>Maintenance</h1><h2>Storage</h2><p>Database: {{.DatabaseBytes}} bytes · WAL: {{.WALBytes}} bytes · SHM: {{.SHMBytes}} bytes</p><p>Local snapshots: {{len .Backups}} / {{.BackupLimit}} · {{.BackupBytes}} bytes</p><h2>Database operations</h2><p>Run a consistent local snapshot or full SQLite integrity check on demand. These can use disk space and I/O; only one operation runs at a time.</p><form method="post" action="/maintenance"><input type="hidden" name="csrf" value="{{.CSRF}}"><button name="action" value="backup" {{if eq .Job.State "running"}}disabled{{end}}>Create backup</button><button name="action" value="check" {{if eq .Job.State "running"}}disabled{{end}}>Check integrity</button></form><p>Last job: {{.Job.Action}} — {{.Job.State}} {{.Job.Code}} {{.Job.Backup}}</p><p><a href="/maintenance">Refresh status</a></p><h2>Local snapshots</h2><section><table><tr><th>Filename</th><th>Bytes</th><th>Created (UTC)</th></tr>{{range .Backups}}<tr><td>{{.Name}}</td><td>{{.Bytes}}</td><td>{{.Modified}}</td></tr>{{else}}<tr><td colspan="3">No snapshots yet.</td></tr>{{end}}</table></section><p>Backups contain viewing history and credentials. Copy them securely off-host; there is no download, automatic deletion or in-app restore. See the README for a stopped restore procedure.</p><h2>Monitoring</h2><p>Uptime Kuma HTTP checks: <code>/healthz</code> (process), <code>/readyz</code> (database connection). Both return status only.</p></main></html>`))

func (a *App) maintenancePage(w http.ResponseWriter, r *http.Request) {
	if a.maintenance == nil {
		code(w, 503, "maintenance_unavailable")
		return
	}
	if r.Method == "POST" {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil {
			code(w, 400, "invalid_form")
			return
		}
		a.settingsMu.Lock()
		valid := tokenEqual(a.csrfToken(), r.PostForm.Get("csrf"))
		a.settingsMu.Unlock()
		if !valid || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			code(w, 403, "csrf_rejected")
			return
		}
		action := r.PostForm.Get("action")
		if action != "backup" && action != "check" {
			code(w, 400, "invalid_maintenance_action")
			return
		}
		err := a.maintenance.start(action)
		switch {
		case errors.Is(err, errMaintenanceBusy):
			code(w, 409, "maintenance_busy")
		case err != nil:
			code(w, 503, "maintenance_unavailable")
		default:
			http.Redirect(w, r, "/maintenance", http.StatusSeeOther)
		}
		return
	}
	v, err := a.maintenance.view()
	if err != nil {
		code(w, 503, "maintenance_unavailable")
		return
	}
	a.settingsMu.Lock()
	v.CSRF = a.csrfToken()
	a.settingsMu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = maintenanceTemplate.Execute(w, v)
}
