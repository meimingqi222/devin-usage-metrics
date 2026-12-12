package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
)

// grokEntry delegates to the shared selection: one deterministic entry, and
// never a foreign cursor::session object carrying the same token shape.
func grokEntry(d object) (string, object) {
	return credentialid.GrokEntry(d)
}
func fetch(ctx context.Context, a Account) (Result, error) {
	if a.Provider == "devin" {
		return fetchDevinAccount(ctx, a)
	}
	if isTencentProvider(a.Provider) {
		return fetchTencentQuota(ctx, a, true)
	}
	if isTraeProvider(a.Provider) {
		return fetchTraeQuota(ctx, a, true)
	}
	l, e := openLogin(a)
	if e != nil {
		return Result{}, e
	}
	if l.token == "" {
		if a.Provider == "codex" {
			return Result{Plan: "API MODE"}, nil
		}
		if a.Provider == "claude" {
			c := obj(l.d["claudeAiOauth"])
			if _, blanked := c["accessToken"]; blanked && str(c["accessToken"]) == "" && str(c["refreshToken"]) == "" {
				// Claude Code blanked its own file store after a failed
				// refresh (#91571). Only re-login repairs it; a bare
				// "missing access token" reads as our bug.
				return Result{}, errors.New("Claude login expired and the stored tokens were blanked; run claude /login to sign in again")
			}
		}
		return Result{}, errors.New("missing access token")
	}
	refreshed := false
	if a.Provider == "claude" && when(l.c[l.expiryKey]) != 0 && when(l.c[l.expiryKey]) <= time.Now().Unix()+300 && str(l.c[l.refreshKey]) != "" {
		refreshed = true
		if e = l.refresh(ctx); e != nil && when(l.c[l.expiryKey]) <= time.Now().Unix() {
			return Result{}, e
		}
	}
	reread := false
	for {
		h := bearer(l.token)
		usage, e := requestUsage(ctx, a.Provider, h)
		// Claude Code may have rotated the token since it was read.
		if status(e) == 401 && a.Provider == "claude" && !reread {
			reread = true
			if latest, err := loadAccount(a); err == nil && str(at(latest, "claudeAiOauth", l.tokenKey)) != "" && str(at(latest, "claudeAiOauth", l.tokenKey)) != l.token {
				l.d = latest
				l.c = obj(l.d["claudeAiOauth"])
				l.token = str(l.c[l.tokenKey])
				continue
			}
		}
		if status(e) == 401 && !refreshed && str(l.c[l.refreshKey]) != "" {
			refreshed = true
			if e = l.refresh(ctx); e != nil {
				return Result{}, e
			}
			continue
		}
		if e != nil {
			if a.Provider == "grok" && status(e) >= 400 && status(e) < 500 && status(e) != 401 && status(e) != 403 && status(e) != 408 && status(e) != 429 {
				return Result{Windows: []Window{{Label: "Weekly"}}}, nil
			}
			return Result{}, e
		}
		return finishUsage(ctx, a, usage, h)
	}
}

func fetchDevinAccount(ctx context.Context, a Account) (Result, error) {
	if strings.HasPrefix(a.source, devinCLISourcePrefix) {
		doc, err := devinCLIDoc()
		if err != nil {
			return Result{}, err
		}
		return fetchCLI(ctx, DevinAPIKey(doc))
	}
	if strings.HasPrefix(a.source, "stored:") {
		i, e := strconv.Atoi(strings.TrimPrefix(a.source, "stored:"))
		s := loadStore()
		if e != nil || i < 0 || i >= len(s.Devin) {
			return Result{}, errors.New("account no longer exists")
		}
		d := s.Devin[i]
		return fetchDevin(ctx, d.Cookie, d.Org)
	}
	doc, err := loadAccount(a)
	if err != nil {
		return Result{}, err
	}
	if token := DevinAPIKey(doc); token != "" {
		return fetchCLI(ctx, token)
	}
	return fetchDevin(ctx, str(doc["cookie"]), DevinOrg(doc))
}

// oauthLogin is a provider login read from its credential document: d is
// the document, c the entry holding the token, under provider-specific keys.
type oauthLogin struct {
	a                                      Account
	d, c                                   object
	entryKey                               string
	tokenKey, expiryKey, refreshKey, token string
}

func openLogin(a Account) (*oauthLogin, error) {
	d, e := loadAccount(a)
	if e != nil {
		return nil, e
	}
	l := &oauthLogin{a: a, d: d, c: d, tokenKey: "access_token", expiryKey: "expired", refreshKey: "refresh_token"}
	switch a.Provider {
	case "claude":
		l.c = obj(d["claudeAiOauth"])
		l.tokenKey, l.expiryKey, l.refreshKey = "accessToken", "expiresAt", "refreshToken"
	case "codex":
		// Codex keeps OAuth tokens under "tokens"; older/API documents are
		// flat. Accept both so switching does not depend on one shape.
		if tokens := obj(d["tokens"]); tokens != nil {
			l.c = tokens
		}
	case "grok":
		l.entryKey, l.c = grokEntry(d)
		l.tokenKey, l.expiryKey = "key", "expires_at"
	case "antigravity":
		if tok := obj(d["token"]); tok != nil {
			l.c = tok
		}
		l.expiryKey = "expiry_date"
	}
	if l.c == nil {
		return nil, errors.New("missing OAuth credentials")
	}
	l.token = str(l.c[l.tokenKey])
	if a.Provider == "antigravity" && str(l.c[l.refreshKey]) != "" {
		if cached := antigravityCachedToken(str(l.c[l.refreshKey])); cached != "" {
			l.token = cached
		}
	}
	return l, nil
}

// refresh gets a new access token and writes it back where the provider's
// own CLI keeps it. For Claude it first adopts a fresher token the CLI
// wrote meanwhile, and never overwrites a login the CLI has since rotated.
func (l *oauthLogin) refresh(ctx context.Context) error {
	a := l.a
	latest, source, le := loadAccountSource(a)
	if a.Provider == "claude" && le != nil {
		return le
	}
	if le == nil && a.Provider == "claude" {
		lc := obj(latest["claudeAiOauth"])
		if str(lc[l.tokenKey]) != l.token && (when(lc[l.expiryKey]) == 0 || when(lc[l.expiryKey]) > time.Now().Unix()+300) {
			l.d, l.c = latest, lc
			l.token = str(l.c[l.tokenKey])
			return nil
		}
		l.d, l.c = latest, lc
	}
	rt := str(l.c[l.refreshKey])
	if rt == "" {
		return errors.New("no refresh token; sign in again")
	}
	v, er := refreshToken(ctx, a.Provider, l.c, rt)
	if er != nil {
		var he *httpError
		if a.Provider == "claude" && errors.As(er, &he) && (he.status == 400 || he.status == 401) && invalidGrant(he.body) {
			latest, le := loadAccount(a)
			lc := obj(latest["claudeAiOauth"])
			if le == nil && str(lc[l.refreshKey]) != "" && str(lc[l.refreshKey]) != rt {
				l.d, l.c = latest, lc
				l.token = str(l.c[l.tokenKey])
				return nil
			}
			return errors.New("Session expired (invalid_grant); run claude to sign in again")
		}
		return er
	}
	l.token = str(v["access_token"])
	if l.token == "" {
		return errors.New("refresh response missing access_token")
	}
	c := l.c
	c[l.tokenKey] = l.token
	if s := str(v["refresh_token"]); s != "" {
		c[l.refreshKey] = s
	}
	if s := str(v["id_token"]); s != "" {
		c["id_token"] = s
	}
	exp := time.Now().Unix() + int64(num(v["expires_in"]))
	if a.Provider == "antigravity" {
		antigravitySaveToken(str(c[l.refreshKey]), l.token, exp)
	}
	switch a.Provider {
	case "claude", "antigravity":
		c[l.expiryKey] = exp * 1000
	case "codex":
		c[l.expiryKey] = time.Unix(exp, 0).UTC().Format(time.RFC3339)
		l.d["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	case "grok":
		if num(c[l.expiryKey]) > 1e12 {
			c[l.expiryKey] = exp * 1000
		} else {
			c[l.expiryKey] = exp
		}
	}
	if a.Provider == "claude" {
		current, ce := loadAccount(Account{Provider: a.Provider, source: source})
		if ce != nil || str(at(current, "claudeAiOauth", l.refreshKey)) != rt {
			return nil
		}
		oauth := obj(current["claudeAiOauth"])
		for _, k := range []string{l.tokenKey, l.refreshKey, l.expiryKey} {
			oauth[k] = c[k]
		}
		l.d = current
		if strings.HasPrefix(source, "keychain:") {
			_ = keyWrite("Claude Code-credentials", l.d)
		} else {
			_ = atomicWrite(source, l.d)
		}
		return nil
	}
	if a.Provider == "grok" {
		l.d[l.entryKey] = c
	}
	if !strings.HasPrefix(a.source, "keychain:") && filepath.Ext(a.source) != ".vscdb" {
		// Another login or a switch may have replaced the live document
		// while the refresh was in flight. Only write back the same login.
		if current, _, ce := loadAccountSource(a); ce != nil || refreshTokenOf(a.Provider, current) != rt {
			return nil
		}
		_ = a.WriteCredential(l.d)
	}
	return nil
}

// refreshTokenOf is the token a provider's document rotates on refresh.
func refreshTokenOf(provider string, d object) string {
	switch provider {
	case "claude":
		return str(at(d, "claudeAiOauth", "refreshToken"))
	case "codex":
		if token := str(at(d, "tokens", "refresh_token")); token != "" {
			return token
		}
		return str(d["refresh_token"])
	case "grok":
		_, entry := grokEntry(d)
		return str(entry["refresh_token"])
	case "antigravity":
		if token := obj(d["token"]); token != nil {
			return str(token["refresh_token"])
		}
		return str(d["refresh_token"])
	}
	return ""
}

func antigravityUserAgent() string {
	arch := runtime.GOARCH
	osName := runtime.GOOS
	return fmt.Sprintf("antigravity/hub/4.5.0 (aidev_client; os_type=%s; arch=%s; cl=998881661)", osName, arch)
}

// requestUsage asks a provider for its quota, as its own CLI does; h is
// completed with the provider's client headers.
func requestUsage(ctx context.Context, provider string, h map[string]string) (object, error) {
	switch provider {
	case "claude":
		h["anthropic-beta"] = "oauth-2025-04-20"
		h["User-Agent"] = "claude-cli/2.1.294 (external, cli)"
		return jsonRequest(ctx, "GET", anthropicOrigin+claudeUsagePath, "", h, false)
	case "codex":
		h["User-Agent"] = "codex-tui/0.149.1 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.149.1)"
		return jsonRequest(ctx, "GET", "https://chatgpt.com/backend-api/wham/usage", "", h, false)
	case "grok":
		h["x-xai-token-auth"] = "xai-grok-cli"
		h["x-grok-client-version"] = "0.2.91"
		h["User-Agent"] = "grok-pager/0.2.91 grok-shell/0.2.91 (windows; x86_64)"
		return jsonRequest(ctx, "GET", "https://cli-chat-proxy.grok.com/v1/billing?format=credits", "", h, false)
	case "antigravity":
		// The official hub UA is version-gated: older values hide Gemini 4
		// Argon from both the model list and its model-level quota.
		ua := antigravityUserAgent()
		h["User-Agent"] = ua
		h["x-goog-api-client"] = ua
		return jsonRequest(ctx, "POST", "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary", "{}", h, false)
	}
	return nil, errors.New("unsupported provider")
}

// finishUsage turns a provider's usage answer into a Result, with the
// follow-up reads some providers need (plan, reset grants, billing).
func finishUsage(ctx context.Context, a Account, usage object, h map[string]string) (Result, error) {
	switch a.Provider {
	case "claude":
		plan := ""
		p, profileErr := jsonRequest(ctx, "GET", anthropicOrigin+"/api/oauth/profile", "", h, false)
		if at(p, "account", "has_claude_max") == true {
			plan = "Max"
		} else if at(p, "account", "has_claude_pro") == true {
			plan = "Pro"
		} else if strings.EqualFold(str(at(p, "organization", "organization_type")), "claude_team") && strings.EqualFold(str(at(p, "organization", "subscription_status")), "active") {
			plan = "Team"
		}
		r := ParseClaudeUsage(usage, plan)
		if status(profileErr) == 429 {
			return r, profileErr
		}
		var err error
		r.Reset, err = claudeResetGrants(ctx, a.source, h)
		return r, err
	case "codex":
		return ParseCodexUsage(usage, str(usage["plan_type"])), nil
	case "grok":
		m, _ := jsonRequest(ctx, "GET", "https://cli-chat-proxy.grok.com/v1/billing", "", h, false)
		return ParseGrokBilling(usage, m), nil
	case "antigravity":
		r := ParseAntigravityQuota(usage)
		// The summary endpoint omits model-only pools (notably Gemini 4
		// Argon). The model list carries their quotaInfo; merge it when the
		// summary has no matching group.
		if models, err := jsonRequest(ctx, "POST", "https://daily-cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels", "{}", h, false); err == nil {
			r.Windows = append(r.Windows, antigravityModelWindows(models, r.Windows)...)
		}
		return r, nil
	}
	return ParseAntigravityQuota(usage), nil
}
func invalidGrant(body string) bool {
	var v object
	if json.Unmarshal([]byte(body), &v) != nil {
		return false
	}
	return str(v["error"]) == "invalid_grant" || str(v["error_description"]) == "invalid_grant" || str(at(v, "error", "type")) == "invalid_grant" || str(at(v, "error", "code")) == "invalid_grant"
}
func refreshToken(ctx context.Context, p string, c object, rt string) (object, error) {
	u := ""
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}}
	h := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json"}
	switch p {
	case "claude":
		b, _ := json.Marshal(object{"client_id": "9d1c250a-e61b-44d9-88ed-5944d1962f5e", "grant_type": "refresh_token", "refresh_token": rt, "scope": "user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload"})
		h["Content-Type"] = "application/json"
		h["User-Agent"] = "axios/1.15.2"
		return jsonRequest(ctx, "POST", "https://platform.claude.com/v1/oauth/token", string(b), h, true)
	case "codex":
		u = "https://auth.openai.com/oauth/token"
		form.Set("client_id", "app_EMoamEEZ73f0CkXaXp7hrann")
		form.Set("scope", "openid profile email")
	case "grok":
		issuer := strings.TrimRight(str(c["oidc_issuer"]), "/")
		if issuer == "" {
			issuer = "https://auth.x.ai"
		}
		u = issuer + "/oauth2/token"
		d, _ := jsonRequest(ctx, "GET", issuer+"/.well-known/openid-configuration", "", nil, false)
		if x, er := url.Parse(str(d["token_endpoint"])); er == nil && x.Scheme == "https" && (x.Hostname() == "x.ai" || strings.HasSuffix(x.Hostname(), ".x.ai")) {
			u = x.String()
		}
		id := str(c["oidc_client_id"])
		if id == "" {
			id = "b1a00492-073a-47ea-816f-4c329264a828"
		}
		form.Set("client_id", id)
	case "antigravity":
		u = "https://oauth2.googleapis.com/token"
		id, secret := os.Getenv("ANTIGRAVITY_CLIENT_ID"), os.Getenv("ANTIGRAVITY_CLIENT_SECRET")
		if id == "" || secret == "" {
			id, secret = antigravityClient()
		}
		form.Set("client_id", id)
		form.Set("client_secret", secret)
	}
	return jsonRequest(ctx, "POST", u, form.Encode(), h, true)
}
func findOrg(v any) string {
	if s := str(v); strings.HasPrefix(s, "org-") {
		return s
	}
	for _, x := range arr(v) {
		if s := findOrg(x); s != "" {
			return s
		}
	}
	keys := []string{}
	for k := range obj(v) {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s := findOrg(obj(v)[k]); s != "" {
			return s
		}
	}
	return ""
}
func DiscoverDevinOrg(ctx context.Context, cookie string) (string, error) {
	v, e := jsonRequest(ctx, "GET", "https://app.devin.ai/api/organizations", "", map[string]string{"Cookie": cookie, "Accept": "application/json"}, false)
	if e != nil {
		return "", e
	}
	s := findOrg(v)
	if s == "" {
		return "", errors.New("no org found in organizations")
	}
	return s, nil
}
func fetchDevin(ctx context.Context, cookie, org string) (Result, error) {
	if org == "" {
		var e error
		org, e = DiscoverDevinOrg(ctx, cookie)
		if e != nil {
			return Result{}, e
		}
	}
	h := map[string]string{"Cookie": cookie, "Accept": "application/json"}
	base := "https://app.devin.ai/api/" + url.PathEscape(org) + "/billing/"
	v, e := jsonRequest(ctx, "GET", base+"quota/usage", "", h, false)
	if e != nil {
		return Result{}, e
	}
	s, _ := jsonRequest(ctx, "GET", base+"status", "", h, false)
	return ParseDevinQuota(v, str(s["plan_slug"])), nil
}

func ParseClaudeUsage(v object, plan string) Result {
	r := Result{Plan: plan}
	for _, k := range []string{"five_hour", "seven_day", "seven_day_oauth_apps", "seven_day_opus", "seven_day_sonnet"} {
		w := obj(v[k])
		if _, ok := w["utilization"].(float64); !ok {
			continue
		}
		label := map[string]string{"five_hour": "5h", "seven_day": "7d", "seven_day_oauth_apps": "7d OAuth apps", "seven_day_opus": "7d Opus", "seven_day_sonnet": "7d Sonnet"}[k]
		reset := when(w["resets_at"])
		if reset == 0 {
			delta := int64(7 * 86400)
			if k == "five_hour" {
				delta = 5 * 3600
			}
			reset = time.Now().Unix() + delta
		}
		r.Windows = append(r.Windows, Window{label, num(w["utilization"]), reset})
	}
	x := obj(v["extra_usage"])
	if x["is_enabled"] == true {
		if n, ok := x["used_credits"].(float64); ok {
			r.Extra, r.ExtraKind = fmt.Sprintf("$%.2f", n), ExtraSpend
			if l, ok := x["monthly_limit"].(float64); ok {
				r.Extra += fmt.Sprintf(" / $%.2f", l)
			}
		}
	}
	return r
}
func codexWindow(v any) (Window, bool) {
	w := obj(v)
	p, ok := w["used_percent"].(float64)
	if !ok {
		return Window{}, false
	}
	s := num(w["limit_window_seconds"])
	label := "Weekly"
	switch {
	case s >= 16000 && s < 20000:
		label = "5h"
	case s >= 600000 && s < 610000:
		label = "7d"
	case s >= 2400000 && s < 2800000:
		label = "Monthly"
	}
	reset := when(w["reset_at"])
	if reset == 0 {
		if n, ok := w["reset_after_seconds"].(float64); ok {
			reset = time.Now().Unix() + int64(n)
		}
	}
	return Window{label, p, reset}, true
}
func ParseCodexUsage(v object, plan string) Result {
	r := Result{Plan: plan}
	for _, k := range []string{"primary_window", "secondary_window"} {
		if w, ok := codexWindow(at(v, "rate_limit", k)); ok {
			r.Windows = append(r.Windows, w)
		}
	}
	for _, x := range arr(v["additional_rate_limits"]) {
		if w, ok := codexWindow(at(x, "rate_limit")); ok {
			w.Label = str(at(x, "limit_name"))
			if w.Label == "" {
				w.Label = "limit"
			}
			r.Windows = append(r.Windows, w)
		}
	}
	return r
}
func ParseDevinQuota(v object, plan string) Result {
	r := Result{Plan: plan}
	for _, k := range []string{"daily", "weekly"} {
		if k == "daily" && v["hide_daily_quota"] == true {
			continue
		}
		if n, ok := v[k+"_percentage"].(float64); ok {
			label := "Daily"
			if k == "weekly" {
				label = "Weekly"
			}
			r.Windows = append(r.Windows, Window{label, 100 - n, when(v[k+"_reset_at"])})
		}
	}
	if n := num(v["overage_balance"]); n > 0 {
		r.Extra, r.ExtraKind = fmt.Sprintf("%.2f ACU", n), ExtraBalance
	}
	return r
}
func either(v object, a, b string) any {
	if x, ok := v[a]; ok {
		return x
	}
	return v[b]
}
func cents(v any) (float64, bool) {
	if m := obj(v); m != nil {
		n, ok := m["val"].(float64)
		return n / 100, ok
	}
	n, ok := v.(float64)
	return n, ok
}
func ParseGrokBilling(v, m object) Result {
	r := Result{}
	c := obj(v["config"])
	if n, ok := either(c, "creditUsagePercent", "credit_usage_percent").(float64); ok {
		p := obj(either(c, "currentPeriod", "current_period"))
		kind := strings.ToLower(strings.TrimPrefix(str(p["type"]), "USAGE_PERIOD_TYPE_"))
		if kind == "" {
			kind = "weekly"
		}
		r.Plan = kind
		label := "Weekly"
		if kind == "monthly" {
			label = "Monthly"
		}
		r.Windows = append(r.Windows, Window{label, n, when(p["end"])})
	}
	c = obj(m["config"])
	l, lok := cents(either(c, "monthlyLimit", "monthly_limit"))
	u, uok := cents(c["used"])
	if lok && uok && l > 0 {
		r.Windows = append(r.Windows, Window{"Monthly", min(999, u/l*100), when(either(c, "billingPeriodEnd", "billing_period_end"))})
	}
	return r
}

// antigravityModelWindows adds the pools the summary endpoint does not list,
// as Gemini 4 Argon's once was, once per pool. A model's quotaInfo is the
// window of its group that runs out first, so a model reporting a summary
// window's figures is that window seen again, not a pool of its own. Models
// that share figures no summary window has share a pool, and their one
// window is named after them.
func antigravityModelWindows(v object, have []Window) []Window {
	models := obj(v["models"])
	ids := make([]string, 0, len(models))
	for id := range models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	type pool struct {
		window Window
		names  []string
	}
	var pools []pool
	for _, id := range ids {
		m := obj(models[id])
		name := str(m["displayName"])
		label := strings.ToLower(id + " " + name)
		if !strings.Contains(label, "argon") && !strings.Contains(label, "gemini-4") && !strings.Contains(label, "gemini 4") {
			continue
		}
		q := obj(m["quotaInfo"])
		frac, ok := q["remainingFraction"].(float64)
		if !ok {
			continue
		}
		if at := strings.Index(name, " ("); at > 0 {
			name = name[:at]
		}
		if name == "" {
			name = id
		}
		w := Window{name, max(0, min(999, (1-frac)*100)), when(q["resetTime"])}
		if antigravitySummaryLists(w, name, have) {
			continue
		}
		same := -1
		for i := range pools {
			if sameAntigravityPool(pools[i].window, w) {
				same = i
				break
			}
		}
		if same < 0 {
			pools = append(pools, pool{w, []string{name}})
		} else if !slices.Contains(pools[same].names, name) {
			pools[same].names = append(pools[same].names, name)
		}
	}
	out := make([]Window, 0, len(pools))
	for _, p := range pools {
		p.window.Label = antigravityPoolName(p.names)
		out = append(out, p.window)
	}
	return out
}

// antigravitySummaryLists reports whether the summary already shows a
// model's pool: a window named after the model, or one with its figures.
func antigravitySummaryLists(w Window, model string, have []Window) bool {
	model = strings.ToLower(model)
	for _, s := range have {
		if strings.Contains(strings.ToLower(s.Label), model) || sameAntigravityPool(s, w) {
			return true
		}
	}
	return false
}

// sameAntigravityPool reports whether two windows are one pool read twice.
// The summary and the model list are two reads a moment apart, so the share
// used may have moved by a point. A window that has not started has no reset
// time in one answer and the next window's in the other.
func sameAntigravityPool(a, b Window) bool {
	return math.Abs(a.UsedPercent-b.UsedPercent) < 1 && (a.ResetsAt == b.ResetsAt || a.ResetsAt == 0 || b.ResetsAt == 0)
}

// antigravityPoolName names a pool after the models that draw on it: one by
// its name, two by both, and more by the first and a count.
func antigravityPoolName(names []string) string {
	switch len(names) {
	case 1:
		return names[0]
	case 2:
		return names[0] + ", " + names[1]
	}
	return fmt.Sprintf("%s +%d", names[0], len(names)-1)
}

func ParseAntigravityQuota(v object) Result {
	r := Result{}
	for _, g := range arr(v["groups"]) {
		for _, b := range arr(at(g, "buckets")) {
			label := str(at(b, "window"))
			if label == "weekly" {
				label = "Weekly"
			}
			remaining := 1.0
			if n, ok := at(b, "remainingFraction").(float64); ok {
				remaining = n
			}
			r.Windows = append(r.Windows, Window{str(at(g, "displayName")) + " – " + label, max(0, min(999, (1-remaining)*100)), when(at(b, "resetTime"))})
		}
	}
	return r
}
