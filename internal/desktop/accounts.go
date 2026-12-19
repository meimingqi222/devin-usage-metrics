package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/devin-usage-metrics/internal/accounts"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncclient"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

type accountMessage struct {
	text string
	err  bool
}

type accountUIState struct {
	menuOpen        bool
	menuProvider    string
	menuCard        string
	switching       map[string]bool
	enabled         bool
	add             string
	confirmOpen     bool
	confirmProvider string
	confirmID       string
	confirmWho      string
	// confirmRunning is what Codex was running as when the open
	// confirmation was shown; it decides what the user agreed to have
	// stopped. nil for every other switch.
	confirmRunning *accounts.CodexService
	// removeID/removeWho hold a pending single-account removal; the
	// confirmation names the account because the removal also syncs.
	removeID, removeProvider, removeWho string
	// disableConfirm holds turning switching off while account sync is on:
	// that also stops account sync, which the plain switch never said.
	disableConfirm bool
	// devinRemoveOpen confirms removing Devin account devinRemove.
	devinRemoveOpen bool
	devinRemove     int
	devinRemoveWho  string
	renameID        string
	renameText      string
	removeAll       bool
	showHidden      bool
	managerMsg      string
	managerErr      bool
	message         map[string]accountMessage
	loginProvider   string
	loginStatus     string
	loginURL        string
	loginErr        string
	loginCancel     context.CancelFunc
	// Devin uses the official authorization-code page rather than an agent
	// CLI login. Token/JSON import also accepts cockpit-tools exports.
	devinMode, devinURL, devinCode, devinInput, devinOrg, devinEmail, devinPassword string
	devinMessage                                                                    string
	devinErr                                                                        bool
}

var accountProviders = []string{"devin", "claude", "codex", "antigravity", "grok", "workbuddy", "workbuddyai", "codebuddy", "codebuddycn", "trae", "traecn"}

func (a *App) profilesFor(provider string) []accounts.Profile {
	var out []accounts.Profile
	for _, p := range a.profiles {
		if p.Provider == provider && !p.Hidden {
			out = append(out, p)
		}
	}
	return out
}

func (a *App) allProfilesFor(provider string) []accounts.Profile {
	var out []accounts.Profile
	for _, p := range a.profiles {
		if p.Provider == provider {
			out = append(out, p)
		}
	}
	return out
}

// profileName keeps two accounts with the same detected name apart in the
// menu, even before the user renames one.
func (a *App) profileName(provider string, p accounts.Profile) string {
	return profileName(a.profiles, provider, p)
}

func profileName(profiles []accounts.Profile, provider string, p accounts.Profile) string {
	name := p.DisplayName()
	count := 0
	for _, q := range profiles {
		if q.Provider == provider && !q.Hidden && q.DisplayName() == name {
			count++
		}
	}
	if count > 1 && len(p.ID) >= 4 {
		return name + " (" + p.ID[:4] + ")"
	}
	return name
}

func (a *App) liveAccount(provider string) (quota.Account, bool) {
	for _, ar := range a.accounts {
		if ar.account.Provider == provider && ar.isLive {
			return ar.account, true
		}
	}
	for _, ar := range a.accounts {
		if ar.account.Provider == provider && ar.profileID == "" {
			return ar.account, true
		}
	}
	return quota.Account{}, false
}

// switchSource is the store a switch writes to. Devin keeps its CLI login in
// files that a switch can create, so a missing live CLI account must not
// block switching; the same goes for a WorkBuddy or Trae client the user
// signed out in, whose saved accounts are what log it back in. Every other
// provider needs a login to capture first.
func (a *App) switchSource(provider string) (quota.Account, bool) {
	if live, ok := a.liveAccount(provider); ok {
		return live, true
	}
	if provider == "devin" {
		return quota.DevinCLIStoreAccount(), true
	}
	if accounts.SwitchClosesClient(provider) {
		if store, ok := quota.ClientStoreAccount(provider); ok {
			return store, true
		}
	}
	return quota.Account{}, false
}

func (a *App) setAccountMessage(provider, text string, err bool) {
	if a.accountUI.message == nil {
		a.accountUI.message = map[string]accountMessage{}
	}
	if text == "" {
		delete(a.accountUI.message, provider)
		return
	}
	a.accountUI.message[provider] = accountMessage{text: text, err: err}
}

func (a *App) openAccounts() {
	a.settings = false
	a.settingsUI.open = false
	a.accountUI.enabled = a.accountStore.Enabled()
	a.accountUI.menuOpen = false
	a.accountUI.renameID, a.accountUI.renameText = "", ""
	a.accountUI.managerMsg, a.accountUI.managerErr = "", false
	a.screen = "accounts"
	// The tray's menu reaches here too, and the page lives in the main
	// window: bring it up.
	if a.trayUI.openDashboard != nil {
		a.trayUI.openDashboard()
	}
}

// accountsOpen reports whether the Accounts page is showing.
func (a *App) accountsOpen() bool { return a.screen == "accounts" }

func switchableProvider(provider string) bool {
	switch provider {
	case "devin", "claude", "codex", "antigravity", "grok", "workbuddy", "workbuddyai", "codebuddy", "codebuddycn", "trae", "traecn":
		return true
	}
	return false
}

// codexService and codexSwitch reach the real machine for a Codex switch:
// the process listing, and the switch that closes the desktop app and
// restarts the background service the user agreed to. Tests replace them so
// they never list the machine's processes or touch Codex.
var (
	codexService = accounts.FindCodexService
	codexSwitch  = (*accounts.Store).SwitchCodexApp
)

func (a *App) openAddAccount(provider string) {
	if !switchableProvider(provider) {
		return
	}
	a.accountUI.add = provider
	a.accountUI.loginErr = ""
	if provider == "devin" {
		a.accountUI.devinMode = "oauth"
		a.accountUI.devinURL = accounts.DevinSignInURL()
		a.accountUI.devinMessage, a.accountUI.devinErr = "", false
	}
}

// switchAccount is the explicit "Switch to this account" button. A switch
// that may close or restart the client confirms first.
func (a *App) switchAccount(provider, id string) {
	a.startSwitch(provider, id, provider == "antigravity" || provider == "devin" || accounts.SwitchClosesClient(provider))
}

// requestSwitch is a click on an account name in a menu. Elsewhere a click on
// a name only previews it, so a menu click that rewrote the agent's sign-in
// without asking surprised people; it always confirms first.
func (a *App) requestSwitch(provider, id string) {
	a.startSwitch(provider, id, true)
}

func (a *App) startSwitch(provider, id string, confirm bool) {
	live, ok := a.switchSource(provider)
	if !ok {
		a.setAccountMessage(provider, a.t("Sign in to this agent first; no live account was detected.", "请先在该 Agent 中登录，目前未检测到可用账号。"), true)
		return
	}
	// Codex asks about what it is running as once the process list is in.
	// The generic confirmation would only be followed by that one whenever
	// the desktop app or the background service is up.
	if !confirm || provider == "codex" {
		a.switchAccountNow(provider, id, live)
		return
	}
	a.accountUI.menuOpen = false
	for _, p := range a.profiles {
		if p.Provider == provider && p.ID == id {
			a.accountUI.confirmOpen = true
			a.accountUI.confirmProvider = provider
			a.accountUI.confirmID = id
			a.accountUI.confirmWho = a.profileName(provider, p)
			a.accountUI.confirmRunning = nil
			return
		}
	}
}

// switchAccountNow switches the sign-in and restarts nothing but what the
// provider's own flow finds running.
func (a *App) switchAccountNow(provider, id string, live quota.Account) {
	a.switchAccountConfirmed(provider, id, live, nil)
}

// switchAccountConfirmed switches the sign-in. running is what Codex was
// running as when the user confirmed the switch: the desktop app and the
// background service are stopped only as far as they were up then. nil means
// nothing was confirmed.
func (a *App) switchAccountConfirmed(provider, id string, live quota.Account, running *accounts.CodexService) {
	if a.accountUI.switching == nil {
		a.accountUI.switching = map[string]bool{}
	}
	if a.accountUI.switching[provider] {
		return
	}
	a.accountUI.switching[provider] = true
	a.accountUI.menuOpen = false
	if provider == "antigravity" {
		a.setAccountMessage(provider, a.t("Switching Antigravity and reconnecting its language service…", "正在切换 Antigravity 并重连语言服务…"), false)
	} else if provider == "devin" {
		a.setAccountMessage(provider, a.t("Switching Devin CLI and desktop sign-in…", "正在切换 Devin CLI 与桌面端登录…"), false)
	} else if accounts.SwitchClosesClient(provider) {
		a.setAccountMessage(provider, fmt.Sprintf(a.t("Switching %s; a running client is closed and reopened…", "正在切换 %s，运行中的客户端会关闭并重新打开…"), providerTitle(provider)), false)
	} else if running != nil {
		a.setAccountMessage(provider, a.t("Switching Codex; a running app or background service is closed and restarted…", "正在切换 Codex，运行中的应用或后台服务会关闭并重启…"), false)
	}
	a.work("switch/"+provider, func() func() {
		ctx := accountDiagnosticContext(a.ctx, "account_switch")
		ctx = syncdiag.WithFields(ctx, "provider", provider, "target_profile", accountRef(id), "source", accountRef(live.Key))
		started := time.Now()
		syncdiag.Log(ctx, "desktop_account_switch_start")
		var err error
		var found accounts.CodexService
		if provider == "codex" && running == nil {
			found = codexService(ctx)
			if found.App.Open || found.Running {
				// The app keeps the sign-in it read when it started, and the
				// service serves every other Codex client from what it read,
				// so the switch only shows once they are stopped, and
				// stopping them interrupts work in progress. Ask before
				// anything is written, as for a client that is closed and
				// reopened.
				return func() {
					delete(a.accountUI.switching, provider)
					a.askCodexRestart(provider, id, found)
				}
			}
		}
		var outcome accounts.CodexSwitchOutcome
		if provider == "codex" {
			// Closing the app, restarting the service and waiting for the app
			// to come back must all fit: the service restart alone is cut off
			// at 45 seconds.
			ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
			defer cancel()
			ctx = syncdiag.WithFields(syncdiag.WithRun(ctx), "operation", "account_switch", "provider", provider)
			var consent accounts.CodexConsent
			if running != nil {
				// The confirmation may have been open for minutes. List again
				// and act on what runs now: a process number from before it
				// may belong to another program by now.
				consent = accounts.CodexConsent{App: running.App.Open, Service: running.Running}
				found = codexService(ctx)
			}
			outcome, err = codexSwitch(a.accountStore, ctx, id, live, found, consent)
		} else if provider == "antigravity" {
			// Quitting, restarting and waiting for the client to come back
			// must all fit: the switch worker waits up to 15s for the
			// language service and again for the client itself.
			ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			ctx = syncdiag.WithFields(syncdiag.WithRun(ctx), "operation", "account_switch", "provider", provider)
			err = a.accountStore.SwitchApp(ctx, provider, id, live)
		} else if provider == "devin" {
			// Devin's switch refreshes auth1, closes the IDE and restarts it,
			// so give the whole flow the same generous budget.
			ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			ctx = syncdiag.WithFields(syncdiag.WithRun(ctx), "operation", "account_switch", "provider", provider)
			err = a.accountStore.SwitchApp(ctx, provider, id, live)
		} else if accounts.SwitchClosesClient(provider) {
			// The client gets a grace period to exit before it is killed,
			// and the relaunch follows the write.
			ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			ctx = syncdiag.WithFields(syncdiag.WithRun(ctx), "operation", "account_switch", "provider", provider)
			err = a.accountStore.SwitchApp(ctx, provider, id, live)
		} else {
			err = a.accountStore.SwitchContext(ctx, provider, id, live)
		}
		syncdiag.Log(ctx, "desktop_account_switch_result", "elapsed_ms", time.Since(started).Milliseconds(), "error", accounts.DiagnosticErrorCode(err))
		return func() {
			delete(a.accountUI.switching, provider)
			if err != nil {
				msg := a.switchError(provider, err)
				if outcome.AppClosed && !outcome.AppReopened {
					// The app was closed for a switch that did not happen.
					msg += " " + a.t("Codex did not reopen; open it yourself.", "Codex 没有重新打开，请手动打开。")
				}
				a.setAccountMessage(provider, msg, true)
				if a.accountsOpen() {
					a.accountUI.managerMsg, a.accountUI.managerErr = msg, true
				}
				// Some failures land after the sign-in was already written
				// (a client that did not reopen, a read-back mismatch); show
				// what the agent holds now instead of the pre-switch state.
				a.profiles = a.accountStore.List()
				a.updateQuotaRoster()
				a.refreshQuota(true)
				return
			}
			msg := a.t("Switched · new sessions use this account.", "已切换，新会话将使用该账号。")
			if provider == "codex" {
				msg = a.codexSwitchMessage(outcome, found)
			}
			a.setAccountMessage(provider, msg, false)
			if a.accountsOpen() {
				a.accountUI.managerMsg, a.accountUI.managerErr = msg, false
			}
			a.profiles = a.accountStore.List()
			a.updateQuotaRoster()
			syncdiag.Log(ctx, "desktop_account_switch_applied", "revision", a.quotaUI.rosterRevision)
			a.refreshQuota(true)
		}
	})
}

// codexSwitchMessage says what a Codex switch did to what Codex was running
// as: one sentence each for the desktop app and the background service, and
// for the sessions beside them, which keep their account until restarted. A
// step that did not work comes first, after a "but": the account did change.
func (a *App) codexSwitchMessage(outcome accounts.CodexSwitchOutcome, found accounts.CodexService) string {
	var done, failed []string
	if outcome.AppClosed {
		if outcome.AppReopened {
			done = append(done, a.t("Codex was closed and reopened on the new account.", "Codex 已关闭并重新打开，现在使用新账号。"))
		} else {
			failed = append(failed, a.t("Codex did not reopen; open it yourself.", "Codex 没有重新打开，请手动打开。"))
		}
	}
	if found.Running {
		if outcome.ServiceRestarted {
			done = append(done, a.t("Codex's background service was restarted.", "Codex 后台服务已重启。"))
		} else {
			failed = append(failed, a.t("Codex's background service did not restart: run codex app-server daemon restart.", "Codex 后台服务未能重启，请手动执行 codex app-server daemon restart。"))
		}
	}
	if found.Clients > 0 {
		done = append(done, a.t("Restart any other Codex session to use the new account.", "其他 Codex 会话需重启后才会使用新账号。"))
	}
	parts := append(failed, done...)
	if len(parts) == 0 {
		return a.t("Switched · new sessions use this account.", "已切换，新会话将使用该账号。")
	}
	sep := " "
	if a.lang == "zh" {
		sep = ""
	}
	if len(failed) > 0 {
		return a.t("Switched, but ", "账号已切换，但 ") + strings.Join(parts, sep)
	}
	return a.t("Switched · ", "已切换。") + strings.Join(parts, sep)
}

// switchError turns the store's known switch failures into the UI language;
// unknown errors pass through unchanged.
func (a *App) switchError(provider string, err error) string {
	if errors.Is(err, accounts.ErrClientStillRunning) {
		return fmt.Sprintf(a.t("%s is still running; close it and try the switch again.", "%s 仍在运行，请先关闭它再切换。"), providerTitle(provider))
	}
	if errors.Is(err, accounts.ErrClientReopenFailed) {
		return fmt.Sprintf(a.t("The account was switched, but %s did not reopen. Open it yourself.", "账号已切换，但 %s 没有重新打开，请手动打开。"), providerTitle(provider))
	}
	if errors.Is(err, accounts.ErrClientExitUnconfirmed) {
		return fmt.Sprintf(a.t("%s may still be running: its exit could not be confirmed. Close it and try the switch again.", "无法确认 %s 是否已退出，请确认它已关闭后重试。"), providerTitle(provider))
	}
	msg := err.Error()
	known := []struct{ en, zh string }{
		{"the live sign-in changed while switching", "切换期间 Agent 的登录发生了变化，请重试。"},
		{"the agent's sign-in store is read-only here", "该 Agent 的登录存储在本机为只读，无法切换。"},
		{"the sign-in did not read back as the selected account", "写入后读回的登录与所选账号不一致，请刷新后重试。"},
		{"holds the current account's sign-in", "这个保存副本里是当前账号的登录，请重新登录该账号以刷新副本。"},
		{"'s sign-in; sign in again to refresh it", "这个保存副本里是另一个账号的登录，请重新登录该账号以刷新副本。"},
		{"the saved sign-in belongs to a different account", "保存的登录属于另一个账号，请重新登录该账号。"},
		{"no saved sign-in", "这个账号在本机没有保存的登录，请重新登录。"},
		{"this saved sign-in has expired; sign in again before switching to it", "这个账号保存的登录已失效，请重新登录后再切换；当前登录未被更改。"},
		{"renew this saved sign-in", "刷新这个账号保存的登录失败（网络或登录服务暂时不可用），未做任何切换，请稍后重试。"},
		{"Codex started after the confirmation", "确认期间 Codex 又启动了，没有做任何切换，请重新切换。"},
		{"not a switchable account", "这个记录不是可切换的账号，请重新登录。"},
		{"account switching is off", "账号切换未启用。"},
		{"sign-in switched, but reopening Antigravity failed", "账号已切换，但重新打开 Antigravity 失败，请手动打开。"},
		{"Devin config.json is unreadable", "Devin CLI 的 config.json 无法解析，登录未被更改。请检查该文件后重试。"},
		{"Devin config.json has an unexpected devin section", "Devin CLI 的 config.json 中 devin 一节不是对象，登录未被更改。请检查该文件后重试。"},
		{"refresh the Devin session token", "Devin 会话令牌刷新失败，未做任何切换。请检查网络后重试。"},
		{"the CLI was switched; writing the IDE sign-in failed", "CLI 已切换，但写入 Devin IDE 登录失败。请关闭 IDE 后重试切换。"},
		{"the CLI was switched; the IDE sign-in was not", "CLI 已切换，但 Devin IDE 无法关闭，IDE 登录未变。请手动关闭 IDE 后重试切换。"},
		{"the Devin IDE may still be running", "无法确认 Devin IDE 是否已退出，请确认它已关闭后重试切换。"},
		{"the Devin IDE is still running", "Devin IDE 仍在运行，请先关闭它再切换。"},
	}
	if a.lang != "zh" {
		return msg
	}
	for _, k := range known {
		if strings.Contains(msg, k.en) {
			return k.zh
		}
	}
	return msg
}

// askRemoveDevin opens the confirmation for removing a saved Devin account.
// The button sits beside the active account's status, so a stray click used
// to delete it outright.
func (a *App) askRemoveDevin(index int, label string) {
	a.accountUI.devinRemoveOpen, a.accountUI.devinRemove, a.accountUI.devinRemoveWho = true, index, label
}

func (a *App) devinRemoveConfirm(c *ui.Context) {
	if !a.accountUI.devinRemoveOpen {
		return
	}
	text := fmt.Sprintf(a.t("Stop tracking the Devin account %s in this app? Devin itself stays signed in.", "不再在本应用中查询 Devin 账号 %s？Devin 自身的登录不受影响。"), a.accountUI.devinRemoveWho)
	if dangerConfirm(c, &a.accountUI.devinRemoveOpen, a.t("Remove Devin account", "移除 Devin 账号"), text, a.t("Cancel", "取消"), a.t("Remove", "移除")) == 1 {
		if err := quota.RemoveDevinAccount(a.accountUI.devinRemove); err != nil {
			a.message = err.Error()
		} else {
			a.refreshQuota(true)
		}
	}
}

func (a *App) accountsConfirm(c *ui.Context) {
	a.devinRemoveConfirm(c)
	if !a.accountUI.confirmOpen {
		return
	}
	provider := a.accountUI.confirmProvider
	if provider == "" {
		provider = "antigravity"
	}
	text := fmt.Sprintf(a.t(
		"Switch %s to %s? New sessions use this account; running sessions keep theirs until restarted.",
		"将 %s 切换到 %s？新会话会使用该账号，已运行的会话在重启前仍使用原账号。"), providerTitle(provider), a.accountUI.confirmWho)
	if provider == "antigravity" {
		text = fmt.Sprintf(a.t(
			"Switch to %s? Antigravity usually stays open and only reconnects its language service; if that fails it restarts. Save any work first.",
			"切换到 %s？Antigravity 通常保持打开，只重连语言服务；失败时会自动重启。请先保存工作。"), a.accountUI.confirmWho)
	} else if provider == "devin" {
		text = fmt.Sprintf(a.t(
			"Switch to %s? This writes both the Devin CLI login and the Devin desktop IDE sign-in; a running IDE is closed and reopened. Save any work first.",
			"切换到 %s？这会同时写入 Devin CLI 登录和 Devin 桌面端登录；正在运行的 IDE 会关闭并重新打开。请先保存工作。"), a.accountUI.confirmWho)
	} else if accounts.SwitchClosesClient(provider) {
		text = fmt.Sprintf(a.t(
			"Switch to %s? A running %s is closed and reopened to load the new sign-in. Save any work first.",
			"切换到 %s？正在运行的 %s 会关闭并重新打开以加载新登录。请先保存工作。"), a.accountUI.confirmWho, providerTitle(provider))
	} else if running := a.accountUI.confirmRunning; running != nil {
		// Only Codex's own confirmation reaches here, and it names what the
		// switch will stop: the app, the service, or both.
		switch {
		case running.App.Open && running.Running:
			text = fmt.Sprintf(a.t(
				"Switch to %s? The Codex app is closed and reopened to load the new account, and its background service restarts, which interrupts open Codex sessions. Save any work first.",
				"切换到 %s？Codex 应用会关闭并重新打开以加载新账号，后台服务也会重启，这会中断正在进行的 Codex 会话。请先保存工作。"), a.accountUI.confirmWho)
		case running.App.Open:
			text = fmt.Sprintf(a.t(
				"Switch to %s? The Codex app is closed and reopened to load the new account. Save any work first.",
				"切换到 %s？Codex 应用会关闭并重新打开以加载新账号。请先保存工作。"), a.accountUI.confirmWho)
		default:
			text = fmt.Sprintf(a.t(
				"Switch to %s? Codex's background service is running and restarts to load the new account, which interrupts open Codex sessions. Save any work first.",
				"切换到 %s？Codex 后台服务正在运行，会重启以加载新账号，这会中断正在进行的 Codex 会话。请先保存工作。"), a.accountUI.confirmWho)
		}
	}
	title := fmt.Sprintf(a.t("Switch %s account", "切换 %s 账号"), providerTitle(provider))
	running := a.accountUI.confirmRunning
	if ui.AlertDialog(c, &a.accountUI.confirmOpen, title, text, a.t("Cancel", "取消"), a.t("Switch", "切换")) == 1 {
		if live, ok := a.switchSource(provider); ok {
			a.switchAccountConfirmed(provider, a.accountUI.confirmID, live, running)
		}
	}
	if !a.accountUI.confirmOpen {
		a.accountUI.confirmRunning = nil
	}
}

// askCodexRestart opens the confirmation for a Codex switch that found the
// desktop app or the background service running. Nothing has been written yet.
func (a *App) askCodexRestart(provider, id string, running accounts.CodexService) {
	for _, p := range a.profiles {
		if p.Provider == provider && p.ID == id {
			a.accountUI.menuOpen = false
			a.accountUI.confirmOpen = true
			a.accountUI.confirmProvider = provider
			a.accountUI.confirmID = id
			a.accountUI.confirmWho = a.profileName(provider, p)
			a.accountUI.confirmRunning = &running
			return
		}
	}
}

// accountLabel is the card header's account name. It becomes a popover
// trigger only when the provider has more than one saved account.
func (a *App) accountLabel(c *ui.Context, ar accountResult, compact bool) ui.Element {
	t := c.Theme()
	if !ar.isLive && ar.profileID != "" {
		return ui.Text(c, ar.account.Label).FontSize(fontFor(compact, 11, 10)).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(ar.account.Label).TextColor(faint(t))
	}
	profiles := a.profilesFor(ar.account.Provider)
	switching := a.accountUI.switching[ar.account.Provider]
	needPicker := len(profiles) > 1
	if !needPicker && !switching {
		return ui.Row(c).Gap(fontFor(compact, 6, 4)).AlignItems(ui.Center).Shrink(1).MinWidth(0).Children(func() {
			if ar.isLive {
				ui.Box(c).Size(fontFor(compact, 6, 5), fontFor(compact, 6, 5)).Shrink(0).Radius(3).Background(quotaGreen)
			}
			ui.Text(c, ar.account.Label).FontSize(fontFor(compact, 11, 10)).Shrink(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(ar.account.Label).TextColor(t.TextMuted)
		})
	}
	size := fontFor(compact, 11, 10)
	pill := ui.Row(c.Key("account/"+ar.account.Provider)).MaxWidth(fontFor(compact, 220, 160)).Shrink(1).MinWidth(0).Gap(6).Padding(0, 6).Height(fontFor(compact, 24, 22)).Radius(4).AlignItems(ui.Center).Label(a.t("Account switcher", "账号切换")).Focusable()
	pillBG, pillBorder := controlColor, strongBorder
	if compact {
		pillBG, pillBorder = trayPill, trayBorder
	}
	if pill.Hovered() || (a.accountUI.menuOpen && a.accountUI.menuProvider == ar.account.Provider) {
		pill.Background(pillBG).Border(1, pillBorder)
	}
	pill.Children(func() {
		if switching {
			ui.Spinner(c).Size(size, size)
			ui.Text(c, a.t("Switching…", "正在切换…")).FontSize(size).TextColor(t.TextMuted).NoWrap()
			return
		}
		ui.Box(c).Size(6, 6).Shrink(0).Radius(3).Background(syncOnColor)
		ui.Text(c, ar.account.Label).FontSize(size).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(ar.account.Label)
		ui.Text(c, "▾").FontSize(9).Shrink(0).TextColor(faint(t))
	})
	if !switching && pill.Clicked() {
		if a.accountUI.menuOpen && a.accountUI.menuCard == ar.account.Key {
			a.accountUI.menuOpen = false
		} else {
			a.accountUI.menuProvider = ar.account.Provider
			a.accountUI.menuCard = ar.account.Key
			a.accountUI.menuOpen = true
		}
	}
	if !switching && a.accountUI.menuOpen && a.accountUI.menuCard == ar.account.Key {
		ui.PopoverBase(c, pill, &a.accountUI.menuOpen, func(panel ui.Element) {
			a.accountMenu(c, panel, ar, compact)
		})
	}
	return pill
}

func (a *App) accountMenu(c *ui.Context, panel ui.Element, ar accountResult, compact bool) {
	t := c.Theme()
	profiles := a.profilesFor(ar.account.Provider)
	w := fontFor(compact, 280, 238)
	bg, border := t.Surface, strongBorder
	if compact {
		bg, border = trayCard, trayBorder
	}
	panel.Width(w).Padding(4).Gap(2).Radius(6).Background(bg).Border(1, border).Shadow(0, 8, 24, 0, ui.Hex("#000000").Alpha(.55))
	panel.Children(func() {
		if !a.accountStore.Enabled() {
			ui.Text(c, a.t("Account switching is off. It stores account names and, only after you enable it, sign-ins on this device.", "账号切换未启用。启用后才在本机保存账号名称和登录信息。")).FontSize(10.5).TextColor(t.TextMuted).Padding(6, 8)
			if menuButton(c, a.t("Enable account switching…", "启用账号切换…"), compact).Clicked() {
				a.accountUI.menuOpen = false
				a.openAccounts()
			}
			return
		}
		for _, p := range profiles {
			a.accountMenuItem(c, ar.account.Provider, p, compact)
		}
		if len(profiles) == 0 {
			ui.Text(c, ar.account.Label).FontSize(11).TextColor(t.Text).Padding(6, 8)
		}
		ui.Box(c).Height(1).Shrink(0).Margin(3, 0).Background(t.Border)
		// Only a switchable agent can take another saved account; the menu is
		// reachable from every quota card, Devin included.
		if switchableProvider(ar.account.Provider) && menuButton(c, "+ "+a.t("Add account…", "添加账号…"), compact).Clicked() {
			a.accountUI.menuOpen = false
			a.openAccounts()
			a.openAddAccount(ar.account.Provider)
		}
		if menuButton(c, a.t("Manage accounts…", "管理账号…"), compact).Clicked() {
			a.accountUI.menuOpen = false
			a.openAccounts()
		}
		ui.Text(c, a.t("Running sessions keep their current account.", "已运行的会话在重启前仍使用原账号。")).FontSize(9).TextColor(faint(t)).Padding(4, 8, 6)
	})
}

func (a *App) accountMenuItem(c *ui.Context, provider string, p accounts.Profile, compact bool) {
	t := c.Theme()
	height := fontFor(compact, 34, 28)
	name := a.profileName(provider, p)
	row := ui.Row(c.Key("account-item/"+p.ID)).FillWidth().Height(height).Shrink(0).Padding(0, 8).Gap(8).Radius(4).AlignItems(ui.Center).Label(name).Focusable()
	switch {
	case p.Active:
		row.Background(t.Accent.Alpha(.12))
	case row.Hovered():
		row.Background(t.SurfaceHover)
	}
	if p.Writable && !p.Active {
		if row.Clicked() {
			a.requestSwitch(provider, p.ID)
		}
	}
	row.Children(func() {
		if p.Active {
			ui.Icon(c, checkIcon).Size(11, 11).Shrink(0).TextColor(t.Accent)
		} else {
			ui.Box(c).Size(7, 7).Shrink(0).Radius(3.5).Border(1, faint(t).Alpha(.6))
		}
		ui.Column(c).Grow(1).MinWidth(0).Gap(0).Children(func() {
			text := ui.Text(c, name).FontSize(fontFor(compact, 11, 10)).TextColor(t.Text).SingleLine().Ellipsis("…").Tooltip(name)
			if p.Active {
				text.TextColor(t.Accent)
			}
			sub := p.Plan
			if !p.Active && p.LastUsedAt > 0 {
				sub = strings.TrimSpace(strings.Join(nonEmpty(sub, fmt.Sprintf(a.t("%s ago", "%s前"), shortAge(time.Since(time.Unix(p.LastUsedAt, 0))))), " · "))
			}
			if !p.Writable && p.Reason != "" {
				sub = p.Reason
			}
			if sub != "" {
				color := faint(t)
				if !p.Writable {
					color = quotaAmber
				}
				ui.Text(c, sub).FontSize(fontFor(compact, 9.5, 9)).TextColor(color).SingleLine().Ellipsis("…")
			}
		})
		if p.Active {
			ui.Text(c, a.t("Active", "当前使用")).FontSize(9).TextColor(t.Accent).NoWrap()
		}
	})
}

func menuButton(c *ui.Context, label string, compact bool) ui.Element {
	t := c.Theme()
	b := ui.ButtonBase(c).Label(label).FontSize(fontFor(compact, 11, 10)).FillWidth().Height(fontFor(compact, 28, 24)).Padding(0, 8).Radius(4).AlignItems(ui.Center).Justify(ui.Start)
	b.Children(func() { ui.Text(c, label).NoWrap() })
	if b.Hovered() {
		b.Background(t.SurfaceHover)
	}
	return b
}

func fontFor(compact bool, wide, small float32) float32 {
	if compact {
		return small
	}
	return wide
}

func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

func shortAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// accountLoginSupported reports whether the add dialog can sign in for the
// provider here. Devin takes its own form; the rest sign in through the
// agent CLI, Google, or the Tencent plugin flow.
func accountLoginSupported(provider string) bool {
	switch provider {
	case "claude", "codex", "grok", "antigravity":
		return true
	default:
		return accounts.TencentLoginSupported(provider) || accounts.TraeLoginSupported(provider)
	}
}

// startAccountLogin adds an account without touching the live sign-in.
// Claude and Codex run their own browser login in an isolated config
// directory; Antigravity uses Google OAuth and the Tencent providers the
// plugin OAuth flow in this process.
func (a *App) startAccountLogin(provider string) {
	if a.accountUI.loginProvider != "" {
		return
	}
	if !a.accountStore.Enabled() {
		a.message = a.t("Enable account switching first.", "请先启用账号切换。")
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Minute)
	ctx = syncdiag.WithFields(syncdiag.WithRun(ctx), "operation", "account_login", "provider", provider)
	a.accountUI.loginProvider = provider
	a.accountUI.loginStatus = a.t("Waiting for the browser sign-in…", "正在等待浏览器登录…")
	a.accountUI.loginURL, a.accountUI.loginErr = "", ""
	a.accountUI.loginCancel = cancel
	go func() {
		defer cancel()
		syncdiag.Log(ctx, "account_login_start")
		var doc map[string]any
		var kind string
		var err error
		openLoginURL := func(raw string) {
			a.post(func() {
				a.accountUI.loginURL = raw
				if a.openURL != nil {
					a.openURL(raw)
				}
			})
		}
		switch {
		case provider == "antigravity":
			doc, kind, err = accounts.AntigravityLogin(ctx, openLoginURL, func() {
				a.post(func() {
					if ctx.Err() == nil {
						a.accountUI.loginStatus = a.t("Google authorized. Exchanging credentials…", "Google 已授权，正在换取登录凭证…")
					}
				})
			})
		case accounts.TencentLoginSupported(provider):
			doc, kind, err = accounts.TencentLogin(ctx, provider, openLoginURL)
		case accounts.TraeLoginSupported(provider):
			doc, kind, err = accounts.TraeLogin(ctx, provider, openLoginURL)
		default:
			doc, kind, err = accounts.CLILogin(ctx, provider)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			syncdiag.Log(ctx, "account_login_save_start")
			_, err = a.accountStore.Add(provider, doc, kind)
		}
		syncdiag.Log(ctx, "account_login_end", "error", syncdiag.ErrorCode(err))
		a.post(func() {
			a.accountUI.loginProvider, a.accountUI.loginStatus, a.accountUI.loginURL = "", "", ""
			a.accountUI.loginCancel = nil
			if err != nil {
				// The dialog renders the failure; the page banner behind the
				// modal would hide it.
				switch {
				case errors.Is(err, context.Canceled):
				case errors.Is(err, context.DeadlineExceeded):
					a.accountUI.loginErr = a.t("Sign-in timed out. Try again.", "登录超时，请重试。")
					if provider == "antigravity" {
						a.accountUI.loginErr = a.t("Google sign-in timed out. Check the connection to oauth2.googleapis.com and try again.", "Google 登录超时，请检查到 oauth2.googleapis.com 的网络连接后重试。")
					}
				default:
					a.accountUI.loginErr = err.Error()
				}
				return
			}
			a.accountUI.add = ""
			a.profiles = a.accountStore.List()
			a.message = a.t("Account added. It is ready to switch.", "账号已添加，可以切换了。")
			a.accountChanged()
		})
	}()
}

func (a *App) cancelAccountLogin() {
	if a.accountUI.loginCancel != nil {
		a.accountUI.loginCancel()
		a.accountUI.loginCancel = nil
	}
	a.accountUI.loginStatus = a.t("Cancelling…", "正在取消…")
}

func accountButton(c *ui.Context, label string, accent bool) ui.Element {
	t := c.Theme()
	b := ui.Button(c, label).FontSize(11.5).FixedLineHeight(18).Padding(3, 10).Radius(4).
		Border(1, t.Border).Shadow(0, 0, 0, 0, ui.Color{}).
		Background(ui.Hex("#161b26")).TextColor(t.TextMuted)
	if b.Hovered() {
		b.Background(t.SurfaceHover).TextColor(t.Text).Border(1, strongBorder)
	}
	if accent {
		b.Background(t.Accent.Alpha(.15)).Border(1, t.Accent.Alpha(.35)).TextColor(t.Accent)
		if b.Hovered() {
			b.Background(t.Accent.Alpha(.25))
		}
	}
	return b
}

// setAccountSwitching keeps a slow store mutation off the UI thread: a
// Keychain approval elsewhere in the account store can legitimately wait for
// the user, while the toggle itself must stay responsive.
func (a *App) setAccountSwitching(on bool) {
	a.accountUI.enabled = on
	a.work("account-enabled", func() func() {
		err := a.accountStore.SetEnabled(on)
		return func() {
			if err != nil {
				a.message = err.Error()
				a.accountUI.enabled = !on
				return
			}
			if on {
				a.refreshQuota(true)
			} else {
				a.lockAccountSync()
			}
		}
	})
}

// accountsView is the Accounts page: the one place that manages saved
// accounts, switching and account sync. It replaced a dialog that also held
// all of this behind a 380px scroll, with sync split off into Settings and
// its password into a third dialog.
func (a *App) accountsView(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(12).MaxWidth(820).Children(func() {
		// 1. Header toolbar with title, description, and top-right actions
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, a.t("Accounts", "账号")).FontSize(16).Bold().TextColor(t.Text)
				ui.Text(c, a.t("Switches the agent's own sign-in. Running sessions keep their account until restarted.", "切换 Agent 自己的登录。已运行的会话在重启前仍使用原账号。")).FontSize(11).TextColor(t.TextMuted)
			})
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				imp := accountButton(c, a.t("Import accounts", "导入账号"), false).Disabled(!a.accountUI.enabled || a.busy["account-backup"])
				if imp.Clicked() {
					a.openAccountBackup("import")
				}
				exp := accountButton(c, a.t("Export accounts", "导出账号"), false).Disabled(len(a.profiles) == 0 || a.busy["account-backup"])
				if exp.Clicked() {
					a.openAccountBackup("export")
				}
				if accountButton(c, a.t("Diagnostic log", "诊断日志"), false).Clicked() {
					a.recordAccountDiagnostics()
					if a.openFolder != nil {
						a.openFolder(filepath.Dir(syncdiag.Path()))
					}
				}
			})
		})
		if a.accountUI.managerMsg != "" {
			color := quotaGreen
			if a.accountUI.managerErr {
				color = quotaRose
			}
			ui.Text(c, a.accountUI.managerMsg).FontSize(11).TextColor(color)
		}

		// 2. Control panel card: account switching & sync settings
		ui.Column(c).Radius(6).Background(t.Surface).Border(1, t.Border).Children(func() {
			before := a.accountStore.Enabled()
			a.accountUI.enabled = before
			ui.Row(c).Padding(10, 14).Gap(12).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, a.t("Account switching", "账号切换")).FontSize(12).FontWeight(600).TextColor(t.Text)
					if !a.accountUI.enabled {
						ui.Text(c, a.t("Off keeps this app read-only: it only queries quotas. Enabling stores account names and copies of the agents' sign-ins on this device.", "关闭时只查询配额，不写任何登录；启用后才在本机保存账号名称和 Agent 登录副本。")).FontSize(10.5).TextColor(faint(t))
					} else {
						ui.Text(c, a.t("Allows switching between multiple accounts for supported agents on this device.", "允许在本机保存多个 Agent 登录凭证并在新会话中切换使用。")).FontSize(10.5).TextColor(t.TextMuted)
					}
				})
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Switch(c, &a.accountUI.enabled).Label(a.t("Account switching", "账号切换"))
					if a.accountUI.enabled {
						status := a.t("On", "已启用")
						ui.Text(c, status).FontSize(10.5).TextColor(quotaGreen).FontWeight(600)
					} else {
						ui.Text(c, a.t("Off", "未启用")).FontSize(10.5).TextColor(faint(t))
					}
				})
			})
			if a.accountUI.enabled != before && !a.accountUI.enabled && syncclient.ReadAccountSyncConfig().Enabled {
				a.accountUI.enabled = before
				a.accountUI.disableConfirm = true
			} else if a.accountUI.enabled != before {
				a.setAccountSwitching(a.accountUI.enabled)
			}
			a.accountSyncSettings(c)
		})

		// 3. Provider account cards
		hidden := 0
		for _, p := range a.profiles {
			if p.Hidden {
				hidden++
			}
		}
		for _, provider := range accountProviders {
			a.accountSection(c, provider)
		}
		if hidden > 0 {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				label := fmt.Sprintf(a.t("Show hidden legacy copies (%d)", "显示已隐藏的旧副本（%d）"), hidden)
				if a.accountUI.showHidden {
					label = a.t("Hide legacy copies", "隐藏旧副本")
				}
				if accountButton(c, label, false).Clicked() {
					a.accountUI.showHidden = !a.accountUI.showHidden
				}
			})
		}

		// 4. Footer maintenance section
		ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(6, 0, 0).Children(func() {
			ui.Text(c, a.accountStorePath()).FontSize(9.5).TextColor(faint(t)).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if a.openFolder != nil {
				if accountButton(c, a.t("Open folder", "打开目录"), false).Clicked() {
					a.openFolder(a.accountStorePath())
				}
			}
			known := a.accountStore.Reconciled()
			removeOthers := accountButton(c, a.t("Remove other saved accounts", "移除其他已保存账号"), false).Disabled(!known)
			if !known {
				removeOthers.Label(a.t("Remove other saved accounts (finding the accounts in use…)", "移除其他已保存账号（正在识别当前登录…）"))
			}
			if removeOthers.Clicked() {
				a.accountUI.removeAll = true
			}
		})
	})
	if a.accountUI.removeAll {
		// The accounts the agents are signed in to are occupied and stay; only
		// the saved copies of the others go, and those removals sync.
		text := a.t("Remove every saved account except the ones the agents are signed in to? The accounts in use stay listed.", "移除除各 Agent 当前登录之外的全部已保存账号？正在使用的账号会保留。")
		if syncclient.ReadAccountSyncConfig().Enabled {
			text = a.t("Remove every saved account except the ones the agents are signed in to, and sync the removals to your other devices? The accounts in use stay listed.", "移除除各 Agent 当前登录之外的全部已保存账号，并同步删除其他设备上的副本？正在使用的账号会保留。")
		}
		if dangerConfirm(c, &a.accountUI.removeAll, a.t("Remove saved accounts", "移除已保存账号"), text, a.t("Cancel", "取消"), a.t("Remove", "移除")) == 1 {
			if err := a.accountStore.RemoveAll(); err != nil {
				a.accountUI.managerMsg, a.accountUI.managerErr = err.Error(), true
			} else {
				a.profiles = a.accountStore.List()
				a.accountUI.managerMsg, a.accountUI.managerErr = a.t("Saved accounts removed.", "已移除保存的账号。"), false
				a.accountChanged()
			}
		}
	}
	a.removeAccountConfirm(c)
	a.disableSwitchingConfirm(c)
}

func (a *App) removeAccountConfirm(c *ui.Context) {
	if a.accountUI.removeID == "" {
		return
	}
	open := true
	text := fmt.Sprintf(a.t("Remove %s and its saved sign-in from this device? The agent's current sign-in is not affected.", "从本机移除 %s 及其保存的登录？Agent 当前的登录不受影响。"), a.accountUI.removeWho)
	if syncclient.ReadAccountSyncConfig().Enabled {
		text = fmt.Sprintf(a.t("Remove %s and its saved sign-in? The removal also syncs to your other devices. The agent's current sign-in is not affected.", "移除 %s 及其保存的登录？移除会同步到你的其他设备，Agent 当前的登录不受影响。"), a.accountUI.removeWho)
	}
	choice := dangerConfirm(c, &open, a.t("Remove account", "移除账号"), text, a.t("Cancel", "取消"), a.t("Remove", "移除"))
	provider, id := a.accountUI.removeProvider, a.accountUI.removeID
	if choice == 1 {
		if err := a.accountStore.Remove(provider, id); err != nil {
			a.accountUI.managerMsg, a.accountUI.managerErr = err.Error(), true
		} else {
			a.profiles = a.accountStore.List()
			a.accountUI.managerMsg, a.accountUI.managerErr = a.t("Account removed.", "账号已移除。"), false
			a.accountChanged()
		}
	}
	if !open || choice >= 0 {
		a.accountUI.removeID, a.accountUI.removeProvider, a.accountUI.removeWho = "", "", ""
	}
}

// disableSwitchingConfirm asks before turning switching off while account
// sync is on: the toggle also stops account sync, which flipping it never
// said.
func (a *App) disableSwitchingConfirm(c *ui.Context) {
	if !a.accountUI.disableConfirm {
		return
	}
	text := a.t("Turn off account switching? Account sync pauses too, and turning it back on may ask for the sync password again. Saved accounts stay on this device.", "关闭账号切换？账号同步也会暂停，再次开启时可能需要重新输入同步密码。已保存的账号会保留在本机。")
	if dangerConfirm(c, &a.accountUI.disableConfirm, a.t("Turn off account switching", "关闭账号切换"), text, a.t("Cancel", "取消"), a.t("Turn off", "关闭")) == 1 {
		a.setAccountSwitching(false)
	}
}

func (a *App) accountSection(c *ui.Context, provider string) {
	t := c.Theme()
	profiles := a.profilesFor(provider)
	hidden := 0
	for _, p := range a.profiles {
		if p.Provider == provider && p.Hidden {
			hidden++
		}
	}
	if a.accountUI.showHidden {
		profiles = a.allProfilesFor(provider)
	}
	ui.Column(c).Radius(6).Background(t.Surface).Border(1, t.Border).Children(func() {
		// Header row with Provider icon, title, count pill, and "+ Add account" button
		ui.Row(c).Padding(8, 12).Background(ui.Hex("#11131a")).BorderWidth(0, 0, 1, 0).BorderColor(t.Border).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Column(c).Size(20, 20).Radius(4).Background(ui.Hex("#171b24")).Border(1, ui.Hex("#232938")).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				if logo := providerLogos[providerName(provider)]; logo != nil {
					ui.Image(c, logo).Size(12, 12)
				} else {
					ui.Text(c, strings.ToUpper(providerName(provider)[:1])).FontSize(10).Bold().TextColor(providerColor(provider))
				}
			})
			ui.Text(c, providerTitle(provider)).FontSize(12).FontWeight(600).TextColor(t.Text)
			ui.Text(c, fmt.Sprintf("%d", len(profiles))).FontSize(10).TextColor(faint(t)).Padding(1, 6).Radius(10).Background(ui.Hex("#1a1e2a")).Border(1, t.Border)
			ui.Spacer(c)
			if a.accountStore.Enabled() {
				addBtn := accountButton(c, "+ "+a.t("Add account", "添加账号"), false).Label(fmt.Sprintf(a.t("Add %s account", "添加 %s 账号"), providerTitle(provider)))
				if addBtn.Clicked() {
					a.openAddAccount(provider)
				}
			}
		})
		for i, p := range profiles {
			a.accountManagerRow(c, provider, p, i > 0)
		}
		if len(profiles) == 0 {
			if live, ok := a.liveAccount(provider); ok {
				reason := live.LoginNote()
				if reason == "" {
					reason = live.ReadOnlyReason()
				}
				// Say what actually happens: a refresh in flight adds the
				// sign-in; once it has run without adding it, waiting longer
				// changes nothing, so point at the retry.
				if reason == "" {
					switch {
					case !a.accountStore.Enabled():
						reason = a.t("Enable account switching to add this sign-in.", "启用账号切换即可自动加入该登录。")
					case a.busy["quota"]:
						reason = a.t("Adding this sign-in…", "正在识别并加入该登录…")
					default:
						reason = a.t("This sign-in was not added. Use Query again to retry, or sign in again.", "该登录尚未加入。可点击“重新查询”重试，或重新登录。")
					}
				}
				apiKey := strings.Contains(reason, "API-key mode")
				if apiKey {
					reason = a.t("Codex is in API-key mode; there is no account to switch", "当前为 API Key 直连模式，无需切换账号")
				} else if strings.Contains(reason, "quota-only") {
					reason = a.t("This Devin card signs in with a web cookie and can only query quota. Sign in to the Devin CLI to switch accounts.", "这张 Devin 卡片使用网页 Cookie 登录，只能查询配额。登录 Devin CLI 后即可切换账号。")
				}
				ui.Row(c).Padding(10, 14).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Box(c).Size(6, 6).Radius(3).Background(faint(t).Alpha(.6))
					ui.Column(c).Grow(1).MinWidth(0).Children(func() {
						ui.Text(c, providerName(provider)).FontSize(12).SingleLine().Ellipsis("…")
						ui.Text(c, reason).FontSize(10.5).TextColor(t.TextMuted).SingleLine().Ellipsis("…")
					})
					if apiKey {
						ui.Text(c, a.t("API key", "API Key 模式")).FontSize(9.5).TextColor(faint(t)).Padding(1, 5).Radius(3).Border(1, t.Border).NoWrap()
					}
				})
			}
		}
	})
}

func (a *App) accountManagerRow(c *ui.Context, provider string, p accounts.Profile, hasDivider bool) {
	t := c.Theme()
	row := ui.Row(c.Key("manager/"+p.ID)).FillWidth().MinHeight(40).Padding(6, 12).Gap(10).AlignItems(ui.Center)
	if hasDivider {
		row.BorderWidth(1, 0, 0, 0).BorderColor(t.Border.Alpha(.5))
	}
	if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	if a.accountUI.renameID == p.ID {
		row.Children(func() {
			ui.Text(c, a.profileName(provider, p)).FontSize(11).TextColor(faint(t))
			input := ui.TextInputBase(c, &a.accountUI.renameText).Label(a.t("Account name", "账号名称")).FontSize(11).FixedLineHeight(20).Padding(3, 8).Radius(4).Grow(1).Background(ui.Hex("#101014")).Border(1, t.Border)
			if input.Focused() {
				input.Border(1, t.Accent)
			}
			if settingsButton(c, a.t("Save", "保存"), true).Clicked() {
				if err := a.accountStore.Rename(provider, p.ID, a.accountUI.renameText); err != nil {
					a.message = err.Error()
				} else {
					a.profiles = a.accountStore.List()
					a.accountUI.renameID = ""
					a.accountChanged()
				}
			}
			if settingsButton(c, a.t("Cancel", "取消"), false).Clicked() {
				a.accountUI.renameID = ""
			}
		})
		return
	}
	row.Children(func() {
		if p.Active {
			ui.Icon(c, checkIcon).Size(12, 12).Shrink(0).TextColor(t.Accent)
		} else {
			ui.Box(c).Size(7, 7).Shrink(0).Radius(3.5).Border(1, faint(t).Alpha(.6))
		}
		name := a.profileName(provider, p)
		ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				text := ui.Text(c, name).FontSize(12).TextColor(t.Text).SingleLine().Ellipsis("…").Tooltip(name)
				if p.Active {
					text.FontWeight(600)
				}
				if p.Active {
					ui.Text(c, a.t("Active now", "当前使用")).FontSize(9.5).TextColor(quotaGreen).Padding(0, 4).Radius(3).Background(quotaGreen.Alpha(.1)).NoWrap()
				}
			})
			var subParts []string
			if p.Plan != "" {
				subParts = append(subParts, strings.ToUpper(p.Plan))
			}
			if p.Email != "" && p.Email != name {
				subParts = append(subParts, p.Email)
			}
			if p.Active {
				subParts = append(subParts, a.t("Active now", "当前使用"))
			} else {
				subParts = append(subParts, a.t("Backup copy", "备用副本"))
			}
			if p.Hidden {
				subParts = append(subParts, a.t("Hidden legacy copy", "已隐藏的旧副本"))
			}
			if p.Reason != "" {
				subParts = append(subParts, p.Reason)
			}
			if len(subParts) > 0 {
				ui.Text(c, strings.Join(subParts, " · ")).FontSize(10).TextColor(faint(t)).SingleLine().Ellipsis("…")
			}
			if skip, ok := a.skippedFor(provider, p.ID); ok {
				ui.Text(c, a.skippedReason(skip.Reason)).FontSize(10).TextColor(quotaAmber).SingleLine().Ellipsis("…")
			}
		})
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			if !p.Active {
				switching := a.accountUI.switching[provider]
				swBtn := ui.ButtonBase(c.Key("sw-row/"+p.ID)).Label(a.t("Switch to this account", "切为此账号")).Gap(4).Padding(2, 8).Radius(4).Background(t.Accent.Alpha(.15)).Border(1, t.Accent.Alpha(.35)).Disabled(!p.Writable || switching)
				if swBtn.Hovered() {
					swBtn.Background(t.Accent.Alpha(.25))
				}
				swBtn.Children(func() {
					if switching {
						ui.Spinner(c).Size(10, 10)
						ui.Text(c, a.t("Switching…", "正在切换…")).FontSize(10).TextColor(t.TextMuted).NoWrap()
					} else {
						ui.Text(c, a.t("Switch to this account", "切为此账号")).FontSize(10.5).FontWeight(600).TextColor(t.Accent).NoWrap()
					}
				})
				if swBtn.Clicked() {
					a.switchAccount(provider, p.ID)
				}
			}
			if accountButton(c, a.t("Rename", "重命名"), false).Label(a.t("Rename ", "重命名 ") + a.profileName(provider, p)).Clicked() {
				a.accountUI.renameID, a.accountUI.renameText = p.ID, p.DisplayName()
			}
			// An account in use is occupied: the refresh captures it again, so
			// removing its copy only undoes itself. The label check also covers a
			// sign-in switched outside the app before the refresh bound it here.
			if !p.Active {
				// Removal is destructive and syncs: it reads as a danger
				// action and asks first, unlike Rename beside it.
				if accountButton(c, a.t("Remove", "移除"), false).Label(a.t("Remove ", "移除 ") + a.profileName(provider, p)).TextColor(quotaRose.Alpha(.8)).Clicked() {
					if live, ok := a.liveAccount(provider); ok && p.Email != "" && strings.EqualFold(live.Label, p.Email) {
						a.accountUI.managerMsg = a.t("This is the live account. Switch to another account before removing it.", "这是当前正在使用的账号。请先切换到其他账号再移除。")
						a.accountUI.managerErr = true
					} else {
						a.accountUI.removeID, a.accountUI.removeProvider, a.accountUI.removeWho = p.ID, provider, a.profileName(provider, p)
					}
				}
			}
		})
	})
}

func (a *App) addAccountDialog(c *ui.Context) {
	if a.accountUI.add == "" {
		return
	}
	provider := a.accountUI.add
	t := c.Theme()
	faintText := faint(t)
	isLoggingIn := a.accountUI.loginProvider == provider

	open := true
	ui.DialogBase(c.Key("dialog/add/"+provider), &open, func(back, panel ui.Element) {
		back.Background(ui.RGBA(0, 0, 0, .6))
		width := float32(440)
		if provider == "devin" {
			width = 520
		}
		panel.Width(width).Padding(18, 20).Gap(14).Radius(8).Background(t.Surface).Border(1, strongBorder).Shadow(0, 8, 24, 0, ui.Hex("#000000").Alpha(.5))

		// 1. Header
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Size(24, 24).Shrink(0).Radius(5).Background(ui.Hex("#171b24")).Border(1, ui.Hex("#232938")).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				if logo := providerLogos[providerName(provider)]; logo != nil {
					ui.Image(c, logo).Size(14, 14)
				} else {
					ui.Text(c, strings.ToUpper(providerName(provider)[:1])).FontSize(11).Bold().TextColor(providerColor(provider))
				}
			})
			ui.Column(c).Gap(1).Grow(1).Children(func() {
				title := fmt.Sprintf(a.t("Add %s account", "添加 %s 账号"), providerTitle(provider))
				ui.Text(c, title).FontSize(13).FontWeight(600).NoWrap()
				ui.Text(c, a.t("Stored in an isolated copy; does not affect active sessions", "在独立副本中存储，不影响当前会话凭证")).FontSize(10.5).TextColor(faintText)
			})
			closeBtn := settingsButton(c, "", false).Padding(3, 6).Label(a.t("Close", "关闭"))
			closeBtn.Children(func() { ui.Icon(c, closeIcon).Size(12, 12) })
			if closeBtn.Clicked() {
				if isLoggingIn {
					a.cancelAccountLogin()
				}
				a.accountUI.add, a.accountUI.loginErr = "", ""
			}
		})

		if provider == "devin" {
			a.devinAddAccountForm(c)
			return
		}

		// 2. Explanatory notice banner
		ui.Column(c).Padding(10, 12).Radius(5).Background(ui.Hex("#10131c")).Border(1, t.Border).Children(func() {
			var text string
			switch provider {
			case "antigravity":
				text = a.t(
					"Opens Google sign-in in your system browser. Google refresh tokens don't rotate, so the saved copy stays valid. You can switch to this account anytime.",
					"将在系统默认浏览器中打开 Google 账户授权页。授权完成后副本将自动保存在本机，可在卡片顶部随时切换预览或激活。")
			case "workbuddy", "codebuddy", "codebuddycn", "trae", "traecn":
				text = fmt.Sprintf(a.t(
					"Opens the %s sign-in page in your system browser. When sign-in finishes the account copy is stored on this device; your current sign-in stays unchanged.",
					"将在系统浏览器中打开 %s 登录页，登录完成后账号副本保存在本机，当前登录保持不变。"), providerTitle(provider))
			default:
				text = a.t(
					"Signs in through the agent's own browser flow, in a separate config folder. Your current sign-in stays as it is.",
					"通过 Agent 自己的浏览器登录流程，在独立配置目录中登录；当前登录保持不变。")
			}
			ui.Text(c, text).FontSize(11).FixedLineHeight(16).TextColor(t.TextMuted)
		})

		// 3. Primary action card
		ui.Column(c).Padding(12, 14).Radius(6).Background(ui.Hex("#111520")).Border(1, t.Accent.Alpha(.25)).AlignItems(ui.Center).Gap(8).Children(func() {
			if isLoggingIn {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(6, 0).Children(func() {
					ui.Spinner(c)
					ui.Text(c, a.accountUI.loginStatus).FontSize(12).TextColor(t.Accent).FontWeight(500)
				})
				ui.Row(c).Gap(8).Children(func() {
					if a.accountUI.loginURL != "" {
						reopen := settingsButton(c, a.t("Open sign-in page again", "重新打开登录页"), false)
						if reopen.Clicked() {
							if a.openURL != nil {
								a.openURL(a.accountUI.loginURL)
							} else {
								c.WriteClipboard(a.accountUI.loginURL)
							}
						}
					}
					cancel := settingsButton(c, a.t("Cancel", "取消"), false)
					if cancel.Clicked() {
						a.cancelAccountLogin()
					}
				})
			} else {
				label := a.t("Sign in with ", "登录 ") + providerTitle(provider)
				if provider == "antigravity" {
					label = a.t("Sign in with Google", "使用 Google 登录")
				}
				supported := accountLoginSupported(provider)
				btn := ui.ButtonBase(c.Key("btn/start-login/" + provider)).FillWidth().Height(34).Radius(5).Background(t.Accent).TextColor(t.AccentText).Label(label).Disabled(!supported)
				if btn.Hovered() {
					btn.Background(t.Accent.Alpha(.85))
				}
				btn.Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						ui.Text(c, label).FontSize(12.5).FontWeight(600).TextColor(t.AccentText)
					})
				})
				if supported && btn.Clicked() {
					a.startAccountLogin(provider)
				}
				if !supported {
					ui.Text(c, fmt.Sprintf(a.t(
						"Signing in to %s here is not supported yet. Sign in to the account in the %s app; it is added on the next refresh.",
						"暂不支持在此处登录 %s。请在 %s 客户端中登录要添加的账号，刷新后会自动加入列表。"), providerTitle(provider), providerTitle(provider))).FontSize(10).TextColor(faintText).TextAlign(ui.Center)
				}
				if provider == "antigravity" {
					ui.Text(c, a.t("Google refresh token does not rotate and remains valid long term.", "Google Refresh Token 不会轮换，授权后可长期有效查询")).FontSize(10).TextColor(faintText)
				}
				if a.accountUI.loginErr != "" {
					ui.Text(c, a.accountUI.loginErr).FontSize(10).FixedLineHeight(15).TextColor(quotaRose).TextAlign(ui.Center)
				}
				// The sign-in this device already has needs no button: the refresh
				// captures it into the roster on its own, so the only reason to
				// be here is adding an account that is not signed in yet.
				ui.Text(c, a.detectedSignInNote(provider)).FontSize(10).TextColor(faintText).TextAlign(ui.Center)
			}
		})
	})
	if !open {
		if isLoggingIn {
			a.cancelAccountLogin()
		}
		a.accountUI.add, a.accountUI.loginErr = "", ""
	}
}

// detectedSignInNote tells the add dialog what this device already has, so
// someone looking for a missing account learns whether it was found instead
// of reading a promise that it would be.
func (a *App) detectedSignInNote(provider string) string {
	live, ok := a.liveAccount(provider)
	if !ok {
		return a.t("No sign-in detected on this device. Accounts signed in here are added automatically.", "本机未检测到该 Agent 的登录。本机已登录的账号会被自动识别并加入。")
	}
	for _, p := range a.profilesFor(provider) {
		if p.Active {
			return fmt.Sprintf(a.t("Signed in on this device: %s (already listed). Sign in above to add another account.", "本机当前登录：%s（已在列表中）。如需添加其他账号，请在上方登录。"), a.profileName(provider, p))
		}
	}
	return fmt.Sprintf(a.t("Signed in on this device: %s. It is added automatically on the next refresh.", "本机当前登录：%s，将在刷新时自动加入。"), live.Label)
}

func (a *App) accountStorePath() string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "devin-usage-metrics", "accounts")
}

func providerTitle(provider string) string {
	switch provider {
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex"
	case "antigravity":
		return "Antigravity"
	case "grok":
		return "Grok"
	case "devin":
		return "Devin"
	case "workbuddy":
		return "WorkBuddy"
	case "workbuddyai":
		return "WorkBuddy AI"
	case "codebuddy":
		return "CodeBuddy"
	case "codebuddycn":
		return "CodeBuddy CN"
	case "trae":
		return "Trae"
	case "traecn":
		return "Trae CN"
	}
	return provider
}
