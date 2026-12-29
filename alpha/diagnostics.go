package main

import (
	"context"
	"html/template"
	"net/http"
	"time"
)

// Bounded process-lifetime counters: no history buffer and no heartbeat writes.
type ConnectionHealth struct {
	Attempts      int64     `json:"attempts"`
	Failures      int64     `json:"failures"`
	Recoveries    int64     `json:"recoveries"`
	Accepted      int64     `json:"accepted"`
	Duplicates    int64     `json:"duplicates"`
	Filtered      int64     `json:"filtered"`
	LastAttempt   time.Time `json:"last_attempt"`
	LastConnected time.Time `json:"last_connected"`
	LastActivity  time.Time `json:"last_activity"`
	NextRetry     time.Time `json:"next_retry"`
	LastError     string    `json:"last_error,omitempty"`
	LastErrorAt   time.Time `json:"last_error_at"`
	LastRejection string    `json:"last_rejection,omitempty"`
	PotentialGap  bool      `json:"potential_gap"`
}

type PushHealth struct {
	Accepted      int64     `json:"accepted"`
	Duplicates    int64     `json:"duplicates"`
	Rejected      int64     `json:"rejected"`
	Unauthorized  int64     `json:"unauthorized"`
	Busy          int64     `json:"busy"`
	StorageErrors int64     `json:"storage_errors"`
	LastDelivery  time.Time `json:"last_delivery"`
	LastError     string    `json:"last_error,omitempty"`
	LastErrorAt   time.Time `json:"last_error_at"`
}

func (a *App) pushOutcome(outcome string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.pushHealth
	switch outcome {
	case "accepted":
		s.Accepted++
		s.LastDelivery = time.Now().UTC()
		return
	case "duplicate":
		s.Duplicates++
		s.LastDelivery = time.Now().UTC()
		return
	case "invalid_token":
		s.Unauthorized++
	case "ingest_busy":
		s.Busy++
	case "storage_unavailable":
		s.StorageErrors++
	default:
		s.Rejected++
	}
	s.LastError = outcome
	s.LastErrorAt = time.Now().UTC()
}

func (a *App) remoteReject(name, reason string) {
	a.updateRemote(name, func(s *RemoteStatus) {
		s.Rejected++
		s.LastRejection = reason
	})
}

type ServerTotals struct {
	Source     string `json:"source"`
	ServerID   string `json:"server_id"`
	Events     int64  `json:"events"`
	PushFirst  int64  `json:"push_first"`
	SSEFirst   int64  `json:"sse_first"`
	LastStored string `json:"last_stored"`
}

func (a *App) serverTotals(ctx context.Context) ([]ServerTotals, error) {
	rows, err := a.db.QueryContext(ctx, `WITH totals AS (
 SELECT source,server_id,count(*) AS n,sum(transport='push') AS pushes,sum(transport='sse') AS streams,max(id) AS newest
 FROM events GROUP BY source,server_id ORDER BY source,server_id LIMIT 100
 ) SELECT t.source,t.server_id,t.n,t.pushes,t.streams,e.received_at FROM totals t JOIN events e ON e.id=t.newest ORDER BY t.source,t.server_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ServerTotals{}
	for rows.Next() {
		var s ServerTotals
		if err := rows.Scan(&s.Source, &s.ServerID, &s.Events, &s.PushFirst, &s.SSEFirst, &s.LastStored); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (a *App) diagnostics(ctx context.Context) (map[string]any, error) {
	s, err := a.status(ctx)
	if err != nil {
		return nil, err
	}
	totals, err := a.serverTotals(ctx)
	if err != nil {
		return nil, err
	}
	s["stored_by_server"] = totals
	s["counter_scope"] = "process lifetime; remote edits reset that connection"
	return s, nil
}

func (a *App) diagnosticsJSON(w http.ResponseWriter, r *http.Request) {
	s, err := a.diagnostics(r.Context())
	if err != nil {
		code(w, 503, "storage_unavailable")
		return
	}
	jsonOut(w, 200, s)
}

var diagnosticPage = template.Must(template.New("diagnostics").Funcs(template.FuncMap{"stamp": func(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format(time.RFC3339)
}}).Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>WatchWeaver · Diagnostics</title><style>body{font:16px system-ui;background:#171722;color:#eee;margin:2rem}main{max-width:1100px;margin:auto}a{color:#c4b5fd}section{overflow:auto}table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:.5rem;border-bottom:1px solid #555}article{border:1px solid #555;padding:1rem;margin:1rem 0;border-radius:8px}small{color:#bbb}dt{font-weight:bold}dd{margin-bottom:.5rem}</style><main><p><a href="/">← Status</a> · <a href="/servers">Servers</a> · <a href="/users">Users</a> · <a href="/api/diagnostics">JSON</a></p><h1>Ingestion diagnostics</h1><p>Live counters reset on restart or connection edits. Stored event totals survive restart.</p>
<h2>Push receiver</h2><p>Enabled: {{.push_enabled}} · Probe: {{stamp .last_probe}}</p>{{with .push}}<p>{{.Accepted}} new · {{.Duplicates}} duplicates · {{.Rejected}} rejected · {{.Unauthorized}} unauthorized · {{.Busy}} busy · {{.StorageErrors}} storage errors</p><p>Last delivery: {{stamp .LastDelivery}} · Last error: {{.LastError}} {{stamp .LastErrorAt}}</p>{{end}}
<h2>Outbound connections</h2>{{range .remotes}}<article><h3>{{.Name}} — {{.State}}</h3><p>{{.Accepted}} new · {{.Duplicates}} duplicates · {{.Rejected}} rejected · {{.Filtered}} filtered</p><p>{{.Attempts}} attempts · {{.Failures}} failures · {{.Recoveries}} recoveries</p><dl><dt>Last activity</dt><dd>{{stamp .LastActivity}}</dd><dt>Last connected</dt><dd>{{stamp .LastConnected}}</dd><dt>Next retry</dt><dd>{{stamp .NextRetry}}</dd><dt>Last error</dt><dd>{{.LastError}} {{stamp .LastErrorAt}}</dd><dt>Last rejection</dt><dd>{{.LastRejection}}</dd></dl>{{if .PotentialGap}}<p>Potential history gap after disconnect; plugin replay is bounded and cannot prove completeness.</p>{{end}}</article>{{else}}<p>No outbound connections configured.</p>{{end}}
<section><h2>Durable totals (first 100 servers)</h2><table><tr><th>Source</th><th>Server ID</th><th>Events</th><th>First received via push</th><th>First received via SSE</th><th>Last stored</th></tr>{{range .stored_by_server}}<tr><td>{{.Source}}</td><td>{{.ServerID}}</td><td>{{.Events}}</td><td>{{.PushFirst}}</td><td>{{.SSEFirst}}</td><td>{{.LastStored}}</td></tr>{{else}}<tr><td colspan="6">No events.</td></tr>{{end}}</table></section></main></html>`))

func (a *App) diagnosticsPage(w http.ResponseWriter, r *http.Request) {
	s, err := a.diagnostics(r.Context())
	if err != nil {
		code(w, 503, "storage_unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = diagnosticPage.Execute(w, s)
}
