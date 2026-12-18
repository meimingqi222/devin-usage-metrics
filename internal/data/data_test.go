package data_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/meimingqi222/devin-usage-metrics/internal/analytics"
	"github.com/meimingqi222/devin-usage-metrics/internal/data"
	"github.com/meimingqi222/devin-usage-metrics/internal/model"
	"github.com/meimingqi222/devin-usage-metrics/internal/pricing"
	"github.com/meimingqi222/devin-usage-metrics/internal/sqlite"
)

func env(t testing.TB) string {
	t.Helper()
	h := t.TempDir()
	t.Setenv("USERPROFILE", h)
	t.Setenv("APPDATA", filepath.Join(h, ".local/share"))
	t.Setenv("LOCALAPPDATA", filepath.Join(h, "cache"))
	for k, v := range map[string]string{"HOME": h, "XDG_CONFIG_HOME": filepath.Join(h, "config"), "XDG_CACHE_HOME": filepath.Join(h, "cache"), "XDG_DATA_HOME": filepath.Join(h, ".local/share"), "CODEX_HOME": filepath.Join(h, ".codex"), "WORKBUDDY_CONFIG_DIR": "", "WORKBUDDY_DIR": "", "CODEBUDDY_CONFIG_DIR": "", "PI_CONFIG_DIR": "", "PI_CODING_AGENT_DIR": "", "STEPCODE_HOME": ""} {
		t.Setenv(k, v)
	}
	return h
}
func write(t testing.TB, h, p, s string) {
	t.Helper()
	p = filepath.Join(h, p)
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte(s), 0600); e != nil {
		t.Fatal(e)
	}
}
func db(t testing.TB, h, p string) *sqlite.DB {
	t.Helper()
	p = filepath.Join(h, p)
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		t.Fatal(e)
	}
	db, e := sqlite.Open(context.Background(), p, sqlite.OpenOptions{})
	if e != nil {
		t.Fatal(e)
	}
	// Fixture databases live in t.TempDir(); skip per-statement fsyncs.
	if _, e = db.Execute(context.Background(), "PRAGMA synchronous = OFF"); e != nil {
		db.Close()
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
func exec(t testing.TB, db *sqlite.DB, s string, args ...any) {
	t.Helper()
	if _, e := db.Execute(context.Background(), s, args...); e != nil {
		t.Fatal(e)
	}
}
func check(t testing.TB, d model.Data, n int) {
	t.Helper()
	if len(d.Errors) > 0 {
		t.Fatalf("errors: %+v", d.Errors)
	}
	if len(d.Turns) != n {
		t.Fatalf("want %d turns: %+v", n, d)
	}
	for _, r := range d.Turns {
		if r.DeviceID == "" || r.DeviceName == "" {
			t.Fatal("unstamped record")
		}
	}
}

func TestClaudeResumeSubagentsAndFinalUsage(t *testing.T) {
	h := env(t)
	line := `{"type":"assistant","timestamp":100,"message":{"id":"m","model":"claude","usage":{"input_tokens":2,"output_tokens":1,"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_1h_input_tokens":4}}}}` + "\n"
	final := strings.Replace(line, `"output_tokens":1`, `"output_tokens":9`, 1)
	write(t, h, ".claude/projects/p/a.jsonl", line+final)
	write(t, h, ".claude/projects/p/resume.jsonl", final)
	write(t, h, ".claude/projects/p/a/subagents/worker.jsonl", strings.Replace(final, `"id":"m"`, `"id":"worker"`, 1))
	d := data.Load(model.Claude, 0, 200, true)
	check(t, d, 2)
	for _, r := range d.Turns {
		if r.OutputTokens != 9 || r.CacheCreation5mTokens != 6 || r.CacheCreation1hTokens != 4 {
			t.Fatalf("wrong usage %+v", r)
		}
	}
	found := false
	for _, r := range d.Turns {
		if r.ContextStream == "subagent/worker" {
			found = true
			if r.SessionKey != "claude-code/a" {
				t.Fatal(r.SessionKey)
			}
		}
	}
	if !found {
		t.Fatal("missing subagent stream")
	}
}
func TestCodexCumulativeSignatureAndModels(t *testing.T) {
	h := env(t)
	write(t, h, ".codex/sessions/s.jsonl", `{"type":"session_meta","timestamp":90,"payload":{"id":"s","cwd":"/project","source":{"guardian":{}}}}
{"type":"turn_context","timestamp":91,"payload":{"model":"gpt"}}
{"type":"event_msg","timestamp":100,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":20,"cached_input_tokens":5,"output_tokens":3},"total_token_usage":{"input_tokens":20,"cached_input_tokens":5,"output_tokens":3}}}}
{"type":"event_msg","timestamp":101,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":20,"cached_input_tokens":5,"output_tokens":3},"total_token_usage":{"input_tokens":20,"cached_input_tokens":5,"output_tokens":3}}}}
{"type":"event_msg","timestamp":102,"payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":8,"cached_input_tokens":2,"output_tokens":1},"total_token_usage":{"input_tokens":28,"cached_input_tokens":7,"output_tokens":4}}}}
`)
	d := data.Load(model.Codex, 0, 200, true)
	check(t, d, 2)
	if d.Turns[0].InputTokens != 15 || d.Turns[1].InputTokens != 6 || d.Turns[0].Model != "gpt" || d.Sessions[0].Source != "guardian" {
		t.Fatalf("wrong codex %+v", d)
	}
}
func TestWorkBuddyAliasesAndZeroPrecedence(t *testing.T) {
	h := env(t)
	write(t, h, ".codebuddy/projects/p/a.jsonl", `{"sessionId":"s","timestamp":1700000000000,"providerData":{"messageId":"m","requestModelName":"glm","usage":{"inputTokens":"100","input_tokens":500,"outputTokens":0,"output_tokens":9,"cached_tokens":10,"inputTokensDetails":[{"cached_tokens":30}],"cache_creation_input_tokens":5,"cacheWriteInputTokens":"8"},"rawUsage":{"prompt_cache_hit_tokens":20}}}
{"sessionId":"s","timestamp":1700000000000,"providerData":{"messageId":"m","usage":{"inputTokens":999}}}
`)
	d := data.Load(model.WorkBuddy, 1699999999, 1700000001, true)
	check(t, d, 1)
	r := d.Turns[0]
	if r.InputTokens != 70 || r.OutputTokens != 0 || r.CacheReadTokens != 30 || r.CacheCreationTokens != 8 || r.Model != "glm" {
		t.Fatalf("wrong aliases %+v", r)
	}
}
func TestStepCodeSessionUsageAndReload(t *testing.T) {
	h := env(t)
	lines := strings.Join([]string{
		`{"type":"session","version":3,"id":"step-session","timestamp":"2026-12-05T06:59:42.250Z","cwd":"/project"}`,
		`{"type":"model_change","id":"model-1","timestamp":"2026-12-05T06:59:42.368Z","provider":"stepfun","modelId":"step-3.5-flash"}`,
		`{"type":"thinking_level_change","id":"thinking-1","timestamp":"2026-12-05T06:59:42.368Z","thinkingLevel":"high"}`,
		`{"type":"message","id":"user-1","timestamp":"2026-12-05T06:59:43Z","message":{"role":"user","content":[{"type":"text","text":"Implement the importer"}],"timestamp":1764931183000}}`,
		`{"type":"message","id":"assistant-1","timestamp":"2026-12-05T06:59:44Z","message":{"role":"assistant","provider":"stepfun","model":"step-3.5-flash","usage":{"input":10,"output":4,"cacheRead":20,"cacheWrite":6,"totalTokens":40,"cost":{"total":0.25}},"timestamp":1764931184000}}`,
		`{"type":"session_info","id":"info-1","timestamp":"2026-12-05T06:59:45Z","name":"Step Code importer"}`,
	}, "\n") + "\n"
	write(t, h, ".stepcode/agent/sessions/project/2026-12-05T06-59-42-250Z_step-session.jsonl", lines)
	d := data.Load(model.StepCode, 0, 2000000000, true)
	check(t, d, 1)
	s := d.Sessions[0]
	if s.Key != "step-code/step-session" || s.Title != "Step Code importer" || s.WorkingDirectory != "/project" || s.SelectedModel != "stepfun/step-3.5-flash" || s.AgentMode != "high" || s.AgentMessages != 1 {
		t.Fatalf("wrong session: %+v", s)
	}
	r := d.Turns[0]
	if r.SessionKey != s.Key || r.Model != "stepfun/step-3.5-flash" || r.InputTokens != 10 || r.OutputTokens != 4 || r.CacheReadTokens != 20 || r.CacheCreationTokens != 6 || r.RecordedCost == nil || *r.RecordedCost != 0.25 {
		t.Fatalf("wrong turn: %+v", r)
	}
	again := data.Reload(model.StepCode, 0, 2000000000)
	check(t, again, 1)
	if len(again.Sessions) != 1 || again.Sessions[0].TotalTokens() != s.TotalTokens() {
		t.Fatalf("reload duplicated usage: %+v", again)
	}
}

func TestStepCodeCustomHome(t *testing.T) {
	h := env(t)
	custom := filepath.Join(h, "custom-stepcode")
	t.Setenv("STEPCODE_HOME", custom)
	write(t, h, "custom-stepcode/agent/sessions/project/s.jsonl", `{"type":"session","id":"custom","timestamp":100}
{"type":"message","timestamp":101,"message":{"role":"assistant","provider":"p","model":"m","usage":{"input":1,"output":2,"cacheRead":3,"cacheWrite":4,"cost":{"total":0}}}}
`)
	d := data.Load(model.StepCode, 0, 200, true)
	check(t, d, 1)
	if d.Sessions[0].Key != "step-code/custom" || d.Turns[0].RecordedCost == nil || *d.Turns[0].RecordedCost != 0 {
		t.Fatal(d)
	}
}

func TestPiAndGrokRecordedCost(t *testing.T) {
	h := env(t)
	write(t, h, ".pi/agent/sessions/s.jsonl", `{"type":"session","id":"s","timestamp":90,"cwd":"/p"}
{"type":"message","timestamp":100,"message":{"role":"assistant","model":"m (high)","provider":"p","usage":{"input":3,"output":4,"cacheRead":5,"cacheWrite":6,"cost":{"total":0}}}}
`)
	d := data.Load(model.Pi, 0, 200, true)
	check(t, d, 1)
	if d.Turns[0].RecordedCost == nil || *d.Turns[0].RecordedCost != 0 || d.Turns[0].Model != "p/m" {
		t.Fatal(d)
	}
	write(t, h, ".grok/sessions/g/summary.json", `{"info":{"id":"g"},"current_model_id":"grok","created_at":90}`)
	write(t, h, ".grok/sessions/g/updates.jsonl", `{"timestamp":100,"params":{"update":{"sessionUpdate":"turn_completed","usage":{"inputTokens":30,"cachedReadTokens":10,"outputTokens":5,"costUsdTicks":2500000000}}}}
`)
	d = data.Load(model.Grok, 0, 200, true)
	check(t, d, 1)
	if d.Turns[0].InputTokens != 20 || d.Turns[0].RecordedCost == nil || *d.Turns[0].RecordedCost != 0.25 {
		t.Fatal(d)
	}
}

func TestGrokModelUsagePreservesAttributionAndTotals(t *testing.T) {
	h := env(t)
	write(t, h, ".grok/sessions/g/summary.json", `{"info":{"id":"g"},"current_model_id":"grok-latest","created_at":90,"num_messages":3}`)
	write(t, h, ".grok/sessions/g/updates.jsonl", `{"timestamp":100,"params":{"update":{"sessionUpdate":"turn_completed","usage":{"inputTokens":100,"cachedReadTokens":20,"cacheCreationTokens":10,"outputTokens":15,"reasoningTokens":4,"costUsdTicks":1000,"modelUsage":{"grok-a":{"inputTokens":30,"cachedReadTokens":5,"cacheCreationTokens":10,"outputTokens":6,"reasoningTokens":2,"costUsdTicks":200},"grok-b":{"inputTokens":50,"cachedReadTokens":15,"outputTokens":9,"reasoningTokens":2,"costUsdTicks":500}}}}}}
{"timestamp":101,"params":{"update":{"sessionUpdate":"turn_completed","usage":{"inputTokens":3,"outputTokens":2,"modelUsage":{"grok-old":{}}}}}}
{"timestamp":102,"params":{"update":{"sessionUpdate":"turn_completed","usage":{"inputTokens":5,"outputTokens":1}}}}
`)
	d := data.Load(model.Grok, 0, 200, true)
	check(t, d, 5)
	for i, want := range []struct {
		name                   string
		input, output, cost    float64
		cacheRead, cacheCreate float64
	}{
		{"grok-a", 15, 6, 200e-10, 5, 10},
		{"grok-b", 35, 9, 500e-10, 15, 0},
		{"unknown", 20, 0, 300e-10, 0, 0},
		{"grok-old", 3, 2, 0, 0, 0},
		{"grok-latest", 5, 1, 0, 0, 0},
	} {
		got := d.Turns[i]
		cost := 0.0
		if got.RecordedCost != nil {
			cost = *got.RecordedCost
		}
		if got.Model != want.name || got.InputTokens != want.input || got.OutputTokens != want.output ||
			got.CacheReadTokens != want.cacheRead || got.CacheCreationTokens != want.cacheCreate || cost != want.cost {
			t.Errorf("turn %d: %+v cost=%g, want %+v", i, got, cost, want)
		}
	}
	if s := d.Sessions[0]; s.AgentMessages != 3 || s.TotalTokens() != 126 {
		t.Fatalf("wrong session totals: %+v", s)
	}
}

func TestGrokAggregateTicksDoNotDoubleChargeModelBreakdown(t *testing.T) {
	h := env(t)
	write(t, h, ".grok/sessions/g/summary.json", `{"info":{"id":"g"},"created_at":90}`)
	write(t, h, ".grok/sessions/g/updates.jsonl", `{"timestamp":100,"params":{"update":{"sessionUpdate":"turn_completed","usage":{"inputTokens":30,"outputTokens":12,"costUsdTicks":1000,"modelUsage":{"grok-a":{"inputTokens":10,"outputTokens":4},"grok-b":{"inputTokens":20,"outputTokens":8}}}}}}
`)
	d := data.Load(model.Grok, 0, 200, true)
	if len(d.Turns) != 2 || len(d.Errors) != 0 {
		t.Fatalf("expected only the two model rows, got %d turns and %d errors", len(d.Turns), len(d.Errors))
	}
}
func TestOmpTranscript(t *testing.T) {
	h := env(t)
	write(t, h, ".omp/agent/sessions/-work-code-app/2026-11-02T00-54-47-761Z_s1.jsonl", `{"type":"title","v":1,"title":"Fix login bug","source":"auto","updatedAt":"2026-11-02T00:55:00.000Z"}
{"type":"session","version":3,"id":"s1","timestamp":"2026-11-02T00:54:47.761Z","cwd":"/app","title":"Fix login bug"}
{"type":"model_change","timestamp":"2026-11-02T00:54:48.000Z","model":"devin/swe-2"}
{"type":"thinking_level_change","timestamp":"2026-11-02T00:54:48.001Z","thinkingLevel":"high"}
{"type":"message","id":"m1","timestamp":"2026-11-02T00:54:50.000Z","message":{"role":"assistant","model":"swe-2","provider":"devin","usage":{"input":3,"output":4,"cacheRead":5,"cacheWrite":6,"cost":{"total":0.5}},"responseId":"r1","ttft":150,"duration":2000}}
{"type":"message","id":"m2","timestamp":"2026-11-02T00:54:51.000Z","message":{"role":"assistant","model":"swe-2","provider":"devin","usage":{"input":1,"output":2,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.25}},"responseId":"r1","ttft":100,"duration":500}}
`)
	d := data.Load(model.Omp, 0, 2000000000, true)
	check(t, d, 1)
	r := d.Turns[0]
	if r.Model != "devin/swe-2" || r.InputTokens != 3 || r.OutputTokens != 4 || r.CacheReadTokens != 5 || r.CacheCreationTokens != 6 || r.TTFTMs != 150 || r.TotalTimeMs != 2000 || r.RecordedCost == nil || *r.RecordedCost != 0.5 {
		t.Fatalf("wrong omp turn %+v", r)
	}
	s := d.Sessions[0]
	if s.Key != "omp/s1" || s.Title != "Fix login bug" || s.WorkingDirectory != "/app" || s.AgentMode != "high" || s.SelectedModel != "devin/swe-2" {
		t.Fatalf("wrong omp session %+v", s)
	}
}

func TestOmpSideChannelUsage(t *testing.T) {
	h := env(t)
	write(t, h, ".omp/agent/sessions/-work-code-app/2026-11-02T01-00-00-000Z_s2.jsonl", `{"type":"session","version":3,"id":"s2","timestamp":"2026-11-02T01:00:00.000Z","cwd":"/app"}
{"type":"model_usage","id":"u1","timestamp":"2026-11-02T01:01:00.000Z","purpose":"find","role":"typesafe","api":"typesafe","provider":"typesafe","model":"jev-latest","usage":{"input":6661,"output":1220,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.0003}},"stopReason":"stop"}
`)
	d := data.Load(model.Omp, 0, 2000000000, true)
	check(t, d, 1)
	r := d.Turns[0]
	if r.Model != "typesafe/jev-latest" || r.ContextStream != "purpose/find" || r.InputTokens != 6661 || r.OutputTokens != 1220 || r.RecordedCost == nil || *r.RecordedCost != 0.0003 || r.SessionKey != "omp/s2" {
		t.Fatalf("model_usage not counted: %+v", r)
	}
}

func TestOmpForkCopiesDeduped(t *testing.T) {
	h := env(t)
	// createBranchedSession/fork deep-copies the parent's root-to-leaf entries
	// into a new session file with the same entry ids, responseIds and entry
	// timestamps; that usage was billed once. The fork's own follow-up turns
	// (new ids, new timestamps) belong to the fork and must still count.
	const copied = `{"type":"message","id":"m1","timestamp":"2026-11-02T01:01:00Z","message":{"role":"assistant","provider":"devin","model":"swe-2","responseId":"r1","usage":{"input":100,"output":10,"cost":{"total":0.001}}}}`
	const fresh = `{"type":"message","id":"m2","timestamp":"2026-11-02T02:01:00Z","message":{"role":"assistant","provider":"devin","model":"swe-2","responseId":"r2","usage":{"input":7,"output":1,"cost":{"total":0.0001}}}}`
	// Transcript names start with the creation timestamp, so basename order —
	// not file mtime order — decides which file owns a copied entry.
	write(t, h, ".omp/agent/sessions/project/2026-11-02T01-00-00-000Z_parent.jsonl",
		`{"type":"session","id":"parent","timestamp":"2026-11-02T01:00:00Z"}`+"\n"+copied+"\n")
	write(t, h, ".omp/agent/sessions/project/2026-11-02T02-00-00-000Z_fork.jsonl",
		`{"type":"session","id":"fork","timestamp":"2026-11-02T02:00:00Z"}`+"\n"+copied+"\n"+fresh+"\n")
	d := data.Load(model.Omp, 0, 2000000000, true)
	check(t, d, 2)
	if d.Turns[0].SessionKey != "omp/parent" || d.Turns[0].InputTokens != 100 {
		t.Fatalf("copied entry must be owned by the parent session: %+v", d.Turns)
	}
	if d.Turns[1].SessionKey != "omp/fork" || d.Turns[1].InputTokens != 7 {
		t.Fatalf("the fork's own turn must still count: %+v", d.Turns)
	}
	if len(d.Sessions) != 2 {
		t.Fatalf("fork must remain a session: %+v", d.Sessions)
	}
}

func TestOmpResumedSessionDeduped(t *testing.T) {
	h := env(t)
	// Resuming appends the same responseId records to a continued file under
	// the same session id; each billed call must count once.
	const copied = `{"type":"message","id":"m1","timestamp":"2026-11-02T01:01:00Z","message":{"role":"assistant","provider":"devin","model":"swe-2","responseId":"r1","usage":{"input":100,"output":10,"cost":{"total":0.001}}}}`
	write(t, h, ".omp/agent/sessions/project/2026-11-02T01-00-00-000Z_a.jsonl",
		`{"type":"session","id":"s","timestamp":"2026-11-02T01:00:00Z"}`+"\n"+copied+"\n")
	write(t, h, ".omp/agent/sessions/project/2026-11-02T02-00-00-000Z_b.jsonl",
		`{"type":"session","id":"s","timestamp":"2026-11-02T02:00:00Z"}`+"\n"+copied+"\n")
	d := data.Load(model.Omp, 0, 2000000000, true)
	check(t, d, 1)
}

func TestOmpCustomDirectories(t *testing.T) {
	h := env(t)
	// PI_CODING_AGENT_DIR points at the agent dir; sessions live in <dir>/sessions.
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(h, "custom-agent"))
	// PI_CONFIG_DIR replaces the whole ~/.omp root, profiles live inside it.
	t.Setenv("PI_CONFIG_DIR", filepath.Join(h, "my-omp"))
	write(t, h, "custom-agent/sessions/p/2026-11-02T01-00-00-000Z_a.jsonl",
		`{"type":"session","id":"a","timestamp":"2026-11-02T01:00:00Z"}`+"\n")
	write(t, h, "my-omp/agent/sessions/p/2026-11-02T01-00-00-000Z_b.jsonl",
		`{"type":"session","id":"b","timestamp":"2026-11-02T01:00:00Z"}`+"\n")
	write(t, h, "my-omp/profiles/work/agent/sessions/p/2026-11-02T01-00-00-000Z_c.jsonl",
		`{"type":"session","id":"c","timestamp":"2026-11-02T01:00:00Z"}`+"\n")
	// XDG data home flattens the layout to <xdg>/omp/sessions.
	write(t, h, ".local/share/omp/sessions/p/2026-11-02T01-00-00-000Z_d.jsonl",
		`{"type":"session","id":"d","timestamp":"2026-11-02T01:00:00Z"}`+"\n")
	d := data.Load(model.Omp, 0, 2000000000, true)
	if len(d.Sessions) != 4 {
		t.Fatalf("expected sessions from all custom roots, got %+v", d.Sessions)
	}
}

func TestOmpOrchestrationAndZeroCost(t *testing.T) {
	h := env(t)
	write(t, h, ".omp/agent/sessions/p/2026-11-02T01-00-00-000Z_s.jsonl",
		`{"type":"session","id":"s","timestamp":"2026-11-02T01:00:00Z"}`+"\n"+
			`{"type":"message","id":"m1","timestamp":"2026-11-02T01:01:00Z","message":{"role":"assistant","provider":"xai","model":"grok-4-7","responseId":"r1","usage":{"input":10,"output":20,"cacheRead":30,"cacheWrite":0,"orchestration":{"input":15,"output":10,"cacheRead":5,"cacheWrite":1},"cost":{"total":0}}}}`+"\n")
	d := data.Load(model.Omp, 0, 2000000000, true)
	check(t, d, 1)
	r := d.Turns[0]
	if r.InputTokens != 25 || r.OutputTokens != 30 || r.CacheReadTokens != 35 || r.CacheCreationTokens != 1 {
		t.Fatalf("orchestration legs must fold into buckets: %+v", r)
	}
	if r.RecordedCost != nil {
		t.Fatalf("zero recorded cost must stay unknown, got %v", *r.RecordedCost)
	}
}

func TestOmpUsesMessageTimestamp(t *testing.T) {
	h := env(t)
	write(t, h, ".omp/agent/sessions/p/2026-11-02T01-00-00-000Z_ts.jsonl",
		`{"type":"session","id":"ts","timestamp":"2026-11-02T00:00:00Z"}`+"\n"+
			`{"type":"message","id":"m1","timestamp":"2026-11-02T00:00:30Z","message":{"role":"assistant","provider":"devin","model":"swe-2","timestamp":1793542378000,"usage":{"input":1}}}`+"\n")
	d := data.Load(model.Omp, 0, 2000000000, true)
	check(t, d, 1)
	if d.Turns[0].CreatedAt != 1793542378 {
		t.Fatalf("message.timestamp must win over entry time, got %d", d.Turns[0].CreatedAt)
	}
}

func TestOmpAdaptiveModels(t *testing.T) {
	h := env(t)
	path := ".omp/agent/sessions/project/2026-11-02T01-00-00-000Z_router.jsonl"
	transcript := `{"type":"session","id":"router","timestamp":"2026-11-02T01:00:00Z"}
{"type":"model_change","model":"devin/adaptive"}
{"type":"message","id":"m1","timestamp":"2026-11-02T01:01:00Z","message":{"role":"assistant","provider":"devin","model":"adaptive","upstreamModel":"swe-2-medium","usage":{"input":10,"output":2,"cost":{"total":0.1}}}}
{"type":"message","id":"m2","timestamp":"2026-11-02T01:02:00Z","message":{"role":"assistant","provider":"devin","model":"adaptive","upstreamModel":"gpt-6-1-sol-low","usage":{"input":20,"output":3,"cost":{"total":0.2}}}}
{"type":"model_usage","id":"u1","timestamp":"2026-11-02T01:03:00Z","provider":"typesafe","model":"jev-latest","purpose":"find","usage":{"input":5,"cost":{"total":0.01}}}
`
	write(t, h, path, transcript)
	// An otherwise fresh version-5 snapshot must not hide adaptive billing.
	old, err := json.Marshal(map[string]any{"Version": 5, "At": time.Now().Unix(), "Data": model.Data{TurnsStart: 0, TurnsEnd: 2000000000}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, h, "cache/devin-usage-metrics/go-data-omp.json", string(old))
	d := data.Load(model.Omp, 0, 2000000000, false)
	check(t, d, 3)
	s := d.Sessions[0]
	if s.SelectedModel != "devin/adaptive" || s.DisplayModel() != "gpt-6-1-sol-low" {
		t.Fatalf("adaptive selection and upstream model lost: %+v", s)
	}
	for i, want := range []string{"devin/swe-2-medium", "devin/gpt-6-1-sol-low", "typesafe/jev-latest"} {
		if d.Turns[i].Model != want {
			t.Fatalf("turn %d model = %q, want %q", i, d.Turns[i].Model, want)
		}
		if (i < 2) != d.Turns[i].IsAdaptive() {
			t.Fatalf("wrong adaptive billing route: %+v", d.Turns[i])
		}
	}
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	bs := analytics.Build(d, analytics.Day, 0, model.Omp, "", now)
	b := bs[len(bs)-1]
	for name, input := range map[string]float64{"devin/swe-2-medium(adaptive)": 10, "devin/gpt-6-1-sol-low(adaptive)": 20, "typesafe/jev-latest": 5} {
		if b.ByModel[name].Input != input || !b.ByModel[name].Priced {
			t.Fatalf("wrong model attribution for %q: %+v", name, b.ByModel)
		}
	}
	wantCost := (30*.5+5*2)/1e6 + .01
	if len(b.ByModel) != 3 || b.Cost < wantCost-1e-10 || b.Cost > wantCost+1e-10 {
		t.Fatalf("wrong routed model totals: %+v", b)
	}

	for _, tc := range []struct {
		name, tail, selected string
	}{
		{"old-message", `{"type":"message","id":"old","timestamp":"2026-11-02T01:04:00Z","message":{"role":"assistant","provider":"devin","model":"adaptive","usage":{"input":7}}}`, "devin/adaptive"},
		{"switch-model", `{"type":"model_change","model":"devin/swe-2"}`, "devin/swe-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, h, path, transcript+tc.tail+"\n")
			updated := data.Load(model.Omp, 0, 2000000000, true)
			if len(updated.Sessions) != 1 || updated.Sessions[0].SelectedModel != tc.selected || updated.Sessions[0].RealModel != nil {
				t.Fatalf("stale upstream model after %s: %+v", tc.name, updated.Sessions)
			}
			if tc.name == "old-message" {
				last := updated.Turns[len(updated.Turns)-1]
				if last.Model != "devin/adaptive" {
					t.Fatalf("old message borrowed a previous upstream model: %+v", last)
				}
			}
		})
	}
}

func TestSQLiteImportersReadOnlyAndParentRollup(t *testing.T) {
	for _, a := range []model.Agent{model.OpenCode, model.MimoCode, model.ZCode} {
		t.Run(string(a), func(t *testing.T) {
			h := env(t)
			p := ".local/share/" + string(a) + "/" + string(a) + ".db"
			if a == model.ZCode {
				p = ".zcode/cli/db/db.sqlite"
			}
			conn := db(t, h, p)
			exec(t, conn, "CREATE TABLE session(id TEXT,parent_id TEXT,directory TEXT,title TEXT,time_created INTEGER,time_updated INTEGER)")
			exec(t, conn, "INSERT INTO session VALUES ('root',NULL,'/p','Root',90,120),('child','root','/p','Child',95,110)")
			if a == model.ZCode {
				exec(t, conn, "CREATE TABLE model_usage(session_id TEXT,status TEXT,started_at INTEGER,completed_at INTEGER,model_id TEXT,input_tokens REAL,output_tokens REAL,cache_creation_input_tokens REAL,cache_read_input_tokens REAL,time_to_first_token_ms REAL)")
				exec(t, conn, "INSERT INTO model_usage VALUES ('child','completed',100,110,'m',12,3,4,5,6)")
			} else {
				exec(t, conn, "CREATE TABLE message(session_id TEXT,time_created INTEGER,data TEXT)")
				exec(t, conn, "INSERT INTO message VALUES (?,?,?)", "child", 100, `{"role":"assistant","modelID":"m","providerID":"p","tokens":{"input":12,"output":-3,"reasoning":7,"cache":{"read":5,"write":4}},"cost":0.5}`)
			}
			conn.Close()
			before, e := os.ReadFile(filepath.Join(h, p))
			if e != nil {
				t.Fatal(e)
			}
			d := data.Load(a, 0, 200, true)
			check(t, d, 1)
			if len(d.Sessions) != 1 || d.Turns[0].SessionKey != string(a)+"/root" {
				t.Fatal(d)
			}
			after, _ := os.ReadFile(filepath.Join(h, p))
			if string(before) != string(after) {
				t.Fatal("importer modified database")
			}
			if a == model.ZCode && d.Turns[0].InputTokens != 7 {
				t.Fatal(d)
			}
			if a != model.ZCode && (d.Turns[0].OutputTokens != 7 || d.Turns[0].RecordedCost == nil || *d.Turns[0].RecordedCost != 0.5) {
				t.Fatalf("reasoning tokens or recorded cost dropped: %+v", d.Turns[0])
			}
		})
	}
}
func TestDevinHiddenDedupMetadataTimeAndNullTTFT(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".local/share/devin/cli/sessions.db")
	exec(t, conn, "CREATE TABLE sessions(id TEXT,title TEXT,created_at INTEGER,last_activity_at INTEGER,hidden INTEGER)")
	exec(t, conn, "INSERT INTO sessions VALUES ('s','hidden',90,200,1)")
	exec(t, conn, "CREATE TABLE message_nodes(session_id TEXT,created_at INTEGER,chat_message TEXT)")
	for _, at := range []int{1000, 2000} {
		exec(t, conn, "INSERT INTO message_nodes VALUES (?,?,?)", "s", at, `{"message_id":"m","metadata":{"started_generation_at":"1970-01-01T00:01:40Z","metrics":{"ttft_ms":null,"input_tokens":3,"cache_creation_tokens":8}}}`)
	}
	d := data.Load(model.Devin, 0, 200, true)
	check(t, d, 1)
	if len(d.Sessions) != 0 || d.Turns[0].CreatedAt != 100 || d.Turns[0].CacheCreationTokens != 8 {
		t.Fatal(d)
	}
}

func TestDevinAdaptiveBilling(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".local/share/devin/cli/sessions.db")
	exec(t, conn, "CREATE TABLE sessions(id TEXT,title TEXT,model TEXT,created_at INTEGER,last_activity_at INTEGER,hidden INTEGER)")
	exec(t, conn, "INSERT INTO sessions VALUES ('s','routed','adaptive',90,200,0)")
	exec(t, conn, "INSERT INTO sessions VALUES ('h','hidden','adaptive',90,200,1)")
	exec(t, conn, "CREATE TABLE message_nodes(session_id TEXT,created_at INTEGER,chat_message TEXT)")
	for i, name := range []string{"gpt-6-1-sol-low", "compactor"} {
		body := fmt.Sprintf(`{"message_id":"m%d","metadata":{"generation_model":%q,"metrics":{"ttft_ms":1,"input_tokens":100,"output_tokens":20,"cache_read_tokens":300,"cache_creation_tokens":40}}}`, i, name)
		exec(t, conn, "INSERT INTO message_nodes VALUES (?,?,?)", "s", 100+i, body)
	}
	exec(t, conn, "INSERT INTO message_nodes VALUES ('h',102,?)", `{"message_id":"hidden","metadata":{"generation_model":"gpt-6-1-sol-low","metrics":{"ttft_ms":1,"input_tokens":100,"output_tokens":20,"cache_read_tokens":300,"cache_creation_tokens":40}}}`)
	d := data.Load(model.Devin, 0, 200, true)
	check(t, d, 3)
	if d.Turns[0].Model != "gpt-6-1-sol-low" || d.Turns[0].BillingModel != "adaptive" || d.Turns[1].BillingModel != "" {
		t.Fatalf("display model and billing route were conflated: %+v", d.Turns)
	}
	cost, ok := pricing.Cost(d.Turns[0], "")
	if !ok || cost < .00014-1e-10 || cost > .00014+1e-10 {
		t.Fatalf("Devin adaptive priced using its upstream: %g, %v", cost, ok)
	}
	if tHidden := d.Turns[2]; len(d.Sessions) != 1 || tHidden.SessionKey != "cli/h" || tHidden.BillingModel != "adaptive" {
		t.Fatalf("hidden request lost its billing route: %+v", tHidden)
	}
	now := time.Unix(102, 0).UTC()
	var input float64
	for _, bucket := range analytics.Build(d, analytics.Day, 0, model.Devin, "", now) {
		input += bucket.ByModel["gpt-6-1-sol-low(adaptive)"].Input
	}
	if input != 200 {
		t.Fatalf("adaptive model input = %g, want 200", input)
	}
}

// Bodies decode in parallel batches; the first occurrence must still win, as
// in a serial scan, and a malformed body must still surface as an error.
func TestDevinParallelDecodeKeepsRowOrder(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".local/share/devin/cli/sessions.db")
	exec(t, conn, "CREATE TABLE sessions(id TEXT,title TEXT,created_at INTEGER,last_activity_at INTEGER,hidden INTEGER)")
	exec(t, conn, "INSERT INTO sessions VALUES ('s','s',90,200,0)")
	exec(t, conn, "CREATE TABLE message_nodes(session_id TEXT,created_at INTEGER,chat_message TEXT)")
	exec(t, conn, "BEGIN")
	for i := range 1000 {
		exec(t, conn, "INSERT INTO message_nodes VALUES ('s',100,?)", fmt.Sprintf(`{"message_id":"m%d","content":%q,"metadata":{"metrics":{"ttft_ms":1,"input_tokens":%d}}}`, i%300, strings.Repeat("x", 8<<10), i))
	}
	exec(t, conn, "COMMIT")
	d := data.Load(model.Devin, 0, 200, true)
	check(t, d, 300)
	var tokens float64
	for _, turn := range d.Turns {
		tokens += turn.InputTokens
	}
	if tokens != 299*300/2 {
		t.Fatalf("later duplicates replaced first rows: %v", tokens)
	}
	exec(t, conn, "INSERT INTO message_nodes VALUES ('s',100,?)", `{"ttft_ms":`)
	if d = data.Load(model.Devin, 0, 200, true); len(d.Errors) != 1 || len(d.Turns) != 300 {
		t.Fatalf("errors=%v turns=%d", d.Errors, len(d.Turns))
	}
}
func TestAntigravityFullUsageSuppressesEcho(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".gemini/antigravity/conversations/s.db")
	exec(t, conn, "CREATE TABLE trajectory_metadata_blob(id TEXT,data BLOB)")
	exec(t, conn, "CREATE TABLE gen_metadata(idx INTEGER,data BLOB)")
	exec(t, conn, "CREATE TABLE steps(idx INTEGER,step_type INTEGER,step_payload BLOB,metadata BLOB)")
	exec(t, conn, "INSERT INTO gen_metadata VALUES (0,?)", []byte{0x0A, 0x11, 0x9A, 0x01, 0x0E, 'g', 'e', 'm', 'i', 'n', 'i', '-', '3', '-', 'f', 'l', 'a', 's', 'h'})
	// Usage: {1: model ID, 2: input, 3: output with thinking, 4: cache
	// write, 5: cache read, 7: message ID, 9: thinking, 10: visible output}.
	usage := []byte{8, 3, 16, 4, 24, 7, 32, 1, 40, 6, 58, 1, 'a', 72, 2, 80, 5}
	exec(t, conn, "INSERT INTO steps VALUES (1,0,NULL,?)", append([]byte{10, 2, 8, 100, 74, byte(len(usage))}, usage...))
	// The same message on a later step counts once.
	exec(t, conn, "INSERT INTO steps VALUES (2,0,NULL,?)", append([]byte{10, 2, 8, 101, 74, byte(len(usage))}, usage...))
	exec(t, conn, "INSERT INTO steps VALUES (3,0,NULL,?)", []byte{10, 2, 8, 100, 88, 3})
	// A retried attempt carries its usage in field 28's field 2.
	retry := []byte{16, 9, 24, 2, 58, 1, 'b'}
	exec(t, conn, "INSERT INTO steps VALUES (4,0,NULL,?)", append([]byte{10, 2, 8, 102, 226, 1, byte(len(retry) + 2), 18, byte(len(retry))}, retry...))
	d := data.Load(model.Antigravity, 0, 200, true)
	check(t, d, 2)
	if d.Turns[0].InputTokens != 4 || d.Turns[0].OutputTokens != 7 || d.Turns[0].CacheReadTokens != 6 || d.Turns[0].CacheCreationTokens != 1 {
		t.Fatal(d)
	}
	if d.Turns[0].Model != "gemini-3-flash" || d.Turns[1].Model != "gemini-3-flash" {
		t.Fatalf("turns should inherit session model: %+v %+v", d.Turns[0], d.Turns[1])
	}
	if d.Turns[1].InputTokens != 9 || d.Turns[1].OutputTokens != 2 || d.Turns[1].CreatedAt != 102 {
		t.Fatal(d)
	}
}

func TestAntigravityAttributesUsageToEachModel(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".gemini/antigravity/conversations/mixed.db")
	exec(t, conn, "CREATE TABLE trajectory_metadata_blob(id TEXT,data BLOB)")
	exec(t, conn, "CREATE TABLE gen_metadata(idx INTEGER,data BLOB)")
	exec(t, conn, "CREATE TABLE steps(idx INTEGER,step_type INTEGER,step_payload BLOB,metadata BLOB)")
	uintField := func(field, value uint64) []byte {
		return binary.AppendUvarint(binary.AppendUvarint(nil, field<<3), value)
	}
	bytesField := func(field uint64, value []byte) []byte {
		key := binary.AppendUvarint(nil, field<<3|2)
		return append(binary.AppendUvarint(key, uint64(len(value))), value...)
	}
	usage := func(enum uint64, message, response string, input uint64) []byte {
		b := append(uintField(1, enum), uintField(2, input)...)
		if message != "" {
			b = append(b, bytesField(7, []byte(message))...)
		}
		if response != "" {
			b = append(b, bytesField(11, []byte(response))...)
		}
		return b
	}
	gen := func(enum uint64, name, message, response string) []byte {
		b := append(uintField(3, enum), bytesField(4, usage(enum, message, response, 0))...)
		return bytesField(1, append(b, bytesField(19, []byte(name))...))
	}
	exec(t, conn, "INSERT INTO gen_metadata VALUES (0,?), (1,?), (2,?)",
		gen(1427, "gemini-4-carbon", "a", "ra"),
		gen(1427, "gemini-4-carbon-trial", "b", "rb"),
		gen(1525, "gemini-4-hydrogen", "c", "rc"))
	for i, result := range []struct {
		field uint64
		usage []byte
	}{
		{9, usage(1427, "a", "", 10)},
		{9, usage(1427, "a", "", 12)}, // Echo of the first response.
		{9, usage(1427, "", "rb", 20)},
		{28, bytesField(2, usage(1525, "retry", "", 30))},
		{9, usage(1427, "ambiguous", "", 40)},
		{9, usage(1532, "unmapped", "", 50)},
	} {
		step := append(bytesField(1, uintField(1, uint64(100+i))), bytesField(result.field, result.usage)...)
		exec(t, conn, "INSERT INTO steps VALUES (?,0,NULL,?)", i, step)
	}
	d := data.Load(model.Antigravity, 0, 200, true)
	check(t, d, 5)
	want := []string{"gemini-4-carbon", "gemini-4-carbon-trial", "gemini-4-hydrogen", "unknown", "unknown"}
	for i, name := range want {
		if d.Turns[i].Model != name {
			t.Errorf("turn %d model = %q, want %q", i, d.Turns[i].Model, name)
		}
	}
	if d.Turns[0].InputTokens != 12 || len(d.Sessions) != 1 || d.Sessions[0].SelectedModel != "gemini-4-hydrogen" || d.Sessions[0].InputTokens != 152 {
		t.Fatalf("wrong deduplicated usage or session summary: %+v", d)
	}
}

func TestAntigravityIncludesCLIStore(t *testing.T) {
	h := env(t)
	desktop := db(t, h, ".gemini/antigravity/conversations/desktop.db")
	cli := db(t, h, ".gemini/antigravity-cli/conversations/cli.db")
	for _, conn := range []*sqlite.DB{desktop, cli} {
		exec(t, conn, "CREATE TABLE trajectory_metadata_blob(id TEXT,data BLOB)")
		exec(t, conn, "CREATE TABLE gen_metadata(idx INTEGER,data BLOB)")
		exec(t, conn, "CREATE TABLE steps(idx INTEGER,step_type INTEGER,step_payload BLOB,metadata BLOB)")
	}
	usage := []byte{8, 3, 16, 4, 24, 7, 32, 1, 40, 6, 58, 1, 'a', 72, 2, 80, 5}
	step := append([]byte{10, 2, 8, 100, 74, byte(len(usage))}, usage...)
	exec(t, desktop, "INSERT INTO steps VALUES (1,0,NULL,?)", step)
	exec(t, cli, "INSERT INTO steps VALUES (1,0,NULL,?)", step)
	d := data.Load(model.Antigravity, 0, 200, true)
	check(t, d, 2)
	sessions := map[string]model.Session{}
	for _, s := range d.Sessions {
		sessions[s.ID] = s
	}
	if s, ok := sessions["desktop"]; !ok || s.Source != "app" || s.Key != "antigravity/desktop" {
		t.Fatalf("desktop session: %+v", sessions)
	}
	if s, ok := sessions["cli"]; !ok || s.Source != "cli" || s.Key != "antigravity-cli/cli" {
		t.Fatalf("cli session: %+v", sessions)
	}
	for _, turn := range d.Turns {
		if turn.SessionKey != "antigravity/desktop" && turn.SessionKey != "antigravity-cli/cli" {
			t.Fatalf("unexpected turn key %q", turn.SessionKey)
		}
	}
}
func TestCacheRefreshExpiryAndDevice(t *testing.T) {
	h := env(t)
	p := ".pi/agent/sessions/s.jsonl"
	line := `{"type":"message","timestamp":100,"message":{"role":"assistant","usage":{"input":1}}}` + "\n"
	write(t, h, p, line)
	d := data.Load(model.Pi, 0, 200, true)
	check(t, d, 1)
	id := data.DeviceID()
	setDeviceName(t, "  Laptop  ")
	if data.DeviceID() != id || data.DeviceName() != "Laptop" {
		t.Fatal("identity changed")
	}
	write(t, h, p, line+line)
	check(t, data.Load(model.Pi, 0, 200, false), 1)
	check(t, data.Load(model.Pi, 0, 200, true), 2)
	cache := filepath.Join(h, "cache/devin-usage-metrics/go-data-pi.json")
	b, e := os.ReadFile(cache)
	if e != nil {
		t.Fatal(e)
	}
	var v map[string]any
	if e = json.Unmarshal(b, &v); e != nil {
		t.Fatal(e)
	}
	v["At"] = time.Now().Unix() - 301
	b, _ = json.Marshal(v)
	if e = os.WriteFile(cache, b, 0600); e != nil {
		t.Fatal(e)
	}
	write(t, h, p, line+line+line)
	check(t, data.Load(model.Pi, 0, 200, false), 3)
	write(t, h, p, "malformed\n")
	d = data.Load(model.Pi, 0, 200, true)
	if len(d.Errors) == 0 {
		t.Fatal("malformed input silently dropped")
	}
	setDeviceName(t, "")
	if data.DeviceID() != id || data.DeviceName() == "" {
		t.Fatal("reset name broke identity")
	}
}
func TestLoadAllReportsMissingSources(t *testing.T) {
	env(t)
	d := data.LoadAll(0, 200, true)
	seen := map[model.Agent]bool{}
	for _, e := range d.Errors {
		seen[e.Agent] = true
	}
	for _, a := range model.Agents {
		if !seen[a] {
			t.Fatalf("missing source unreported: %s", a)
		}
	}
}

func TestOpenCodeV2AndDatabaseErrors(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".local/share/opencode/opencode.db")
	exec(t, conn, "CREATE TABLE session_v2(id TEXT,parent_id TEXT,directory TEXT,title TEXT,agent TEXT,model TEXT,time_created INTEGER,time_updated INTEGER)")
	exec(t, conn, "INSERT INTO session_v2 VALUES ('s',NULL,'/project','v2','build','{}',90,110)")
	exec(t, conn, "CREATE TABLE session_message(session_id TEXT,time_created INTEGER,type TEXT,data TEXT)")
	exec(t, conn, "INSERT INTO session_message VALUES ('s',100,'assistant',?)", `{"model":{"id":"m","providerID":"p"},"tokens":{"input":2,"output":3,"cache":{"read":4,"write":5}},"cost":0.2}`)
	d := data.Load(model.OpenCode, 0, 200, true)
	check(t, d, 1)
	if d.Turns[0].Model != "p/m" || d.Turns[0].RecordedCost == nil || *d.Turns[0].RecordedCost != 0.2 {
		t.Fatal(d)
	}
	exec(t, conn, "DROP TABLE session_message")
	d = data.Load(model.OpenCode, 0, 200, true)
	if len(d.Errors) == 0 {
		t.Fatal("schema/query failure silently dropped")
	}
}

func TestOpenCodeReadsBothSchemasWithoutDuplicatingMigratedMessages(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".local/share/opencode/opencode.db")
	exec(t, conn, "CREATE TABLE session(id TEXT PRIMARY KEY,parent_id TEXT,title TEXT,time_created INTEGER,time_updated INTEGER)")
	exec(t, conn, "CREATE TABLE message(id TEXT PRIMARY KEY,session_id TEXT,time_created INTEGER,data TEXT)")
	exec(t, conn, "CREATE TABLE session_v2(id TEXT PRIMARY KEY,parent_id TEXT,title TEXT,time_created INTEGER,time_updated INTEGER)")
	exec(t, conn, "CREATE TABLE session_message(id TEXT PRIMARY KEY,session_id TEXT,time_created INTEGER,type TEXT,data TEXT)")
	exec(t, conn, "INSERT INTO session VALUES ('s',NULL,'old title',90,110),('legacy','s','legacy child',90,110)")
	exec(t, conn, "INSERT INTO message VALUES ('overlap','s',100,?),('legacy-only','legacy',101,?)",
		`{"role":"assistant","modelID":"old","tokens":{"output":2}}`,
		`{"role":"assistant","modelID":"legacy","tokens":{"output":3,"reasoning":4}}`)
	d := data.Load(model.OpenCode, 0, 200, true)
	check(t, d, 2)
	exec(t, conn, "INSERT INTO session_v2 VALUES ('s',NULL,'new title',90,110)")
	exec(t, conn, "INSERT INTO session_message VALUES ('overlap','s',100,'assistant',?),('new-only','s',102,'assistant',?)",
		`{"model":{"id":"new"},"tokens":{"output":5,"reasoning":1}}`,
		`{"model":{"id":"new"},"tokens":{"output":8,"reasoning":2}}`)
	d = data.Load(model.OpenCode, 0, 200, true)
	check(t, d, 3)
	if len(d.Sessions) != 1 || d.Sessions[0].Title != "new title" || d.Sessions[0].OutputTokens != 23 {
		t.Fatalf("wrong merged session: %+v", d.Sessions)
	}
	var byModel = map[string]float64{}
	for _, turn := range d.Turns {
		byModel[turn.Model] += turn.OutputTokens
	}
	if len(byModel) != 2 || byModel["legacy"] != 7 || byModel["new"] != 16 {
		t.Fatalf("wrong merged usage: %v", byModel)
	}
}

func TestExpiredUnchangedAndDeletedFiles(t *testing.T) {
	h := env(t)
	line := `{"type":"assistant","timestamp":100,"message":{"id":"m","usage":{"input_tokens":2}}}` + "\n"
	p := ".claude/projects/p/s.jsonl"
	write(t, h, p, line)
	check(t, data.Load(model.Claude, 0, 200, true), 1)
	expire := func() {
		t.Helper()
		cache := filepath.Join(h, "cache/devin-usage-metrics/go-data-claude.json")
		b, e := os.ReadFile(cache)
		if e != nil {
			t.Fatal(e)
		}
		var v map[string]any
		if e = json.Unmarshal(b, &v); e != nil {
			t.Fatal(e)
		}
		v["At"] = time.Now().Unix() - 301
		b, _ = json.Marshal(v)
		if e = os.WriteFile(cache, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	expire()
	check(t, data.Load(model.Claude, 0, 200, false), 1)
	write(t, h, ".claude/projects/p/resume.jsonl", line)
	expire()
	check(t, data.Load(model.Claude, 0, 200, false), 1)
	if e := os.Remove(filepath.Join(h, p)); e != nil {
		t.Fatal(e)
	}
	expire()
	d := data.Load(model.Claude, 0, 200, false)
	check(t, d, 1)
	if d.Turns[0].SessionKey != "claude-code/resume" {
		t.Fatal("deleted session retained", d)
	}
}

func TestGrokOptionalUpdatesAndUsageMatchRust(t *testing.T) {
	h := env(t)
	write(t, h, ".grok/sessions/summary-only/summary.json", `{"info":{"id":"summary-only"},"created_at":1700000000}`)
	write(t, h, ".grok/sessions/with-updates/summary.json", `{"info":{"id":"with-updates"},"created_at":1700000000}`)
	write(t, h, ".grok/sessions/with-updates/updates.jsonl", `{"timestamp":1700000001,"params":{"update":{"sessionUpdate":"turn_completed"}}}
{"timestamp":1700000002,"params":{"update":{"sessionUpdate":"turn_completed","usage":{"inputTokens":10,"outputTokens":2}}}}
`)
	d := data.Load(model.Grok, 0, 1800000000, true)
	if len(d.Errors) != 0 || len(d.Sessions) != 2 || len(d.Turns) != 1 {
		t.Fatalf("summary-only sessions and unmetered events: sessions=%d turns=%d errors=%d", len(d.Sessions), len(d.Turns), len(d.Errors))
	}
}

func TestWorkBuddyMissingSessionIDUsesFileNamePerRecord(t *testing.T) {
	h := env(t)
	write(t, h, ".workbuddy/projects/project/fallback.jsonl", `{"sessionId":"explicit","timestamp":1700000000,"providerData":{"usage":{"inputTokens":10,"outputTokens":2}}}
{"type":"ai-title","aiTitle":"Fallback title","timestamp":1700000001}
`)
	d := data.Load(model.WorkBuddy, 0, 1800000000, true)
	if len(d.Sessions) != 2 || len(d.Turns) != 1 {
		t.Fatalf("fallback metadata session lost: sessions=%d turns=%d", len(d.Sessions), len(d.Turns))
	}
	found := false
	for _, s := range d.Sessions {
		if s.ID == "fallback" && s.Title == "Fallback title" {
			found = true
		}
	}
	if !found {
		t.Fatal("record without sessionId inherited the previous record's ID")
	}
}

func TestParserUpdatesKeepUnchangedAgentSnapshots(t *testing.T) {
	h := env(t)
	for _, tc := range []struct {
		agent model.Agent
		turns int
	}{
		{model.WorkBuddy, 1},
		{model.Grok, 0},
	} {
		old := map[string]any{"Version": 10, "At": time.Now().Unix(), "Data": model.Data{
			TurnsStart: 0, TurnsEnd: 200, Turns: []model.Turn{{Agent: tc.agent, CreatedAt: 100}},
		}}
		raw, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		write(t, h, "cache/devin-usage-metrics/go-data-"+string(tc.agent)+".json", string(raw))
		if d := data.Load(tc.agent, 0, 200, false); len(d.Turns) != tc.turns {
			t.Errorf("%s: got %d cached turns, want %d", tc.agent, len(d.Turns), tc.turns)
		}
	}
}

func TestLegacySnapshotCannotHideImporterFixes(t *testing.T) {
	h := env(t)
	write(t, h, ".workbuddy/projects/project/fallback.jsonl", `{"type":"ai-title","aiTitle":"Recovered session","timestamp":1700000000}`)
	legacy := map[string]any{"Version": 1, "At": time.Now().Unix(), "Data": model.Data{TurnsStart: 0, TurnsEnd: 1800000000}}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	write(t, h, "cache/devin-usage-metrics/go-data-workbuddy.json", string(b))
	d := data.Load(model.WorkBuddy, 0, 1800000000, false)
	if len(d.Sessions) != 1 {
		t.Fatal("legacy cache hid corrected importer output")
	}
}

// setDeviceName writes a name into device.json as the Rust app's device
// settings did; the Go app honours it but has no editor for it.
func setDeviceName(t *testing.T, name string) {
	t.Helper()
	dir, _ := os.UserConfigDir()
	p := filepath.Join(dir, "devin-usage-metrics", "device.json")
	v := map[string]any{}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &v)
	}
	v["name"] = name
	b, _ := json.Marshal(v)
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDimModelUsageTurns(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".dimcode-alpha/rust/dimcode.sqlite")
	exec(t, conn, "CREATE TABLE agent_sessions (session_id TEXT PRIMARY KEY, config TEXT, created_at_ms INTEGER, origin TEXT)")
	exec(t, conn, "CREATE TABLE session_metadata (session_id TEXT PRIMARY KEY, revision INTEGER, title TEXT, title_source TEXT)")
	exec(t, conn, "CREATE TABLE session_catalog (session_id TEXT PRIMARY KEY, updated_at_ms INTEGER, preview TEXT, cwd TEXT)")
	exec(t, conn, "CREATE TABLE timeline_events (session_id TEXT, branch_id TEXT, sequence INTEGER, last_sequence INTEGER, kind TEXT, body TEXT, event_id TEXT)")
	exec(t, conn, "INSERT INTO agent_sessions VALUES ('sess-1', ?, 1700000000000, 'client')", `{"model":{"providerId":"grok-build","modelId":"grok-4.6"},"cwd":"/work"}`)
	exec(t, conn, "INSERT INTO agent_sessions VALUES ('sess-empty', '{}', 1700000000000, 'client')")
	exec(t, conn, "INSERT INTO session_metadata VALUES ('sess-1', 1, 'Ask identity', 'auto')")
	exec(t, conn, "INSERT INTO session_catalog VALUES ('sess-1', 1700000100000, 'hello', '/work')")
	call := `{"encoding":"event","record":{"event":{"id":"c1","sequence":1,"create_at":1700000050000,"type":"model","name":"call","data":{"turn_id":"t1","request_id":"req-1","request":{"providerId":"grok-build","modelId":"grok-4.6"}}}}}`
	usage := `{"encoding":"event","record":{"event":{"id":"u1","sequence":2,"create_at":1700000060000,"type":"model","name":"usage","data":{"turn_id":"t1","request_id":"req-1","usage":{"promptTokens":100,"completionTokens":20,"totalTokens":120,"cacheReadTokens":30}}}}}`
	dup := `{"encoding":"event","record":{"event":{"id":"u2","sequence":3,"create_at":1700000061000,"type":"model","name":"usage","data":{"turn_id":"t1","request_id":"req-1","usage":{"promptTokens":100,"completionTokens":20,"totalTokens":120,"cacheReadTokens":30}}}}}`
	exec(t, conn, "INSERT INTO timeline_events VALUES ('sess-1','main',1,1,'model/call',?, 'c1')", call)
	exec(t, conn, "INSERT INTO timeline_events VALUES ('sess-1','main',2,2,'model/usage',?, 'u1')", usage)
	exec(t, conn, "INSERT INTO timeline_events VALUES ('sess-1','main',3,3,'model/usage',?, 'u2')", dup)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	d := data.Load(model.Dim, 0, 2000000000, true)
	check(t, d, 1)
	if len(d.Sessions) != 1 || d.Sessions[0].Title != "Ask identity" || d.Sessions[0].WorkingDirectory != "/work" || d.Sessions[0].Key != "dimcode-alpha/sess-1" {
		t.Fatalf("session %+v", d.Sessions)
	}
	r := d.Turns[0]
	if r.InputTokens != 70 || r.OutputTokens != 20 || r.CacheReadTokens != 30 || r.Model != "grok-build/grok-4.6" || r.DedupKey != "req-1" {
		t.Fatalf("turn %+v", r)
	}
	cost, ok := pricing.Cost(r, "")
	origin, originOK := pricing.Cost(model.Turn{Agent: model.Dim, Model: "grok-4.6", InputTokens: 70, OutputTokens: 20, CacheReadTokens: 30}, "")
	if !ok || !originOK || cost != origin {
		t.Fatalf("grok-build priced %v %v, origin %v %v", cost, ok, origin, originOK)
	}
}

func TestDimDesktopRunStatsIgnoresPluginLedger(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".dimcode/v2/dimcode.sqlite")
	exec(t, conn, "CREATE TABLE sessions (sessionId TEXT, cwd TEXT, title TEXT, createdAt TEXT, updatedAt TEXT)")
	exec(t, conn, "CREATE TABLE usage_run_stats (runId TEXT, sessionId TEXT, providerId TEXT, modelId TEXT, status TEXT, startedAt TEXT, endedAt TEXT, inputTokens REAL, outputTokens REAL, totalTokens REAL, cacheReadTokens REAL, cacheWriteTokens REAL, cost TEXT)")
	exec(t, conn, "CREATE TABLE usage_ledger (ledgerId TEXT, sessionId TEXT, runId TEXT, providerId TEXT, modelId TEXT, usage TEXT, cost TEXT, createdAt TEXT)")
	exec(t, conn, "INSERT INTO sessions VALUES ('desk-1', '/work', 'Desktop chat', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z')")
	exec(t, conn, "INSERT INTO sessions VALUES ('desk-empty', '/work', 'Idle', '2023-11-14T22:13:20Z', '2023-11-14T22:13:20Z')")
	exec(t, conn, "INSERT INTO usage_run_stats VALUES ('run-1', 'desk-1', 'grok-build', 'grok-4.6', 'completed', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z', 100, 20, 120, 30, 0, '{\"totalCostUsd\":0.01}')")
	exec(t, conn, "INSERT INTO usage_ledger VALUES ('plugin_ledger_1', 'desk-1', 'run-1', 'grok-build', 'grok-4.6', '{\"promptTokens\":740,\"completionTokens\":9,\"totalTokens\":749,\"cacheReadTokens\":512}', NULL, '2023-11-14T22:13:21Z')")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	d := data.Load(model.Dim, 0, 2000000000, true)
	check(t, d, 1)
	if len(d.Sessions) != 1 || d.Sessions[0].Key != "dimcode-desktop/desk-1" || d.Sessions[0].Title != "Desktop chat" {
		t.Fatalf("sessions %+v", d.Sessions)
	}
	r := d.Turns[0]
	if r.InputTokens != 70 || r.OutputTokens != 20 || r.CacheReadTokens != 30 || r.Model != "grok-build/grok-4.6" || r.DedupKey != "run-1" || r.RecordedCost == nil || *r.RecordedCost != 0.01 {
		t.Fatalf("turn %+v", r)
	}
}

func TestDimDesktopMissingPriceIsNotRecordedZero(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".dimcode/v2/dimcode.sqlite")
	exec(t, conn, "CREATE TABLE sessions (sessionId TEXT, cwd TEXT, title TEXT, createdAt TEXT, updatedAt TEXT)")
	exec(t, conn, "CREATE TABLE usage_run_stats (runId TEXT, sessionId TEXT, providerId TEXT, modelId TEXT, status TEXT, startedAt TEXT, endedAt TEXT, inputTokens REAL, outputTokens REAL, totalTokens REAL, cacheReadTokens REAL, cacheWriteTokens REAL, cost TEXT)")
	exec(t, conn, "INSERT INTO sessions VALUES ('desk-1', '/work', 'Desktop chat', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z')")
	exec(t, conn, "INSERT INTO usage_run_stats VALUES ('run-free', 'desk-1', 'grok-build', 'grok-4.6', 'completed', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z', 10, 2, 12, 0, 0, '{\"totalCostUsd\":0,\"quality\":\"exact\"}')")
	exec(t, conn, "INSERT INTO usage_run_stats VALUES ('run-unknown', 'desk-1', 'custom-copilot-api', 'hy4free', 'completed', '2023-11-14T22:13:21Z', '2023-11-14T22:14:01Z', 20, 3, 23, 0, 0, '{\"totalCostUsd\":0,\"quality\":\"missing_price\"}')")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	d := data.Load(model.Dim, 0, 2000000000, true)
	check(t, d, 2)
	by := map[string]model.Turn{}
	for _, r := range d.Turns {
		by[r.DedupKey] = r
	}
	free := by["run-free"]
	unknown := by["run-unknown"]
	if free.RecordedCost == nil || *free.RecordedCost != 0 {
		t.Fatalf("exact zero must stay recorded: %+v", free)
	}
	if unknown.RecordedCost != nil {
		t.Fatalf("missing_price must not be billed as $0: %+v", unknown)
	}
}

func TestDimDesktopLedgerSkipsPluginWhenRunExists(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".dimcode/v2/dimcode.sqlite")
	exec(t, conn, "CREATE TABLE sessions (sessionId TEXT, cwd TEXT, title TEXT, createdAt TEXT, updatedAt TEXT)")
	exec(t, conn, "CREATE TABLE usage_ledger (ledgerId TEXT, sessionId TEXT, runId TEXT, providerId TEXT, modelId TEXT, usage TEXT, cost TEXT, createdAt TEXT)")
	exec(t, conn, "INSERT INTO sessions VALUES ('desk-1', '/work', 'Ledger only', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z')")
	exec(t, conn, "INSERT INTO usage_ledger VALUES ('usage_run_1', 'desk-1', 'run-1', 'grok-build', 'grok-4.6', ?, NULL, '2023-11-14T22:14:00Z')", `{"promptTokens":100,"completionTokens":20,"totalTokens":120,"cacheReadTokens":30}`)
	exec(t, conn, "INSERT INTO usage_ledger VALUES ('plugin_ledger_1', 'desk-1', 'run-1', 'grok-build', 'grok-4.6', ?, NULL, '2023-11-14T22:13:21Z')", `{"promptTokens":740,"completionTokens":9,"totalTokens":749,"cacheReadTokens":512}`)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	d := data.Load(model.Dim, 0, 2000000000, true)
	check(t, d, 1)
	r := d.Turns[0]
	if r.InputTokens != 70 || r.DedupKey != "run-1" {
		t.Fatalf("turn %+v", r)
	}
}

func TestDimLoadsCLIAndDesktopTogether(t *testing.T) {
	h := env(t)
	cli := db(t, h, ".dimcode-alpha/rust/dimcode.sqlite")
	exec(t, cli, "CREATE TABLE agent_sessions (session_id TEXT PRIMARY KEY, config TEXT, created_at_ms INTEGER, origin TEXT)")
	exec(t, cli, "CREATE TABLE session_metadata (session_id TEXT PRIMARY KEY, revision INTEGER, title TEXT, title_source TEXT)")
	exec(t, cli, "CREATE TABLE session_catalog (session_id TEXT PRIMARY KEY, updated_at_ms INTEGER, preview TEXT, cwd TEXT)")
	exec(t, cli, "CREATE TABLE timeline_events (session_id TEXT, branch_id TEXT, sequence INTEGER, last_sequence INTEGER, kind TEXT, body TEXT, event_id TEXT)")
	exec(t, cli, "INSERT INTO agent_sessions VALUES ('cli-1', '{\"model\":{\"providerId\":\"grok-build\",\"modelId\":\"grok-4.6\"}}', 1700000000000, 'client')")
	exec(t, cli, "INSERT INTO session_metadata VALUES ('cli-1', 1, 'CLI', 'auto')")
	exec(t, cli, "INSERT INTO session_catalog VALUES ('cli-1', 1700000100000, 'hi', '/cli')")
	usage := `{"encoding":"event","record":{"event":{"id":"u1","sequence":1,"create_at":1700000060000,"type":"model","name":"usage","data":{"request_id":"req-cli","usage":{"promptTokens":10,"completionTokens":2,"totalTokens":12,"cacheReadTokens":0}}}}}`
	exec(t, cli, "INSERT INTO timeline_events VALUES ('cli-1','main',1,1,'model/usage',?, 'u1')", usage)
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}
	desk := db(t, h, ".dimcode/v2/dimcode.sqlite")
	exec(t, desk, "CREATE TABLE sessions (sessionId TEXT, cwd TEXT, title TEXT, createdAt TEXT, updatedAt TEXT)")
	exec(t, desk, "CREATE TABLE usage_run_stats (runId TEXT, sessionId TEXT, providerId TEXT, modelId TEXT, startedAt TEXT, endedAt TEXT, inputTokens REAL, outputTokens REAL, cacheReadTokens REAL, cacheWriteTokens REAL, cost TEXT)")
	exec(t, desk, "INSERT INTO sessions VALUES ('desk-1', '/desk', 'Desktop', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z')")
	exec(t, desk, "INSERT INTO usage_run_stats VALUES ('run-1', 'desk-1', 'grok-build', 'grok-4.6', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z', 8, 1, 0, 0, NULL)")
	if err := desk.Close(); err != nil {
		t.Fatal(err)
	}
	d := data.Load(model.Dim, 0, 2000000000, true)
	check(t, d, 2)
	keys := map[string]bool{}
	for _, s := range d.Sessions {
		keys[s.Key] = true
	}
	if !keys["dimcode-alpha/cli-1"] || !keys["dimcode-desktop/desk-1"] || len(d.Sessions) != 2 {
		t.Fatalf("keys %+v sessions %+v", keys, d.Sessions)
	}
}

func TestDimDroppingDesktopDoesNotKeepStaleSessions(t *testing.T) {
	h := env(t)
	cli := db(t, h, ".dimcode-alpha/rust/dimcode.sqlite")
	exec(t, cli, "CREATE TABLE agent_sessions (session_id TEXT PRIMARY KEY, config TEXT, created_at_ms INTEGER, origin TEXT)")
	exec(t, cli, "CREATE TABLE session_metadata (session_id TEXT PRIMARY KEY, revision INTEGER, title TEXT, title_source TEXT)")
	exec(t, cli, "CREATE TABLE session_catalog (session_id TEXT PRIMARY KEY, updated_at_ms INTEGER, preview TEXT, cwd TEXT)")
	exec(t, cli, "CREATE TABLE timeline_events (session_id TEXT, branch_id TEXT, sequence INTEGER, last_sequence INTEGER, kind TEXT, body TEXT, event_id TEXT)")
	exec(t, cli, "INSERT INTO agent_sessions VALUES ('cli-1', '{}', 1700000000000, 'client')")
	exec(t, cli, "INSERT INTO session_metadata VALUES ('cli-1', 1, 'CLI', 'auto')")
	exec(t, cli, "INSERT INTO session_catalog VALUES ('cli-1', 1700000100000, 'hi', '/cli')")
	usage := `{"encoding":"event","record":{"event":{"id":"u1","sequence":1,"create_at":1700000060000,"type":"model","name":"usage","data":{"request_id":"req-cli","usage":{"promptTokens":10,"completionTokens":2,"totalTokens":12,"cacheReadTokens":0}}}}}`
	exec(t, cli, "INSERT INTO timeline_events VALUES ('cli-1','main',1,1,'model/usage',?, 'u1')", usage)
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}
	desk := db(t, h, ".dimcode/v2/dimcode.sqlite")
	exec(t, desk, "CREATE TABLE sessions (sessionId TEXT, cwd TEXT, title TEXT, createdAt TEXT, updatedAt TEXT)")
	exec(t, desk, "CREATE TABLE usage_run_stats (runId TEXT, sessionId TEXT, providerId TEXT, modelId TEXT, startedAt TEXT, endedAt TEXT, inputTokens REAL, outputTokens REAL, cacheReadTokens REAL, cacheWriteTokens REAL, cost TEXT)")
	exec(t, desk, "INSERT INTO sessions VALUES ('desk-1', '/desk', 'Desktop', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z')")
	exec(t, desk, "INSERT INTO usage_run_stats VALUES ('run-1', 'desk-1', 'grok-build', 'grok-4.6', '2023-11-14T22:13:20Z', '2023-11-14T22:14:00Z', 8, 1, 0, 0, NULL)")
	if err := desk.Close(); err != nil {
		t.Fatal(err)
	}
	d := data.Load(model.Dim, 0, 2000000000, true)
	if len(d.Sessions) != 2 {
		t.Fatalf("setup sessions %+v", d.Sessions)
	}
	deskPath := filepath.Join(h, ".dimcode/v2/dimcode.sqlite")
	for _, p := range []string{deskPath, deskPath + "-wal", deskPath + "-shm"} {
		_ = os.Remove(p)
	}
	d = data.Reload(model.Dim, 0, 2000000000)
	check(t, d, 1)
	if len(d.Sessions) != 1 || d.Sessions[0].Key != "dimcode-alpha/cli-1" {
		t.Fatalf("stale desktop session remained: %+v", d.Sessions)
	}
}

// pbTS encodes a protobuf Timestamp field: {1: seconds, 2: nanos}.
func pbTS(field byte, sec, nanos uint64) []byte {
	ts := binary.AppendUvarint([]byte{8}, sec)
	if nanos > 0 {
		ts = binary.AppendUvarint(append(ts, 16), nanos)
	}
	return append([]byte{field<<3 | 2, byte(len(ts))}, ts...)
}

func TestAntigravityStepTimes(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".gemini/antigravity/conversations/s.db")
	exec(t, conn, "CREATE TABLE trajectory_metadata_blob(id TEXT,data BLOB)")
	exec(t, conn, "CREATE TABLE gen_metadata(idx INTEGER,data BLOB)")
	exec(t, conn, "CREATE TABLE steps(idx INTEGER,step_type INTEGER,step_payload BLOB,metadata BLOB)")
	usage := func(msg byte) []byte {
		u := []byte{16, 4, 24, 7, 58, 1, msg}
		return append([]byte{74, byte(len(u))}, u...)
	}
	step := func(parts ...[]byte) []byte {
		var b []byte
		for _, p := range parts {
			b = append(b, p...)
		}
		return b
	}
	// Message a: starts at 100 s, first content at 101.5 s, ends at 110 s;
	// a later step of the same response ends at 112 s.
	exec(t, conn, "INSERT INTO steps VALUES (1,0,NULL,?)", step(pbTS(1, 100, 0), pbTS(6, 101, 5e8), pbTS(7, 110, 0), usage('a')))
	exec(t, conn, "INSERT INTO steps VALUES (2,0,NULL,?)", step(pbTS(1, 111, 0), pbTS(6, 111, 0), pbTS(7, 112, 0), usage('a')))
	// Message b: first content after the end is not known; its duration is.
	exec(t, conn, "INSERT INTO steps VALUES (3,0,NULL,?)", step(pbTS(1, 120, 0), pbTS(6, 130, 0), pbTS(7, 125, 0), usage('b')))
	// A retried attempt (field 28) gets no times of the step.
	retry := []byte{16, 9, 24, 2, 58, 1, 'c'}
	exec(t, conn, "INSERT INTO steps VALUES (4,0,NULL,?)", step(pbTS(1, 140, 0), pbTS(6, 141, 0), pbTS(7, 150, 0), []byte{226, 1, byte(len(retry) + 2), 18, byte(len(retry))}, retry))
	d := data.Load(model.Antigravity, 0, 200, true)
	check(t, d, 3)
	got := map[int64][2]float64{}
	for _, turn := range d.Turns {
		got[turn.CreatedAt] = [2]float64{turn.TTFTMs, turn.TotalTimeMs}
	}
	want := map[int64][2]float64{100: {1500, 12000}, 120: {0, 5000}, 140: {0, 0}}
	for at, w := range want {
		if g := got[at]; g != w {
			t.Errorf("turn at %d: ttft/total %v, want %v", at, g, w)
		}
	}
}

func TestOpenCodeAndPiTiming(t *testing.T) {
	h := env(t)
	conn := db(t, h, ".local/share/opencode/opencode.db")
	exec(t, conn, "CREATE TABLE session_v2(id TEXT,parent_id TEXT,directory TEXT,title TEXT,agent TEXT,model TEXT,time_created INTEGER,time_updated INTEGER)")
	exec(t, conn, "INSERT INTO session_v2 VALUES ('s',NULL,'/project','v2','build','{}',100000000000,100000090000)")
	exec(t, conn, "CREATE TABLE session_message(session_id TEXT,time_created INTEGER,type TEXT,data TEXT)")
	// 1. Both firstToken and streamed present: TotalTimeMs uses streamed (excludes tool time after streamed).
	exec(t, conn, "INSERT INTO session_message VALUES ('s',100000010000,'assistant',?)",
		`{"model":{"id":"m"},"tokens":{"output":100},"time":{"created":100000010000,"firstToken":100000011200,"streamed":100000013000,"completed":100000025000}}`)
	// 2. firstToken without streamed: falls back to completed.
	exec(t, conn, "INSERT INTO session_message VALUES ('s',100000030000,'assistant',?)",
		`{"model":{"id":"m"},"tokens":{"output":50},"time":{"created":100000030000,"firstToken":100000030800,"completed":100000032800}}`)
	// 3. No firstToken: keeps TotalTimeMs, TTFTMs stays 0.
	exec(t, conn, "INSERT INTO session_message VALUES ('s',100000040000,'assistant',?)",
		`{"model":{"id":"m"},"tokens":{"output":50},"time":{"created":100000040000,"completed":100000044000}}`)
	// 4. Out-of-range firstToken (> streamed): TotalTimeMs kept, TTFTMs ignored.
	exec(t, conn, "INSERT INTO session_message VALUES ('s',100000050000,'assistant',?)",
		`{"model":{"id":"m"},"tokens":{"output":50},"time":{"created":100000050000,"firstToken":100000055000,"streamed":100000052000,"completed":100000056000}}`)
	d := data.Load(model.OpenCode, 0, 200000000, true)
	check(t, d, 4)
	got := map[int64][2]float64{}
	for _, turn := range d.Turns {
		got[turn.CreatedAt] = [2]float64{turn.TTFTMs, turn.TotalTimeMs}
	}
	want := map[int64][2]float64{
		100000010: {1200, 3000},
		100000030: {800, 2800},
		100000040: {0, 4000},
		100000050: {0, 2000},
	}
	for at, w := range want {
		if g := got[at]; g != w {
			t.Errorf("opencode turn at %d: ttft/total %v, want %v", at, g, w)
		}
	}

	write(t, h, ".pi/agent/sessions/p/s.jsonl",
		`{"type":"session","id":"s","timestamp":100}`+"\n"+
			`{"type":"message","timestamp":101,"message":{"role":"assistant","provider":"p","model":"m","durationMs":2345,"usage":{"input":10,"output":20}}}`+"\n")
	pd := data.Load(model.Pi, 0, 200, true)
	check(t, pd, 1)
	if pd.Turns[0].TTFTMs != 0 || pd.Turns[0].TotalTimeMs != 2345 {
		t.Errorf("pi turn timing: ttft=%v total=%v, want 0/2345", pd.Turns[0].TTFTMs, pd.Turns[0].TotalTimeMs)
	}
}

func TestClaudeAndCodexTiming(t *testing.T) {
	h := env(t)
	// Claude Code: streaming assistant lines for the same message id measure from
	// the preceding user message to the final assistant line.
	write(t, h, ".claude/projects/p/s.jsonl", strings.Join([]string{
		`{"type":"user","timestamp":"2026-11-23T03:00:00.000Z","message":{"role":"user","content":"hi"}}`,
		`{"type":"assistant","timestamp":"2026-11-23T03:00:02.500Z","message":{"id":"m1","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":500}}}`,
		`{"type":"assistant","timestamp":"2026-11-23T03:00:12.500Z","message":{"id":"m1","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":1500}}}`,
		`{"type":"user","timestamp":"2026-11-23T03:00:15.000Z","message":{"role":"user","content":"next"}}`,
		`{"type":"assistant","timestamp":"2026-11-23T03:00:18.200Z","message":{"id":"m2","model":"claude-sonnet-4","usage":{"input_tokens":20,"output_tokens":300}}}`,
	}, "\n")+"\n")
	cd := data.Load(model.Claude, 0, 1800000000, true)
	check(t, cd, 2)
	if cd.Turns[0].TTFTMs != 0 || cd.Turns[0].TotalTimeMs != 12500 {
		t.Errorf("claude m1 timing: ttft=%v total=%v, want 0/12500", cd.Turns[0].TTFTMs, cd.Turns[0].TotalTimeMs)
	}
	if cd.Turns[1].TTFTMs != 0 || cd.Turns[1].TotalTimeMs != 3200 {
		t.Errorf("claude m2 timing: ttft=%v total=%v, want 0/3200", cd.Turns[1].TTFTMs, cd.Turns[1].TotalTimeMs)
	}

	// Codex:
	// Turn 1 has a single model call (even with a duplicate token_count event):
	// task_complete fills both TTFTMs and TotalTimeMs.
	// Turn 2 has two model calls: task_complete does NOT overwrite per-call durations,
	// each call keeps its own timestamp-delta TotalTimeMs.
	write(t, h, ".codex/sessions/2026/11/23/rollout.jsonl", strings.Join([]string{
		`{"timestamp":"2026-11-23T03:00:00.000Z","type":"session_meta","payload":{"id":"cx1","cwd":"/p"}}`,
		`{"timestamp":"2026-11-23T03:00:01.000Z","type":"turn_context","payload":{"turn_id":"t1","model":"gpt-5"}}`,
		`{"timestamp":"2026-11-23T03:00:01.000Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"2026-11-23T03:00:08.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":600},"total_token_usage":{"input_tokens":100,"output_tokens":600}}}}`,
		`{"timestamp":"2026-11-23T03:00:08.010Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":600},"total_token_usage":{"input_tokens":100,"output_tokens":600}}}}`,
		`{"timestamp":"2026-11-23T03:00:08.500Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","duration_ms":7200,"time_to_first_token_ms":1200}}`,
		`{"timestamp":"2026-11-23T03:01:00.000Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t2"}}`,
		`{"timestamp":"2026-11-23T03:01:05.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":200,"output_tokens":400},"total_token_usage":{"input_tokens":300,"output_tokens":1000}}}}`,
		`{"timestamp":"2026-11-23T03:01:10.000Z","type":"response_item","payload":{"type":"function_call_output"}}`,
		`{"timestamp":"2026-11-23T03:01:22.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":250,"output_tokens":1200},"total_token_usage":{"input_tokens":550,"output_tokens":2200}}}}`,
		`{"timestamp":"2026-11-23T03:01:22.500Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t2","duration_ms":22500,"time_to_first_token_ms":1500}}`,
	}, "\n")+"\n")
	xd := data.Load(model.Codex, 0, 1800000000, true)
	check(t, xd, 3)
	if xd.Turns[0].TTFTMs != 1200 || xd.Turns[0].TotalTimeMs != 7200 {
		t.Errorf("codex single-call turn: ttft=%v total=%v, want 1200/7200", xd.Turns[0].TTFTMs, xd.Turns[0].TotalTimeMs)
	}
	if xd.Turns[1].TTFTMs != 0 || xd.Turns[1].TotalTimeMs != 5000 {
		t.Errorf("codex multi-call turn[1]: ttft=%v total=%v, want 0/5000", xd.Turns[1].TTFTMs, xd.Turns[1].TotalTimeMs)
	}
	if xd.Turns[2].TTFTMs != 0 || xd.Turns[2].TotalTimeMs != 12000 {
		t.Errorf("codex multi-call turn[2]: ttft=%v total=%v, want 0/12000", xd.Turns[2].TTFTMs, xd.Turns[2].TotalTimeMs)
	}
}

func TestDeepSeekHarnessJSONLGenerationAndUsage(t *testing.T) {
	h := env(t)
	base := ".dsh/sessions/--project--/abc/"
	write(t, h, base+"session.v3.jsonl", `{"type":"session","version":3,"id":"old","createdAt":1700000000000,"cwd":"/bad","isSeeded":false,"delegationDepth":0}
{"type":"assistant/message","time":1700000000100,"data":{"turn":1,"step":1,"message":{"id":"old","source":{"provider":"deepseek-official","model":"deepseek-v4-flash"}},"usage":{"inputTokens":999,"outputTokens":999}}}
`)
	write(t, h, base+"session.v4.jsonl", `{"type":"session","version":4,"id":"s","createdAt":1700000000000,"cwd":"/project","isSeeded":false,"delegationDepth":0}
{"type":"request/header","time":1700000000001,"data":{"header":{"config":{"provider":"deepseek-official","model":"deepseek-v4-flash"}},"reason":"initial"}}
{"type":"turn/start","time":1700000000010,"data":{"turn":1}}
{"type":"user/message","time":1700000000011,"data":{"role":"user","id":"u1","content":[{"type":"text","text":"hello harness"}]}}
{"type":"step/start","time":1700000000020,"data":{"turn":1,"step":1}}
{"type":"assistant/message","time":1700000000120,"data":{"turn":1,"step":1,"message":{"id":"m1","role":"assistant","source":{"provider":"deepseek-official","model":"deepseek-v4-flash"}},"usage":{"inputTokens":100,"outputTokens":20,"cacheReadTokens":30,"cacheWriteTokens":5},"stream":[{"type":"chunk","time":1700000000070,"chunk":{"type":"usage","usage":{"inputTokens":100,"outputTokens":20,"cacheReadTokens":30,"cacheWriteTokens":5}}}]}}
{"type":"session/title","time":1700000000121,"data":{"title":"Harness title"}}
`)
	d := data.Load(model.DeepSeek, 0, 1800000000, true)
	check(t, d, 1)
	r := d.Turns[0]
	if r.InputTokens != 100 || r.OutputTokens != 20 || r.CacheReadTokens != 30 || r.CacheCreationTokens != 5 || r.Model != "deepseek-official/deepseek-v4-flash" || r.DedupKey != "m1" {
		t.Fatalf("wrong deepseek turn %+v", r)
	}
	if r.TTFTMs != 50 || r.TotalTimeMs != 50 {
		t.Fatalf("wrong deepseek timing %+v", r)
	}
	if len(d.Sessions) != 1 || d.Sessions[0].ID != "s" || d.Sessions[0].Title != "Harness title" || d.Sessions[0].WorkingDirectory != "/project" || d.Sessions[0].InputTokens != 100 {
		t.Fatalf("wrong deepseek session %+v", d.Sessions)
	}
}

func TestDeepSeekHarnessZstdConcatenatedFrames(t *testing.T) {
	h := env(t)
	header := []byte(`{"type":"session","version":4,"id":"z","createdAt":1700000000000,"cwd":"/project","isSeeded":false,"delegationDepth":0}
`)
	events := []byte(`{"type":"request/context","time":1700000000001,"data":{"provider":"deepseek-official","model":"deepseek-v4-flash"}}
{"type":"step/start","time":1700000000010,"data":{"turn":1,"step":1}}
{"type":"assistant/attempt","time":1700000000100,"data":{"turn":1,"step":1,"stream":[{"type":"chunk","time":1700000000090,"chunk":{"type":"usage","usage":{"inputTokens":7,"outputTokens":3,"cacheReadTokens":2,"cacheWriteTokens":1}}}]}}
`)
	var compressed []byte
	for _, part := range [][]byte{header, events} {
		var buf strings.Builder
		w, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(part); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		compressed = append(compressed, buf.String()...)
	}
	path := filepath.Join(h, ".dsh/sessions/--project--/z/session.v4.jsonl.zstd")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, compressed, 0600); err != nil {
		t.Fatal(err)
	}
	d := data.Load(model.DeepSeek, 0, 1800000000, true)
	check(t, d, 1)
	r := d.Turns[0]
	if r.InputTokens != 7 || r.OutputTokens != 3 || r.CacheReadTokens != 2 || r.CacheCreationTokens != 1 || r.Model != "deepseek-official/deepseek-v4-flash" {
		t.Fatalf("wrong compressed deepseek turn %+v", r)
	}
}
