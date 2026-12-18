package data_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/data"
	"github.com/meimingqi222/devin-usage-metrics/internal/model"
)

func TestRiverPilotLoadSessionsUsageAndErrors(t *testing.T) {
	h := env(t)
	t.Setenv("RIVER_PILOT_HOME", filepath.Join(h, "rp"))
	database := db(t, h, "rp/threads.sqlite")
	exec(t, database, "CREATE TABLE threads (id TEXT PRIMARY KEY, body TEXT NOT NULL)")
	exec(t, database, "CREATE TABLE events (seq INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT, thread_id TEXT, body TEXT)")
	exec(t, database, "INSERT INTO threads VALUES (?, ?)", "fixture-thread", `{"id":"fixture-thread","title":"Synthetic fixture","cwd":"/projects/example","model":"fixture/default-model","effort":"high","lastUsedAt":"2026-01-02T03:04:05.250Z"}`)
	call := `{"kind":"call","responseId":"response-1","startedAt":"2026-01-02T03:04:05.000Z","firstVisibleAt":"2026-01-02T03:04:05.250Z","completedAt":"2026-01-02T03:04:06.000Z","usage":{"input_tokens":100,"cached_input_tokens":40,"cache_creation_input_tokens":10,"output_tokens":23,"reasoning_output_tokens":5,"total_tokens":128},"routing":{"model":"fixture/Kimi-K3.1-Pro","provider":"river"},"threadId":"fixture-thread"}`
	for _, body := range []string{
		call, "{", call, call,
		`{"kind":"call","responseId":"response-partial","startedAt":"","usage":{"input_tokens":5,"output_tokens":2},"threadId":"fixture-thread"}`,
		`{"kind":"call","responseId":"response-empty","startedAt":"2026-01-02T03:04:05.000Z","usage":null,"threadId":"fixture-thread"}`,
		`{"kind":"call","responseId":"response-1","startedAt":"2026-01-02T03:04:05.000Z","usage":null,"threadId":"fixture-thread"}`,
		`{"kind":"request","threadId":"fixture-thread"}`,
	} {
		exec(t, database, "INSERT INTO events (thread_id,body) VALUES ('fixture-thread',?)", body)
	}
	// A second call outside the requested time window remains in session totals.
	exec(t, database, "INSERT INTO events (thread_id, body) VALUES ('fixture-thread', ?)", `{"kind":"call","responseId":"response-2","startedAt":"2026-01-03T03:04:05.000Z","completedAt":"2026-01-03T03:04:05.500Z","usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11},"routing":{"model":"fixture/latest-model"},"threadId":"fixture-thread"}`)
	// A same response ID in a different thread is an independent call.
	exec(t, database, "INSERT INTO threads VALUES ('fixture-other', ?)", `{"id":"fixture-other","title":"Second synthetic thread","cwd":"/projects/other","model":"fixture/other-model","lastUsedAt":"2026-01-04T03:04:05.000Z"}`)
	exec(t, database, "INSERT INTO events (thread_id, body) VALUES ('fixture-other', ?)", `{"kind":"call","responseId":"response-1","startedAt":"2026-01-04T03:04:05.000Z","completedAt":"2026-01-04T03:04:05.125Z","usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9},"routing":{"model":"fixture/other-model"},"threadId":"fixture-other"}`)
	// Completed prompts produce exactly one turn, even with duplicated event rows.
	exec(t, database, "INSERT INTO events (thread_id, body) VALUES ('untracked-thread', ?)", `{"kind":"request","threadId":"untracked-thread"}`)
	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC).Unix()
	end := start + 3600
	loaded := data.Load(model.RiverPilot, start, end, true)
	if len(loaded.Errors) != 1 {
		t.Fatalf("want one isolated event error: %+v", loaded.Errors)
	}
	if len(loaded.Turns) != 1 {
		t.Fatalf("turns=%d sessions=%+v errors=%+v", len(loaded.Turns), loaded.Sessions, loaded.Errors)
	}
	errors := loaded.Errors
	loaded.Errors = nil // Malformed rows are an expected part of this fixture.
	check(t, loaded, 1)
	if len(loaded.Sessions) != 2 {
		t.Fatalf("sessions=%d errors=%+v", len(loaded.Sessions), errors)
	}
	turn := loaded.Turns[0]
	if turn.Agent != model.RiverPilot || turn.SessionKey != "river-pilot/fixture-thread" || turn.DedupKey != "response-1" {
		t.Fatalf("identity: %+v", turn)
	}
	if turn.Model != "fixture/Kimi-K3.1-Pro" || turn.InputTokens != 50 || turn.OutputTokens != 23 || turn.CacheReadTokens != 40 || turn.CacheCreationTokens != 10 {
		t.Fatalf("normalized usage: %+v", turn)
	}
	if turn.InputTokens+turn.OutputTokens+turn.CacheReadTokens+turn.CacheCreationTokens != 123 {
		t.Fatalf("input/output/cache sums: %+v", turn)
	}
	if turn.TTFTMs != 250 || turn.TotalTimeMs != 1000 || turn.CreatedAt != time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC).Unix() {
		t.Fatalf("timing: %+v", turn)
	}
	s := loaded.Sessions[1]
	if s.Title != "Synthetic fixture" || s.WorkingDirectory != "/projects/example" || s.SelectedModel != "fixture/latest-model" || s.AgentMode != "high" {
		t.Fatalf("thread metadata: %+v", s)
	}
	if s.TotalTokens() != 134 || s.AgentMessages != 2 || s.LastActivityAt != time.Date(2026, 1, 3, 3, 4, 5, 0, time.UTC).Unix() {
		t.Fatalf("session aggregates: %+v", s)
	}
	other := loaded.Sessions[0]
	if other.ID != "fixture-other" || other.TotalTokens() != 9 || other.AgentMessages != 1 || other.SelectedModel != "fixture/other-model" {
		t.Fatalf("second thread: %+v", other)
	}
	// No usage-bearing turn is produced for a request event or missing response.
	if loaded.SyncContentHash == "" || !strings.Contains(errors[0].Message, "unexpected end of JSON input") {
		t.Fatalf("snapshot/errors: %+v", loaded)
	}
}
