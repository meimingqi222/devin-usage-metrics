package data

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/model"
	"github.com/meimingqi222/devin-usage-metrics/internal/sqlite"
)

// RiverPilotDatabasePath returns the one local history database to inspect.
func RiverPilotDatabasePath() string { return riverPilotPaths()[0] }

func riverPilotPaths() []string {
	homeDir, _ := os.UserHomeDir()
	return []string{riverPilotPathForOS(runtime.GOOS, homeDir, os.Getenv)}
}

func riverPilotPathForOS(goos, homeDir string, getenv func(string) string) string {
	if base := strings.TrimSpace(getenv("RIVER_PILOT_HOME")); base != "" {
		return filepath.Join(base, "threads.sqlite")
	}
	base := getenv("XDG_DATA_HOME")
	if base == "" {
		base = filepath.Join(homeDir, ".local", "share")
	}
	if goos == "darwin" {
		base = filepath.Join(homeDir, "Library", "Application Support")
	} else if goos == "windows" {
		base = getenv("LOCALAPPDATA")
	}
	return filepath.Join(base, "river-pilot", "threads.sqlite")
}

type riverPilotThread struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	CWD        string `json:"cwd"`
	Model      string `json:"model"`
	Effort     string `json:"effort"`
	LastUsedAt string `json:"lastUsedAt"`
}

type riverPilotEvent struct {
	Kind           string `json:"kind"`
	ResponseID     string `json:"responseId"`
	ThreadID       string `json:"threadId"`
	StartedAt      string `json:"startedAt"`
	FirstVisibleAt string `json:"firstVisibleAt"`
	CompletedAt    string `json:"completedAt"`
	Usage          *struct {
		InputTokens              int64 `json:"input_tokens"`
		CachedInputTokens        int64 `json:"cached_input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
	} `json:"usage"`
	Routing struct {
		Model string `json:"model"`
	} `json:"routing"`
}

func riverPilotTime(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, value)
	return at, err == nil
}

// parseRiverPilot imports usage-bearing model calls, rather than treating turn
// bodies as an additional usage record. Live events contain all call counters;
// compressed archived_segments have a separate, undocumented encoding.
func parseRiverPilot(ctx context.Context, d *model.Data, db *sqlite.DB) {
	const a = model.RiverPilot
	rows := query(ctx, d, a, db, "threads_and_call_events", `SELECT t.id AS thread_id, t.body AS thread_body,
		e.seq, e.thread_id AS event_thread_id, e.body AS event_body
		FROM threads t LEFT JOIN events e ON e.thread_id=t.id ORDER BY t.id, e.seq`)
	var current *model.Session
	currentID := ""
	seen := map[string]bool{}
	for _, row := range rows {
		id := str(row["thread_id"])
		if id != currentID {
			if current != nil {
				d.Sessions = append(d.Sessions, *current)
			}
			var thread riverPilotThread
			if err := json.Unmarshal(jsonColumnBytes(row["thread_body"]), &thread); err != nil {
				fail(d, a, fmt.Errorf("thread %s: %w", id, err))
				current, currentID = nil, id
				continue
			}
			if thread.ID != "" {
				id = thread.ID
			}
			current = session(a, id)
			current.Title = thread.Title
			current.WorkingDirectory = thread.CWD
			current.SelectedModel = thread.Model
			current.AgentMode = thread.Effort
			if at, ok := riverPilotTime(thread.LastUsedAt); ok {
				current.CreatedAt = at.Unix()
				current.LastActivityAt = at.Unix()
			}
			currentID = id
		}
		if current == nil || str(row["event_thread_id"]) == "" {
			continue
		}
		var event riverPilotEvent
		if err := json.Unmarshal(jsonColumnBytes(row["event_body"]), &event); err != nil {
			fail(d, a, fmt.Errorf("event %v: %w", row["seq"], err))
			continue
		}
		if event.ThreadID != "" && event.ThreadID != id {
			continue
		}
		if event.Kind != "call" {
			continue
		}
		if event.Routing.Model != "" {
			current.SelectedModel = event.Routing.Model
		}
		if event.Usage == nil {
			continue
		}
		started, ok := riverPilotTime(event.StartedAt)
		if !ok {
			continue
		}
		if event.ResponseID != "" {
			key := id + "\x00" + event.ResponseID
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		created := started.Unix()
		if completed, ok := riverPilotTime(event.CompletedAt); ok {
			created = completed.Unix()
		}
		u := event.Usage
		cached := max(0, float64(u.CachedInputTokens))
		written := max(0, float64(u.CacheCreationInputTokens))
		t := model.Turn{
			Agent: a, SessionKey: current.Key, CreatedAt: created,
			Model: event.Routing.Model, DedupKey: event.ResponseID,
			// River Pilot totals already include their cached/reasoning parts.
			InputTokens:     max(0, float64(u.InputTokens)-cached-written),
			OutputTokens:    max(0, float64(u.OutputTokens)),
			CacheReadTokens: cached, CacheCreationTokens: written,
		}
		if completed, ok := riverPilotTime(event.CompletedAt); ok {
			t.TotalTimeMs = max(0, float64(completed.Sub(started).Milliseconds()))
			if first, ok := riverPilotTime(event.FirstVisibleAt); ok {
				elapsed := first.Sub(started)
				if elapsed >= 0 && elapsed <= completed.Sub(started) {
					t.TTFTMs = float64(elapsed.Milliseconds())
				}
			}
		}
		recordTurn(d, current, t)
	}
	if current != nil {
		d.Sessions = append(d.Sessions, *current)
	}
}
