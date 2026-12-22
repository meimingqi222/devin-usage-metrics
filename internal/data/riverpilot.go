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

// RiverPilotDatabasePath returns the one local history database to
// inspect: the first candidate that exists, or the preferred candidate
// when none does (so errors name the expected location).
func RiverPilotDatabasePath() string {
	paths := riverPilotPaths()
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return paths[0]
}

func riverPilotPaths() []string {
	homeDir, _ := os.UserHomeDir()
	return riverPilotCandidates(runtime.GOOS, homeDir, os.Getenv)
}

// riverPilotCandidates lists history locations in preference order; the
// loader takes the first that exists. The macOS app's daemon keeps the
// same XDG-style layout as Linux (~/.local/share/river-pilot), so the
// Application Support location is only a fallback candidate there.
func riverPilotCandidates(goos, homeDir string, getenv func(string) string) []string {
	if base := strings.TrimSpace(getenv("RIVER_PILOT_HOME")); base != "" {
		return []string{filepath.Join(base, "threads.sqlite")}
	}
	if goos == "windows" {
		base := getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(homeDir, "AppData", "Local")
		}
		return []string{filepath.Join(base, "river-pilot", "threads.sqlite")}
	}
	base := getenv("XDG_DATA_HOME")
	if base == "" {
		base = filepath.Join(homeDir, ".local", "share")
	}
	paths := []string{filepath.Join(base, "river-pilot", "threads.sqlite")}
	if goos == "darwin" {
		paths = append(paths, filepath.Join(homeDir, "Library", "Application Support", "river-pilot", "threads.sqlite"))
	}
	return paths
}

func riverPilotPathForOS(goos, homeDir string, getenv func(string) string) string {
	return riverPilotCandidates(goos, homeDir, getenv)[0]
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
	sessions := map[string]*model.Session{}
	each(ctx, d, a, db, "threads", "SELECT id AS thread_id, body AS data FROM threads ORDER BY id", func(row obj) {
		id := str(row["thread_id"])
		var thread riverPilotThread
		if err := json.Unmarshal(jsonColumnBytes(row["data"]), &thread); err != nil {
			fail(d, a, fmt.Errorf("thread %s: %w", id, err))
			return
		}
		s := session(a, id)
		if thread.ID != "" {
			s.ID = thread.ID
			s.Key = prefix(a) + "/" + thread.ID
		}
		s.Title = thread.Title
		s.WorkingDirectory = thread.CWD
		s.SelectedModel = thread.Model
		s.AgentMode = thread.Effort
		if at, ok := riverPilotTime(thread.LastUsedAt); ok {
			s.CreatedAt = at.Unix()
			s.LastActivityAt = at.Unix()
		}
		sessions[id] = s
	})
	seen := map[string]bool{}
	each(ctx, d, a, db, "call_events", "SELECT seq, thread_id AS event_thread_id, body AS data FROM events ORDER BY thread_id, seq", func(row obj) {
		current := sessions[str(row["event_thread_id"])]
		if current == nil {
			return
		}
		var event riverPilotEvent
		if err := json.Unmarshal(jsonColumnBytes(row["data"]), &event); err != nil {
			fail(d, a, fmt.Errorf("event %v: %w", row["seq"], err))
			return
		}
		if event.ThreadID != "" && event.ThreadID != current.ID {
			return
		}
		if event.Kind != "call" {
			return
		}
		if event.Routing.Model != "" {
			current.SelectedModel = event.Routing.Model
		}
		if event.Usage == nil {
			return
		}
		started, ok := riverPilotTime(event.StartedAt)
		if !ok {
			return
		}
		if event.ResponseID != "" {
			key := current.ID + "\x00" + event.ResponseID
			if seen[key] {
				return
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
	})
	for _, s := range sessions {
		d.Sessions = append(d.Sessions, *s)
	}
}
