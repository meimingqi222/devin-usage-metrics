package quota

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/sqlite"
)

type localTransport struct {
	base *url.URL
	next http.RoundTripper
}

func (l localTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	u := *r.URL
	u.Scheme = l.base.Scheme
	u.Host = l.base.Host
	r.URL = &u
	return l.next.RoundTrip(r)
}
func fixtureHome(t *testing.T) {
	t.Helper()
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	t.Setenv("APPDATA", filepath.Join(h, ".config"))
	t.Setenv("LOCALAPPDATA", filepath.Join(h, "local"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, ".config"))
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Cleanup(ForgetTestCredential)
	registry.Lock()
	registry.m = map[string]*entry{}
	registry.Unlock()
	claudeGrants.Lock()
	claudeGrants.m = map[string]claudeGrantsCheck{}
	claudeGrants.Unlock()
}
func fixture(t *testing.T, p, data string) {
	t.Helper()
	p = homePath(p)
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
}
func localServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	old := client
	client = &http.Client{Transport: localTransport{u, http.DefaultTransport}}
	t.Cleanup(func() { client = old })
}
func TestDiscoveryAndPrivateStore(t *testing.T) {
	fixtureHome(t)
	for p, data := range map[string]string{".claude/.credentials.json": `{"claudeAiOauth":{"accessToken":"fixture-secret","emailAddress":"a@example.test"}}`, ".codex/auth.json": `{"OPENAI_API_KEY":"fixture-secret"}`, ".grok/auth.json": `{"issuer":{"key":"fixture-secret","refresh_token":"r"}}`, ".gemini/oauth_creds.json": `{"access_token":"fixture-secret"}`} {
		fixture(t, p, data)
	}
	if KeychainAllowed() {
		t.Fatal("consent must default false")
	}
	if e := SetKeychainAllowed(true); e != nil {
		t.Fatal(e)
	}
	if !KeychainAllowed() {
		t.Fatal("preference not saved")
	}
	if e := saveDevinAccount("manual", "fixture-secret", "org-test"); e != nil {
		t.Fatal(e)
	}
	a := Discover(false)
	if len(a) != 5 {
		t.Fatalf("accounts: %v", a)
	}
	b, _ := json.Marshal(a)
	if strings.Contains(string(b), "fixture-secret") || strings.Contains(fmt.Sprintf("%#v", a), "fixture-secret") {
		t.Fatal("credential leak")
	}
	s, e := os.Stat(configPath("quota-accounts.json"))
	if e != nil || (runtime.GOOS != "windows" && s.Mode().Perm() != 0600) {
		t.Fatal("store must be private")
	}
	if e := RemoveDevinAccount(0); e != nil {
		t.Fatal(e)
	}
	if len(Discover(false)) != 4 {
		t.Fatal("remove failed")
	}
}
func TestFetchCacheForceCooldownAndClone(t *testing.T) {
	fixtureHome(t)
	fixture(t, ".codex/auth.json", `{"access_token":"fake"}`)
	calls := 0
	limited := false
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/backend-api/wham/usage" || r.Header.Get("Authorization") != "Bearer fake" {
			t.Error("request contract")
		}
		if limited {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"secret":"never render"}`)
			return
		}
		fmt.Fprint(w, `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":25,"limit_window_seconds":18000,"reset_at":1788163200000}}}`)
	})
	a := Discover(false)[0]
	ctx := context.Background()
	r, e := Fetch(ctx, a, false)
	if e != nil || r.Plan != "pro" || len(r.Windows) != 1 || r.Windows[0].ResetsAt != 1788163200 {
		t.Fatalf("%+v %v", r, e)
	}
	r.Windows[0].UsedPercent = 99
	r, e = Fetch(ctx, a, false)
	if e != nil || r.Windows[0].UsedPercent != 25 || calls != 1 {
		t.Fatal("cache alias or miss")
	}
	limited = true
	r, e = Fetch(ctx, a, true)
	if e != nil || r.Stale == "" || strings.Contains(r.Stale, "never render") {
		t.Fatalf("fallback %+v %v", r, e)
	}
	_, _ = Fetch(ctx, a, true)
	if calls != 2 {
		t.Fatal("force bypassed cooldown")
	}
	c, cancel := context.WithCancel(ctx)
	cancel()
	if _, e = Fetch(c, a, false); e != context.Canceled {
		t.Fatal(e)
	}
}
func TestClaudeCooldownSurvivesRestartAndBacksOff(t *testing.T) {
	for _, tc := range []struct {
		header  string
		minimum int64
	}{{"", 300}, {"0", 300}, {"invalid", 300}, {"-3", 300}, {"past", 300}, {"7200", 7200}, {"future", 7200}} {
		// HTTP-date headers are absolute: build them inside the subtest so a
		// slow -race run does not eat into the remaining cooldown.
		header := tc.header
		switch header {
		case "past":
			header = time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
		case "future":
			header = time.Now().Add(2 * time.Hour).UTC().Format(http.TimeFormat)
		}
		t.Run(header, func(t *testing.T) {
			fixtureHome(t)
			fixture(t, ".claude/.credentials.json", `{"claudeAiOauth":{"accessToken":"private-fixture-token","refreshToken":"private-refresh"}}`)
			a := Discover(false)[0]
			limited, calls := false, 0
			localServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/oauth/usage" && r.URL.RawQuery == "" {
					calls++
					if limited {
						w.Header().Set("Retry-After", header)
						w.WriteHeader(429)
						fmt.Fprint(w, `{"error":"private-upstream-body"}`)
						return
					}
					fmt.Fprint(w, `{"five_hour":{"utilization":37}}`)
					return
				}
				fmt.Fprint(w, `{}`)
			})
			ctx := context.Background()
			if _, err := Fetch(ctx, a, false); err != nil {
				t.Fatal(err)
			}
			limited = true
			check := func(seconds int64) {
				t.Helper()
				r, err := Fetch(ctx, a, true)
				if err != nil || len(r.Windows) != 1 || r.Windows[0].UsedPercent != 37 || r.Stale == "" || r.RetryIn < seconds-2 || r.RetryIn > seconds+1 {
					t.Fatalf("cached windows/cooldown: %+v %v, need >= %ds", r, err, seconds)
				}
			}
			check(tc.minimum)
			b, err := os.ReadFile(quotaCachePath(quotaKey(a)))
			if err != nil || strings.Contains(string(b), "private-") {
				t.Fatal("quota cache missing or contains credentials/upstream error")
			}
			// Drop all process-local quota and grants state: the next Fetch can
			// only recover the cooldown and last-good windows from disk.
			registry.m = map[string]*entry{}
			claudeGrants.m = map[string]claudeGrantsCheck{}
			check(tc.minimum)
			if calls != 2 {
				t.Fatal("restart or forced refresh bypassed cooldown")
			}
			if tc.header == "0" {
				for _, seconds := range []int64{600, 1200, 2400, 3600, 3600} {
					registry.m[quotaKey(a)].until = time.Now().Add(-time.Second)
					check(seconds)
				}
				registry.m[quotaKey(a)].until = time.Now().Add(-time.Second)
				limited = false
				if r, err := Fetch(ctx, a, true); err != nil || r.Stale != "" || r.RetryIn != 0 {
					t.Fatalf("successful refresh did not recover: %+v %v", r, err)
				}
				limited = true
				check(300)
				if r, _ := Fetch(ctx, a, true); r.RetryIn > 301 {
					t.Fatal("success did not reset exponential backoff")
				}
			}
		})
	}
}

func TestClaudeAuxiliary429SharesCooldownAndKeepsFreshUsage(t *testing.T) {
	for _, path := range []string{"profile", "grants"} {
		t.Run(path, func(t *testing.T) {
			fixtureHome(t)
			fixture(t, ".claude/.credentials.json", `{"claudeAiOauth":{"accessToken":"first-login"}}`)
			a := Discover(false)[0]
			calls := 0
			localServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.RawQuery != "" || r.URL.Path == "/api/oauth/profile" && path == "profile" {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(429)
					return
				}
				fmt.Fprint(w, `{"five_hour":{"utilization":61}}`)
			})
			r, err := Fetch(context.Background(), a, false)
			if err != nil || len(r.Windows) != 1 || r.Windows[0].UsedPercent != 61 || r.RetryIn < 299 {
				t.Fatalf("auxiliary 429 discarded fresh bars: %+v %v", r, err)
			}
			before := calls
			registry.m = map[string]*entry{}
			claudeGrants.m = map[string]claudeGrantsCheck{}
			if _, err = Fetch(context.Background(), a, true); err != nil || calls != before {
				t.Fatal("auxiliary 429 cooldown not restored")
			}
			if path == "grants" {
				registry.m[quotaKey(a)].until = time.Now().Add(-time.Second)
				r, err = Fetch(context.Background(), a, true)
				if err != nil || r.Stale != "" || calls != before+2 {
					t.Fatal("restart lost the hourly grants check")
				}
				before = calls
			}
			// A different login in the same file must not inherit the prior
			// login's cooldown, bars or hourly grant status.
			fixture(t, ".claude/.credentials.json", `{"claudeAiOauth":{"accessToken":"second-login"}}`)
			if _, err = Fetch(context.Background(), a, false); err != nil || calls == before {
				t.Fatal("new login inherited old quota cache")
			}
		})
	}
}

func TestClaudeFirst429RestoresCooldownWithoutCachedUsage(t *testing.T) {
	fixtureHome(t)
	fixture(t, ".claude/.credentials.json", `{"claudeAiOauth":{"accessToken":"first-login"}}`)
	a := Discover(false)[0]
	calls := 0
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(429)
	})
	for i := 0; i < 2; i++ {
		registry.m = map[string]*entry{}
		if _, err := Fetch(context.Background(), a, true); err == nil || !strings.Contains(err.Error(), "429") {
			t.Fatal("missing first-query rate limit")
		}
	}
	if calls != 1 {
		t.Fatal("cold 429 cooldown was lost on restart")
	}
}

func TestRefreshPersistsWithoutDiscardingFields(t *testing.T) {
	fixtureHome(t)
	fixture(t, ".codex/auth.json", `{"access_token":"old","refresh_token":"refresh","other":42}`)
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			if e := r.ParseForm(); e != nil || r.Form.Get("refresh_token") != "refresh" || r.Form.Get("client_id") != "app_EMoamEEZ73f0CkXaXp7hrann" {
				t.Error("refresh contract")
			}
			fmt.Fprint(w, `{"access_token":"new","refresh_token":"rotated","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer old" {
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"plan_type":"pro"}`)
	})
	_, e := Fetch(context.Background(), Discover(false)[0], true)
	if e != nil {
		t.Fatal(e)
	}
	d, e := readDoc(homePath(".codex/auth.json"))
	if e != nil || str(d["access_token"]) != "new" || str(d["refresh_token"]) != "rotated" || num(d["other"]) != 42 {
		t.Fatalf("writeback: %v %v", d, e)
	}
}
func TestProviderWindows(t *testing.T) {
	tests := []struct {
		name, doc string
		parse     func(object) Result
		count     int
		used      float64
	}{{"claude", `{"five_hour":{"utilization":23.5},"seven_day_opus":{"utilization":0}}`, func(v object) Result { return ParseClaudeUsage(v, "Max") }, 2, 23.5}, {"devin", `{"daily_percentage":42,"weekly_percentage":17,"overage_balance":193.45}`, func(v object) Result { return ParseDevinQuota(v, "pro") }, 2, 58}, {"grok", `{"config":{"creditUsagePercent":25,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY"}}}`, func(v object) Result { return ParseGrokBilling(v, nil) }, 1, 25}, {"antigravity", `{"groups":[{"displayName":"Gemini","buckets":[{"window":"weekly","remainingFraction":0.75}]}]}`, ParseAntigravityQuota, 1, 25}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v object
			_ = json.Unmarshal([]byte(tt.doc), &v)
			r := tt.parse(v)
			if len(r.Windows) != tt.count || r.Windows[0].UsedPercent != tt.used {
				t.Fatalf("%+v", r)
			}
		})
	}
}
func TestDevinManualAndCLI(t *testing.T) {
	fixtureHome(t)
	if e := saveDevinAccount("manual", "session=fake", "org-fixture"); e != nil {
		t.Fatal(e)
	}
	fixture(t, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$fake\"\n")
	fixture(t, ".config/devin/config.json", `{"devin":{"org_id":"org-fixture"}}`)
	localServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "GetUserStatus"):
			if r.Header.Get("Authorization") != "Basic devin-session-token$fake-devin-session-token$fake" {
				t.Error("CLI auth")
			}
			q := append(pbBytes(1, pbBytes(2, []byte("Pro"))), []byte{0x70, 72, 0x78, 68}...)
			_, _ = w.Write(pbBytes(1, pbBytes(13, q)))
		case strings.HasSuffix(r.URL.Path, "quota/usage"):
			if r.Header.Get("Cookie") != "session=fake" {
				t.Error("cookie")
			}
			fmt.Fprint(w, `{"daily_percentage":42,"weekly_percentage":17}`)
		default:
			fmt.Fprint(w, `{"plan_slug":"pro"}`)
		}
	})
	a := Discover(false)
	if len(a) != 2 {
		t.Fatal(a)
	}
	for _, account := range a {
		r, e := Fetch(context.Background(), account, true)
		if e != nil || r.Plan != "pro" || len(r.Windows) != 2 {
			t.Fatalf("%s %+v %v", account, r, e)
		}
	}
}

// saveDevinAccount stores a cookie account the way the Rust app's quota
// store holds them; the Go app only reads and removes them.
func saveDevinAccount(label, cookie, org string) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	s := loadStore()
	s.Devin = append(s.Devin, storedDevin{label, cookie, org})
	return atomicWrite(configPath("quota-accounts.json"), s)
}

func TestKeychainValueEncoding(t *testing.T) {
	d := object{"token": map[string]any{"refresh_token": "r"}}
	v, err := keychainValue("antigravity", d)
	if err != nil || !strings.HasPrefix(v, "go-keyring-base64:") {
		t.Fatalf("antigravity encoding: %q %v", v, err)
	}
	v, err = keychainValue("claude", d)
	if err != nil || strings.Contains(v, "\n") {
		t.Fatalf("claude keychain value must be one-line JSON: %q %v", v, err)
	}
}

func TestCodexReadOnlyStoreModes(t *testing.T) {
	fixtureHome(t)
	home := filepath.Join(os.Getenv("HOME"), ".codex")
	t.Setenv("CODEX_HOME", home)
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, "config.toml")
	if err := os.WriteFile(cfg, []byte("cli_auth_credentials_store = \"keyring\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		if codexStoreReason() == "" {
			t.Fatal("macOS keychain store must require keychain access opt-in")
		}
		if err := SetKeychainAllowed(true); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		if codexStoreReason() != "" {
			t.Fatal("Platform keychain store must be writable once keychain access is available")
		}
	} else if codexStoreReason() == "" {
		t.Fatal("keyring store must be read-only outside Windows and macOS")
	}
	if err := os.WriteFile(cfg, []byte("cli_auth_credentials_store = \"file\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if codexStoreReason() != "" {
		t.Fatal("file store must stay writable")
	}
	if err := os.WriteFile(cfg, []byte("cli_auth_credentials_store = \"auto\"\n[features]\nsecret_auth_storage = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if codexStoreReason() != "" {
		t.Fatal("auto mode must stay writable through secure storage or auth.json fallback")
	}
}

func TestAntigravityStateTokenCarriesEmail(t *testing.T) {
	fixtureHome(t)
	path := filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(context.Background(), path, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Execute(context.Background(), "PRAGMA synchronous = OFF"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Execute(context.Background(), "CREATE TABLE ItemTable(key TEXT, value TEXT)"); err != nil {
		t.Fatal(err)
	}
	info := append(pbBytes(1, []byte("access")), pbBytes(3, []byte("refresh"))...)
	entry := append(pbBytes(1, []byte("oauthTokenInfoSentinelKey")), pbBytes(2, pbBytes(1, []byte(base64.StdEncoding.EncodeToString(info))))...)
	value := base64.StdEncoding.EncodeToString(pbBytes(1, entry))
	for key, val := range map[string]string{
		"antigravityUnifiedStateSync.oauthToken": value,
		"antigravityAuthStatus":                  `{"email":"g@example.com"}`,
	} {
		if _, err := db.Execute(context.Background(), "INSERT INTO ItemTable(key, value) VALUES (?, ?)", key, val); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := readAntigravityStateToken(path)
	if err != nil || doc["access_token"] != "access" || doc["refresh_token"] != "refresh" {
		t.Fatalf("state token: %#v %v", doc, err)
	}
	// The auth-status email must not ride along: it names the client's UI
	// state, which can disagree with the tokens while an account switch
	// settles, and claims copied from it crossed saved accounts.
	if _, ok := doc["email"]; ok {
		t.Fatalf("state token carries unverified claims: %#v", doc)
	}
}

func TestAntigravityModelLevelArgonQuota(t *testing.T) {
	models := object{"models": object{
		"gemini-4-argon-high":   object{"displayName": "Gemini 4 Argon (High)", "quotaInfo": object{"remainingFraction": 0.75, "resetTime": "2026-11-09T07:33:21Z"}},
		"gemini-4-argon-medium": object{"displayName": "Gemini 4 Argon (Medium)", "quotaInfo": object{"remainingFraction": 0.75, "resetTime": "2026-11-09T07:33:21Z"}},
		"gemini-3.8-flash-high": object{"displayName": "Gemini 3.8 Flash (High)", "quotaInfo": object{"remainingFraction": 1}},
	}}
	got := antigravityModelWindows(models, nil)
	if len(got) != 1 || got[0].Label != "Gemini 4 Argon" || got[0].UsedPercent != 25 {
		t.Fatalf("model-level Argon: %+v", got)
	}
	if got := antigravityModelWindows(models, []Window{{Label: "Gemini 4 Argon – Weekly"}}); len(got) != 0 {
		t.Fatalf("summary group duplicated: %+v", got)
	}
	if ua := antigravityUserAgent(); !strings.Contains(ua, "antigravity/hub/4.5.0") || !strings.Contains(ua, "aidev_client") {
		t.Fatalf("user agent: %q", ua)
	}
	// A summary group named after another model is that model's pool, whoever
	// else shares the model list with it.
	models["models"].(object)["gemini-4-neon-high"] = object{"displayName": "Gemini 4 Neon (High)", "quotaInfo": object{"remainingFraction": 0.1}}
	if got := antigravityModelWindows(models, []Window{{Label: "Gemini 4 Neon – Weekly", UsedPercent: 70}}); len(got) != 1 || got[0].Label != "Gemini 4 Argon" {
		t.Fatalf("summary group duplicated: %+v", got)
	}
}

// TestAntigravityModelsInASummaryPoolAddNoWindow pins that a model's
// quotaInfo is its group's window read again. Every Gemini model reported the
// Gemini weekly bucket's figures, and a bar for each Gemini 4 model repeated
// that bar under four names.
func TestAntigravityModelsInASummaryPoolAddNoWindow(t *testing.T) {
	summary := ParseAntigravityQuota(object{"groups": []any{
		object{"displayName": "Gemini Models", "buckets": []any{
			object{"window": "weekly", "remainingFraction": 0.25, "resetTime": "2026-12-20T00:00:00Z"},
			object{"window": "5h", "remainingFraction": 1, "resetTime": "2026-12-13T12:00:00Z"},
		}},
		object{"displayName": "Claude and GPT models", "buckets": []any{
			object{"window": "weekly", "remainingFraction": 1},
			object{"window": "5h", "remainingFraction": 1},
		}},
	}})
	if len(summary.Windows) != 4 {
		t.Fatalf("summary windows: %+v", summary.Windows)
	}
	models := object{"models": object{}}
	add := func(id, name string, frac float64, reset string) {
		m := object{"quotaInfo": object{"remainingFraction": frac}}
		if reset != "" {
			m["quotaInfo"].(object)["resetTime"] = reset
		}
		if name != "" {
			m["displayName"] = name
		}
		models["models"].(object)[id] = m
	}
	for _, v := range [][2]string{
		{"gemini-4-carbon-high", "Gemini 4 Carbon (High)"}, {"gemini-4-carbon-medium", "Gemini 4 Carbon (Medium)"},
		{"gemini-4-hydrogen-high", "Gemini 4 Hydrogen (High)"}, {"gemini-4-neon-high", "Gemini 4 Neon (High)"},
	} {
		add(v[0], v[1], 0.25, "2026-12-20T00:00:00Z")
	}
	add("gemini-4-hydrogen-sonar", "", 0.25, "2026-12-20T00:00:00Z")
	for range 5 {
		if got := antigravityModelWindows(models, summary.Windows); len(got) != 0 {
			t.Fatalf("the Gemini weekly pool was listed per model: %+v", got)
		}
	}
	// The summary and the model list are two reads a moment apart: figures
	// that moved by less than a point, or a reset time one answer leaves out
	// of a window that has not started, are still the same pool.
	add("gemini-4-carbon-low", "Gemini 4 Carbon (Low)", 0.243, "2026-12-20T00:00:00Z")
	add("gemini-4-neon-low", "Gemini 4 Neon (Low)", 1, "2026-12-27T00:00:00Z")
	if got := antigravityModelWindows(models, summary.Windows); len(got) != 0 {
		t.Fatalf("figures that moved between the two reads were listed as pools: %+v", got)
	}
}

// A pool only the model list tells of keeps a bar. Models that draw on it
// share that bar, which is named after them; one that has figures of its own
// gets its own.
func TestAntigravityPoolTheSummaryOmitsIsListedOnce(t *testing.T) {
	summary := []Window{{Label: "Gemini Models – Weekly", UsedPercent: 60, ResetsAt: 1800000000}, {Label: "Gemini Models – 5h", ResetsAt: 1799996400}}
	own := func(name string, frac float64) object {
		return object{"displayName": name, "quotaInfo": object{"remainingFraction": frac, "resetTime": "2026-12-20T07:33:21Z"}}
	}
	models := object{"models": object{
		"gemini-4-neon-high":     own("Gemini 4 Neon (High)", 0.5),
		"gemini-4-argon-medium":  own("Gemini 4 Argon (Medium)", 0.5),
		"gemini-4-carbon-high":   own("Gemini 4 Carbon (High)", 0.5),
		"gemini-4-argon-high":    own("Gemini 4 Argon (High)", 0.5),
		"gemini-4-hydrogen-high": own("Gemini 4 Hydrogen (High)", 0.25),
		"gemini-3.8-flash-high":  own("Gemini 3.8 Flash (High)", 0.125),
	}}
	want := []Window{
		{Label: "Gemini 4 Argon +2", UsedPercent: 50, ResetsAt: when("2026-12-20T07:33:21Z")},
		{Label: "Gemini 4 Hydrogen", UsedPercent: 75, ResetsAt: when("2026-12-20T07:33:21Z")},
	}
	if got := antigravityModelWindows(models, summary); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("pools the summary omits = %+v, want %+v", got, want)
	}
	// A pool of two models is named after both.
	delete(models["models"].(object), "gemini-4-carbon-high")
	if got := antigravityModelWindows(models, summary); len(got) != 2 || got[0].Label != "Gemini 4 Argon, Gemini 4 Neon" {
		t.Fatalf("a pool of two models = %+v", got)
	}
}

func TestSameAntigravityPool(t *testing.T) {
	for _, c := range []struct {
		name     string
		a, b     Window
		samePool bool
	}{
		{"one pool", Window{UsedPercent: 40, ResetsAt: 100}, Window{UsedPercent: 40, ResetsAt: 100}, true},
		{"read a moment apart", Window{UsedPercent: 40.2, ResetsAt: 100}, Window{UsedPercent: 40.9, ResetsAt: 100}, true},
		{"another pool", Window{UsedPercent: 40, ResetsAt: 100}, Window{UsedPercent: 42, ResetsAt: 100}, false},
		{"resets at another time", Window{UsedPercent: 40, ResetsAt: 100}, Window{UsedPercent: 40, ResetsAt: 200}, false},
		{"not started in one answer", Window{}, Window{ResetsAt: 100}, true},
	} {
		if got := sameAntigravityPool(c.a, c.b); got != c.samePool {
			t.Errorf("%s: same pool = %v", c.name, got)
		}
	}
}

func TestCodexSecureFileRoundTrip(t *testing.T) {
	oldFactor := codexSecureWorkFactor
	codexSecureWorkFactor = 10
	t.Cleanup(func() { codexSecureWorkFactor = oldFactor })
	passphrase := base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	doc := object{"version": float64(1), "secrets": object{codexAuthSecret: `{"tokens":{"access_token":"a","refresh_token":"r"}}`}}
	ciphertext, err := encodeCodexSecureFile(doc, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeCodexSecureFile(ciphertext, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	payload := str(obj(decoded["secrets"])[codexAuthSecret])
	var auth object
	if err := json.Unmarshal([]byte(payload), &auth); err != nil {
		t.Fatal(err)
	}
	if str(at(auth, "tokens", "refresh_token")) != "r" {
		t.Fatalf("wrong secure auth round trip: %#v", auth)
	}
	if _, err := decodeCodexSecureFile(ciphertext, "wrong"); err == nil {
		t.Fatal("wrong passphrase must not decrypt")
	}
}

func TestCodexDirectSecureStoreWriteReadWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows Credential Manager store")
	}
	fixtureHome(t)
	home := filepath.Join(os.Getenv("HOME"), ".codex")
	t.Setenv("CODEX_HOME", home)
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("cli_auth_credentials_store = \"keyring\"\n[features]\nsecret_auth_storage = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	target := codexSecureTarget(home, "Codex Auth", "cli")
	_ = winCredDelete(target)
	t.Cleanup(func() { _ = winCredDelete(target) })
	auth := object{"tokens": object{"access_token": "secure-a", "refresh_token": "secure-r"}}
	authPath := filepath.Join(home, "auth.json")
	if err := os.WriteFile(authPath, []byte(`{"tokens":{"access_token":"old","refresh_token":"old"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	account := Account{Key: "codex-local", Provider: "codex", Label: "Codex", source: authPath}
	strict, err := account.CredentialDoc()
	if err != nil || len(strict) != 0 {
		t.Fatalf("keyring mode must not fall back to auth.json: %#v %v", strict, err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("cli_auth_credentials_store = \"auto\"\n[features]\nsecret_auth_storage = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fallback, err := account.CredentialDoc()
	if err != nil || str(at(fallback, "tokens", "access_token")) != "old" {
		t.Fatalf("auto mode must fall back to auth.json: %#v %v", fallback, err)
	}
	if err := account.WriteCredential(auth); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(authPath); !os.IsNotExist(err) {
		t.Fatal("secure write must remove the auth.json fallback")
	}
	got, found, err := readCodexSecureAuth(home)
	if err != nil || !found {
		t.Fatalf("secure auth read: found=%v err=%v", found, err)
	}
	if str(at(got, "tokens", "refresh_token")) != "secure-r" {
		t.Fatalf("wrong secure auth: %#v", got)
	}
	live, err := account.CredentialDoc()
	if err != nil || str(at(live, "tokens", "access_token")) != "secure-a" {
		t.Fatalf("live secure auth: %#v %v", live, err)
	}
	foundSecureOnly := false
	for _, discovered := range Discover(false) {
		if discovered.Provider == "codex" && sameFilePath(discovered.source, authPath) {
			foundSecureOnly = true
		}
	}
	if !foundSecureOnly {
		t.Fatal("secure-only Codex sign-in must still be discoverable")
	}
	profilePath := filepath.Join(home, "profile-other.json")
	if err := os.WriteFile(profilePath, []byte(`{"tokens":{"access_token":"saved-a","refresh_token":"saved-r"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	profile := ProfileAccount("profile-other", "codex", "Other", profilePath)
	saved, err := profile.CredentialDoc()
	if err != nil || str(at(saved, "tokens", "access_token")) != "saved-a" {
		t.Fatalf("saved profile must not read live secure auth: %#v %v", saved, err)
	}
}

func TestDiscoverUsesCustomClaudeAndCodexHomes(t *testing.T) {
	fixtureHome(t)
	root := t.TempDir()
	codexHome := filepath.Join(root, "codex-custom")
	claudeHome := filepath.Join(root, "claude-custom")
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(claudeHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"OPENAI_API_KEY":"codex-key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeHome, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"claude-token"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var codexSource, claudeSource string
	for _, account := range Discover(false) {
		if account.Provider == "codex" {
			codexSource = account.source
		}
		if account.Provider == "claude" {
			claudeSource = account.source
		}
	}
	if !sameFilePath(codexSource, filepath.Join(codexHome, "auth.json")) {
		t.Fatalf("custom Codex home not used: %q", codexSource)
	}
	if !sameFilePath(claudeSource, filepath.Join(claudeHome, ".credentials.json")) {
		t.Fatalf("custom Claude config home not used: %q", claudeSource)
	}
}
