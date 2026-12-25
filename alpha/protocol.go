package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrInvalidEvent = errors.New("invalid event")
var ErrEventConflict = errors.New("event conflict")

func trim(s string) string { return strings.TrimSpace(s) }

type Event struct {
	SchemaVersion int      `json:"schema_version"`
	EventID       string   `json:"event_id"`
	EventType     string   `json:"event_type"`
	OccurredAt    string   `json:"occurred_at"`
	Server        Server   `json:"server"`
	Plugin        Plugin   `json:"plugin"`
	User          User     `json:"user"`
	Item          Item     `json:"item"`
	Playback      Playback `json:"playback"`
}
type Server struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Name    string `json:"name,omitempty"`
}
type Plugin struct {
	Version   string `json:"version"`
	TargetABI string `json:"target_abi,omitempty"`
}
type User struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}
type Item struct {
	ID                          string            `json:"id"`
	Type                        string            `json:"type"`
	Title                       string            `json:"title"`
	Year                        *int              `json:"year,omitempty"`
	SeriesTitle                 string            `json:"series_title,omitempty"`
	SeriesID                    string            `json:"series_id,omitempty"`
	SeasonID                    string            `json:"season_id,omitempty"`
	SeasonNumber                *int              `json:"season_number,omitempty"`
	EpisodeNumber               *int              `json:"episode_number,omitempty"`
	ProviderIDs                 map[string]string `json:"provider_ids,omitempty"`
	SeriesProviderIDs           map[string]string `json:"series_provider_ids,omitempty"`
	SeasonProviderIDs           map[string]string `json:"season_provider_ids,omitempty"`
	EpisodeType                 string            `json:"episode_type,omitempty"`
	SeasonEpisodeCount          *int              `json:"season_episode_count,omitempty"`
	SeasonWatchedEpisodeCount   *int              `json:"season_watched_episode_count,omitempty"`
	SeasonFutureEpisodeCount    *int              `json:"season_future_episode_count,omitempty"`
	LatestReleasedEpisodeNumber *int              `json:"latest_released_episode_number,omitempty"`
}
type Playback struct {
	Played          bool     `json:"played"`
	PositionTicks   *int64   `json:"position_ticks,omitempty"`
	RuntimeTicks    *int64   `json:"runtime_ticks,omitempty"`
	ProgressPercent *float64 `json:"progress_percent,omitempty"`
	PlayCount       *int     `json:"play_count,omitempty"`
	Client          string   `json:"client,omitempty"`
	Device          string   `json:"device,omitempty"`
}
type Result struct {
	WatchEventID    int64 `json:"watch_event_id"`
	Duplicate       bool  `json:"duplicate"`
	ProtocolVersion int   `json:"protocol_version"`
}

func validate(e Event) error {
	if e.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported_schema", ErrInvalidEvent)
	}
	if trim(e.EventID) == "" || len(e.EventID) > 128 || trim(e.Server.ID) == "" || len(e.Server.ID) > 256 || trim(e.Server.Version) == "" || trim(e.Plugin.Version) == "" || trim(e.User.ID) == "" || trim(e.Item.ID) == "" || trim(e.Item.Title) == "" {
		return fmt.Errorf("%w: missing_field", ErrInvalidEvent)
	}
	if e.EventType != "played" && e.EventType != "marked_played" {
		return fmt.Errorf("%w: unsupported_event_type", ErrInvalidEvent)
	}
	if e.Item.Type != "movie" && e.Item.Type != "episode" {
		return fmt.Errorf("%w: unsupported_item_type", ErrInvalidEvent)
	}
	if !e.Playback.Played {
		return fmt.Errorf("%w: not_played", ErrInvalidEvent)
	}
	if _, err := time.Parse(time.RFC3339Nano, e.OccurredAt); err != nil {
		return fmt.Errorf("%w: invalid_timestamp", ErrInvalidEvent)
	}
	if e.Item.Year != nil && (*e.Item.Year < 1888 || *e.Item.Year > 3000) {
		return fmt.Errorf("%w: invalid_number", ErrInvalidEvent)
	}
	if e.Item.Type == "episode" && (trim(e.Item.SeriesTitle) == "" || e.Item.SeasonNumber == nil || e.Item.EpisodeNumber == nil || *e.Item.SeasonNumber < 0 || *e.Item.EpisodeNumber < 0 || !hasStableIdentity(e.Item.SeriesID, e.Item.SeriesProviderIDs) || !hasStableIdentity(e.Item.SeasonID, e.Item.SeasonProviderIDs)) {
		return fmt.Errorf("%w: invalid_episode", ErrInvalidEvent)
	}
	if invalidCount(e.Item.SeasonEpisodeCount) || invalidCount(e.Item.SeasonWatchedEpisodeCount) || invalidCount(e.Item.SeasonFutureEpisodeCount) || (e.Item.SeasonEpisodeCount != nil && e.Item.SeasonWatchedEpisodeCount != nil && *e.Item.SeasonWatchedEpisodeCount > *e.Item.SeasonEpisodeCount) {
		return fmt.Errorf("%w: invalid_inventory", ErrInvalidEvent)
	}
	if e.Playback.PositionTicks != nil && *e.Playback.PositionTicks < 0 || e.Playback.RuntimeTicks != nil && *e.Playback.RuntimeTicks < 0 || e.Playback.ProgressPercent != nil && (*e.Playback.ProgressPercent < 0 || *e.Playback.ProgressPercent > 100) || e.Playback.PlayCount != nil && *e.Playback.PlayCount < 0 {
		return fmt.Errorf("%w: invalid_number", ErrInvalidEvent)
	}
	return nil
}
func invalidCount(value *int) bool { return value != nil && *value < 0 }
func hasStableIdentity(jellyfinID string, providerIDs map[string]string) bool {
	if trim(jellyfinID) != "" {
		return true
	}
	for _, provider := range []string{"tmdb", "tvdb", "imdb"} {
		if trim(providerIDs[provider]) != "" {
			return true
		}
	}
	return false
}

func eventFingerprint(e Event) (string, error) {
	identity := struct{ EventType, OccurredAt, ServerID, UserID, ItemID, ItemType string }{e.EventType, trim(e.OccurredAt), trim(e.Server.ID), trim(e.User.ID), trim(e.Item.ID), e.Item.Type}
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
