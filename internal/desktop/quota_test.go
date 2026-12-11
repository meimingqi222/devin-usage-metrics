package desktop

import (
	"errors"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

func quotaFixture(t *testing.T) *App {
	a := fixture(t)
	a.screen = "quota"
	now := time.Now()
	// Half a minute of slack keeps countdowns on the intended minute when a
	// busy machine renders a second or more after the fixture is built.
	h := func(d time.Duration) int64 { return now.Add(d + 30*time.Second).Unix() }
	a.accounts = []accountResult{
		{account: quota.Account{Key: "claude-1", Provider: "claude", Label: "work@example.com"}, result: quota.Result{Plan: "Max", Windows: []quota.Window{{Label: "5h", UsedPercent: 37.5, ResetsAt: h(2 * time.Hour)}, {Label: "7d", UsedPercent: 82, ResetsAt: h(75 * time.Hour)}, {Label: "7d Opus", UsedPercent: 12, ResetsAt: h(75 * time.Hour)}}, Reset: &quota.ClaudeReset{Left: 2, Total: 3, EndsAt: h(24 * 24 * time.Hour), GrantID: "g", Clears: []string{"five_hour"}}}},
		{account: quota.Account{Key: "codex-1", Provider: "codex", Label: "a-very-long-account-label-that-must-ellipsize@example.com"}, result: quota.Result{Plan: "Plus", Windows: []quota.Window{{Label: "5h", UsedPercent: 5, ResetsAt: h(30 * time.Minute)}, {Label: "7d", UsedPercent: 64, ResetsAt: h(100 * time.Hour)}}}},
		{account: quota.Account{Key: "devin-0", Provider: "devin", Label: "team"}, result: quota.Result{Plan: "Teams", Extra: "120.00 ACU", ExtraKind: quota.ExtraBalance, Windows: []quota.Window{{Label: "Monthly", UsedPercent: 48, ResetsAt: h(240 * time.Hour)}}}},
		{account: quota.Account{Key: "grok-1", Provider: "grok", Label: "me"}, err: errors.New("HTTP 401")},
		{account: quota.Account{Key: "ag-1", Provider: "antigravity", Label: "g@example.com"}, result: quota.Result{Windows: []quota.Window{{Label: "Gemini 3 Pro – 5h", UsedPercent: 90, ResetsAt: h(time.Hour)}, {Label: "Claude Sonnet – 5h", UsedPercent: 0, ResetsAt: h(time.Hour)}}}},
		{account: quota.Account{Key: "devin-cli", Provider: "devin", Label: "cli"}, result: quota.Result{}},
		{account: quota.Account{Key: "claude-2", Provider: "claude", Label: "home@example.com"}, result: quota.Result{Windows: []quota.Window{{Label: "5h", UsedPercent: 100, ResetsAt: h(10 * time.Minute)}}, Stale: "HTTP 429", StaleAge: 300, RetryIn: 120, Reset: &quota.ClaudeReset{Left: 1, Total: 1, EndsAt: h(26 * time.Hour), GrantID: "g", Blocker: "cooldown", CooldownUntil: h(30 * time.Minute)}}},
	}
	return a
}

func TestQuotaCardsFormAUniformGrid(t *testing.T) {
	a := quotaFixture(t)
	tt := ui.NewTester(a.View, 1240, 1000)
	tt.SetScale(2)
	capture(t, tt, "go-quota-cards")
	rect := func(label string) ui.Rect {
		t.Helper()
		r, ok := tt.Find(label)
		if !ok {
			t.Fatalf("missing card %q", label)
		}
		return r
	}
	// Two columns of one width; cards in a row share its height even when
	// their content differs, and the next row starts below both.
	claude, codex, devin := rect("Claude"), rect("Codex · a-very-long-account-label-that-must-ellipsize@example.com"), rect("Devin")
	if codex.Y != claude.Y || codex.H != claude.H || codex.W != claude.W || codex.X <= claude.X {
		t.Fatalf("cards in one row differ: %+v vs %+v", codex, claude)
	}
	if devin.W != claude.W || devin.X != claude.X || devin.Y < claude.Y+claude.H {
		t.Fatalf("second row breaks the grid: %+v under %+v", devin, claude)
	}
	// The odd card out keeps the column width instead of filling the row.
	if last := rect("Antigravity · g@example.com"); last.W != claude.W {
		t.Fatalf("last card left the grid: %+v vs %+v", last, claude)
	}
	if !tt.HasText("7 accounts · 3 high-usage alerts") {
		t.Fatalf("missing summary: %q", tt.Texts())
	}
	if label, ok := tt.Find("a-very-long-account-label-that-must-ellipsize@example.com"); ok && label.X+label.W > codex.X+codex.W {
		t.Fatalf("account label overflows its card: %+v in %+v", label, codex)
	}
	for _, text := range []string{"5-hour window", "7-day · Opus", "Gemini 3 Pro · 5-hour window", "resets in 3d 3h", "Query failed: HTTP 401", "Overage balance: 120.00 ACU"} {
		if !tt.HasText(text) {
			t.Fatalf("missing %q: %q", text, tt.Texts())
		}
	}
	if remove, ok := tt.Find("Remove"); !ok || remove.H > 24 {
		t.Fatalf("remove must be a compact link, not a button: %+v", remove)
	}

	// In the multi-account tabbed view, clicking tabs previews the secondary account quotas
	if err := tt.Click("cli"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("No record") {
		t.Fatalf("missing No record for Devin cli tab: %q", tt.Texts())
	}

	if err := tt.Click("home@example.com"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("Cached data (5m ago) - rate limited, retry in 2m") {
		t.Fatalf("missing cached data for Claude home tab: %q", tt.Texts())
	}
}

// Claude reset grants show their count and expiry; the reset button asks
// before spending one, and a blocked grant shows why instead.
func TestClaudeResetGrantNeedsConfirmation(t *testing.T) {
	a := quotaFixture(t)
	tt := ui.NewTester(a.View, 1240, 780)
	tt.SetScale(2)
	// The expiry shows its hour and minute, since a grant lapses at an instant.
	expires := time.Unix(a.accounts[0].result.Reset.EndsAt, 0).Format("01-02 15:04")
	if !tt.HasText("Reset grants: 2 of 3 left") || !tt.HasText("Expires "+expires) {
		t.Fatalf("missing grant summary: %q", tt.Texts())
	}
	// Clicking the secondary account tab previews its blocked grant without switching credentials
	if err := tt.Click("home@example.com"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	soon := time.Unix(a.accounts[6].result.Reset.EndsAt, 0).Format("01-02 15:04")
	if !tt.HasText("Reset grants: 1 of 1 left") || !tt.HasText("Expires "+soon+" (in 1d 2h)") {
		t.Fatalf("missing blocked grant: %q", tt.Texts())
	}
	// Switch back to work account and test reset flow
	if err := tt.Click("work@example.com"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	click(t, tt, "Reset now")
	if !tt.HasText("Spend one Claude reset grant for work@example.com? This clears 5h now and cannot be undone.") {
		t.Fatalf("reset did not ask first: %q", tt.Texts())
	}
	capture(t, tt, "go-claude-reset-confirm")
	click(t, tt, "Cancel")
	if a.quotaUI.resetAccount != nil || a.busy["claude-reset"] {
		t.Fatal("cancelling still spent a reset")
	}
}

// Like Rust, the Keychain banner shows only where a Claude or Antigravity
// login may live in the macOS Keychain.
func TestKeychainBannerOnlyWhereLikely(t *testing.T) {
	a := quotaFixture(t)
	a.quotaUI.keychainLikely = false
	tt := ui.NewTester(a.View, 1240, 780)
	if tt.HasText("Allow Keychain access") {
		t.Fatal("banner shown without any Keychain login")
	}
	a.quotaUI.keychainLikely = true
	tt.Frame()
	if quota.KeychainAllowed() == tt.HasText("Allow Keychain access") {
		t.Fatalf("banner state wrong: allowed=%v", quota.KeychainAllowed())
	}
}

// Grant status is read hourly; a full window it clears overrides a stale
// "not at the limit" so the reset can be offered (the claim re-checks).
func TestStaleNotLimitedYieldsToFullWindow(t *testing.T) {
	five := []string{"five_hour"}
	if !resetWindowFull(five, []quota.Window{{Label: "5h", UsedPercent: 100}}) {
		t.Fatal("full 5h window not seen")
	}
	if resetWindowFull(five, []quota.Window{{Label: "5h", UsedPercent: 99}, {Label: "7d", UsedPercent: 100}}) {
		t.Fatal("a window the grant does not clear enabled it")
	}
}

func TestQuotaRefreshShowsProgress(t *testing.T) {
	a := quotaFixture(t)
	a.lang = "zh"
	a.busy["quota"] = true
	defer delete(a.busy, "quota") // fake-pending only for this render; the fixture cleanup's waitIdle would otherwise spin out its full deadline
	tt := ui.NewTester(a.View, 1240, 1000)
	tt.Frame()
	for _, text := range []string{"正在刷新…", "查询中…"} {
		if !tt.HasText(text) {
			t.Fatalf("refresh progress missing %q: %q", text, tt.Texts())
		}
	}
}
