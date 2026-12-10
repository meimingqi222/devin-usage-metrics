package data

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"github.com/meimingqi222/devin-usage-metrics/internal/model"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

type obj = map[string]any

func get(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}
func str(v any) string { s, _ := v.(string); return s }
func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case string:
		n, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return n
	}
	return 0
}
func ts(v any) int64 {
	if s, ok := v.(string); ok {
		t, e := time.Parse(time.RFC3339Nano, s)
		if e == nil {
			return t.Unix()
		}
	}
	n := int64(num(v))
	if n > 10000000000 {
		n /= 1000
	}
	return n
}

const maxTurnDurationMs = 2 * 3600 * 1000

func tsMs(v any) int64 {
	if s, ok := v.(string); ok {
		t, e := time.Parse(time.RFC3339Nano, s)
		if e == nil {
			return t.UnixMilli()
		}
	}
	n := int64(num(v))
	if n <= 0 {
		return 0
	}
	if n > 10000000000 {
		return n
	}
	return n * 1000
}
func first(v ...any) any {
	for _, x := range v {
		if x != nil {
			return x
		}
	}
	return nil
}
func text(v any) string {
	if s, ok := v.(string); ok {
		return compact(s)
	}
	a, _ := v.([]any)
	for _, x := range a {
		if s := str(get(x, "text")); strings.TrimSpace(s) != "" {
			return compact(s)
		}
	}
	return ""
}
func compact(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > 100 {
		return string(r[:100])
	}
	return s
}
func prefix(a model.Agent) string { return strings.ReplaceAll(strings.ToLower(a.Label()), " ", "-") }
func session(a model.Agent, id string) *model.Session {
	return &model.Session{Agent: a, ID: id, Key: prefix(a) + "/" + id, Source: "local"}
}
func observe(s *model.Session, at int64) {
	if at <= 0 {
		return
	}
	if s.CreatedAt == 0 || at < s.CreatedAt {
		s.CreatedAt = at
	}
	s.LastActivityAt = max(s.LastActivityAt, at)
}
func add(s *model.Session, t model.Turn) {
	s.InputTokens += t.InputTokens
	s.OutputTokens += t.OutputTokens
	s.CachedTokens += t.CacheReadTokens
	s.CacheCreationTokens += t.CacheCreationTokens
	s.CacheCreation5mTokens += t.CacheCreation5mTokens
	s.CacheCreation1hTokens += t.CacheCreation1hTokens
	s.AgentMessages++
	if t.RecordedCost != nil {
		v := *t.RecordedCost
		if s.RecordedCost != nil {
			v += *s.RecordedCost
		}
		s.RecordedCost = &v
	}
}

// recordTurn accounts for a normalized source record in its session and in
// the requested reporting window.
func recordTurn(d *model.Data, s *model.Session, t model.Turn) {
	observe(s, t.CreatedAt)
	add(s, t)
	if t.CreatedAt >= d.TurnsStart && t.CreatedAt < d.TurnsEnd {
		d.Turns = append(d.Turns, t)
	}
}

func files(d *model.Data, a model.Agent, roots []string, ext string) []string {
	seen := map[string]bool{}
	var paths []string
	found := false
	for _, root := range roots {
		if _, e := os.Stat(root); os.IsNotExist(e) {
			continue
		}
		found = true
		e := filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
			if err != nil {
				fail(d, a, err)
				return nil
			}
			if !e.IsDir() && strings.HasSuffix(p, ext) && !seen[p] {
				paths = append(paths, p)
				seen[p] = true
			}
			return nil
		})
		if e != nil {
			fail(d, a, e)
		}
	}
	if !found {
		fail(d, a, "data source not found: "+strings.Join(roots, ", "))
	}
	forgetRemoved(roots, ext, seen)
	// Stat once per file; the comparator runs O(n log n) times.
	mtimes := make(map[string]int64, len(paths))
	for _, p := range paths {
		if info, e := os.Stat(p); e == nil {
			mtimes[p] = info.ModTime().UnixNano()
		}
	}
	sort.Slice(paths, func(i, j int) bool {
		a, okA := mtimes[paths[i]]
		b, okB := mtimes[paths[j]]
		if okA && okB && a != b {
			return a > b
		}
		return paths[i] < paths[j]
	})
	if len(paths) > 20000 {
		fail(d, a, "session file limit exceeded (20000)")
		paths = paths[:20000]
	}
	return paths
}

// deepseekFiles selects one canonical generation per Harness session
// directory. Migrated sessions keep older session.vN artifacts beside the
// current one; reading every match would count the same model calls again.
func deepseekFiles(d *model.Data, a model.Agent, roots []string) []string {
	type candidate struct {
		path    string
		version int
		mtime   int64
	}
	byDir := map[string][]candidate{}
	seen := map[string]bool{}
	found := false
	for _, root := range roots {
		if _, e := os.Stat(root); os.IsNotExist(e) {
			continue
		}
		found = true
		e := filepath.WalkDir(root, func(p string, entry os.DirEntry, err error) error {
			if err != nil {
				fail(d, a, err)
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			version, ok := deepseekLogVersion(entry.Name())
			if !ok || seen[p] {
				return nil
			}
			seen[p] = true
			var mtime int64
			if info, e := entry.Info(); e == nil {
				mtime = info.ModTime().UnixNano()
			}
			dir := filepath.Dir(p)
			byDir[dir] = append(byDir[dir], candidate{p, version, mtime})
			return nil
		})
		if e != nil {
			fail(d, a, e)
		}
	}
	if !found {
		fail(d, a, "data source not found: "+strings.Join(roots, ", "))
	}
	var paths []string
	for _, candidates := range byDir {
		best := candidates[0]
		for _, item := range candidates[1:] {
			if item.version > best.version || item.version == best.version && item.mtime > best.mtime {
				best = item
			}
		}
		paths = append(paths, best.path)
	}
	forgetRemoved(roots, ".jsonl", seen)
	mtimes := make(map[string]int64, len(paths))
	for _, candidates := range byDir {
		for _, item := range candidates {
			mtimes[item.path] = item.mtime
		}
	}
	sort.Slice(paths, func(i, j int) bool {
		if mtimes[paths[i]] != mtimes[paths[j]] {
			return mtimes[paths[i]] > mtimes[paths[j]]
		}
		return paths[i] < paths[j]
	})
	if len(paths) > 20000 {
		fail(d, a, "session file limit exceeded (20000)")
		paths = paths[:20000]
	}
	return paths
}

func deepseekLogVersion(name string) (int, bool) {
	name = strings.TrimSuffix(name, ".zstd")
	if name == "session.jsonl" {
		return 0, true
	}
	if !strings.HasPrefix(name, "session.v") || !strings.HasSuffix(name, ".jsonl") {
		return 0, false
	}
	digits := strings.TrimSuffix(strings.TrimPrefix(name, "session.v"), ".jsonl")
	if digits == "" || strings.HasPrefix(digits, "0") {
		return 0, false
	}
	version, err := strconv.Atoi(digits)
	return version, err == nil
}

func roots(a model.Agent) []string {
	switch a {
	case model.Claude:
		return []string{home(".claude/projects")}
	case model.Codex:
		b := codexHome()
		return []string{filepath.Join(b, "sessions"), filepath.Join(b, "archived_sessions")}
	case model.Pi:
		return []string{home(".pi/agent/sessions")}
	case model.StepCode:
		return []string{filepath.Join(stepCodeHome(), "agent", "sessions")}
	case model.Omp:
		return ompRoots()
	case model.Grok:
		return []string{home(".grok/sessions")}
	case model.DeepSeek:
		return []string{filepath.Join(deepseekHome(), "sessions")}
	case model.WorkBuddy:
		var r []string
		for _, k := range []string{"WORKBUDDY_CONFIG_DIR", "CODEBUDDY_CONFIG_DIR", "WORKBUDDY_DIR"} {
			if v := os.Getenv(k); v != "" {
				r = append(r, filepath.Join(v, "projects"))
			}
		}
		return append(r, home(".workbuddy/projects"), home(".workbuddy-ai/projects"), home(".codebuddy/projects"))
	}
	return nil
}

// ompRoots mirrors OMP's directory resolution (packages/utils/src/dirs.ts):
// PI_CONFIG_DIR replaces the config root (~/.omp), PI_CODING_AGENT_DIR
// replaces the agent dir itself, named profiles keep their sessions under
// <configRoot>/profiles/<profile>/agent, and an XDG data home flattens
// <configRoot>/agent/sessions to <xdg>/omp/sessions. Several roots can hold
// history at once, so all existing ones are scanned and deduped by path.
func ompRoots() []string {
	configRoot := os.Getenv("PI_CONFIG_DIR")
	if configRoot == "" {
		configRoot = home(".omp")
	}
	var roots []string
	if d := os.Getenv("PI_CODING_AGENT_DIR"); d != "" {
		roots = append(roots, filepath.Join(d, "sessions"))
	}
	roots = append(roots, filepath.Join(configRoot, "agent", "sessions"))
	// Keep scanning the default root as well: history written before a
	// config-dir migration still belongs to the user, and path dedup in
	// files() removes the overlap when the roots coincide.
	if configRoot != home(".omp") {
		roots = append(roots, home(".omp/agent/sessions"))
	}
	if entries, e := os.ReadDir(filepath.Join(configRoot, "profiles")); e == nil {
		for _, en := range entries {
			if en.IsDir() {
				roots = append(roots, filepath.Join(configRoot, "profiles", en.Name(), "agent", "sessions"))
			}
		}
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		roots = append(roots, filepath.Join(d, "omp", "sessions"))
	}
	return roots
}

type lineCache struct {
	Mtime  int64
	Size   int64
	Lines  []obj
	Errors []error
	// Weight estimates the decoded lines' memory for the cache budget.
	Weight int64
	// Digest verifies the old prefix before decoding only appended bytes.
	Digest          []byte
	EndsWithNewline bool
	access          uint64
}

// appendHash verifies the entire old prefix before reusing decoded records.
// A matching tail alone cannot detect a rewrite near the start of the file.
func appendHash(f *os.File, c lineCache, size int64) hash.Hash {
	if c.Size <= 0 || size <= c.Size || len(c.Errors) != 0 || !c.EndsWithNewline {
		return nil
	}
	h := sha256.New()
	if n, err := io.CopyBuffer(h, io.NewSectionReader(f, 0, c.Size), make([]byte, 1<<20)); err != nil || n != c.Size || !bytes.Equal(h.Sum(nil), c.Digest) {
		return nil
	}
	return h
}

var decodedFiles sync.Map

// decodedBudget caps the decoded-transcript cache. Beyond it the files
// used longest ago are dropped and decoded again on the next reload:
// a large history otherwise kept over a gigabyte resident in the tray app.
// Reloads re-decode only evicted files on four workers, so a tight budget
// costs a little CPU on reload, never correctness.
const decodedBudget = 16 << 20

var decodedWeight struct {
	sync.Mutex
	total int64
	clock uint64
}

func rememberDecoded(p string, c lineCache) (evicted int) {
	decodedWeight.Lock()
	defer decodedWeight.Unlock()
	// One oversized source must not evict every useful cached source, then
	// remain over budget itself. Its prefetched result still reaches accounting.
	if c.Weight > decodedBudget {
		if old, ok := decodedFiles.LoadAndDelete(p); ok {
			decodedWeight.total -= old.(lineCache).Weight
		}
		return
	}
	decodedWeight.clock++
	c.access = decodedWeight.clock
	if old, ok := decodedFiles.Swap(p, c); ok {
		decodedWeight.total -= old.(lineCache).Weight
	}
	decodedWeight.total += c.Weight
	if decodedWeight.total <= decodedBudget {
		return
	}
	type entry struct {
		path   string
		access uint64
		bytes  int64
	}
	var all []entry
	decodedFiles.Range(func(key, value any) bool {
		if key != p {
			v := value.(lineCache)
			all = append(all, entry{key.(string), v.access, v.Weight})
		}
		return true
	})
	sort.Slice(all, func(i, j int) bool { return all[i].access < all[j].access })
	for _, e := range all {
		if decodedWeight.total <= decodedBudget {
			break
		}
		decodedFiles.Delete(e.path)
		decodedWeight.total -= e.bytes
		evicted++
	}
	return
}

// cachedDecoded updates recency on reads too: old history can be hot when the
// user revisits an agent after another agent's background collection.
func cachedDecoded(p string) (lineCache, bool) {
	decodedWeight.Lock()
	defer decodedWeight.Unlock()
	value, ok := decodedFiles.Load(p)
	if !ok {
		return lineCache{}, false
	}
	c := value.(lineCache)
	decodedWeight.clock++
	c.access = decodedWeight.clock
	decodedFiles.Store(p, c)
	return c, true
}

func forgetDecoded(p string) {
	decodedWeight.Lock()
	defer decodedWeight.Unlock()
	if old, ok := decodedFiles.LoadAndDelete(p); ok {
		decodedWeight.total -= old.(lineCache).Weight
	}
}

// slimThreshold bounds strings kept in decoded transcripts. Message bodies
// and tool output made the cache over a gigabyte, while parsers read only
// identifiers, numbers, roles, short metadata and titles that compact()
// limits to 100 runes.
const slimThreshold = 1024

// slim shortens long strings in a decoded line in place, keeping a prefix
// that leaves every parsed value unchanged (see titlePrefix). It returns the
// slimmed value and a rough estimate of its memory.
func slim(v any) (any, int64) {
	switch x := v.(type) {
	case map[string]any:
		weight := int64(48)
		for k, e := range x {
			var w int64
			x[k], w = slim(e)
			weight += int64(len(k)) + 48 + w
		}
		return x, weight
	case []any:
		weight := int64(24)
		for i, e := range x {
			var w int64
			x[i], w = slim(e)
			weight += 16 + w
		}
		return x, weight
	case string:
		if len(x) > slimThreshold {
			x = titlePrefix(x)
		}
		return x, int64(len(x)) + 16
	}
	return v, 16
}

// titlePrefix keeps at least slimThreshold bytes and at least 101
// non-space runes: compact() then yields the same first 100 runes and a
// blank check the same answer as for the whole string.
func titlePrefix(s string) string {
	visible := 0
	for i, r := range s {
		if !unicode.IsSpace(r) {
			visible++
		}
		if end := i + utf8.RuneLen(r); visible > 100 && end >= slimThreshold {
			return strings.Clone(s[:end]) // a substring would pin the whole body
		}
	}
	return s
}

// forgetRemoved drops decoded transcripts that disappeared from a walked root,
// so deleted sessions do not stay in memory for the life of the process.
func forgetRemoved(roots []string, ext string, seen map[string]bool) {
	decodedFiles.Range(func(key, _ any) bool {
		p := key.(string)
		matches := strings.HasSuffix(p, ext) || ext == ".jsonl" && strings.HasSuffix(p, ".jsonl.zstd")
		if seen[p] || !matches {
			return true
		}
		for _, root := range roots {
			if strings.HasPrefix(p, filepath.Clean(root)+string(filepath.Separator)) {
				if _, e := os.Stat(p); os.IsNotExist(e) {
					forgetDecoded(p)
				}
				break
			}
		}
		return true
	})
}

// Only changed transcripts are decoded again after the five-minute snapshot
// expires. Rebuild accounting globally so resumed Claude copies still dedup
// against unchanged files, and removed files cannot leave stale turns behind.
func readLinesContext(ctx context.Context, d *model.Data, a model.Agent, p string, refresh bool) []obj {
	started := time.Now()
	ctx = sourceContext(ctx, p)
	stats, _ := ctx.Value(decodeStatsKey{}).(*decodeStats)
	mode, reason := "error", "stat_failed"
	var cached lineCache
	var inputBytes, sourceBytes, decodedLines int64
	var diagnosticErr error
	defer func() {
		if stats != nil {
			switch mode {
			case "hit":
				stats.hits.Add(1)
			case "decode", "append":
				stats.misses.Add(1)
				stats.bytes.Add(inputBytes)
				stats.lines.Add(decodedLines)
			}
		}
		if syncdiag.HasRun(ctx) && (diagnosticErr != nil || time.Since(started) >= 100*time.Millisecond || mode != "hit" && inputBytes >= 1<<20) {
			syncdiag.Log(ctx, "file_read_result", "mode", mode, "reason", reason, "elapsed_ms", stageMS(started), "file_bytes", sourceBytes, "decoded_input_bytes", inputBytes, "lines", len(cached.Lines), "error", syncdiag.ErrorCode(diagnosticErr))
		}
	}()
	info, e := os.Stat(p)
	if e != nil {
		diagnosticErr = e
		fail(d, a, e)
		return nil
	}
	sourceBytes = info.Size()
	d.FileMtimes[p] = info.ModTime().UnixNano()
	cached, ok := cachedDecoded(p)
	mode, reason = "hit", "unchanged"
	if refresh || !ok || cached.Mtime != info.ModTime().UnixNano() || cached.Size != info.Size() {
		mode = "decode"
		f, e := os.Open(p)
		if e != nil {
			diagnosticErr = e
			fail(d, a, e)
			return nil
		}
		defer f.Close()
		// Verify the prefix and read the suffix through the same descriptor,
		// even if the path is replaced while a collection is running.
		info, e = f.Stat()
		if e != nil {
			diagnosticErr = e
			fail(d, a, e)
			return nil
		}
		sourceBytes = info.Size()
		d.FileMtimes[p] = info.ModTime().UnixNano()
		var offset int64
		h := sha256.New()
		var prefix hash.Hash
		compressed := a == model.DeepSeek && strings.HasSuffix(p, ".zstd")
		if !refresh && ok && !compressed {
			prefix = appendHash(f, cached, info.Size())
		}
		switch {
		case refresh:
			reason = "forced_rebuild"
		case !ok:
			reason = "decoded_cache_miss"
		case prefix != nil:
			// Transcripts are append-only while a session runs: keep the
			// decoded lines and decode only what was added.
			mode, reason, offset = "append", "source_appended", cached.Size
			h = prefix
		default:
			reason = "source_changed"
		}
		if syncdiag.HasRun(ctx) && sourceBytes-offset >= 1<<20 {
			_, finished := syncdiag.Watch(ctx, "file_decode")
			defer func() { finished(diagnosticErr) }()
		}
		next := lineCache{Mtime: info.ModTime().UnixNano(), Size: info.Size()}
		if offset > 0 {
			// Clip so appending never writes into a slice other loads share.
			next.Lines = slices.Clip(cached.Lines)
			next.Errors = slices.Clip(cached.Errors)
			next.Weight = cached.Weight
		}
		// Read exactly the stat'ed size, so Digest and Size describe the same
		// bytes even while a writer appends.
		var scan *bufio.Scanner
		if compressed {
			encoded := make([]byte, info.Size())
			if _, e := io.ReadFull(io.NewSectionReader(f, 0, info.Size()), encoded); e != nil {
				next.Errors = append(next.Errors, fmt.Errorf("%s: %w", p, e))
			} else {
				zr, e := zstd.NewReader(bytes.NewReader(encoded))
				if e == nil {
					var plain []byte
					plain, e = io.ReadAll(zr)
					zr.Close()
					if len(plain) > 0 || e == nil {
						// zstd returns complete records decoded before a torn final
						// frame together with its error; those records are committed.
						_, _ = h.Write(plain)
						scan = bufio.NewScanner(bytes.NewReader(plain))
					}
				}
				if e != nil {
					next.Errors = append(next.Errors, fmt.Errorf("%s: %w", p, e))
				}
			}
			if scan == nil {
				scan = bufio.NewScanner(bytes.NewReader(nil))
			}
		} else {
			r := io.NewSectionReader(f, offset, info.Size()-offset)
			scan = bufio.NewScanner(io.TeeReader(r, h))
		}
		scan.Buffer(make([]byte, 65536), 64*1024*1024)
		for order := len(next.Lines) + 1; scan.Scan(); order++ {
			raw := scan.Bytes()
			decodedLines++
			inputBytes += int64(len(raw))
			var v obj
			if len(bytes.TrimSpace(raw)) == 0 {
				next.Lines = append(next.Lines, nil)
				continue
			}
			var e error
			if a == model.Claude {
				v, e = decodeClaudeLine(raw)
			} else if projection := transcriptProjections[a]; projection != nil {
				v, e = decodeProjectedJSON(raw, projection)
			} else {
				e = json.Unmarshal(trimLongStrings(raw), &v)
			}
			if e != nil {
				next.Errors = append(next.Errors, fmt.Errorf("%s:%d: %w", p, order, e))
			}
			_, weight := slim(v)
			next.Weight += weight
			next.Lines = append(next.Lines, v)
		}
		if e := scan.Err(); e != nil {
			next.Errors = append(next.Errors, fmt.Errorf("%s: %w", p, e))
		}
		var last [1]byte
		if info.Size() > 0 {
			if n, _ := f.ReadAt(last[:], info.Size()-1); n == 1 {
				next.EndsWithNewline = last[0] == '\n'
			}
		}
		next.Digest = h.Sum(nil)
		cached = next
		evicted := rememberDecoded(p, cached)
		if stats != nil {
			stats.evictions.Add(int64(evicted))
		}
	}
	for _, e := range cached.Errors {
		if diagnosticErr == nil {
			diagnosticErr = e
		}
		fail(d, a, e)
	}
	return cached.Lines
}

func loadFiles(ctx context.Context, d *model.Data, a model.Agent, refresh bool, previous *model.Data, signatures map[string]string) map[string]string {
	ctx, finish := syncdiag.Watch(ctx, "file_sources")
	defer func() { finish(sourceResultError(*d)) }()
	_, discovered := syncdiag.Watch(ctx, "discover_files")
	paths, tracked := fileSources(d, a)
	if a == model.Omp {
		// omp transcript names start with the creation timestamp, so basename
		// order is chronological. Accounting oldest-first lets a fork's copied
		// prefix lose the (entry id, timestamp) dedup race to the parent file,
		// like OMP's own first-write-wins stats.
		sort.Slice(paths, func(i, j int) bool { return filepath.Base(paths[i]) < filepath.Base(paths[j]) })
	}
	current := map[string]string{}
	for _, p := range tracked {
		if info, err := os.Stat(p); err == nil {
			current[p] = fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
		}
	}
	discovered(sourceResultError(*d))
	changed, removed := 0, 0
	for p, signature := range current {
		if signatures[p] != signature {
			changed++
		}
	}
	for p := range signatures {
		if _, ok := current[p]; !ok {
			removed++
		}
	}
	syncdiag.Log(ctx, "file_sources_plan", "files", len(paths), "tracked_files", len(tracked), "changed_files", changed, "removed_files", removed, "has_baseline", previous != nil)
	if previous != nil && len(d.Errors) == 0 && maps.Equal(current, signatures) {
		syncdiag.Log(ctx, "file_sources_cache", "mode", "unchanged")
		*d = filter(*previous, d.TurnsStart, d.TurnsEnd)
		return current
	}
	syncdiag.Log(ctx, "file_sources_cache", "mode", "reparse", "refresh", refresh)
	// Decode a few files ahead on worker goroutines while accounting runs
	// serially in path order, which resumed-session and cross-file dedup
	// need. Each file is decoded once per load, and only a bounded window of
	// decoded files is held beyond the cache budget.
	sources := paths
	if a == model.Grok {
		sources = make([]string, len(paths))
		for i, p := range paths {
			sources[i] = grokUpdates(p)
		}
	}
	take := decodeAhead(ctx, a, sources, d.TurnsStart, d.TurnsEnd, refresh)
	merge := func(r prefetched) []obj {
		for k, v := range r.part.FileMtimes {
			d.FileMtimes[k] = v
		}
		d.Errors = append(d.Errors, r.part.Errors...)
		return r.lines
	}
	_, accounted := syncdiag.Watch(ctx, "account_file_records")
	defer func() { accounted(sourceResultError(*d)) }()
	sessions := map[string]*model.Session{}
	seen := map[string]bool{}
	for i, p := range paths {
		if a == model.Grok {
			r := take(i)
			parseGrok(d, p, sessions, r.missing, func() []obj { return merge(r) })
			continue
		}
		f := newFileParser(a, p, sessions)
		for _, v := range merge(take(i)) {
			f.line(v)
		}
		d.FileSessions[p] = prefix(a) + "/" + f.id
		f.account(d, seen)
	}
	if a == model.Codex {
		index := filepath.Join(codexHome(), "session_index.jsonl")
		if _, e := os.Stat(index); e == nil {
			for _, v := range readLinesContext(ctx, d, a, index, refresh) {
				if s := sessions[str(v["id"])]; s != nil {
					if title := strings.TrimSpace(str(v["thread_name"])); title != "" {
						s.Title = title
					}
				}
			}
		}
	}
	for _, s := range sessions {
		if s.Title == "" {
			s.Title = s.ID
		}
		if a == model.WorkBuddy {
			if s.SelectedModel == "" {
				s.SelectedModel = "unknown"
			}
			if s.AgentMode == "" {
				s.AgentMode = "cli"
			}
		}
		d.Sessions = append(d.Sessions, *s)
	}
	return current
}

// fileSources lists an agent's transcripts in accounting order, and every
// file whose change must trigger a reparse.
func fileSources(d *model.Data, a model.Agent) (paths, tracked []string) {
	if a == model.Grok {
		paths = files(d, a, roots(a), "summary.json")
	} else if a == model.DeepSeek {
		paths = deepseekFiles(d, a, roots(a))
	} else {
		paths = files(d, a, roots(a), ".jsonl")
	}
	tracked = append([]string(nil), paths...)
	switch a {
	case model.Grok:
		for _, p := range paths {
			tracked = append(tracked, grokUpdates(p))
		}
	case model.Codex:
		tracked = append(tracked, filepath.Join(codexHome(), "session_index.jsonl"))
	}
	return paths, tracked
}

func grokUpdates(summary string) string { return filepath.Join(filepath.Dir(summary), "updates.jsonl") }

func stepCodeHome() string {
	if base := os.Getenv("STEPCODE_HOME"); base != "" {
		return base
	}
	return home(".stepcode")
}

func codexHome() string {
	if base := os.Getenv("CODEX_HOME"); base != "" {
		return base
	}
	return home(".codex")
}

func deepseekHome() string {
	if base := os.Getenv("DSH_HOME"); strings.TrimSpace(base) != "" {
		return base
	}
	return home(".dsh")
}

type codexTurnTrack struct {
	count    int
	firstIdx int
}

// fileParser accounts one JSONL transcript. Sessions span files, since a
// resumed session continues in a new one; id, the active model and order
// are the file's own, and records may switch id mid-file.
type fileParser struct {
	a           model.Agent
	p           string
	id, stream  string
	activeModel string
	order       uint64
	sessions    map[string]*model.Session
	// latest keeps Claude's last record of each message; ordered holds the
	// other agents' turns as they appear.
	latest  map[string]model.Turn
	ordered []model.Turn
	// Timing state within the file for Claude Code and Codex.
	claudeAskedMs    int64
	claudeFirstAsked map[string]int64
	codexTurnID      string
	codexAskedMs     int64
	codexTurns       map[string]*codexTurnTrack
	codexSeen        map[string]bool
	// DeepSeek Harness session events number turns and steps explicitly.
	deepseekTurn        float64
	deepseekTurnStartMs int64
	deepseekStepStartMs int64
}

func newFileParser(a model.Agent, p string, sessions map[string]*model.Session) *fileParser {
	id := fileID(p)
	if a == model.Omp {
		// omp names transcripts "<createdAt>_<session-id>.jsonl"; the UUID
		// suffix matches the session record's id, which the "title" record
		// can precede.
		if i := strings.LastIndexByte(id, '_'); i >= 0 {
			id = id[i+1:]
		}
	}
	f := &fileParser{
		a: a, p: p, id: id, stream: "main", sessions: sessions,
		latest:           map[string]model.Turn{},
		claudeFirstAsked: map[string]int64{},
		codexTurns:       map[string]*codexTurnTrack{},
		codexSeen:        map[string]bool{},
	}
	if a == model.Claude && filepath.Base(filepath.Dir(p)) == "subagents" {
		f.id = filepath.Base(filepath.Dir(filepath.Dir(p)))
		f.stream = "subagent/" + strings.TrimSuffix(filepath.Base(p), ".jsonl")
	}
	return f
}

func fileID(p string) string { return strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)) }

// line applies one decoded record: the session fields every agent shares,
// then the agent's own turn rules.
func (f *fileParser) line(v obj) {
	f.order++
	if v == nil {
		return
	}
	kind := str(v["type"])
	m := v["message"]
	payload := v["payload"]
	if f.a == model.WorkBuddy {
		// Rust resolves missing IDs per record, not from the previous line.
		f.id = fileID(f.p)
	}
	if f.a == model.Codex && kind == "session_meta" {
		if s := str(first(get(payload, "id"), get(payload, "session_id"))); s != "" {
			f.id = s
		}
	} else if (f.a == model.Pi || f.a == model.Omp || f.a == model.StepCode || f.a == model.DeepSeek) && kind == "session" {
		if s := str(v["id"]); s != "" {
			f.id = s
		}
	} else if s := str(first(v["sessionId"], v["session_id"])); s != "" {
		f.id = s
	}
	s := f.sessions[f.id]
	if s == nil {
		s = session(f.a, f.id)
		f.sessions[f.id] = s
	}
	at := ts(v["timestamp"])
	atMs := tsMs(v["timestamp"])
	if f.a == model.DeepSeek {
		atMs = tsMs(first(v["time"], v["createdAt"]))
		if atMs == 0 {
			firstMs, lastMs := deepseekStreamTimes(get(v, "data", "stream"))
			atMs = max(firstMs, lastMs)
		}
		if atMs == 0 && s.CreatedAt > 0 {
			atMs = s.CreatedAt * 1000
		}
		at = atMs / 1000
	}
	if f.a == model.Omp {
		// OMP stats buckets a turn by message.timestamp (request time) when
		// present; the entry envelope time is only the write timestamp.
		if mt := ts(get(m, "timestamp")); mt > 0 {
			at = mt
		}
	}
	observe(s, at)
	if cwd := str(v["cwd"]); cwd != "" {
		s.WorkingDirectory = cwd
	}
	if s.Title == "" && (kind == "user" || str(get(m, "role")) == "user") {
		s.Title = text(get(m, "content"))
	}
	if f.a == model.StepCode && kind == "session_info" {
		if name := strings.TrimSpace(str(v["name"])); name != "" {
			s.Title = compact(name)
		}
	}
	if f.a == model.StepCode && kind == "model_change" {
		if name := modelName(str(v["provider"]), str(v["modelId"])); name != "unknown" {
			f.activeModel = name
			s.SelectedModel = name
		}
	}
	if kind == "ai-title" {
		s.Title = compact(str(v["aiTitle"]))
	}
	if kind == "custom-title" {
		s.Title = compact(str(v["customTitle"]))
	}
	t := model.Turn{Agent: f.a, SessionKey: s.Key, CreatedAt: at, ContextStream: f.stream, ContextOrder: f.order - 1}
	valid := false
	switch f.a {
	case model.Claude:
		f.claude(v, s, t, kind, m, atMs)
	case model.Codex:
		t, valid = f.codex(s, t, kind, payload, atMs)
	case model.Pi:
		t, valid = pi(v, s, t, kind, m)
	case model.StepCode:
		t, valid = f.stepCode(v, s, t, kind, m)
	case model.Omp:
		t, valid = f.omp(v, s, t, kind, m)
	case model.WorkBuddy:
		t, valid = f.workBuddy(v, s, t)
	case model.DeepSeek:
		t, valid = f.deepseek(v, s, t, kind, atMs)
	}
	if valid {
		f.ordered = append(f.ordered, t)
	}
}

// claude keeps the last record of each message: streaming writes the same
// message id several times with growing usage.
func (f *fileParser) claude(v obj, s *model.Session, t model.Turn, kind string, m any, atMs int64) {
	if x := str(v["entrypoint"]); x != "" {
		s.Source = x
	}
	if x := str(v["effort"]); x != "" {
		s.AgentMode = x
	}
	if kind == "user" {
		if atMs > 0 {
			f.claudeAskedMs = atMs
		}
		return
	}
	if kind != "assistant" {
		return
	}
	if x := str(get(m, "model")); x != "" {
		s.SelectedModel = x
	}
	u := get(m, "usage")
	if u == nil {
		return
	}
	t.Model = str(get(m, "model"))
	t.InputTokens = num(get(u, "input_tokens"))
	t.OutputTokens = num(get(u, "output_tokens"))
	t.CacheReadTokens = num(get(u, "cache_read_input_tokens"))
	t.CacheCreation5mTokens = num(get(u, "cache_creation", "ephemeral_5m_input_tokens"))
	t.CacheCreation1hTokens = num(get(u, "cache_creation", "ephemeral_1h_input_tokens"))
	t.CacheCreation5mTokens += max(0, num(get(u, "cache_creation_input_tokens"))-t.CacheCreation5mTokens-t.CacheCreation1hTokens)
	t.CacheCreationTokens = t.CacheCreation5mTokens + t.CacheCreation1hTokens
	t.DedupKey = str(first(get(m, "id"), v["requestId"]))
	if t.DedupKey == "" {
		t.DedupKey = fmt.Sprintf("anon:%s:%d", f.p, f.order)
	}
	asked, ok := f.claudeFirstAsked[t.DedupKey]
	if !ok {
		asked = f.claudeAskedMs
		f.claudeFirstAsked[t.DedupKey] = asked
	}
	if asked > 0 && atMs > asked && atMs-asked < maxTurnDurationMs {
		t.TotalTimeMs = float64(atMs - asked)
	}
	f.latest[t.DedupKey] = t
}

func (f *fileParser) codex(s *model.Session, t model.Turn, kind string, payload any, atMs int64) (model.Turn, bool) {
	s.WorkingDirectory = str(first(get(payload, "cwd"), s.WorkingDirectory))
	switch kind {
	case "session_meta":
		if x := get(payload, "source"); x != nil {
			if st, ok := x.(string); ok {
				s.Source = st
			} else {
				b, _ := json.Marshal(x)
				s.Source = "subagent"
				if strings.Contains(string(b), "guardian") {
					s.Source = "guardian"
				}
			}
		}
	case "turn_context":
		f.activeModel = str(get(payload, "model"))
		s.SelectedModel = f.activeModel
		s.AgentMode = str(first(get(payload, "collaboration_mode", "kind"), get(payload, "collaboration_mode")))
		if tid := str(get(payload, "turn_id")); tid != "" {
			f.codexTurnID = tid
		}
	case "response_item":
		role := str(get(payload, "role"))
		if s.Title == "" && role == "user" {
			s.Title = text(get(payload, "content"))
		}
		itemType := str(get(payload, "type"))
		if atMs > 0 && (role == "user" || itemType == "function_call_output" || itemType == "custom_tool_call_output") {
			f.codexAskedMs = atMs
		}
	case "event_msg":
		switch str(get(payload, "type")) {
		case "task_started":
			if tid := str(get(payload, "turn_id")); tid != "" {
				f.codexTurnID = tid
			}
			if atMs > 0 {
				f.codexAskedMs = atMs
			}
			return t, false
		case "user_message":
			if s.Title == "" {
				s.Title = compact(str(get(payload, "message")))
			}
			if atMs > 0 {
				f.codexAskedMs = atMs
			}
			return t, false
		case "task_complete":
			tid := str(get(payload, "turn_id"))
			if tid == "" {
				tid = f.codexTurnID
			}
			if track := f.codexTurns[tid]; track != nil && track.count == 1 && track.firstIdx < len(f.ordered) {
				if dur := num(get(payload, "duration_ms")); dur > 0 {
					f.ordered[track.firstIdx].TotalTimeMs = dur
					if ft := num(get(payload, "time_to_first_token_ms")); ft > 0 && ft <= dur {
						f.ordered[track.firstIdx].TTFTMs = ft
					}
				}
			}
			return t, false
		case "token_count":
		default:
			return t, false
		}
		u := get(payload, "info", "last_token_usage")
		if u == nil {
			return t, false
		}
		// Codex repeats a token count when it re-emits events; the running
		// total identifies the turn.
		total := first(get(payload, "info", "total_token_usage"), u)
		t.DedupKey = fmt.Sprintf("%s#%g:%g:%g:%g", f.id, num(get(total, "input_tokens")), num(get(total, "cached_input_tokens")), num(get(total, "cache_write_input_tokens")), num(get(total, "output_tokens")))
		t.CacheReadTokens = num(get(u, "cached_input_tokens"))
		t.InputTokens = max(0, num(get(u, "input_tokens"))-t.CacheReadTokens)
		t.OutputTokens = num(get(u, "output_tokens"))
		t.CacheCreationTokens = num(get(u, "cache_write_input_tokens"))
		t.Model = f.activeModel
		if !f.codexSeen[t.DedupKey] {
			f.codexSeen[t.DedupKey] = true
			if f.codexAskedMs > 0 && atMs > f.codexAskedMs && atMs-f.codexAskedMs < maxTurnDurationMs {
				t.TotalTimeMs = float64(atMs - f.codexAskedMs)
			}
			if atMs > 0 {
				f.codexAskedMs = atMs
			}
			if f.codexTurnID != "" {
				track := f.codexTurns[f.codexTurnID]
				if track == nil {
					track = &codexTurnTrack{firstIdx: len(f.ordered)}
					f.codexTurns[f.codexTurnID] = track
				}
				track.count++
			}
		}
		return t, true
	}
	return t, false
}

func pi(v obj, s *model.Session, t model.Turn, kind string, m any) (model.Turn, bool) {
	if kind == "thinking_level_change" {
		s.AgentMode = str(v["thinkingLevel"])
	}
	if kind != "message" || str(get(m, "role")) != "assistant" || get(m, "usage") == nil {
		return t, false
	}
	u := get(m, "usage")
	t.InputTokens = num(get(u, "input"))
	t.OutputTokens = num(get(u, "output"))
	t.CacheReadTokens = num(get(u, "cacheRead"))
	t.CacheCreationTokens = num(get(u, "cacheWrite"))
	if c := get(u, "cost", "total"); c != nil && num(c) >= 0 {
		cost := num(c)
		t.RecordedCost = &cost
	}
	t.Model = modelName(str(get(m, "provider")), str(get(m, "model")))
	t.TotalTimeMs = max(0, num(get(m, "durationMs")))
	s.SelectedModel = t.Model
	return t, true
}

func (f *fileParser) stepCode(v obj, s *model.Session, t model.Turn, kind string, m any) (model.Turn, bool) {
	if kind == "thinking_level_change" {
		s.AgentMode = str(v["thinkingLevel"])
	}
	t, valid := pi(v, s, t, kind, m)
	if !valid {
		return t, false
	}
	t.DedupKey = str(get(m, "responseId"))
	if t.DedupKey == "" {
		t.DedupKey = str(v["id"])
	}
	if t.Model == "unknown" {
		t.Model = f.activeModel
	}
	s.SelectedModel = t.Model
	return t, true
}

// omp transcripts share pi's record schema; omp also carries titles, a model
// change record, per-response ttft/duration and a responseId that dedups
// repeated assistant records.
func (f *fileParser) omp(v obj, s *model.Session, t model.Turn, kind string, m any) (model.Turn, bool) {
	if kind == "thinking_level_change" {
		s.AgentMode = str(v["thinkingLevel"])
		return t, false
	}
	switch kind {
	case "title", "title_change":
		if x := str(v["title"]); x != "" {
			s.Title = compact(x)
		}
		return t, false
	case "model_change":
		if x := str(v["model"]); x != "" {
			s.SelectedModel = x
			s.RealModel = nil
		}
		return t, false
	case "session":
		if s.Title == "" {
			s.Title = compact(str(v["title"]))
		}
		return t, false
	}
	if kind == "model_usage" {
		// Side-channel calls (find, auto-thinking, judge) log usage outside
		// the message stream; purpose marks them in the turn's stream.
		u := get(v, "usage")
		if u == nil {
			return t, false
		}
		ompUsage(u, &t)
		if p := str(v["purpose"]); p != "" {
			t.ContextStream = "purpose/" + p
		}
		t.Model = modelName(str(v["provider"]), str(v["model"]))
		t.DedupKey = str(v["id"])
		return t, true
	}
	if kind != "message" || str(get(m, "role")) != "assistant" || get(m, "usage") == nil {
		return t, false
	}
	u := get(m, "usage")
	ompUsage(u, &t)
	t.TTFTMs = max(0, num(get(m, "ttft")))
	t.TotalTimeMs = max(0, num(get(m, "duration")))
	t.Model = modelName(str(get(m, "provider")), str(get(m, "model")))
	t.DedupKey = str(first(get(m, "responseId"), v["id"]))
	s.SelectedModel = t.Model
	s.RealModel = nil
	if s.IsAdaptive() {
		t.BillingModel = "devin/adaptive"
	}
	if upstream := strings.TrimSpace(str(get(m, "upstreamModel"))); upstream != "" {
		// Keep the requested model for Devin-style adaptive display, but
		// attribute each turn to its own upstream, never the session's last
		// one. Billing is unaffected: adaptive turns already pinned
		// BillingModel to the router rate above, and non-adaptive turns
		// estimate by the served model — matching what OMP actually bills.
		s.RealModel = &upstream
		t.Model = modelName(str(get(m, "provider")), upstream)
	}
	return t, true
}

// ompUsage maps an OMP usage object onto a turn. Orchestration legs
// (multi-agent routing) are billed inside usage, so they fold into the
// same buckets — OMP's totalTokens includes them. A recorded cost of 0 is
// not a free request: OMP initializes usage/cost to zero at stream start
// and only fills it on success, so zero means unknown and repricing wins.
func ompUsage(u any, t *model.Turn) {
	t.InputTokens = num(get(u, "input"))
	t.OutputTokens = num(get(u, "output"))
	t.CacheReadTokens = num(get(u, "cacheRead"))
	t.CacheCreationTokens = num(get(u, "cacheWrite"))
	t.InputTokens += num(get(u, "orchestration", "input"))
	t.OutputTokens += num(get(u, "orchestration", "output"))
	t.CacheReadTokens += num(get(u, "orchestration", "cacheRead"))
	t.CacheCreationTokens += num(get(u, "orchestration", "cacheWrite"))
	if c := get(u, "cost", "total"); c != nil && num(c) > 0 {
		cost := num(c)
		t.RecordedCost = &cost
	}
}

func (f *fileParser) workBuddy(v obj, s *model.Session, t model.Turn) (model.Turn, bool) {
	pr := v["providerData"]
	u := get(pr, "usage")
	raw := get(pr, "rawUsage")
	if s.AgentMode == "" {
		s.AgentMode = str(get(pr, "agent"))
	}
	if u == nil {
		return t, false
	}
	t.DedupKey = str(first(get(pr, "messageId"), v["id"]))
	if t.DedupKey == "" {
		t.DedupKey = fmt.Sprintf("anon:%s:%d", f.p, f.order)
	}
	t.InputTokens, t.OutputTokens, t.CacheReadTokens, t.CacheCreationTokens = buddyUsage(u, raw)
	if t.InputTokens+t.OutputTokens+t.CacheReadTokens+t.CacheCreationTokens == 0 {
		return t, false
	}
	for _, k := range []string{"model", "requestModelId", "requestModelName"} {
		if x := strings.TrimSpace(str(get(pr, k))); x != "" {
			t.Model = x
			break
		}
	}
	if t.Model == "" {
		t.Model = "unknown"
	}
	if s.SelectedModel == "" || s.SelectedModel == "unknown" {
		s.SelectedModel = t.Model
	}
	return t, true
}

func (f *fileParser) deepseek(v obj, s *model.Session, t model.Turn, kind string, atMs int64) (model.Turn, bool) {
	data := v["data"]
	turnNo := num(get(data, "turn"))
	if kind == "turn/start" || kind == "step/start" {
		// Normalized fixture generations can omit envelope times. A session-header
		// fallback is useful for bucketing but is not a request start time.
		timed := tsMs(first(v["time"], v["createdAt"])) != 0
		if timed && turnNo != f.deepseekTurn {
			f.deepseekTurn = turnNo
			f.deepseekTurnStartMs = atMs
		}
		if timed && kind == "step/start" {
			f.deepseekStepStartMs = atMs
		}
		return t, false
	}
	switch kind {
	case "user/message":
		if s.Title == "" {
			s.Title = text(get(data, "content"))
		}
		return t, false
	case "session/title":
		if title := strings.TrimSpace(str(get(data, "title"))); title != "" {
			s.Title = compact(title)
		}
		return t, false
	case "request/header":
		name := modelName(str(get(data, "header", "config", "provider")), str(get(data, "header", "config", "model")))
		if name != "unknown" {
			f.activeModel = name
			s.SelectedModel = name
		}
		return t, false
	case "request/context":
		name := modelName(str(get(data, "provider")), str(get(data, "model")))
		if name != "unknown" {
			f.activeModel = name
			s.SelectedModel = name
		}
		return t, false
	}
	if kind != "assistant/message" && kind != "assistant/attempt" {
		return t, false
	}
	usage := get(data, "usage")
	if usage == nil {
		usage = deepseekStreamUsage(get(data, "stream"))
	}
	if usage == nil {
		return t, false
	}
	t.InputTokens = num(get(usage, "inputTokens"))
	t.OutputTokens = num(get(usage, "outputTokens"))
	t.CacheReadTokens = num(get(usage, "cacheReadTokens"))
	t.CacheCreationTokens = num(get(usage, "cacheWriteTokens"))
	if t.InputTokens+t.OutputTokens+t.CacheReadTokens+t.CacheCreationTokens == 0 {
		return t, false
	}
	t.Model = modelName(str(get(data, "message", "source", "provider")), str(get(data, "message", "source", "model")))
	if t.Model == "unknown" {
		t.Model = f.activeModel
	}
	if t.Model == "" {
		t.Model = "unknown"
	}
	if s.SelectedModel == "" || s.SelectedModel == "unknown" {
		s.SelectedModel = t.Model
	}
	stepNo := num(get(data, "step"))
	messageID := str(get(data, "message", "id"))
	if messageID != "" {
		t.DedupKey = messageID
	} else {
		t.DedupKey = fmt.Sprintf("turn:%g:step:%g", turnNo, stepNo)
	}
	if kind == "assistant/attempt" {
		// Failed and retried attempts can share one step and have no message id;
		// the file order separates them locally while their timestamps remain the
		// stable part of synchronized identity.
		t.DedupKey = fmt.Sprintf("attempt:%s:%d", t.DedupKey, f.order)
	}
	startMs := f.deepseekStepStartMs
	if startMs == 0 || turnNo != f.deepseekTurn {
		startMs = f.deepseekTurnStartMs
	}
	first, last := deepseekStreamTimes(get(data, "stream"))
	if startMs > 0 && first > 0 {
		t.TTFTMs = max(0, float64(first-startMs))
	}
	if startMs > 0 && last > startMs {
		t.TotalTimeMs = float64(last - startMs)
	} else if startMs > 0 && atMs > startMs {
		t.TotalTimeMs = float64(atMs - startMs)
	}
	return t, true
}

func deepseekStreamUsage(stream any) any {
	items, _ := stream.([]any)
	var usage any
	for _, item := range items {
		if str(get(item, "type")) == "chunk" && str(get(item, "chunk", "type")) == "usage" {
			usage = get(item, "chunk", "usage")
		}
	}
	return usage
}

func deepseekStreamTimes(stream any) (first, last int64) {
	items, _ := stream.([]any)
	for _, item := range items {
		at := tsMs(firstNonNil(get(item, "time"), get(item, "time0")))
		if at <= 0 {
			continue
		}
		if first == 0 || at < first {
			first = at
		}
		last = max(last, at)
	}
	return first, last
}

func firstNonNil(values ...any) any {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

// account adds the file's turns to d, dropping any already counted. Claude
// dedups globally by message id (a resumed session copies earlier messages);
// omp keeps the per-session responseId dedup and additionally dedups
// (responseId or entry id, timestamp) across sessions: fork/branch copies the
// parent's entries into a new session file with the same ids and timestamps.
// The other agents dedup per session.
func (f *fileParser) account(d *model.Data, seen map[string]bool) {
	if f.a == model.Claude {
		for _, t := range f.latest {
			f.ordered = append(f.ordered, t)
		}
		sort.Slice(f.ordered, func(i, j int) bool { return f.ordered[i].ContextOrder < f.ordered[j].ContextOrder })
	}
	for _, t := range f.ordered {
		key := t.SessionKey + "\x00" + t.DedupKey
		if f.a == model.Claude {
			key = t.DedupKey
		}
		if t.DedupKey != "" && seen[key] {
			continue
		}
		seen[key] = true
		if f.a == model.Omp && t.DedupKey != "" {
			// fork/branch deep-copies the parent's entries into a new session
			// file with the same entry ids, responseIds and timestamps; OMP's
			// own stats dedupe on that (id, timestamp) pair, first write wins.
			// The per-session check above stays responseId-only so a retry that
			// rewrites a response under a new entry id still dedups.
			key = t.DedupKey + "\x00" + strconv.FormatInt(t.CreatedAt, 10)
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		s := f.sessions[strings.TrimPrefix(t.SessionKey, prefix(f.a)+"/")]
		if f.a == model.Claude && (t.CreatedAt < d.TurnsStart || t.CreatedAt >= d.TurnsEnd) {
			continue
		}
		recordTurn(d, s, t)
	}
}

func modelName(provider, id string) string {
	id = strings.TrimSpace(strings.SplitN(id, "(", 2)[0])
	if id == "" {
		return "unknown"
	}
	if provider == "" || strings.HasPrefix(id, provider+"/") {
		return id
	}
	return provider + "/" + id
}
func pick(v any, keys ...string) any {
	for _, k := range keys {
		if x := get(v, k); x != nil {
			return x
		}
	}
	return nil
}
func buddyUsage(u, raw any) (input, output, cached, write float64) {
	for _, v := range []any{u, raw} {
		for _, k := range []string{"cached_tokens", "cachedTokens", "cache_read_input_tokens", "cacheReadInputTokens", "prompt_cache_hit_tokens", "promptCacheHitTokens"} {
			cached = max(cached, num(get(v, k)))
		}
		for _, k := range []string{"cache_creation_input_tokens", "cacheCreationInputTokens", "prompt_cache_write_tokens", "promptCacheWriteTokens", "cache_write_input_tokens", "cacheWriteInputTokens"} {
			write = max(write, num(get(v, k)))
		}
	}
	cached = max(cached, num(get(raw, "prompt_tokens_details", "cached_tokens")))
	for _, k := range []string{"inputTokensDetails", "input_tokens_details"} {
		arr, _ := get(u, k).([]any)
		sum := 0.0
		for _, it := range arr {
			for _, key := range []string{"cached_tokens", "cachedTokens", "cache_read_input_tokens", "cacheReadInputTokens"} {
				sum += num(get(it, key))
			}
		}
		cached = max(cached, sum)
	}
	input = math.Max(0, num(first(pick(u, "inputTokens", "input_tokens", "prompt_tokens"), pick(raw, "prompt_tokens", "inputTokens", "input_tokens")))-cached)
	output = max(0, num(first(pick(u, "outputTokens", "output_tokens", "completion_tokens"), pick(raw, "completion_tokens", "outputTokens", "output_tokens"))))
	return
}

// parseGrok reads a session summary; updates yields its prefetched update
// log, which missing reports absent.
func parseGrok(d *model.Data, p string, sessions map[string]*model.Session, missing bool, updates func() []obj) {
	b, e := os.ReadFile(p)
	if e != nil {
		fail(d, model.Grok, e)
		return
	}
	var v obj
	if e = json.Unmarshal(b, &v); e != nil {
		fail(d, model.Grok, e)
		return
	}
	id := str(get(v, "info", "id"))
	if id == "" {
		id = filepath.Base(filepath.Dir(p))
	}
	s := session(model.Grok, id)
	sessions[id] = s
	s.Title = compact(str(first(v["generated_title"], v["session_summary"])))
	s.WorkingDirectory = str(get(v, "info", "cwd"))
	s.SelectedModel = str(v["current_model_id"])
	s.AgentMode = str(v["agent_name"])
	if s.SelectedModel == "" {
		s.SelectedModel = "grok"
	}
	if s.AgentMode == "" {
		s.AgentMode = "grok-build"
	}
	messages := num(first(v["num_messages"], v["num_chat_messages"]))
	defer func() { s.AgentMessages = messages }()
	observe(s, ts(v["created_at"]))
	observe(s, max(ts(v["updated_at"]), ts(v["last_active_at"])))
	if info, e := os.Stat(p); e == nil {
		d.FileMtimes[p] = info.ModTime().UnixNano()
		d.FileSessions[p] = s.Key
	}
	// A Grok summary is a valid session before its optional update log exists.
	if missing {
		return
	}
	for _, v := range updates() {
		u := get(v, "params", "update")
		if str(get(u, "sessionUpdate")) != "turn_completed" {
			continue
		}
		usage := get(u, "usage")
		if usage == nil {
			continue
		}
		t := model.Turn{Agent: model.Grok, SessionKey: s.Key, CreatedAt: ts(v["timestamp"]), Model: s.SelectedModel}
		if t.CreatedAt <= 0 {
			t.CreatedAt = ts(get(v, "_meta", "agentTimestampMs"))
			if t.CreatedAt == 0 {
				t.CreatedAt = s.CreatedAt
			}
		}
		recordGrokUsage(d, s, t, usage)
	}
}

func grokUsage(t model.Turn, usage, fallback any) (model.Turn, float64) {
	value := func(key string) float64 {
		v := get(usage, key)
		if v == nil && fallback != nil {
			v = get(fallback, key)
		}
		return max(0, num(v))
	}
	input := value("inputTokens")
	t.CacheReadTokens = value("cachedReadTokens")
	t.CacheCreationTokens = value("cacheCreationTokens")
	// Grok reports the full prompt, including both cache buckets.
	t.InputTokens = max(0, input-t.CacheReadTokens-t.CacheCreationTokens)
	// Grok's output counter already includes reasoning tokens.
	t.OutputTokens = value("outputTokens")
	t.TotalTimeMs = value("apiDurationMs")
	return t, value("costUsdTicks")
}

func recordGrokUsage(d *model.Data, s *model.Session, base model.Turn, usage any) {
	emit := func(t model.Turn, ticks float64) {
		if ticks > 0 {
			cost := ticks / 1e10
			t.RecordedCost = &cost
		}
		recordTurn(d, s, t)
	}
	models, _ := get(usage, "modelUsage").(obj)
	if len(models) == 1 {
		for name, details := range models {
			if name != "" {
				base.Model = name
			}
			part, partTicks := grokUsage(base, details, usage)
			emit(part, partTicks)
		}
		return
	}
	total, ticks := grokUsage(base, usage, nil)
	if len(models) == 0 {
		emit(total, ticks)
		return
	}

	// The aggregate may include work omitted from the model breakdown.
	// Keep those tokens once and leave their model unknown.
	total.Model = "unknown"
	for _, name := range slices.Sorted(maps.Keys(models)) {
		part, partTicks := grokUsage(base, models[name], nil)
		if !hasGrokTokens(part) && partTicks == 0 {
			continue
		}
		part.Model = name
		if name == "" {
			part.Model = "unknown"
		}
		emit(part, partTicks)
		total.InputTokens = max(0, total.InputTokens-part.InputTokens)
		total.OutputTokens = max(0, total.OutputTokens-part.OutputTokens)
		total.CacheReadTokens = max(0, total.CacheReadTokens-part.CacheReadTokens)
		total.CacheCreationTokens = max(0, total.CacheCreationTokens-part.CacheCreationTokens)
		ticks = max(0, ticks-partTicks)
	}
	// Aggregate-only ticks can describe the same requests that the model
	// rows already price. Use the remainder only with unattributed tokens.
	if hasGrokTokens(total) {
		emit(total, ticks)
	}
}

func hasGrokTokens(t model.Turn) bool {
	return t.InputTokens+t.OutputTokens+t.CacheReadTokens+t.CacheCreationTokens > 0
}

// prefetched is one source decoded ahead of accounting: its lines, and the
// errors and mtime readLinesContext recorded for it.
type prefetched struct {
	lines   []obj
	part    model.Data
	missing bool
	done    chan struct{}
}

// decodeAhead decodes sources on four workers, at most eight ahead of the
// consumer, and returns take, which waits for source i. Every index must be
// taken once, in order.
func decodeAhead(ctx context.Context, a model.Agent, sources []string, start, end int64, refresh bool) (take func(i int) prefetched) {
	results := make([]prefetched, len(sources))
	for i := range results {
		results[i].done = make(chan struct{})
	}
	window := make(chan struct{}, 8)
	work := make(chan int)
	go func() {
		for i := range sources {
			window <- struct{}{}
			work <- i
		}
		close(work)
	}()
	for range 4 {
		go func() {
			for i := range work {
				r := &results[i]
				r.part = empty(start, end)
				if _, err := os.Stat(sources[i]); a == model.Grok && os.IsNotExist(err) {
					r.missing = true
				} else {
					r.lines = readLinesContext(ctx, &r.part, a, sources[i], refresh)
				}
				close(r.done)
			}
		}()
	}
	return func(i int) prefetched {
		<-results[i].done
		<-window
		r := results[i]
		results[i] = prefetched{} // let the decoded lines go after use
		return r
	}
}
