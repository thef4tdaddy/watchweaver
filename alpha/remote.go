package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func remoteURL(r RemoteConfig) (string, error) {
	u, err := url.Parse(r.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || (u.Scheme != "https" && !(r.AllowHTTP && u.Scheme == "http")) {
		return "", errors.New("invalid remote URL")
	}
	return strings.TrimRight(u.String(), "/") + "/api/watchweaver/events", nil
}
func selected(ids []string, id string) bool {
	if len(ids) == 0 {
		return true
	} // plugin itself selects users
	normalize := func(v string) string { return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(v), "-", "")) }
	for _, v := range ids {
		if normalize(v) == normalize(id) {
			return true
		}
	}
	return false
}
func (a *App) updateRemote(name string, fn func(*RemoteStatus)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.remotes[name]
	s.Name = name
	fn(&s)
	a.remotes[name] = s
}
func (a *App) runRemote(ctx context.Context, r RemoteConfig) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.ResponseHeaderTimeout = 15 * time.Second
	t.MaxResponseHeaderBytes = 32 << 10
	defer t.CloseIdleConnections()
	client := &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		a.updateRemote(r.Name, func(s *RemoteStatus) {
			s.State = "connecting"
			s.Attempts++
			s.LastAttempt = started.UTC()
			s.NextRetry = time.Time{}
		})
		err := a.consume(ctx, client, r, 65*time.Second)
		if ctx.Err() != nil {
			return
		}
		state := "reconnecting"
		if err != nil {
			state = err.Error()
		} // consume only returns fixed redacted codes
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		delay := backoff + time.Duration(rand.Int63n(int64(backoff/4)+1))
		a.updateRemote(r.Name, func(s *RemoteStatus) {
			s.State = state
			s.LastError = state
			s.LastErrorAt = time.Now().UTC()
			s.Failures++
			if !s.LastConnected.IsZero() {
				s.PotentialGap = true
			}
			s.NextRetry = time.Now().UTC().Add(delay)
		})
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < time.Minute {
			backoff *= 2
			if backoff > time.Minute {
				backoff = time.Minute
			}
		}
	}
}
func (a *App) consume(parent context.Context, client *http.Client, r RemoteConfig, stale time.Duration) error {
	endpoint, err := remoteURL(r)
	if err != nil {
		return errors.New("invalid_url")
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	watchdog := time.AfterFunc(stale, cancel)
	defer watchdog.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errors.New("invalid_url")
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Emby-Token", r.APIKey)
	res, err := client.Do(req)
	if err != nil {
		return errors.New("network_or_timeout")
	}
	defer res.Body.Close()
	if res.StatusCode == 401 || res.StatusCode == 403 {
		return errors.New("authentication_failed")
	}
	if res.StatusCode == 404 {
		return errors.New("plugin_endpoint_missing")
	}
	if res.StatusCode != 200 {
		return errors.New("http_error")
	}
	ct, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || ct != "text/event-stream" {
		return errors.New("invalid_stream")
	}
	hello := false
	err = parseSSE(res.Body, func(name string, data []byte) error {
		if name == "hello" {
			if hello {
				return errors.New("duplicate_hello")
			}
			var v struct {
				ProtocolVersion int `json:"protocol_version"`
			}
			if json.Unmarshal(data, &v) != nil || v.ProtocolVersion != 1 {
				return errors.New("unsupported_protocol")
			}
			hello = true
			watchdog.Reset(stale)
			a.updateRemote(r.Name, func(s *RemoteStatus) {
				s.State = "connected"
				if s.Failures > 0 {
					s.Recoveries++
				}
				s.LastConnected = time.Now().UTC()
				s.LastActivity = s.LastConnected
			})
			return nil
		}
		if !hello {
			return errors.New("missing_hello")
		}
		if name == "ping" {
			watchdog.Reset(stale)
			a.updateRemote(r.Name, func(s *RemoteStatus) { s.LastActivity = time.Now().UTC() })
			return nil
		}
		if name != "watchweaver.event" {
			return nil
		}
		watchdog.Reset(stale)
		var e Event
		a.updateRemote(r.Name, func(s *RemoteStatus) { s.LastActivity = time.Now().UTC() })
		if json.Unmarshal(data, &e) != nil {
			a.remoteReject(r.Name, "invalid_json")
			return nil
		}
		if trim(e.Server.ID) != r.ServerID {
			a.remoteReject(r.Name, "server_id_mismatch")
			return nil
		}
		if !selected(r.UserIDs, e.User.ID) {
			a.updateRemote(r.Name, func(s *RemoteStatus) { s.Filtered++ })
			return nil
		}
		result, err := a.accept(ctx, e, "sse")
		if errors.Is(err, ErrInvalidEvent) {
			a.remoteReject(r.Name, "invalid_event")
			return nil
		}
		if errors.Is(err, ErrEventConflict) {
			a.remoteReject(r.Name, "event_conflict")
			return nil
		}
		if err != nil {
			return errors.New("storage_unavailable")
		}
		a.updateRemote(r.Name, func(s *RemoteStatus) {
			s.Received++
			s.LastEvent = time.Now().UTC()
			if result.Duplicate {
				s.Duplicates++
			} else {
				s.Accepted++
			}
		})
		return nil
	})
	if ctx.Err() != nil {
		return errors.New("stream_timeout_or_cancelled")
	}
	if err != nil {
		return err
	}
	return errors.New("stream_closed")
}
func parseSSE(r io.Reader, receive func(string, []byte) error) error {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 4096), maxPayload)
	name := "message"
	data := make([]byte, 0, 4096)
	for s.Scan() {
		line := s.Text()
		if line == "" {
			if len(data) > 0 {
				if err := receive(name, data[:len(data)-1]); err != nil {
					return err
				}
			}
			name = "message"
			data = data[:0]
			continue
		}
		if strings.HasPrefix(line, "event:") {
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
		if strings.HasPrefix(line, "data:") {
			v := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			if len(v)+len(data)+1 > maxPayload {
				return errors.New("oversize_stream_frame")
			}
			data = append(data, v...)
			data = append(data, '\n')
		}
	}
	if s.Err() != nil {
		return errors.New("stream_read_failed")
	}
	// A frame without its terminating blank line is incomplete; never acknowledge.
	return nil
}
