package desktop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/accounts"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// codexSwitchFixture signs Codex in as one account and saves a second one.
// Neither copy is due, so no issuer is asked, and the quota refresh a switch
// triggers is held back so that no request leaves the test.
func codexSwitchFixture(t *testing.T) (*App, accounts.Profile) {
	t.Helper()
	a := fixture(t)
	t.Setenv("CODEX_HOME", "")
	if err := a.accountStore.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	// Two accounts in one workspace: the account ID is shared, the id_token
	// tells them apart.
	tokens := func(access, refresh, email string) map[string]any {
		claims, _ := json.Marshal(map[string]any{"email": email})
		return map[string]any{"access_token": access, "refresh_token": refresh, "account_id": "acct",
			"id_token": "x." + base64.RawURLEncoding.EncodeToString(claims) + ".y"}
	}
	raw, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": tokens("live-access", "live-refresh", "one@example.test")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	target, err := a.accountStore.Add("codex", map[string]any{"auth_mode": "chatgpt", "tokens": tokens("saved-access", "saved-refresh", "two@example.test")}, "file")
	if err != nil {
		t.Fatal(err)
	}
	a.profiles = a.accountStore.List()
	// The live login as the roster would list it; a confirmation resolves the
	// live store through the roster, not through discovery.
	var live quota.Account
	for _, acc := range quota.Discover(false) {
		if acc.Provider == "codex" {
			live = acc
		}
	}
	a.accounts = []accountResult{{account: live, isLive: true}}
	a.busy["quota"] = true
	t.Cleanup(func() { delete(a.busy, "quota") })
	return a, target
}

func codexLiveRefresh(t *testing.T) string {
	t.Helper()
	path := filepath.Join(os.Getenv("HOME"), ".codex", "auth.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Tokens struct {
			Refresh string `json:"refresh_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Tokens.Refresh
}

// stubCodexService answers what Codex is running as. It counts listings.
func stubCodexService(t *testing.T, service accounts.CodexService) *int {
	t.Helper()
	listings := 0
	old := codexService
	t.Cleanup(func() { codexService = old })
	codexService = func(context.Context) accounts.CodexService {
		listings++
		return service
	}
	return &listings
}

// codexCall is one Codex switch as the interface made it: the account, what
// Codex was running as when it ran, and what the user had agreed to.
type codexCall struct {
	id      string
	running accounts.CodexService
	consent accounts.CodexConsent
}

// stubCodexSwitch answers every Codex switch as the test decides, writing
// nothing, and records what each one was given. What a switch does with it
// is tested in the accounts package.
func stubCodexSwitch(t *testing.T, outcome accounts.CodexSwitchOutcome, err error) *[]codexCall {
	t.Helper()
	calls := []codexCall{}
	old := codexSwitch
	t.Cleanup(func() { codexSwitch = old })
	codexSwitch = func(_ *accounts.Store, _ context.Context, id string, _ quota.Account, running accounts.CodexService, consent accounts.CodexConsent) (accounts.CodexSwitchOutcome, error) {
		calls = append(calls, codexCall{id, running, consent})
		return outcome, err
	}
	return &calls
}

// switchCodex runs a Codex switch to the given account and waits until it
// is no longer in progress. It stops at a confirmation, as a real one does.
func switchCodex(t *testing.T, a *App, id string) {
	t.Helper()
	var live quota.Account
	for _, acc := range quota.Discover(false) {
		if acc.Provider == "codex" {
			live = acc
		}
	}
	if live.Key == "" {
		t.Fatal("no live Codex account was discovered")
	}
	a.switchAccountNow("codex", id, live)
	waitCodexSwitch(t, a)
}

func waitCodexSwitch(t *testing.T, a *App) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for (a.accountUI.switching["codex"] || a.busy["switch/codex"]) && time.Now().Before(deadline) {
		a.drain()
		time.Sleep(2 * time.Millisecond)
	}
	a.drain()
	if a.accountUI.switching["codex"] {
		t.Fatalf("the Codex switch did not finish: %+v", a.accountUI.message)
	}
}

func codexMessage(a *App) accountMessage { return a.accountUI.message["codex"] }

var (
	codexApp    = accounts.CodexApp{Open: true, PIDs: []int{44616, 50016}, Exec: `/WindowsApps/OpenAI.Codex_26.1215.5372.0_x64__2p2nqsd0c76g0/app/ChatGPT.exe`, Entry: "OpenAI.Codex_2p2nqsd0c76g0!App"}
	codexDaemon = accounts.CodexService{Running: true, PIDs: []int{33560}, Exec: `/releases/0.179.0/bin/codex.exe`}
)

func appAndDaemon() accounts.CodexService {
	both := codexDaemon
	both.App = codexApp
	return both
}

// TestCodexSwitchAsksBeforeStoppingTheAppOrTheService: the desktop app keeps
// the sign-in it read when it started and writes back what it refreshes, and
// the background service serves every other Codex client from what it read.
// A switch only shows once they are stopped, and stopping them interrupts
// work in progress, so the confirmation names exactly what is running. The
// switch writes nothing until the user agrees.
func TestCodexSwitchAsksBeforeStoppingTheAppOrTheService(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		running                accounts.CodexService
		says, saysZh, switched string
		consent                accounts.CodexConsent
	}{
		{"app and service", appAndDaemon(),
			"The Codex app is closed and reopened to load the new account, and its background service restarts, which interrupts open Codex sessions. Save any work first.",
			"Codex 应用会关闭并重新打开以加载新账号，后台服务也会重启，这会中断正在进行的 Codex 会话。请先保存工作。",
			"Switched · Codex was closed and reopened on the new account. Codex's background service was restarted.",
			accounts.CodexConsent{App: true, Service: true}},
		{"app alone", accounts.CodexService{App: codexApp},
			"The Codex app is closed and reopened to load the new account. Save any work first.",
			"Codex 应用会关闭并重新打开以加载新账号。请先保存工作。",
			"Switched · Codex was closed and reopened on the new account.",
			accounts.CodexConsent{App: true}},
		{"service alone", codexDaemon,
			"Codex's background service is running and restarts to load the new account, which interrupts open Codex sessions. Save any work first.",
			"Codex 后台服务正在运行，会重启以加载新账号，这会中断正在进行的 Codex 会话。请先保存工作。",
			"Switched · Codex's background service was restarted.",
			accounts.CodexConsent{Service: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, target := codexSwitchFixture(t)
			listings := stubCodexService(t, tc.running)
			calls := stubCodexSwitch(t, accounts.CodexSwitchOutcome{AppClosed: tc.consent.App, AppReopened: tc.consent.App, ServiceRestarted: tc.consent.Service}, nil)

			switchCodex(t, a, target.ID)
			if !a.accountUI.confirmOpen || a.accountUI.confirmRunning == nil || a.accountUI.confirmWho == "" {
				t.Fatalf("running Codex did not stop the switch at a confirmation: %+v", a.accountUI)
			}
			if codexLiveRefresh(t) != "live-refresh" || len(*calls) != 0 {
				t.Fatal("the sign-in was written before anything was confirmed")
			}
			tt := newTester(a.View, 1240, 780)
			if !tt.HasText(tc.says) {
				t.Fatalf("the confirmation does not say what it stops: %q", tt.Texts())
			}

			// Cancelled: nothing is written and nothing is stopped.
			click(t, tt, "Cancel")
			tt.Frame()
			if a.accountUI.confirmOpen || a.accountUI.confirmRunning != nil {
				t.Fatalf("a cancelled confirmation left the switch pending: %+v", a.accountUI)
			}
			if codexLiveRefresh(t) != "live-refresh" || len(*calls) != 0 {
				t.Fatal("a cancelled confirmation changed something")
			}

			// Confirmed: the switch is told what the user agreed to.
			switchCodex(t, a, target.ID)
			if !a.accountUI.confirmOpen {
				t.Fatal("the second attempt did not ask either")
			}
			tt.Frame()
			click(t, tt, "Switch")
			waitCodexSwitch(t, a)
			if msg := codexMessage(a); msg.err || msg.text != tc.switched {
				t.Fatalf("confirmed switch: %+v, want %q", msg, tc.switched)
			}
			if len(*calls) != 1 || (*calls)[0].id != target.ID || (*calls)[0].consent != tc.consent {
				t.Fatalf("the switch was not made with the user's agreement: %+v", *calls)
			}
			if got := (*calls)[0].running; got.App.Open != tc.running.App.Open || got.Running != tc.running.Running {
				t.Fatalf("the switch saw %+v, want what is running", got)
			}
			// One listing per attempt, and one more when the second was
			// confirmed: the first listing may be minutes old by then.
			if *listings != 3 {
				t.Fatalf("process listings: %d, want 3", *listings)
			}

			// The same confirmation in Chinese.
			a.lang = "zh"
			switchCodex(t, a, target.ID)
			tt.Frame()
			if !tt.HasText(tc.saysZh) {
				t.Fatalf("the Chinese confirmation is missing: %q", tt.Texts())
			}
			click(t, tt, "切换")
			waitCodexSwitch(t, a)
		})
	}
}

// TestCodexConfirmedSwitchSeesWhatRunsNow: the confirmation can stay open for
// minutes, so a confirmed switch lists the processes again and is told what
// runs now, with the agreement the confirmation gave. Something that started
// since it is refused by the switch, and the message says to try again.
func TestCodexConfirmedSwitchSeesWhatRunsNow(t *testing.T) {
	a, target := codexSwitchFixture(t)
	stubCodexService(t, appAndDaemon())
	calls := stubCodexSwitch(t, accounts.CodexSwitchOutcome{ServiceRestarted: true}, nil)
	switchCodex(t, a, target.ID)
	// The app was closed by hand while the confirmation was open.
	stubCodexService(t, codexDaemon)
	tt := newTester(a.View, 1240, 780)
	click(t, tt, "Switch")
	waitCodexSwitch(t, a)
	if len(*calls) != 1 || (*calls)[0].running.App.Open || !(*calls)[0].running.Running {
		t.Fatalf("the confirmed switch saw %+v, want the app closed and the daemon up", *calls)
	}
	if (*calls)[0].consent != (accounts.CodexConsent{App: true, Service: true}) {
		t.Fatalf("agreement: %+v", (*calls)[0].consent)
	}
	if msg := codexMessage(a); msg.err || msg.text != "Switched · Codex's background service was restarted." {
		t.Fatalf("switch after the app was closed: %+v", msg)
	}

	// Something started after the confirmation opened: nothing is written.
	started := errors.New("Codex started after the confirmation; try the switch again")
	calls = stubCodexSwitch(t, accounts.CodexSwitchOutcome{}, started)
	a.lang = "zh"
	switchCodex(t, a, target.ID)
	tt.Frame()
	click(t, tt, "切换")
	waitCodexSwitch(t, a)
	if len(*calls) != 1 {
		t.Fatalf("the refused switch was not made once: %+v", *calls)
	}
	if msg := codexMessage(a); !msg.err || msg.text != "确认期间 Codex 又启动了，没有做任何切换，请重新切换。" {
		t.Fatalf("a switch refused for what started since: %+v", msg)
	}
}

// TestCodexSwitchMessageNamesWhatDidNotWork: the account did change when the
// app did not come back or the service did not restart. The message says so
// after a "but", and names the other sessions, which keep their account
// until restarted.
func TestCodexSwitchMessageNamesWhatDidNotWork(t *testing.T) {
	a := fixture(t)
	withSessions := appAndDaemon()
	withSessions.Clients = 3
	for _, tc := range []struct {
		lang    string
		outcome accounts.CodexSwitchOutcome
		found   accounts.CodexService
		want    string
	}{
		{"en", accounts.CodexSwitchOutcome{}, codexDaemon,
			"Switched, but Codex's background service did not restart: run codex app-server daemon restart."},
		{"en", accounts.CodexSwitchOutcome{AppClosed: true, ServiceRestarted: true}, appAndDaemon(),
			"Switched, but Codex did not reopen; open it yourself. Codex's background service was restarted."},
		{"en", accounts.CodexSwitchOutcome{AppClosed: true}, appAndDaemon(),
			"Switched, but Codex did not reopen; open it yourself. Codex's background service did not restart: run codex app-server daemon restart."},
		{"en", accounts.CodexSwitchOutcome{AppClosed: true, AppReopened: true, ServiceRestarted: true}, withSessions,
			"Switched · Codex was closed and reopened on the new account. Codex's background service was restarted. Restart any other Codex session to use the new account."},
		{"zh", accounts.CodexSwitchOutcome{}, codexDaemon,
			"账号已切换，但 Codex 后台服务未能重启，请手动执行 codex app-server daemon restart。"},
		{"zh", accounts.CodexSwitchOutcome{AppClosed: true, ServiceRestarted: true}, appAndDaemon(),
			"账号已切换，但 Codex 没有重新打开，请手动打开。Codex 后台服务已重启。"},
		{"zh", accounts.CodexSwitchOutcome{AppClosed: true, AppReopened: true, ServiceRestarted: true}, appAndDaemon(),
			"已切换。Codex 已关闭并重新打开，现在使用新账号。Codex 后台服务已重启。"},
	} {
		a.lang = tc.lang
		if got := a.codexSwitchMessage(tc.outcome, tc.found); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.lang, got, tc.want)
		}
	}
	a.lang = "en"
	if got := a.codexSwitchMessage(accounts.CodexSwitchOutcome{}, accounts.CodexService{Clients: 2}); got != "Switched · Restart any other Codex session to use the new account." {
		t.Errorf("sessions beside a stopped service: %q", got)
	}
	if got := a.codexSwitchMessage(accounts.CodexSwitchOutcome{}, accounts.CodexService{}); got != "Switched · new sessions use this account." {
		t.Errorf("nothing running: %q", got)
	}
}

// TestCodexFailedSwitchReopensTheApp: when the write fails the app is still
// started again, and if it does not come back the failure message says so
// beside the reason the switch was refused.
func TestCodexFailedSwitchReopensTheApp(t *testing.T) {
	a, target := codexSwitchFixture(t)
	stubCodexService(t, accounts.CodexService{App: codexApp})
	refused := errors.New("the live sign-in changed while switching; try again")
	stubCodexSwitch(t, accounts.CodexSwitchOutcome{AppClosed: true, AppReopened: true}, refused)
	switchCodex(t, a, target.ID)
	click(t, newTester(a.View, 1240, 780), "Switch")
	waitCodexSwitch(t, a)
	if msg := codexMessage(a); !msg.err || msg.text != refused.Error() {
		t.Fatalf("a refused switch whose app came back: %+v", msg)
	}

	stubCodexSwitch(t, accounts.CodexSwitchOutcome{AppClosed: true}, refused)
	a.lang = "zh"
	switchCodex(t, a, target.ID)
	tt := newTester(a.View, 1240, 780)
	tt.Frame()
	click(t, tt, "切换")
	waitCodexSwitch(t, a)
	if msg := codexMessage(a); !msg.err || msg.text != "切换期间 Agent 的登录发生了变化，请重试。 Codex 没有重新打开，请手动打开。" {
		t.Fatalf("a refused switch whose app did not come back: %+v", msg)
	}
	if codexLiveRefresh(t) != "live-refresh" {
		t.Fatal("the live sign-in changed")
	}
}

// TestCodexSwitchWithoutAServiceAsksNothing: with neither the app nor the
// service running there is nothing to interrupt, so the switch goes through
// as before and reaches Codex. A Codex session that is open keeps the sign-in
// it read when it started, and is named.
func TestCodexSwitchWithoutAServiceAsksNothing(t *testing.T) {
	a, target := codexSwitchFixture(t)
	stubCodexService(t, accounts.CodexService{Clients: 2})
	switchCodex(t, a, target.ID)
	if a.accountUI.confirmOpen || a.accountUI.confirmRunning != nil {
		t.Fatalf("no app or service is running, yet the switch asked: %+v", a.accountUI)
	}
	if msg := codexMessage(a); msg.err || msg.text != "Switched · Restart any other Codex session to use the new account." {
		t.Fatalf("open sessions were not named: %+v", msg)
	}
	if codexLiveRefresh(t) != "saved-refresh" {
		t.Fatal("the saved sign-in did not reach Codex")
	}

	stubCodexService(t, accounts.CodexService{})
	switchCodex(t, a, target.ID)
	if msg := codexMessage(a); msg.err || msg.text != "Switched · new sessions use this account." {
		t.Fatalf("nothing is running: %+v", msg)
	}
	// A menu click asks about Codex itself; the generic confirmation would
	// only be followed by that one.
	a.requestSwitch("codex", target.ID)
	waitCodexSwitch(t, a)
	if a.accountUI.confirmOpen {
		t.Fatal("a Codex menu click opened the generic confirmation")
	}
}

// TestCodexSwitchErrorsReadInChinese: the refusals a Codex switch adds say
// in both languages that the current sign-in was left alone.
func TestCodexSwitchErrorsReadInChinese(t *testing.T) {
	a := fixture(t)
	a.lang = "zh"
	expired := errors.New("this saved sign-in has expired; sign in again before switching to it")
	if got := a.switchError("codex", expired); got != "这个账号保存的登录已失效，请重新登录后再切换；当前登录未被更改。" {
		t.Fatalf("expired copy not translated: %q", got)
	}
	unreachable := errors.New("renew this saved sign-in: HTTP 503")
	if got := a.switchError("codex", unreachable); got != "刷新这个账号保存的登录失败（网络或登录服务暂时不可用），未做任何切换，请稍后重试。" {
		t.Fatalf("unavailable issuer not translated: %q", got)
	}
	stillRunning := fmt.Errorf("Codex %w", accounts.ErrClientStillRunning)
	if got := a.switchError("codex", stillRunning); got != "Codex 仍在运行，请先关闭它再切换。" {
		t.Fatalf("an app that will not exit not translated: %q", got)
	}
	a.lang = "en"
	if got := a.switchError("codex", expired); got != expired.Error() {
		t.Fatalf("English error changed: %q", got)
	}
}
