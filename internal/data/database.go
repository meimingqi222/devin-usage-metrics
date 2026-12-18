package data

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/model"
	"github.com/meimingqi222/devin-usage-metrics/internal/sqlite"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

func query(ctx context.Context, d *model.Data, a model.Agent, db *sqlite.DB, label, sql string, args ...any) []obj {
	done := queryDiagnostic(ctx, db, label)
	r, e := db.Query(ctx, sql, args...)
	var bytes int64
	consumer := time.Now()
	defer func() { done(len(r.Values), bytes, time.Since(consumer), e) }()
	if e != nil {
		fail(d, a, e)
		return nil
	}
	var out []obj
	for _, row := range r.Values {
		bytes += materializedBytes(row)
		v := obj{}
		for i, k := range r.Columns {
			v[k] = row[i]
		}
		out = append(out, v)
	}
	return out
}

// each streams a query's rows as objects; a query error is recorded like query.
func each(ctx context.Context, d *model.Data, a model.Agent, db *sqlite.DB, label, sql string, fn func(obj), args ...any) {
	done := queryDiagnostic(ctx, db, label)
	var rows int
	var bytes int64
	var consumer time.Duration
	textColumn := "data"
	if a == model.Devin {
		textColumn = "chat_message"
	}
	e := db.EachBorrowedText(ctx, sql, textColumn, func(columns []string, row []any) error {
		started := time.Now()
		rows++
		bytes += materializedBytes(row)
		v := obj{}
		for i, k := range columns {
			v[k] = row[i]
		}
		fn(v)
		consumer += time.Since(started)
		return nil
	}, args...)
	done(rows, bytes, consumer, e)
	if e != nil {
		fail(d, a, e)
	}
}

// Only borrowed TEXT and ordinary strings are JSON inputs. BLOB/numeric values
// keep the old str() behavior rather than silently becoming accepted JSON.
func jsonColumnBytes(v any) []byte {
	if b, ok := v.(sqlite.BorrowedText); ok {
		return b
	}
	return []byte(str(v))
}

type databaseCache struct {
	Signature string
	Data      model.Data
}

var parsedDatabases sync.Map

func databaseSignature(p string) string {
	var b strings.Builder
	for _, suffix := range []string{"", "-wal"} {
		if s, e := os.Stat(p + suffix); e == nil {
			fmt.Fprintf(&b, "%s:%d:%d;", suffix, s.ModTime().UnixNano(), s.Size())
		}
	}
	return b.String()
}
func loadDBs(ctx context.Context, d *model.Data, a model.Agent, refresh bool, previous *model.Data, signatures map[string]string) map[string]string {
	var paths []string
	switch a {
	case model.Devin:
		base := home(".local/share/devin")
		if runtime.GOOS == "windows" {
			base = filepath.Join(os.Getenv("APPDATA"), "devin")
		}
		paths = []string{filepath.Join(base, "cli/sessions.db"), filepath.Join(base, "cli-next/sessions.db")}
	case model.Antigravity:
		paths = files(d, a, []string{home(".gemini/antigravity/conversations"), home(".gemini/antigravity-cli/conversations")}, ".db")
	case model.ZCode:
		paths = []string{home(".zcode/cli/db/db.sqlite"), home("Library/Application Support/zcode/cli/db/db.sqlite")}
	case model.RiverPilot:
		paths = riverPilotPaths()
	case model.Dim:
		paths = []string{home(".dimcode-alpha/rust/dimcode.sqlite"), home(".dimcode/rust/dimcode.sqlite"), home(".dimcode/v2/dimcode.sqlite")}
	default:
		base := os.Getenv("XDG_DATA_HOME")
		if base == "" {
			base = home(".local/share")
		}
		if runtime.GOOS == "windows" {
			base = os.Getenv("APPDATA")
		} else if runtime.GOOS == "darwin" {
			base = home("Library/Application Support")
		}
		paths = []string{filepath.Join(base, string(a), string(a)+".db"), home(".local/share/" + string(a) + "/" + string(a) + ".db")}
	}
	var existing []string
	seen := map[string]bool{}
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		if _, e := os.Stat(p); os.IsNotExist(e) {
			continue
		}
		existing = append(existing, p)
		if a != model.Devin && a != model.Antigravity && a != model.Dim {
			break
		}
	}
	if len(existing) == 0 && a != model.Antigravity {
		fail(d, a, "database not found: "+strings.Join(paths, ", "))
	}
	parts := make([]model.Data, len(existing))
	current := make([]string, len(existing))
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for i, p := range existing {
		wg.Go(func() {
			sourceCtx := sourceContext(ctx, p)
			sourceCtx, finished := syncdiag.Watch(sourceCtx, "database_load")
			queued := time.Now()
			limit <- struct{}{}
			defer func() { <-limit }()
			syncdiag.Log(sourceCtx, "database_queue_result", "elapsed_ms", stageMS(queued))
			signature := databaseSignature(p)
			part := empty(d.TurnsStart, d.TurnsEnd)
			mode := "full"
			started := time.Now()
			defer func() {
				syncdiag.Log(sourceCtx, "database_result", "elapsed_ms", stageMS(started), "mode", mode, "sessions", len(part.Sessions), "turns", len(part.Turns), "source_errors", len(part.Errors), "signature_saved", current[i] != "")
				finished(sourceResultError(part))
			}()
			var cached databaseCache
			if value, ok := parsedDatabases.Load(p); ok {
				cached = value.(databaseCache)
			}
			if previous != nil && a == model.Devin {
				// Split the persisted agent snapshot by source, including hidden-session turns.
				base := empty(previous.TurnsStart, previous.TurnsEnd)
				prefix := filepath.Base(filepath.Dir(p)) + "/"
				for _, s := range previous.Sessions {
					if strings.HasPrefix(s.Key, prefix) {
						base.Sessions = append(base.Sessions, s)
					}
				}
				for _, turn := range previous.Turns {
					if strings.HasPrefix(turn.SessionKey, prefix) {
						base.Turns = append(base.Turns, turn)
					}
				}
				cached = databaseCache{signatures[p], base}
			} else if previous != nil && len(existing) == 1 && a != model.Antigravity && a != model.Dim && a != model.RiverPilot {
				cached = databaseCache{signatures[p], *previous}
			}
			covered := cached.Data.TurnsStart <= d.TurnsStart && cached.Data.TurnsEnd >= min(d.TurnsEnd, time.Now().Unix())
			var dbBytes, walBytes int64
			if s, err := os.Stat(p); err == nil {
				dbBytes = s.Size()
			}
			if s, err := os.Stat(p + "-wal"); err == nil {
				walBytes = s.Size()
			}
			syncdiag.Log(sourceCtx, "database_cache_result", "has_baseline", cached.Signature != "", "range_covered", covered, "signature_match", cached.Signature == signature, "forced_rebuild", refresh && previous == nil, "db_bytes", dbBytes, "wal_bytes", walBytes)
			if (!refresh || previous != nil) && covered && cached.Signature == signature {
				mode = "unchanged"
				part = filter(cached.Data, d.TurnsStart, d.TurnsEnd)
			} else {
				_, opened := syncdiag.Watch(sourceCtx, "database_open")
				db, e := sqlite.Open(ctx, p, sqlite.OpenOptions{ReadOnly: true, BusyTimeout: time.Second, InterleavedReads: a == model.Devin})
				opened(e)
				if e != nil {
					fail(&part, a, fmt.Errorf("%s: %w", p, e))
				} else {
					switch a {
					case model.Devin:
						var baseline *model.Data
						// An expired end still seeds the incremental watermark;
						// manual reloads of changed sources must rebuild instead.
						if !refresh && cached.Data.TurnsStart <= d.TurnsStart {
							baseline = &cached.Data
							if cached.Signature != "" {
								mode = "incremental"
							}
						}
						parseDevin(sourceCtx, &part, db, filepath.Base(filepath.Dir(p)), baseline)
					case model.Antigravity:
						parseAG(sourceCtx, &part, db, strings.TrimSuffix(filepath.Base(p), ".db"), antigravitySource(p))
					case model.Dim:
						parseDim(sourceCtx, &part, db, dimSource(p))
					case model.RiverPilot:
						parseRiverPilot(sourceCtx, &part, db)
					default:
						parseSQLAgent(sourceCtx, &part, a, db)
					}
					db.Close()
				}
			}
			// Never persist a signature for a partial parse or a concurrent write.
			stable := databaseSignature(p) == signature
			if !stable {
				syncdiag.Log(sourceCtx, "database_changed_during_read")
			}
			if len(part.Errors) == 0 && stable {
				current[i] = signature
				parsedDatabases.Store(p, databaseCache{signature, part})
			}
			parts[i] = part
		})
	}
	wg.Wait()
	out := map[string]string{}
	for i, p := range existing {
		part := parts[i]
		d.Sessions = append(d.Sessions, part.Sessions...)
		d.Turns = append(d.Turns, part.Turns...)
		d.Errors = append(d.Errors, part.Errors...)
		if current[i] != "" {
			out[p] = current[i]
		}
		if info, e := os.Stat(p); e == nil {
			d.FileMtimes[p] = info.ModTime().UnixNano()
		}
	}
	return out
}
func parseDevin(ctx context.Context, d *model.Data, db *sqlite.DB, source string, previous *model.Data) {
	a := model.Devin
	rows := query(ctx, d, a, db, "devin_sessions", "SELECT * FROM sessions ORDER BY last_activity_at DESC LIMIT 20001")
	if len(rows) > 20000 {
		fail(d, a, "session limit exceeded (20000)")
		rows = rows[:20000]
	}
	ids := map[string]bool{}
	adaptiveSessions := map[string]bool{}
	for _, r := range rows {
		id := str(r["id"])
		ids[id] = true
		selected := str(r["model"])
		// Hidden sessions still contribute requests and need their billing route.
		if selected == "adaptive" || selected == "devin/adaptive" {
			adaptiveSessions[source+"/"+id] = true
		}
		if num(r["hidden"]) != 0 {
			continue
		}
		s := session(a, id)
		s.Source = source
		s.Key = source + "/" + id
		s.Title = str(r["title"])
		s.WorkingDirectory = str(r["working_directory"])
		s.SelectedModel = selected
		s.AgentMode = str(r["agent_mode"])
		s.CreatedAt = ts(r["created_at"])
		s.LastActivityAt = ts(r["last_activity_at"])
		var meta obj
		if json.Unmarshal([]byte(str(r["metadata"])), &meta) == nil {
			dims, _ := meta["response_dimensions"].([]any)
			for _, dim := range dims {
				val := first(get(dim, "kind", "Metric", "value"), get(dim, "kind", "CumulativeMetric", "value"))
				switch str(get(dim, "uid")) {
				case "model":
					m := str(val)
					s.RealModel = &m
				case "input_tokens":
					s.InputTokens = num(val)
				case "output_tokens":
					s.OutputTokens = num(val)
				case "cached_input_tokens":
					s.CachedTokens = num(val)
				case "agent_messages":
					s.AgentMessages = num(val)
				}
			}
		}
		d.Sessions = append(d.Sessions, *s)
	}
	seen := map[string]bool{}
	latest := map[string]int64{}
	legacy := map[string]bool{}
	watermark := d.TurnsStart
	if previous != nil {
		for _, turn := range previous.Turns {
			id := strings.TrimPrefix(turn.SessionKey, source+"/")
			if !ids[id] || turn.CreatedAt < d.TurnsStart || turn.CreatedAt >= d.TurnsEnd {
				continue
			}
			if turn.DedupKey == "" {
				legacy[id] = true
				continue
			}
			if turn.DedupKey != "" && seen[turn.DedupKey] {
				continue
			}
			if turn.DedupKey != "" {
				seen[turn.DedupKey] = true
			}
			latest[id] = max(latest[id], turn.CreatedAt)
			watermark = max(watermark, turn.CreatedAt)
			d.Turns = append(d.Turns, turn)
		}
	}
	var active []any
	queryStart := d.TurnsEnd
	for _, row := range rows {
		id := str(row["id"])
		floor, cached := latest[id]
		if !cached || legacy[id] {
			floor = d.TurnsStart
		}
		if cached && !legacy[id] && ts(row["last_activity_at"]) < watermark-86400 {
			continue
		}
		active = append(active, id)
		queryStart = min(queryStart, floor)
	}
	syncdiag.Log(ctx, "devin_scan_plan", "sessions", len(rows), "active_sessions", len(active), "cached_turns", len(d.Turns), "batches", (len(active)+499)/500, "query_start", queryStart-86400, "query_end", d.TurnsEnd+7*86400, "incremental", previous != nil)
	// Decoding validates every body in full, which costs about as much as
	// SQLite reading it. Workers decode batches while the query streams on;
	// one collector applies them in row order, so dedup matches a serial scan.
	// Only the collector touches part until the query and collector finish.
	part := model.Data{TurnsStart: d.TurnsStart, TurnsEnd: d.TurnsEnd}
	workers := max(1, min(runtime.GOMAXPROCS(0)-1, 6))
	pending := make(chan *devinBatch, workers)
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		for b := range pending {
			<-b.done
			for _, r := range b.rows {
				applyDevinRow(&part, r, seen, source)
			}
		}
	}()
	batch := &devinBatch{done: make(chan struct{})}
	flush := func() {
		if len(batch.rows) == 0 {
			return
		}
		b := batch
		pending <- b
		go b.decode()
		batch = &devinBatch{done: make(chan struct{})}
	}
	// Chunk the IN list below SQLite's parameter limit. Filter like Rust on
	// "ttft_ms": every node carries a "metrics" key (null without usage), so
	// matching it selected all rows and decoded every message body in Go. On
	// real histories "ttft_ms" occurs exactly on nodes whose metrics is an
	// object; a body that merely mentions it is still rejected below.
	for offset := 0; offset < len(active); offset += 500 {
		chunk := active[offset:min(offset+500, len(active))]
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := append(append([]any{}, chunk...), queryStart-86400, d.TurnsEnd+7*86400)
		sql := "SELECT rowid AS node_id, session_id, created_at, chat_message FROM message_nodes WHERE session_id IN (" + marks + ") AND created_at >= ? AND created_at < ? AND chat_message LIKE '%\"ttft_ms\"%'"
		// Stream: each chat_message carries the whole message and tool output,
		// so materializing the result set peaked at gigabytes.
		each(ctx, d, a, db, "devin_messages", sql, func(r obj) {
			id := str(r["session_id"])
			if !ids[id] {
				return
			}
			body := bytes.Clone(jsonColumnBytes(r["chat_message"]))
			batch.rows = append(batch.rows, devinRow{session: id, nodeID: r["node_id"], createdAt: r["created_at"], body: body})
			batch.bytes += len(body)
			if batch.bytes >= 2<<20 || len(batch.rows) >= 256 {
				flush()
			}
		}, args...)
	}
	flush()
	close(pending)
	<-collected
	d.Turns = append(d.Turns, part.Turns...)
	d.Errors = append(d.Errors, part.Errors...)
	for i := range d.Turns {
		turn := &d.Turns[i]
		if turn.Agent == model.Devin && adaptiveSessions[turn.SessionKey] && turn.Model != "compactor" {
			turn.BillingModel = "adaptive"
		}
	}
}

type devinRow struct {
	session           string
	nodeID, createdAt any
	body              []byte
	message           obj
	err               error
}

type devinBatch struct {
	rows  []devinRow
	bytes int
	done  chan struct{}
}

func (b *devinBatch) decode() {
	for i := range b.rows {
		r := &b.rows[i]
		r.message, r.err = decodeProjectedJSON(r.body, devinMessageProjection)
		r.body = nil
	}
	close(b.done)
}

func applyDevinRow(d *model.Data, r devinRow, seen map[string]bool, source string) {
	a, id := model.Devin, r.session
	v, e := r.message, r.err
	if e != nil {
		fail(d, a, e)
		return
	}
	m := v["metadata"]
	u := get(m, "metrics")
	if u == nil {
		return
	}
	at := ts(first(get(m, "started_generation_at"), get(m, "created_at")))
	if at <= 0 {
		at = ts(r.createdAt)
	}
	key := str(first(v["message_id"], get(m, "request_id")))
	if key == "" {
		key = fmt.Sprint("row:", r.nodeID)
	}
	if key != "" {
		key = id + "\x00" + key
		if seen[key] {
			return
		}
		seen[key] = true
	}
	if at < d.TurnsStart || at >= d.TurnsEnd {
		return
	}
	d.Turns = append(d.Turns, model.Turn{Agent: a, SessionKey: source + "/" + id, CreatedAt: at, Model: str(get(m, "generation_model")), InputTokens: num(get(u, "input_tokens")), OutputTokens: num(get(u, "output_tokens")), CacheReadTokens: num(get(u, "cache_read_tokens")), CacheCreationTokens: num(get(u, "cache_creation_tokens")), TTFTMs: max(0, num(get(u, "ttft_ms"))), TotalTimeMs: num(get(u, "total_time_ms")), DedupKey: key})
}
func parseSQLAgent(ctx context.Context, d *model.Data, a model.Agent, db *sqlite.DB) {
	sessionSQL := []string{"SELECT * FROM session"}
	messageSQL := []string{"SELECT * FROM message ORDER BY time_created, rowid"}
	if a == model.OpenCode {
		tables := map[string]bool{}
		for _, r := range query(ctx, d, a, db, "schema", "SELECT name FROM sqlite_master WHERE type='table' AND name IN ('session','message','session_v2','session_message')") {
			tables[str(r["name"])] = true
		}
		if tables["session_v2"] && tables["session_message"] {
			sessionSQL[0] = "SELECT * FROM session_v2"
			messageSQL[0] = "SELECT * FROM session_message ORDER BY time_created, rowid"
			if tables["session"] && tables["message"] {
				// Use one SQLite snapshot for both schemas while a migration
				// may be moving live rows. Select orphan IDs through covering
				// indexes before fetching their full legacy rows.
				if _, err := db.Execute(ctx, "BEGIN"); err != nil {
					fail(d, a, err)
					return
				}
				defer db.Execute(context.WithoutCancel(ctx), "ROLLBACK")
				sessionSQL = append(sessionSQL, "SELECT * FROM session WHERE id IN (SELECT old.id FROM session AS old WHERE NOT EXISTS (SELECT 1 FROM session_v2 AS new WHERE new.id=old.id))")
				messageSQL = append(messageSQL, "SELECT * FROM message WHERE id IN (SELECT old.id FROM message AS old WHERE NOT EXISTS (SELECT 1 FROM session_message AS new WHERE new.id=old.id)) ORDER BY time_created, rowid")
			}
		}
	}
	if a == model.ZCode {
		messageSQL[0] = "SELECT * FROM model_usage WHERE status='completed' OR input_tokens>0 OR output_tokens>0"
	}
	sessions := map[string]*model.Session{}
	parents := map[string]string{}
	readSession := func(r obj) {
		id := str(r["id"])
		s := session(a, id)
		s.Title = str(r["title"])
		s.WorkingDirectory = str(r["directory"])
		s.CreatedAt = ts(r["time_created"])
		s.LastActivityAt = ts(r["time_updated"])
		s.AgentMode = str(first(r["agent"], r["task_type"]))
		var m obj
		if json.Unmarshal([]byte(str(r["model"])), &m) == nil {
			s.SelectedModel = modelName(str(m["providerID"]), str(m["id"]))
		}
		sessions[id] = s
		if p := str(r["parent_id"]); p != "" {
			parents[id] = p
		}
	}
	for _, sql := range sessionSQL {
		for _, row := range query(ctx, d, a, db, "sessions", sql) {
			readSession(row)
		}
	}
	root := func(id string) string {
		seen := map[string]bool{}
		for parents[id] != "" && !seen[id] {
			seen[id] = true
			id = parents[id]
		}
		return id
	}
	readMessage := func(r obj) {
		id := root(str(r["session_id"]))
		s := sessions[id]
		if s == nil {
			s = session(a, id)
			sessions[id] = s
		}
		t := model.Turn{Agent: a, SessionKey: s.Key}
		if a == model.ZCode {
			t.CreatedAt = ts(r["started_at"])
			t.Model = str(r["model_id"])
			t.CacheReadTokens = num(r["cache_read_input_tokens"])
			t.InputTokens = max(0, num(r["input_tokens"])-t.CacheReadTokens)
			t.OutputTokens = num(r["output_tokens"])
			t.CacheCreationTokens = num(r["cache_creation_input_tokens"])
			t.TTFTMs = num(r["time_to_first_token_ms"])
			t.TotalTimeMs = max(0, num(r["completed_at"])-num(r["started_at"]))
		} else {
			v, e := decodeProjectedJSON(jsonColumnBytes(r["data"]), sqlMessageProjection)
			if e != nil {
				fail(d, a, e)
				return
			}
			if str(v["role"]) != "assistant" && str(r["type"]) != "assistant" {
				return
			}
			t.CreatedAt = ts(r["time_created"])
			t.Model = modelName(str(first(get(v, "model", "providerID"), v["providerID"])), str(first(get(v, "model", "id"), v["modelID"])))
			t.InputTokens = max(0, num(get(v, "tokens", "input")))
			t.OutputTokens = max(0, num(get(v, "tokens", "output"))) + max(0, num(get(v, "tokens", "reasoning")))
			t.CacheReadTokens = max(0, num(get(v, "tokens", "cache", "read")))
			t.CacheCreationTokens = max(0, num(get(v, "tokens", "cache", "write")))
			if c := num(v["cost"]); c > 0 {
				t.RecordedCost = &c
			}
			start := num(first(get(v, "time", "created"), r["time_created"]))
			end := num(first(get(v, "time", "streamed"), get(v, "time", "completed")))
			if start > 0 && end >= start {
				t.TotalTimeMs = end - start
				if ft := num(get(v, "time", "firstToken")); ft >= start && ft <= end {
					t.TTFTMs = ft - start
				}
			}
			if s.AgentMode == "" {
				s.AgentMode = str(v["mode"])
			}
		}
		if s.SelectedModel == "" {
			s.SelectedModel = t.Model
		}
		recordTurn(d, s, t)
	}
	// Stream: message rows carry full message bodies.
	for _, sql := range messageSQL {
		each(ctx, d, a, db, "messages_or_usage", sql, readMessage)
	}
	for id, s := range sessions {
		if parents[id] == "" {
			if s.Title == "" {
				s.Title = id
			}
			d.Sessions = append(d.Sessions, *s)
		}
	}
}

// Protobuf fields are decoded directly: Antigravity uses private field numbers.
type field struct {
	n uint64
	b []byte
	v uint64
}

func protoField(b []byte, want uint64) (found field) {
	protoWalk(b, func(f field) bool {
		if f.n == want {
			found = f
			return false
		}
		return true
	})
	return found
}

// protoWalk calls fn with each top-level field until fn returns false or the
// message ends or is malformed.
func protoWalk(b []byte, fn func(field) bool) {
	for len(b) > 0 {
		k, n := binary.Uvarint(b)
		if n <= 0 {
			return
		}
		b = b[n:]
		f := field{n: k >> 3}
		switch k & 7 {
		case 0:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return
			}
			f.v = v
			b = b[n:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) {
				return
			}
			f.b = b[n : n+int(l)]
			b = b[n+int(l):]
		case 1:
			if len(b) < 8 {
				return
			}
			b = b[8:]
		case 5:
			if len(b) < 4 {
				return
			}
			b = b[4:]
		default:
			return
		}
		if !fn(f) {
			return
		}
	}
}
func pb(b []byte, path ...uint64) field {
	for i, n := range path {
		found := protoField(b, n)
		if i == len(path)-1 {
			return found
		}
		b = found.b
	}
	return field{}
}

// pbTime reads a protobuf Timestamp {1: seconds, 2: nanos} as seconds; 0
// when absent.
func pbTime(b []byte) float64 {
	if b == nil {
		return 0
	}
	return float64(pb(b, 1).v) + float64(pb(b, 2).v)/1e9
}
func blob(v any) []byte {
	if b, ok := v.(sqlite.BorrowedText); ok {
		return b
	}
	if b, ok := v.([]byte); ok {
		return b
	}
	return []byte(str(v))
}

// antigravitySource names the client that wrote a conversation database. The
// desktop app and the CLI share the same schema but keep separate stores.
func antigravitySource(p string) string {
	cli := filepath.Clean(home(".gemini/antigravity-cli/conversations")) + string(filepath.Separator)
	if strings.HasPrefix(filepath.Clean(p), cli) {
		return "cli"
	}
	return "app"
}

// Keep ambiguous keys empty. In particular, one enum can cover several rollout
// labels within a conversation.
func addAGModel[K comparable](models map[K]string, key K, name string) {
	if prior, ok := models[key]; ok && prior != name {
		name = ""
	}
	models[key] = name
}

func parseAG(ctx context.Context, d *model.Data, db *sqlite.DB, id, source string) {
	a := model.Antigravity
	s := session(a, id)
	s.Source = source
	if source == "cli" {
		// Keep the app's existing keys stable; namespace CLI sessions so a
		// shared conversation UUID can never merge the two stores.
		s.Key = "antigravity-cli/" + id
	}
	for _, r := range query(ctx, d, a, db, "trajectory_metadata", "SELECT data FROM trajectory_metadata_blob WHERE id='main'") {
		b := blob(r["data"])
		s.WorkingDirectory = strings.TrimPrefix(string(pb(b, 1, 1).b), "file://")
		if s.WorkingDirectory == "" {
			s.WorkingDirectory = strings.TrimPrefix(string(pb(b, 7).b), "file://")
		}
		observe(s, int64(pb(b, 2, 1).v))
	}
	each(ctx, d, a, db, "title_steps", "SELECT step_payload FROM steps WHERE step_type=14 ORDER BY idx LIMIT 5", func(r obj) {
		b := blob(r["step_payload"])
		for _, path := range [][]uint64{{26, 3, 1}, {26, 2, 1}, {19, 3, 1}, {19, 2, 1}} {
			if txt := string(pb(b, path...).b); txt != "" && s.Title == "" {
				s.Title = compact(txt)
			}
		}
	})
	byMessageModel := map[string]string{}
	byResponseModel := map[string]string{}
	byEnumModel := map[uint64]string{}
	each(ctx, d, a, db, "generation_metadata", "SELECT data FROM gen_metadata ORDER BY idx", func(r obj) {
		gen := pb(blob(r["data"]), 1).b
		name := string(pb(gen, 19).b)
		if name == "" {
			return
		}
		s.SelectedModel = name
		usage := pb(gen, 4).b
		if id := string(pb(usage, 7).b); id != "" {
			addAGModel(byMessageModel, id, name)
		}
		if id := string(pb(usage, 11).b); id != "" {
			addAGModel(byResponseModel, id, name)
		}
		if enum := pb(gen, 3).v; enum != 0 {
			addAGModel(byEnumModel, enum, name)
		}
	})
	var full, fallback []model.Turn
	// starts[i] is the start, in seconds, of the first step of full[i].
	var starts []float64
	// A response can be recorded on more than one step; keep it once.
	byMessage := map[string]int{}
	each(ctx, d, a, db, "step_usage", "SELECT metadata FROM steps ORDER BY idx", func(r obj) {
		b := blob(r["metadata"])
		at := int64(pb(b, 1, 1).v)
		observe(s, at)
		// Step timestamps: 1 its start, 6 its first content, 7 its model's
		// end. A first content outside start..end is not known.
		start, firstAt, end := pbTime(pb(b, 1).b), pbTime(pb(b, 6).b), pbTime(pb(b, 7).b)
		times := func(t *model.Turn, from float64) {
			if from <= 0 || end < from {
				return
			}
			t.TotalTimeMs = max(t.TotalTimeMs, (end-from)*1000)
			if t.TTFTMs == 0 && firstAt >= from && firstAt <= end {
				t.TTFTMs = (firstAt - from) * 1000
			}
		}
		// Field 9 is the step's usage and each field 28 a retried attempt,
		// whose usage is its field 2: {1: numeric model enum, 2: input, 3: output
		// including thinking, 4: cache write, 5: cache read, 7: message ID,
		// 9: thinking, 10: visible output, 11: response ID}.
		var usages [][]byte
		// own[i]: usages[i] is the step's own call (field 9), whose times
		// the step records; a retried attempt's are not known.
		var own []bool
		protoWalk(b, func(f field) bool {
			if f.n == 9 && f.b != nil {
				usages = append(usages, f.b)
				own = append(own, true)
			} else if f.n == 28 && f.b != nil {
				if u := pb(f.b, 2).b; u != nil {
					usages = append(usages, u)
					own = append(own, false)
				}
			}
			return true
		})
		for ui, u := range usages {
			t := model.Turn{Agent: a, SessionKey: s.Key, CreatedAt: at}
			t.InputTokens = float64(pb(u, 2).v)
			t.OutputTokens = float64(max(pb(u, 3).v, pb(u, 9).v+pb(u, 10).v))
			t.CacheCreationTokens = float64(pb(u, 4).v)
			t.CacheReadTokens = float64(pb(u, 5).v)
			msg := string(pb(u, 7).b)
			response := string(pb(u, 11).b)
			t.Model = byMessageModel[msg]
			if t.Model == "" {
				t.Model = byResponseModel[response]
			}
			if enum := pb(u, 1).v; t.Model == "" && enum != 0 && len(byEnumModel) != 0 {
				t.Model = byEnumModel[enum]
				if t.Model == "" {
					t.Model = "unknown"
				}
			}
			if msg == "" {
				msg = response
			}
			timed := own[ui]
			if i, ok := byMessage[msg]; ok {
				f := &full[i]
				f.InputTokens = max(f.InputTokens, t.InputTokens)
				f.OutputTokens = max(f.OutputTokens, t.OutputTokens)
				f.CacheCreationTokens = max(f.CacheCreationTokens, t.CacheCreationTokens)
				f.CacheReadTokens = max(f.CacheReadTokens, t.CacheReadTokens)
				if timed {
					// A response's later step keeps its first step's start.
					if starts[i] == 0 {
						starts[i] = start
					}
					times(f, starts[i])
				}
				if f.Model == "" || (f.Model == "unknown" && t.Model != "") {
					f.Model = t.Model
				}
				continue
			}
			if msg != "" {
				byMessage[msg] = len(full)
			}
			if timed {
				times(&t, start)
				starts = append(starts, start)
			} else {
				starts = append(starts, 0)
			}
			full = append(full, t)
		}
		if len(usages) > 0 {
			return
		}
		t := model.Turn{Agent: a, SessionKey: s.Key, CreatedAt: at}
		if p := pb(b, 11); p.n != 0 {
			t.InputTokens = float64(p.v)
			fallback = append(fallback, t)
		}
	})
	if len(full) == 0 {
		full = fallback
	}
	for _, t := range full {
		if t.Model == "" {
			t.Model = s.SelectedModel
		}
		recordTurn(d, s, t)
	}
	if s.Title == "" {
		s.Title = id
	}
	if s.AgentMessages > 0 {
		d.Sessions = append(d.Sessions, *s)
	}
}

func dimSource(p string) string {
	p = filepath.ToSlash(p)
	switch {
	case strings.Contains(p, "dimcode-alpha"):
		return "dimcode-alpha"
	case strings.Contains(p, "/v2/"):
		return "dimcode-desktop"
	default:
		return "dimcode"
	}
}

func dimOpen(sessions map[string]*model.Session, source, id string) *model.Session {
	if s := sessions[id]; s != nil {
		return s
	}
	s := session(model.Dim, id)
	s.Source = source
	s.Key = source + "/" + id
	sessions[id] = s
	return s
}

func dimCost(v any, quality any) *float64 {
	if v == nil || str(quality) == "missing_price" {
		return nil
	}
	n := num(v)
	return &n
}

func dimRecord(d *model.Data, s *model.Session, t model.Turn) {
	if t.CreatedAt < d.TurnsStart || t.CreatedAt >= d.TurnsEnd {
		return
	}
	if t.Model == "" || t.Model == "unknown" {
		if s.SelectedModel != "" {
			t.Model = s.SelectedModel
		} else {
			t.Model = "unknown"
		}
	}
	if s.SelectedModel == "" {
		s.SelectedModel = t.Model
	}
	recordTurn(d, s, t)
}

func dimKeep(d *model.Data, sessions map[string]*model.Session) {
	for _, s := range sessions {
		if s.AgentMessages == 0 {
			continue
		}
		if s.Title == "" {
			s.Title = s.ID
		}
		d.Sessions = append(d.Sessions, *s)
	}
}

func parseDim(ctx context.Context, d *model.Data, db *sqlite.DB, source string) {
	names := map[string]bool{}
	for _, r := range query(ctx, d, model.Dim, db, "dim_schema", "SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('timeline_events', 'usage_run_stats', 'usage_ledger')") {
		names[str(r["name"])] = true
	}
	switch {
	case names["timeline_events"]:
		parseDimCLI(ctx, d, db, source)
	case names["usage_run_stats"] || names["usage_ledger"]:
		parseDimDesktop(ctx, d, db, source, names)
	default:
		fail(d, model.Dim, "unrecognized DimAgent database")
	}
}

func parseDimCLI(ctx context.Context, d *model.Data, db *sqlite.DB, source string) {
	a := model.Dim
	sessions := map[string]*model.Session{}
	for _, r := range query(ctx, d, a, db, "dim_sessions", "SELECT s.session_id, s.created_at_ms, m.title, c.cwd, c.updated_at_ms, json_extract(s.config, '$.model.providerId') AS provider_id, json_extract(s.config, '$.model.modelId') AS model_id FROM agent_sessions s LEFT JOIN session_metadata m ON m.session_id = s.session_id LEFT JOIN session_catalog c ON c.session_id = s.session_id") {
		id := str(r["session_id"])
		if id == "" {
			continue
		}
		s := dimOpen(sessions, source, id)
		s.Title = str(r["title"])
		s.WorkingDirectory = str(r["cwd"])
		s.CreatedAt = ts(r["created_at_ms"])
		s.LastActivityAt = ts(r["updated_at_ms"])
		if s.LastActivityAt == 0 {
			s.LastActivityAt = s.CreatedAt
		}
		s.SelectedModel = modelName(str(r["provider_id"]), str(r["model_id"]))
	}
	models := map[string]string{}
	for _, r := range query(ctx, d, a, db, "dim_model_calls", "SELECT json_extract(body, '$.record.event.data.request_id') AS request_id, json_extract(body, '$.record.event.data.request.providerId') AS provider_id, json_extract(body, '$.record.event.data.request.modelId') AS model_id FROM timeline_events WHERE branch_id = 'main' AND kind = 'model/call'") {
		id := str(r["request_id"])
		if id == "" {
			continue
		}
		models[id] = modelName(str(r["provider_id"]), str(r["model_id"]))
	}
	seen := map[string]bool{}
	for _, r := range query(ctx, d, a, db, "dim_model_usage", "SELECT session_id, json_extract(body, '$.record.event.id') AS event_id, json_extract(body, '$.record.event.create_at') AS create_at, json_extract(body, '$.record.event.data.request_id') AS request_id, json_extract(body, '$.record.event.data.usage.promptTokens') AS prompt_tokens, json_extract(body, '$.record.event.data.usage.completionTokens') AS completion_tokens, json_extract(body, '$.record.event.data.usage.cacheReadTokens') AS cache_read_tokens FROM timeline_events WHERE branch_id = 'main' AND kind = 'model/usage'") {
		req := str(r["request_id"])
		key := req
		if key == "" {
			key = str(r["event_id"])
		}
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		cache := num(r["cache_read_tokens"])
		s := dimOpen(sessions, source, str(r["session_id"]))
		dimRecord(d, s, model.Turn{Agent: a, SessionKey: s.Key, CreatedAt: ts(r["create_at"]), Model: models[req], InputTokens: max(0, num(r["prompt_tokens"])-cache), OutputTokens: num(r["completion_tokens"]), CacheReadTokens: cache, DedupKey: key})
	}
	dimKeep(d, sessions)
}

func parseDimDesktop(ctx context.Context, d *model.Data, db *sqlite.DB, source string, tables map[string]bool) {
	a := model.Dim
	sessions := map[string]*model.Session{}
	for _, r := range query(ctx, d, a, db, "dim_desktop_sessions", "SELECT sessionId, cwd, title, createdAt, updatedAt FROM sessions") {
		id := str(r["sessionId"])
		if id == "" {
			continue
		}
		s := dimOpen(sessions, source, id)
		s.Title = str(r["title"])
		s.WorkingDirectory = str(r["cwd"])
		s.CreatedAt = ts(r["createdAt"])
		s.LastActivityAt = ts(r["updatedAt"])
		if s.LastActivityAt == 0 {
			s.LastActivityAt = s.CreatedAt
		}
	}
	seen := map[string]bool{}
	addRow := func(sid, provider, modelID string, at int64, prompt, out, cache, write float64, cost *float64, key string) {
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		s := dimOpen(sessions, source, sid)
		dimRecord(d, s, model.Turn{Agent: a, SessionKey: s.Key, CreatedAt: at, Model: modelName(provider, modelID), InputTokens: max(0, prompt-cache), OutputTokens: out, CacheReadTokens: cache, CacheCreationTokens: write, RecordedCost: cost, DedupKey: key})
	}
	if tables["usage_run_stats"] {
		for _, r := range query(ctx, d, a, db, "dim_desktop_run_stats", "SELECT runId, sessionId, providerId, modelId, startedAt, endedAt, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, json_extract(cost, '$.totalCostUsd') AS total_cost, json_extract(cost, '$.quality') AS cost_quality FROM usage_run_stats") {
			addRow(str(r["sessionId"]), str(r["providerId"]), str(r["modelId"]), ts(first(r["endedAt"], r["startedAt"])), num(r["inputTokens"]), num(r["outputTokens"]), num(r["cacheReadTokens"]), num(r["cacheWriteTokens"]), dimCost(r["total_cost"], r["cost_quality"]), str(r["runId"]))
		}
	}
	if len(seen) == 0 && tables["usage_ledger"] {
		for _, r := range query(ctx, d, a, db, "dim_desktop_ledger", "SELECT ledgerId, sessionId, runId, providerId, modelId, createdAt, json_extract(usage, '$.promptTokens') AS prompt_tokens, json_extract(usage, '$.completionTokens') AS completion_tokens, json_extract(usage, '$.cacheReadTokens') AS cache_read_tokens, json_extract(cost, '$.totalCostUsd') AS total_cost, json_extract(cost, '$.quality') AS cost_quality FROM usage_ledger WHERE ledgerId NOT LIKE 'plugin_%' OR coalesce(runId, '') NOT IN (SELECT runId FROM usage_ledger WHERE ledgerId NOT LIKE 'plugin_%' AND ifnull(runId, '') != '')") {
			key := str(r["runId"])
			if key == "" {
				key = str(r["ledgerId"])
			}
			addRow(str(r["sessionId"]), str(r["providerId"]), str(r["modelId"]), ts(r["createdAt"]), num(r["prompt_tokens"]), num(r["completion_tokens"]), num(r["cache_read_tokens"]), 0, dimCost(r["total_cost"], r["cost_quality"]), key)
		}
	}
	dimKeep(d, sessions)
}
