// Package pricing supplies offline-first USD per-million-token quotes.
package pricing

import (
	"embed"
	"encoding/json"
	"math"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/model"
)

//go:embed *.json
var snapshots embed.FS

type Price struct {
	Input             float64 `json:"i"`
	Output            float64 `json:"o"`
	CacheRead         float64 `json:"cr"`
	CacheWrite        float64 `json:"cw"`
	Context           uint64  `json:"ctx"`
	Label             string  `json:"l"`
	Source            string  `json:"source"`
	SourceModel       string  `json:"source_model"`
	MissingCacheRead  bool    `json:"missing_cache_read"`
	MissingCacheWrite bool    `json:"missing_cache_write"`
	Tiers             []Tier  `json:"tiers"`
}
type Tier struct {
	Above             uint64  `json:"above"`
	Input             float64 `json:"i"`
	Output            float64 `json:"o"`
	CacheRead         float64 `json:"cr"`
	CacheWrite        float64 `json:"cw"`
	MissingCacheRead  bool    `json:"missing_cache_read"`
	MissingCacheWrite bool    `json:"missing_cache_write"`
}

func (p Price) ForPrompt(prompt float64) Price {
	var best uint64
	for _, t := range p.Tiers {
		if prompt > float64(t.Above) && t.Above >= best {
			best = t.Above
			p.Input = t.Input
			p.Output = t.Output
			p.CacheRead = t.CacheRead
			p.CacheWrite = t.CacheWrite
			p.MissingCacheRead = t.MissingCacheRead
			p.MissingCacheWrite = t.MissingCacheWrite
		}
	}
	return p
}
func (p Price) SupportsCacheUsage(read, write float64) bool {
	return (read <= 0 || !p.MissingCacheRead) && (write <= 0 || !p.MissingCacheWrite)
}
func (p Price) Cost(input, output, cached, write float64) float64 {
	p = p.ForPrompt(input + cached + write)
	return (input*p.Input + output*p.Output + cached*p.CacheRead + write*p.CacheWrite) / 1e6
}
func (p Price) Total(input, output, cached, write float64) float64 {
	return p.Cost(input, output, cached, write)
}

var mu sync.RWMutex
var api, pro, legacy map[string]Price
var catalogRevision uint64

func init() {
	api = embedded("models-dev-pricing.json")
	pro = embedded("devin-pro-pricing.json")
	legacy = embedded("devin-model-pricing.json")
	if disabled() {
		return
	}
	api = cachedCatalog("DEVIN_USAGE_MODELS_PATH", "models-dev.json", parseCatalog, api)
	pro = cachedCatalog("DEVIN_USAGE_PRO_PRICING_PATH", "devin-pro-models.md", parsePro, pro)
}

// cachedCatalog overlays a downloaded catalog on the embedded snapshot.
//
// A test binary uses the snapshot unless the test names a file: the same
// fixture is otherwise priced on a machine with a fresh cache and renders
// "unknown (no pricing match)" on one whose cached catalog is older or lacks
// the bare alias, which makes the suite depend on the developer's machine.
// An explicit DEVIN_USAGE_MODELS_PATH still wins, so a test that wants a
// catalog can ask for one.
func cachedCatalog(env, name string, parse func([]byte) (map[string]Price, error), fallback map[string]Price) map[string]Price {
	if testing.Testing() && strings.TrimSpace(os.Getenv(env)) == "" {
		return fallback
	}
	b, err := os.ReadFile(cachePath(env, name))
	if err != nil {
		return fallback
	}
	m, err := parse(b)
	if err != nil {
		return fallback
	}
	return m
}
func embedded(name string) map[string]Price {
	b, _ := snapshots.ReadFile(name)
	var m map[string]Price
	_ = json.Unmarshal(b, &m)
	return m
}

var dateSuffix = regexp.MustCompile(`(-[0-9]{8}|-[0-9]{4}-[0-9]{2}-[0-9]{2})$`)
var gptVersion = regexp.MustCompile(`^gpt-([0-9]+)-([0-9]+)(.*)$`)
var fireworksP = regexp.MustCompile(`([a-z0-9])p([0-9])`)

func bare(s string) string { return s[strings.LastIndex(s, "/")+1:] }
func normalize(s string) string {
	for _, prefix := range []string{"accounts/fireworks/models/", "fireworks/", "fireworks-ai/"} {
		if strings.HasPrefix(s, prefix) {
			return "fireworks-ai/" + fireworksP.ReplaceAllString(strings.TrimPrefix(s, prefix), "${1}.${2}")
		}
	}
	id := bare(s)
	prefix := strings.TrimSuffix(s, id)
	if strings.HasPrefix(id, "gk-") {
		id = "grok-" + strings.TrimPrefix(id, "gk-")
	}
	// Grok Build logs coding SKUs as grok-4.6-build; that is the same
	// product as grok-4.6, not a distinct rate table.
	if strings.HasPrefix(id, "grok-") && strings.HasSuffix(id, "-build") {
		id = strings.TrimSuffix(id, "-build")
	}
	return prefix + gptVersion.ReplaceAllString(id, "gpt-${1}.${2}${3}")
}
func effort(s string) bool {
	for _, v := range []string{"-low", "-medium", "-high", "-xhigh", "-max", "-thinking", "-think", " low", " medium", " high", " xhigh", " max", " low thinking", " medium thinking", " high thinking", " xhigh thinking", " max thinking"} {
		if s == v {
			return true
		}
	}
	if strings.HasPrefix(s, "-thinking:") {
		s = strings.TrimPrefix(s, "-thinking:")
		return s != "" && strings.Trim(s, "0123456789") == ""
	}
	return false
}
func lookup(m map[string]Price, s string) (Price, bool) {
	if p, ok := m[s]; ok {
		return p, true
	}
	s = normalize(s)
	if p, ok := m[s]; ok {
		return p, true
	}
	s = dateSuffix.ReplaceAllString(s, "")
	if p, ok := m[s]; ok {
		return p, true
	}
	for i := len(s) - 1; i > 0; i-- {
		if effort(s[i:]) {
			b := bare(s[:i])
			if strings.HasPrefix(b, "gpt-") || strings.HasPrefix(b, "claude-") || strings.HasPrefix(b, "gemini-") {
				if p, ok := m[s[:i]]; ok {
					return p, true
				}
			}
		}
	}
	// Agent-local routing prefixes (DimAgent grok-build/, custom-provider/,
	// OpenCode custom ids) are not models.dev billing channels. Fall back
	// to the remainder as an origin alias. A prefix that already exists as
	// a catalog provider keeps its channel identity, even if this model is
	// missing from that channel.
	if i := strings.IndexByte(s, '/'); i > 0 {
		rest := s[i+1:]
		if rest != "" && !catalogProvider(m, s[:i]) {
			return lookup(m, rest)
		}
	}
	return Price{}, false
}

func catalogProvider(m map[string]Price, prefix string) bool {
	if prefix == "" {
		return false
	}
	if _, ok := m[prefix]; ok {
		return true
	}
	want := prefix + "/"
	for k := range m {
		if strings.HasPrefix(k, want) {
			return true
		}
	}
	return false
}

// Lookup inspects quotes, including legacy Devin labels. Cost always selects the billing channel explicitly.
func Lookup(name string) (price Price, found bool) {
	mu.RLock()
	defer mu.RUnlock()
	defer func() { price.Tiers = append([]Tier(nil), price.Tiers...) }()
	s := strings.ToLower(strings.TrimSpace(name))
	if p, ok := legacy[s]; ok {
		return p, true
	}
	if p, ok := lookup(api, s); ok {
		return p, true
	}
	return labelLookup(legacy, s)
}
func labelLookup(m map[string]Price, s string) (Price, bool) {
	var result Price
	best := -1
	for _, p := range m {
		l := strings.ToLower(p.Label)
		if l != "" && (s == l || (strings.HasPrefix(s, l) && effort(s[len(l):]))) && len(l) > best {
			result = p
			best = len(l)
		}
	}
	return result, best >= 0
}
func devin(s string) (Price, bool) {
	s = bare(s)
	if p, ok := pro[s]; ok {
		return p, true
	}
	if p, ok := pro[strings.ReplaceAll(s, ".", "-")]; ok {
		return p, true
	}
	return labelLookup(pro, s)
}
func valid(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

// Cost prices one request. Adaptive requests use the router's rate.
// Valid recorded billing (including zero) otherwise takes precedence,
// except Grok's costUsdTicks, which are an internal estimate rather than
// an API invoice: catalog quotes win when the model can be priced.
func Cost(t model.Turn, fallbackModel string) (float64, bool) {
	return costResolved(t, fallbackModel, resolve)
}

func costResolved(t model.Turn, fallbackModel string, resolveFn func(model.Agent, string) (Price, bool)) (float64, bool) {
	recorded := !t.IsAdaptive() && t.RecordedCost != nil && valid(*t.RecordedCost)
	if recorded && t.Agent != model.Grok {
		return *t.RecordedCost, true
	}
	p, ok := resolveFn(t.Agent, costModel(t, fallbackModel))
	if cost, priced := costWithPrice(t, p, ok); priced {
		return cost, true
	}
	if recorded {
		return *t.RecordedCost, true
	}
	return 0, false
}

func costModel(t model.Turn, fallback string) string {
	if t.BillingModel != "" {
		return t.BillingModel
	}
	if t.Model != "" {
		return t.Model
	}
	return fallback
}

func resolve(agent model.Agent, name string) (Price, bool) {
	mu.RLock()
	defer mu.RUnlock()
	return resolveLocked(agent, name)
}

// Caller holds mu; catalog replacement and lookup share the same lock.
func resolveLocked(agent model.Agent, name string) (Price, bool) {
	s := strings.ToLower(strings.TrimSpace(name))
	var p Price
	var ok bool
	if agent == model.Devin || (agent == model.Omp && strings.HasPrefix(s, "devin/")) {
		p, ok = devin(s)
		if !ok {
			// A model missing from the Pro table (new Devin models such as
			// gemini-4-neon-high, or OMP-routed Devin requests) can still
			// exist in the API catalog. The Pro rate wins whenever listed.
			p, ok = lookup(api, s)
		}
	} else {
		p, ok = lookup(api, s)
	}
	if !ok && agent == model.Antigravity {
		p, ok = antigravityAlias(s)
	}
	return p, ok
}

// antigravityFamilies bill any unknown variant as the base model, except
// variants that are separate products with their own prices.
var antigravityFamilies = []struct {
	base       string
	restricted []string
}{
	{"gemini-3.8-flash", []string{"lite", "tts", "cyber"}},
	{"gemini-4-argon", nil},
}

// antigravityAlias prices Antigravity's internal labels. It tags builds with
// -trial / -exp, effort levels (gemini-4-neon-high/-low) and one-letter
// rollout arms (gemini-4-argon-c, gemini-3-flash-a, gemini-3.7-flash-exp-a);
// those bill as the base model.
// Google lists some of them only as -preview (gemini-3-flash-preview).
// Caller holds mu.
func antigravityAlias(s string) (Price, bool) {
	find := func(base string) (Price, bool) {
		if p, ok := lookup(api, base); ok {
			return p, true
		}
		if p, ok := lookup(api, base+"-preview"); ok {
			return p, true
		}
		// Google lists the helium codename without its generation
		// number (gemini-helium), while Antigravity calls it
		// gemini-4-helium. The reseller-only gemini-4-helium quotes
		// disagree on price, so they never become a bare alias;
		// dropping the generation segment reaches the google quote.
		if rest, ok := strings.CutPrefix(bare(base), "gemini-"); ok {
			if i := strings.IndexByte(rest, '-'); i > 0 && rest[i+1:] != "" && strings.Trim(rest[:i], "0123456789") == "" {
				if p, ok := lookup(api, "gemini-"+rest[i+1:]); ok {
					return p, true
				}
				return lookup(api, "gemini-"+rest[i+1:]+"-preview")
			}
		}
		return Price{}, false
	}
	if p, ok := find(s); ok {
		return p, true
	}
	for base := s; ; {
		i := strings.LastIndexByte(base, '-')
		if i <= 0 || !antigravityTag(base[i+1:]) {
			break
		}
		base = base[:i]
		if p, ok := find(base); ok {
			return p, true
		}
	}
	// Gemini codename labels carry arbitrary build tail segments
	// (gemini-4-neon-unknown-xyz, ...-sonar, date pins): strip segments
	// until a catalogued base appears. Product segments are never crossed,
	// and a stripped label never lands on a restricted product (the flash
	// lite/tts/cyber variants keep their own price or none).
	if strings.HasPrefix(s, "gemini-") {
		for base := s; ; {
			i := strings.LastIndexByte(base, '-')
			if i <= 0 || geminiProductSegment(base[i+1:]) {
				break
			}
			base = base[:i]
			if j := strings.LastIndexByte(base, '-'); j >= 0 && antigravityRestricted(base[j+1:]) {
				break
			}
			if p, ok := find(base); ok {
				return p, true
			}
		}
	}
	for _, f := range antigravityFamilies {
		suffix, ok := strings.CutPrefix(s, f.base+"-")
		if !ok || suffix == "" {
			continue
		}
		restricted := false
		for _, r := range f.restricted {
			restricted = restricted || suffix == r || strings.HasPrefix(suffix, r+"-")
		}
		if !restricted {
			return lookup(api, f.base)
		}
	}
	return Price{}, false
}

func antigravityTag(s string) bool {
	switch s {
	case "trial", "exp", "preview", "low", "medium", "high", "xhigh", "max", "thinking":
		return true
	}
	return len(s) == 1 && s[0] >= 'a' && s[0] <= 'z'
}

// geminiProductSegment reports tail segments that name a distinct product
// or pricing tier rather than a build of the base model; alias stripping
// must not cross them to reach a cheaper base.
func geminiProductSegment(s string) bool {
	switch s {
	case "lite", "tts", "cyber", "image", "live", "audio", "fast", "contributor", "transcribe", "customtools", "latest", "pro", "flash":
		return true
	}
	return false
}

func antigravityRestricted(s string) bool {
	switch s {
	case "lite", "tts", "cyber":
		return true
	}
	return false
}

func costWithPrice(t model.Turn, p Price, ok bool) (float64, bool) {
	if !ok {
		return 0, false
	}
	i, o, r, w := t.InputTokens, t.OutputTokens, t.CacheReadTokens, t.CacheCreationTokens
	if t.Agent == model.Claude && (t.CacheCreation5mTokens > 0 || t.CacheCreation1hTokens > 0) {
		p = p.ForPrompt(i + r + t.CacheCreation5mTokens + t.CacheCreation1hTokens)
		if !p.SupportsCacheUsage(r, t.CacheCreation5mTokens) {
			return 0, false
		}
		return (i*p.Input + o*p.Output + r*p.CacheRead + t.CacheCreation5mTokens*p.CacheWrite + t.CacheCreation1hTokens*p.Input*2) / 1e6, true
	}
	p = p.ForPrompt(i + r + w)
	// Google and DeepSeek quote cache-hit and cache-miss input rates rather
	// than a cache-write premium; estimate first processing at the input rate
	// rather than leaving the turn unpriced.
	if p.MissingCacheWrite && ((t.Agent == model.Antigravity && p.Source == "google") || p.Source == "deepseek") {
		i += w
		w = 0
	}
	if t.Agent != model.Devin && !p.SupportsCacheUsage(r, w) {
		return 0, false
	}
	return p.Cost(i, o, r, w), true
}
