package desktop

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// quotaUIState is the quota page's own state.
type quotaUIState struct {
	keychainDismissed, keychainLikely bool
	rosterRevision                    uint64
	refreshPending, refreshForce      bool
	// queriedAt is when the accounts were last queried.
	queriedAt string
	// The reset dialog: the account a confirmation would spend a grant of,
	// and the windows it clears.
	resetConfirm bool
	resetAccount *quota.Account
	resetClears  string
	// resetFromTray shows the confirmation in the tray popover, where the
	// reset was asked, instead of the dashboard.
	resetFromTray bool
	// resetResult is the last claim's outcome, also shown in the tray.
	resetResult string
	// selectedAccount maps provider -> selected account.Key in tabbed multi-account view.
	selectedAccount map[string]string
	// creditDetails maps an account's credit pool -> whether its packs are
	// listed under it.
	creditDetails map[string]bool
}

func providerName(provider string) string {
	switch strings.ToLower(provider) {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "grok":
		return "Grok"
	case "devin":
		return "Devin"
	case "antigravity":
		return "Antigravity"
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

// providerColor matches src/main.rs provider_color.
func providerColor(provider string) ui.Color {
	switch providerName(provider) {
	case "Claude":
		return ui.Hex("#d97757")
	case "Codex":
		return ui.Hex("#3ddc97")
	case "Devin":
		return ui.Hex("#4cc2ff")
	case "Antigravity":
		return ui.Hex("#4285f4")
	case "WorkBuddy", "WorkBuddy AI":
		return ui.Hex("#00a870")
	case "CodeBuddy", "CodeBuddy CN":
		return ui.Hex("#006eff")
	case "Trae", "Trae CN":
		return ui.Hex("#f79009")
	}
	return ui.Hex("#e6e6ee")
}

// Quota status colors by remaining share, the thresholds of Rust's pct_color.
var (
	quotaGreen = ui.Hex("#10b981")
	quotaAmber = ui.Hex("#f59e0b")
	quotaRose  = ui.Hex("#f43f5e")
)

func quotaColor(used float64) ui.Color {
	switch remaining := 100 - used; {
	case remaining >= 66:
		return quotaGreen
	case remaining >= 33:
		return quotaAmber
	default:
		return quotaRose
	}
}

// quotaAlert reports a window with under a third left.
func quotaAlert(r quota.Result) bool {
	for _, w := range r.Windows {
		if 100-w.UsedPercent < 33 {
			return true
		}
	}
	return false
}

// windowLabel localizes the provider-neutral window names, for the
// dashboard and the tray alike; model-specific names (Antigravity) keep the
// model and translate only their window part.
func (a *App) windowLabel(label string) string {
	names := map[string][2]string{
		"5h":             {"5-hour window", "5 小时窗口"},
		"5-hour":         {"5-hour window", "5 小时窗口"},
		"7d":             {"7-day window", "7 天窗口"},
		"7-day":          {"7-day window", "7 天窗口"},
		"7d OAuth apps":  {"7-day · OAuth apps", "7 天 · OAuth 应用"},
		"7d Opus":        {"7-day · Opus", "7 天 · Opus"},
		"7d Sonnet":      {"7-day · Sonnet", "7 天 · Sonnet"},
		"Daily":          {"Daily quota", "日配额"},
		"Weekly":         {"Weekly quota", "周配额"},
		"Monthly":        {"Monthly quota", "月配额"},
		"Credits":        {"Credits", "积分"},
		"Member credits": {"Member credits", "会员积分"},
		"Bonus credits":  {"Bonus credits", "奖励积分"},
	}
	if n, ok := names[label]; ok {
		return a.t(n[0], n[1])
	}
	if model, window, ok := strings.Cut(label, " – "); ok {
		if n, ok := names[window]; ok {
			return model + " · " + a.t(n[0], n[1])
		}
	}
	return label
}

// duration matches Rust's fmt_duration: the two largest units.
func (a *App) duration(secs int64) string {
	days, hours, minutes := secs/86400, secs%86400/3600, secs%3600/60
	switch {
	case days > 0:
		return fmt.Sprintf(a.t("%dd %dh", "%d天%d小时"), days, hours)
	case hours > 0:
		return fmt.Sprintf(a.t("%dh %dm", "%d小时%d分"), hours, minutes)
	default:
		return fmt.Sprintf(a.t("%dm", "%d分钟"), minutes)
	}
}

func (a *App) quotaView(c *ui.Context) {
	t := c.Theme()
	// Like Rust, offer Keychain access only where a Keychain login may exist.
	if a.quotaUI.keychainLikely && !quota.KeychainAllowed() && !a.quotaUI.keychainDismissed {
		a.keychainBanner(c)
	}
	if a.busy["quota"] && len(a.accounts) == 0 {
		ui.Row(c).Padding(16).Gap(12).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, a.t("Querying subscription quotas", "正在查询订阅配额")).FontSize(14).TextColor(t.TextMuted)
		})
		return
	}
	if len(a.accounts) == 0 {
		ui.Text(c, a.t("No logged-in accounts detected. Log in via the agent CLI first.", "未检测到已登录账号。请先在对应 Agent 的 CLI 中登录。")).FontSize(14).TextColor(t.TextMuted).Padding(16)
		return
	}
	alerts := 0
	for _, ar := range a.accounts {
		if ar.err == nil && quotaAlert(ar.result) {
			alerts++
		}
	}
	ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Size(7, 7).Radius(4).Background(quotaGreen)
			ui.Text(c, a.t("Live subscription quotas", "实时订阅配额")).FontSize(15).Bold()
		})
		summary := fmt.Sprintf(a.t("%d accounts", "%d 个已授权账号"), len(a.accounts))
		if len(a.profiles) > 0 {
			active := 0
			for _, ar := range a.accounts {
				if a.isAccountLive(ar.account.Provider, ar) {
					active++
				}
			}
			summary = fmt.Sprintf(a.t("%d accounts · %d active", "%d 个账号 · %d 个当前使用"), len(a.accounts), active)
		}
		if alerts > 0 {
			summary += fmt.Sprintf(a.t(" · %d high-usage alerts", " · %d 个高用量告警"), alerts)
		}
		ui.Text(c, summary).FontSize(11).Padding(4, 10).Radius(4).Background(ui.Hex("#161a23")).Border(1, t.Border).TextColor(t.TextMuted).NoWrap()
		ui.Spacer(c)
		busy := a.busy["quota"]
		requeryLabel := a.t("Query again", "重新查询")
		if busy {
			requeryLabel = a.t("Refreshing…", "正在刷新…")
		}
		requery := ui.ButtonBase(c).Label(requeryLabel).FontSize(11).Padding(3, 8).Radius(4).Background(ui.Hex("#141720")).Border(1, t.Border).TextColor(t.TextMuted)
		if requery.Hovered() && !busy {
			requery.TextColor(t.Text)
		}
		requery.Children(func() {
			ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
				spinIcon(c, requeryIcon, 11, busy)
				ui.Text(c, requeryLabel).NoWrap()
			})
		})
		if !busy && requery.Clicked() {
			a.refreshQuota(true)
		}
		if a.quotaUI.queriedAt != "" {
			ui.Text(c, a.quotaUI.queriedAt).FontSize(11).FontFeatures("tnum").TextColor(faint(t))
		}
	})
	// A uniform two-column grid: cards in a row share its height.
	ui.Grid(c).Columns(2).Gap(12).Children(func() {
		for _, grp := range a.groupedAccounts() {
			a.quotaProviderCard(c.Key("grp/"+grp.provider), grp)
		}
	})
	if !a.quotaUI.resetFromTray {
		a.claudeResetDialog(c)
	}
}

type providerQuotaGroup struct {
	provider string
	accounts []accountResult
}

func (a *App) groupedAccounts() []providerQuotaGroup {
	var groups []providerQuotaGroup
	index := map[string]int{}
	for _, ar := range a.accounts {
		p := ar.account.Provider
		if i, ok := index[p]; ok {
			groups[i].accounts = append(groups[i].accounts, ar)
		} else {
			index[p] = len(groups)
			groups = append(groups, providerQuotaGroup{provider: p, accounts: []accountResult{ar}})
		}
	}
	return groups
}

func (a *App) quotaProviderCard(c *ui.Context, grp providerQuotaGroup) {
	t := c.Theme()
	faintText := faint(t)
	hasAlert := false
	for _, ar := range grp.accounts {
		if ar.err == nil && quotaAlert(ar.result) {
			hasAlert = true
			break
		}
	}
	card := ui.Column(c).MinWidth(0).Padding(14, 16).Gap(12).Radius(6).Background(t.Surface).Border(1, t.Border).Shadow(0, 1, 3, 0, ui.Hex("#000000").Alpha(.2))
	switch {
	case hasAlert:
		card.Border(1, quotaRose.Alpha(.4))
	case card.Hovered():
		card.Border(1, strongBorder)
	}
	brand := providerColor(grp.provider)
	label := providerName(grp.provider)
	if len(grp.accounts) == 1 {
		label += " · " + grp.accounts[0].account.Label
	}
	card.Label(label).Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Size(22, 22).Shrink(0).Radius(5).Background(ui.Hex("#171b24")).Border(1, ui.Hex("#232938")).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				if logo := providerLogos[providerName(grp.provider)]; logo != nil {
					ui.Image(c, logo).Size(14, 14)
				} else {
					ui.Text(c, strings.ToUpper(providerName(grp.provider)[:1])).FontSize(10).FixedLineHeight(12).Bold().TextColor(brand)
				}
			})
			ui.Text(c, providerName(grp.provider)).FontSize(13).FontWeight(600).NoWrap()
			if len(grp.accounts) > 1 {
				ui.Text(c, fmt.Sprintf(a.t("%d accounts", "%d 个账号"), len(grp.accounts))).FontSize(10.5).FontWeight(500).Padding(1, 6).Radius(3).Background(controlColor).Border(1, ui.Hex("#242c3d")).TextColor(faintText).NoWrap()
			} else {
				a.accountLabel(c, grp.accounts[0], false)
				if r := grp.accounts[0].result; r.Plan != "" && grp.accounts[0].err == nil {
					tag := ui.Text(c, strings.ToUpper(r.Plan)).FontSize(10).FontWeight(600).Padding(1, 6).Radius(3).Background(controlColor).Border(1, ui.Hex("#242c3d")).TextColor(faintText).NoWrap()
					if r.Plan != "API MODE" {
						tag.Background(t.Accent.Alpha(.08)).Border(1, t.Accent.Alpha(.25)).TextColor(t.Accent)
					}
				}
			}
			ui.Spacer(c)
			if a.busy["quota"] {
				ui.Spinner(c).Size(12, 12).Label(a.t("Refreshing…", "正在刷新…"))
			}
			// The entry stays visible with switching off: hiding it left people
			// without a way to find where accounts are added. It then leads to
			// the manager, where switching is turned on.
			if switchableProvider(grp.provider) {
				addBtn := ui.ButtonBase(c).Label(fmt.Sprintf(a.t("Add %s account", "添加 %s 账号"), providerName(grp.provider))).Padding(2, 6).Radius(4).Background(ui.Color{}).Border(1, t.Border).TextColor(t.TextMuted)
				if addBtn.Hovered() {
					addBtn.TextColor(t.Text).Border(1, strongBorder)
				}
				addBtn.Children(func() { ui.Text(c, "+ "+a.t("Add account", "添加账号")).FontSize(10).NoWrap() })
				if addBtn.Clicked() {
					if a.accountStore.Enabled() {
						a.openAddAccount(grp.provider)
					} else {
						a.openAccounts()
					}
				}
			}
			if len(grp.accounts) == 1 {
				ar := grp.accounts[0]
				if index, err := strconv.Atoi(strings.TrimPrefix(ar.account.Key, "devin-")); strings.HasPrefix(ar.account.Key, "devin-") && err == nil {
					remove := ui.ButtonBase(c).Padding(0, 4).Border(0, ui.Color{}).Background(ui.Color{}).TextColor(quotaRose.Alpha(.75))
					if remove.Hovered() {
						remove.TextColor(quotaRose)
					}
					remove.Children(func() { ui.Text(c, a.t("Remove", "移除")).FontSize(11).NoWrap() })
					if remove.Clicked() {
						a.askRemoveDevin(index, ar.account.Label)
					}
				}
			}
		})

		if m, ok := a.accountUI.message[grp.provider]; ok && m.text != "" {
			color := t.TextMuted
			if m.err {
				color = quotaRose
			} else {
				color = quotaGreen
			}
			ui.Text(c, m.text).FontSize(11).MinWidth(0).TextColor(color)
		}

		if len(grp.accounts) == 1 {
			a.singleAccountBody(c, grp.accounts[0])
		} else {
			a.tabbedAccountBody(c, grp)
		}
	})
}

func (a *App) isAccountLive(provider string, ar accountResult) bool {
	if ar.isLive {
		return true
	}
	if ar.profileID != "" {
		return false
	}
	profiles := a.profilesFor(provider)
	if len(profiles) > 0 {
		for _, p := range profiles {
			if p.Active && (p.Label == ar.account.Label || p.DisplayName() == ar.account.Label || p.Email == ar.account.Label) {
				return true
			}
		}
		return false
	}
	for _, aRes := range a.accounts {
		if aRes.account.Provider == provider {
			return aRes.account.Key == ar.account.Key
		}
	}
	return false
}

func (a *App) selectedAccountForProvider(grp providerQuotaGroup) accountResult {
	if a.quotaUI.selectedAccount == nil {
		a.quotaUI.selectedAccount = make(map[string]string)
	}
	selKey := a.quotaUI.selectedAccount[grp.provider]
	if selKey != "" {
		for _, ar := range grp.accounts {
			if ar.account.Key == selKey {
				return ar
			}
		}
	}
	for _, ar := range grp.accounts {
		if a.isAccountLive(grp.provider, ar) {
			return ar
		}
	}
	return grp.accounts[0]
}

func (a *App) tabbedAccountBody(c *ui.Context, grp providerQuotaGroup) {
	t := c.Theme()
	faintText := faint(t)
	selected := a.selectedAccountForProvider(grp)

	ui.Column(c).Gap(10).Children(func() {
		// 1. Account selection tabs bar
		ui.Row(c.Key("tabs/" + grp.provider)).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
			for _, ar := range grp.accounts {
				ar := ar
				isLive := a.isAccountLive(grp.provider, ar)
				isSelected := ar.account.Key == selected.account.Key

				tabBG := ui.Hex("#13161f")
				tabBorder := t.Border
				if isSelected {
					tabBG = controlColor
					tabBorder = t.Accent.Alpha(.4)
				}
				tab := ui.ButtonBase(c.Key("tab/"+ar.account.Key)).Label(ar.account.Label).Padding(4, 9).Radius(5).Background(tabBG).Border(1, tabBorder)
				if tab.Hovered() && !isSelected {
					tab.Border(1, strongBorder)
				}
				tab.Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						dotColor := faintText.Alpha(.6)
						switch {
						// Live outranks high usage: the "Active" tag beside an
						// amber dot read as two different states. Usage
						// levels stay visible on the bars below.
						case ar.err != nil:
							dotColor = quotaRose
						case isLive:
							dotColor = quotaGreen
						case quotaAlert(ar.result):
							dotColor = quotaAmber
						}
						ui.Box(c).Size(6, 6).Radius(3).Background(dotColor)

						labelColor := t.TextMuted
						if isSelected {
							labelColor = t.Text
						}
						ui.Text(c, ar.account.Label).FontSize(11.5).FontWeight(func() int {
							if isSelected {
								return 600
							}
							return 400
						}()).NoWrap().TextColor(labelColor)

						if ar.result.Plan != "" && ar.err == nil {
							planTag := ui.Text(c, strings.ToUpper(ar.result.Plan)).FontSize(9).FontWeight(600).Padding(1, 4).Radius(3).Background(ui.Hex("#1a1e28")).Border(1, ui.Hex("#273040")).TextColor(faintText).NoWrap()
							if ar.result.Plan != "API MODE" {
								planTag.Background(t.Accent.Alpha(.08)).Border(1, t.Accent.Alpha(.25)).TextColor(t.Accent)
							}
						}

						if isLive {
							ui.Text(c, a.t("Active", "当前使用")).FontSize(9).FontWeight(600).Padding(1, 5).Radius(3).Background(t.Accent.Alpha(.15)).Border(1, t.Accent.Alpha(.35)).TextColor(t.Accent).NoWrap()
						}
					})
				})
				if tab.Clicked() {
					if a.quotaUI.selectedAccount == nil {
						a.quotaUI.selectedAccount = make(map[string]string)
					}
					a.quotaUI.selectedAccount[grp.provider] = ar.account.Key
				}
			}
		})

		// 2. Selected account action & status banner
		selectedLive := a.isAccountLive(grp.provider, selected)
		bannerBG := ui.Hex("#11151f")
		bannerBorder := t.Border.Alpha(.7)
		if selectedLive {
			bannerBorder = quotaGreen.Alpha(.25)
		}
		ui.Row(c.Key("banner/"+selected.account.Key)).Gap(8).Padding(6, 10).Radius(5).Background(bannerBG).Border(1, bannerBorder).AlignItems(ui.Center).Children(func() {
			if selectedLive {
				ui.Box(c).Size(6, 6).Radius(3).Background(quotaGreen)
				ui.Text(c, a.t("Active now · Local sessions use this account", "本机当前使用 · 新会话即时生效")).FontSize(11).TextColor(quotaGreen).FontWeight(500)
			} else {
				ui.Box(c).Size(6, 6).Radius(3).Border(1, faintText.Alpha(.6))
				// Name the previewed account: the quota bars below look the
				// same as the live account's, so the banner has to say whose
				// numbers these are.
				ui.Text(c, fmt.Sprintf(a.t("Previewing %s · not in use", "正在预览 %s · 未切换"), selected.account.Label)).FontSize(11).TextColor(quotaAmber).SingleLine().Ellipsis("…").Tooltip(selected.account.Label).MinWidth(0).Shrink(1)
			}
			ui.Spacer(c)
			profileID := selected.profileID
			if !selectedLive && profileID != "" {
				switching := a.accountUI.switching[grp.provider]
				sw := ui.ButtonBase(c.Key("sw/"+profileID)).Label(a.t("Switch to this account", "切为此账号")).Gap(5).Padding(3, 10).Radius(4).Background(t.Accent.Alpha(.15)).Border(1, t.Accent.Alpha(.35)).Disabled(switching || !a.canSwitchProfile(grp.provider, profileID))
				if sw.Hovered() {
					sw.Background(t.Accent.Alpha(.25))
				}
				sw.Children(func() {
					if switching {
						ui.Spinner(c).Size(10.5, 10.5)
						ui.Text(c, a.t("Switching…", "正在切换…")).FontSize(10.5).TextColor(t.TextMuted).NoWrap()
					} else {
						ui.Text(c, a.t("Switch to this account", "切为此账号")).FontSize(10.5).FontWeight(600).TextColor(t.Accent).NoWrap()
					}
				})
				if sw.Clicked() {
					a.switchAccount(grp.provider, profileID)
				}
			}
			if index, err := strconv.Atoi(strings.TrimPrefix(selected.account.Key, "devin-")); strings.HasPrefix(selected.account.Key, "devin-") && err == nil {
				remove := ui.ButtonBase(c.Key("rm/"+selected.account.Key)).Padding(0, 4).Border(0, ui.Color{}).Background(ui.Color{}).TextColor(quotaRose.Alpha(.75))
				if remove.Hovered() {
					remove.TextColor(quotaRose)
				}
				remove.Children(func() { ui.Text(c, a.t("Remove", "移除")).FontSize(11).NoWrap() })
				if remove.Clicked() {
					a.askRemoveDevin(index, selected.account.Label)
				}
			}
		})

		// 3. Quota windows body for selected account
		a.singleAccountBody(c, selected)
	})
}

func (a *App) singleAccountBody(c *ui.Context, ar accountResult) {
	t := c.Theme()
	faintText := faint(t)
	if ar.err != nil {
		if errors.Is(ar.err, errSavedSignInUnavailable) {
			ui.Text(c, a.t("Saved sign-in unavailable on this device. Sign in again to query quota.", "本机缺少此账号的登录凭据，请重新登录以查询配额。")).FontSize(11.5).TextColor(quotaAmber)
			return
		}
		if strings.Contains(ar.err.Error(), "the stored tokens were blanked") {
			ui.Text(c, a.t("Claude Code's stored login was blanked after a failed token refresh. Run /login in Claude Code to sign in again.", "Claude Code 保存的登录在刷新失败后被清空。请在 Claude Code 中执行 /login 重新登录。")).FontSize(11.5).TextColor(quotaAmber)
			return
		}
		ui.Text(c, fmt.Sprintf(a.t("Query failed: %s", "查询失败：%s"), ar.err)).FontSize(11.5).TextColor(quotaRose)
		return
	}
	r := ar.result
	if r.Credits != nil {
		a.creditsBody(c, ar.account.Key, *r.Credits)
	} else {
		ui.Column(c).Gap(8).Children(func() {
			for _, w := range r.Windows {
				a.quotaWindow(c, w)
			}
			switch {
			case len(r.Windows) == 0 && r.Plan == "API MODE":
				ui.Row(c).Gap(6).Padding(4, 0).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, checkIcon).Size(12, 12).TextColor(quotaGreen)
					ui.Text(c, a.t("Pay-as-you-go API · no window limits", "按量直连模式 · 无窗口速率限制")).FontSize(11.5).TextColor(t.TextMuted)
				})
			case len(r.Windows) == 0 && a.busy["quota"]:
				ui.Row(c).Gap(6).Padding(4, 0).AlignItems(ui.Center).Children(func() {
					ui.Spinner(c)
					ui.Text(c, a.t("Querying quota…", "正在查询配额…")).FontSize(11.5).TextColor(t.TextMuted)
				})
			case len(r.Windows) == 0:
				ui.Text(c, a.t("No record", "无记录")).FontSize(11.5).TextColor(faintText)
			}
		})
	}
	if r.Extra == "" && r.Stale == "" && r.Reset == nil {
		return
	}
	ui.Spacer(c)
	ui.Column(c).Gap(4).Padding(8, 0, 0, 0).BorderWidth(1, 0, 0, 0).BorderColor(ui.Hex("#1a1e2a")).Children(func() {
		if r.Reset != nil {
			a.claudeResetBar(c, ar.account, *r.Reset, r.Windows)
		}
		if r.Extra != "" {
			ui.Text(c, a.extraLabel(r)).FontSize(11).MinWidth(0).TextColor(faintText)
		}
		if r.Stale != "" {
			age := a.duration(max(r.StaleAge, 60))
			text := fmt.Sprintf(a.t("Cached data (%s ago) - refresh failed: %s", "缓存数据（%s前），本次查询失败：%s"), age, r.Stale)
			if r.RetryIn > 0 {
				text = fmt.Sprintf(a.t("Cached data (%s ago) - rate limited, retry in %s", "缓存数据（%s前），被限流，%s后重试"), age, a.duration(max(r.RetryIn, 60)))
			}
			ui.Text(c, text).FontSize(11).MinWidth(0).TextColor(quotaAmber)
		}
	})
}

func (a *App) keychainBanner(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Padding(12).Gap(8).Radius(6).Background(t.Surface).Border(1, t.Border).Children(func() {
		ui.Text(c, a.t(
			"Claude Code / Antigravity logins may be stored in the macOS Keychain. Reading them is required to query subscription quotas. Credentials stay on this machine. The system may show an authorization prompt on first access.",
			"检测到本机可能有 Claude Code / Antigravity 登录信息存在「钥匙串」中。读取它们才能查询订阅配额；凭证仅在本机使用，不会上传。首次读取时系统可能会弹出授权框。")).FontSize(12).TextColor(t.TextMuted)
		ui.Row(c).Gap(8).Children(func() {
			allow := ui.ButtonBase(c).Height(24).Padding(2, 12).Radius(6).Border(0, ui.Color{}).Background(t.Accent).TextColor(t.AccentText)
			allow.Children(func() { ui.Text(c, a.t("Allow Keychain access", "允许读取钥匙串")).FontSize(12).Bold().NoWrap() })
			if allow.Clicked() {
				if err := quota.SetKeychainAllowed(true); err != nil {
					a.message = err.Error()
				} else {
					a.refreshQuota(false)
				}
			}
			if textButton(c, a.t("Not now", "暂不"), false).Height(24).Clicked() {
				a.quotaUI.keychainDismissed = true
			}
		})
	})
}

// quotaWindow is one window: its name, the share used and the time to
// reset on one line, over a thin rail.
func (a *App) quotaWindow(c *ui.Context, w quota.Window) {
	t := c.Theme()
	color := quotaColor(w.UsedPercent)
	pct := color
	if w.UsedPercent <= 0 {
		pct = faint(t)
	}
	ui.Column(c).Gap(3).Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, a.windowLabel(w.Label)).FontSize(11.5).FontWeight(500).TextColor(t.Text.Alpha(.85)).Grow(1).MinWidth(0).SingleLine()
			ui.Text(c, fmt.Sprintf("%.0f%%", w.UsedPercent)).FontSize(11.5).FontWeight(600).FontFeatures("tnum").TextColor(pct)
			if left := w.ResetsAt - time.Now().Unix(); left > 0 {
				ui.Text(c, fmt.Sprintf(a.t("resets in %s", "%s 后重置"), a.duration(left))).FontSize(10.5).FontFeatures("tnum").TextColor(faint(t)).NoWrap()
			}
		})
		ui.Box(c).FillWidth().Height(3).Radius(1.5).Background(ui.Hex("#1c212c")).Draw(func(p *ui.Painter, r ui.Rect) {
			r.W *= float32(math.Max(0, math.Min(1, w.UsedPercent/100)))
			p.Fill(r, color, 1.5)
		})
	})
}

// creditsBody is the body of a card for an account billed in credits, as
// Trae is. It follows cockpit-tools' credits summary: what is left on top,
// then each pool with what was spent of it over a bar, and its packs on
// request. Nothing says when it resets, because credits do not reset: a pack
// ends, and the next one is a different pack.
func (a *App) creditsBody(c *ui.Context, accountKey string, credits quota.Credits) {
	t := c.Theme()
	faintText := faint(t)
	left, leftColor := "--", t.Text
	switch {
	case !credits.Known:
		leftColor = faintText
	case credits.Unlimited:
		left, leftColor = a.t("Unlimited", "无限额度"), quotaGreen
	default:
		left = quota.FormatCredits(credits.Remaining)
	}
	ui.Column(c).Gap(2).Children(func() {
		ui.Text(c, a.t("Credits left", "剩余积分")).FontSize(11).TextColor(faintText)
		ui.Text(c, left).FontSize(20).FontWeight(700).FontFeatures("tnum").TextColor(leftColor)
	})
	if len(credits.Groups) == 0 {
		ui.Text(c, a.t("No record", "无记录")).FontSize(11.5).TextColor(faintText)
	}
	for _, group := range credits.Groups {
		a.creditGroup(c, accountKey, group)
	}
}

// creditGroup is one pool of credits: its name, what was spent of it and a
// bar. A pool of several packs, or one that is named, opens on a click and
// lists them.
func (a *App) creditGroup(c *ui.Context, accountKey string, group quota.CreditGroup) {
	t := c.Theme()
	faintText := faint(t)
	details := len(group.Items) > 1 || len(group.Items) == 1 && group.Items[0].Name != ""
	key := accountKey + "/" + group.Label
	open := a.quotaUI.creditDetails[key]
	color := quotaColor(group.UsedPercent)
	chevron, whole := "▸", t.TextMuted
	if open {
		chevron, whole = "▾", t.Text
	}
	header := func() {
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			if details {
				ui.Text(c, chevron).FontSize(10).FixedLineHeight(14).TextColor(faintText)
			}
			ui.Text(c, a.windowLabel(group.Label)).FontSize(11.5).FontWeight(500).TextColor(whole).Grow(1).MinWidth(0).SingleLine()
			if details {
				ui.Text(c, fmt.Sprintf("(%d)", len(group.Items))).FontSize(10.5).FontFeatures("tnum").TextColor(faintText)
			}
			ui.Text(c, a.creditFigure(group.Used, group.Total, group.Unlimited)).FontSize(11.5).FontWeight(600).FontFeatures("tnum").TextColor(color).NoWrap()
		})
	}
	ui.Column(c).Gap(3).Children(func() {
		if details {
			toggle := ui.ButtonBase(c.Key("credits/" + key)).FillWidth().Children(header)
			if toggle.Hovered() {
				toggle.Background(t.SurfaceHover)
			}
			if toggle.Clicked() {
				if a.quotaUI.creditDetails == nil {
					a.quotaUI.creditDetails = map[string]bool{}
				}
				a.quotaUI.creditDetails[key] = !open
			}
		} else {
			header()
		}
		rail := color
		if group.UsedPercent <= 0 {
			rail = faintText
		}
		ui.Box(c).FillWidth().Height(3).Radius(1.5).Background(ui.Hex("#1c212c")).Draw(func(p *ui.Painter, r ui.Rect) {
			r.W *= float32(math.Max(0, math.Min(1, group.UsedPercent/100)))
			p.Fill(r, rail, 1.5)
		})
		if open && details {
			ui.Column(c).Gap(4).Padding(2, 0, 0, 14).Children(func() {
				for _, item := range group.Items {
					a.creditPackRow(c, item)
				}
			})
		}
	})
}

// creditPackRow is one pack of a pool: its name, what was spent of it, and
// when it ends.
func (a *App) creditPackRow(c *ui.Context, item quota.CreditPack) {
	t := c.Theme()
	faintText := faint(t)
	remaining := 100.0
	if !item.Unlimited && item.Total > 0 {
		remaining = math.Max(0, math.Min(100, item.Remaining/item.Total*100))
	}
	name := item.Name
	if name == "" {
		name = a.t("Credits", "积分")
	}
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, name).FontSize(11).TextColor(t.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(item.Name)
		ui.Text(c, a.creditFigure(item.Used, item.Total, item.Unlimited)).FontSize(11).FontFeatures("tnum").TextColor(quotaColor(100 - remaining)).NoWrap()
		ui.Text(c, a.creditExpiry(item.ExpiresAt)).FontSize(10.5).FontFeatures("tnum").TextColor(faintText).NoWrap()
	})
}

// creditFigure is what was spent of a limit, "used / total", or that there
// is no limit.
func (a *App) creditFigure(used, total float64, unlimited bool) string {
	if unlimited {
		return a.t("Unlimited", "无限额度")
	}
	return quota.FormatCredits(used) + " / " + quota.FormatCredits(total)
}

func (a *App) creditExpiry(at int64) string {
	left := at - time.Now().Unix()
	switch {
	case at <= 0:
		return ""
	case left <= 0:
		return a.t("Ended", "已到期")
	}
	return fmt.Sprintf(a.t("ends in %s", "%s 后到期"), a.duration(left))
}

// resetWindows names the windows a Claude reset clears.
func (a *App) resetWindows(clears []string) string {
	var names []string
	for _, w := range clears {
		names = append(names, map[string]string{"five_hour": "5h", "seven_day": a.t("7d", "7 天"), "seven_day_overage_included": a.t("7d incl. extra", "7 天（含附加）")}[w])
	}
	return strings.Join(names, " / ")
}

func (a *App) resetBlocker(r quota.ClaudeReset) string {
	switch r.Blocker {
	case "not_limited":
		return a.t("Available once a window reaches its limit", "窗口达到上限后才可使用")
	case "cooldown":
		return fmt.Sprintf(a.t("Cooling down, available in %s", "冷却中，%s 后可用"), a.duration(max(r.CooldownUntil-time.Now().Unix(), 60)))
	case "exhausted":
		return a.t("No resets left", "重置次数已用完")
	case "ineligible":
		return a.t("This account is not eligible", "此账号暂不符合条件")
	case "paused":
		return a.t("Resets are paused", "重置已暂停")
	}
	return a.t("Not available right now", "当前不可用")
}

// claudeResetBar shows the account's reset grants and spends one after a
// confirmation; it stays disabled with the reason while none can be spent.
func (a *App) claudeResetBar(c *ui.Context, account quota.Account, r quota.ClaudeReset, windows []quota.Window) {
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		a.claudeResetControls(c, account, r, windows, false)
	})
}

// claudeResetControls is the grant summary and reset button, on the quota
// page or, smaller, in the tray; the confirmation opens where it was asked.
func (a *App) claudeResetControls(c *ui.Context, account quota.Account, r quota.ClaudeReset, windows []quota.Window, tray bool) {
	t := c.Theme()
	size := float32(11)
	if tray {
		size = 10
	}
	// Count and expiry take a line each, so neither is cut at any width;
	// the hour decides whether a grant can still be used.
	ui.Column(c).Gap(2).Grow(1).MinWidth(0).Children(func() {
		ui.Text(c, fmt.Sprintf(a.t("Reset grants: %d of %d left", "储备权益：剩余 %d / %d 次"), r.Left, r.Total)).FontSize(size).TextColor(t.TextMuted)
		if r.EndsAt > 0 {
			expiry := fmt.Sprintf(a.t("Expires %s", "%s 到期"), time.Unix(r.EndsAt, 0).Format("01-02 15:04"))
			if left := r.EndsAt - time.Now().Unix(); left > 0 && left < 7*86400 {
				expiry += fmt.Sprintf(a.t(" (in %s)", "（剩 %s）"), a.duration(left))
			}
			ui.Text(c, expiry).FontSize(size).FontFeatures("tnum").TextColor(faint(t))
		}
	})
	label := a.t("Reset now", "立即重置")
	busy := a.busy["claude-reset"]
	if busy {
		label = a.t("Resetting…", "正在重置…")
	}
	// Grant status is read at most hourly, so "not at the limit" may be
	// stale once a window it clears is full; the claim re-checks live.
	if r.Blocker == "not_limited" && resetWindowFull(r.Clears, windows) {
		r.Blocker = ""
	}
	disabled := busy || r.Blocker != "" || r.GrantID == ""
	b := ui.ButtonBase(c).Label(label).FontSize(size).FontWeight(500).Padding(3, 8).Radius(4).Background(t.Accent.Alpha(.08)).Border(1, t.Accent.Alpha(.25)).TextColor(t.Accent).Disabled(disabled)
	if tray {
		b.Padding(2, 7).Radius(3)
	}
	switch {
	case disabled:
		b.Background(controlColor).Border(1, t.Border).TextColor(faint(t))
	case b.Hovered():
		b.Background(t.Accent.Alpha(.18)).Border(1, t.Accent.Alpha(.45))
	}
	b.Children(func() {
		ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, resetIcon).Size(size-1, size-1)
			ui.Text(c, label).NoWrap()
		})
	})
	switch w := a.resetWindows(r.Clears); {
	case r.Blocker != "":
		b.Tooltip(a.resetBlocker(r))
	case w != "":
		b.Tooltip(fmt.Sprintf(a.t("Clears %s", "清空 %s"), w))
	}
	if b.Clicked() && !disabled {
		account := account
		q := &a.quotaUI
		q.resetAccount, q.resetClears, q.resetConfirm, q.resetFromTray = &account, a.resetWindows(r.Clears), true, tray
	}
}

func (a *App) claudeResetDialog(c *ui.Context) {
	if a.quotaUI.resetAccount == nil {
		return
	}
	account := *a.quotaUI.resetAccount
	text := fmt.Sprintf(a.t("Spend one Claude reset grant for %s? This clears its usage window now and cannot be undone.", "为 %s 消耗 1 次 Claude 重置权益？用量窗口会立即清空，且无法撤销。"), account.Label)
	if a.quotaUI.resetClears != "" {
		text = fmt.Sprintf(a.t("Spend one Claude reset grant for %s? This clears %s now and cannot be undone.", "为 %s 消耗 1 次 Claude 重置权益？会立即清空 %s，且无法撤销。"), account.Label, a.quotaUI.resetClears)
	}
	if ui.AlertDialog(c, &a.quotaUI.resetConfirm, a.t("Reset Claude usage", "重置 Claude 用量"), text, a.t("Cancel", "取消"), a.t("Reset", "重置")) == 1 {
		a.quotaUI.resetAccount = nil
		a.claimClaudeReset(account)
	}
	if !a.quotaUI.resetConfirm {
		a.quotaUI.resetAccount, a.quotaUI.resetFromTray = nil, false
	}
}

func (a *App) claimClaudeReset(account quota.Account) {
	a.work("claude-reset", func() func() {
		code, err := quota.ClaimClaudeReset(a.ctx, account)
		return func() {
			messages := map[string][2]string{
				"reset":        {"Claude usage reset.", "已重置 Claude 用量窗口。"},
				"already_used": {"This reset was already applied.", "这次重置已生效。"},
				"not_limited":  {"Not at a limit yet; no reset was spent.", "尚未达到上限，未消耗次数。"},
				"cooldown":     {"Resets are cooling down; none was spent.", "重置冷却中，未消耗次数。"},
				"ineligible":   {"This account is not eligible; none was spent.", "此账号暂不符合条件，未消耗次数。"},
				"unavailable":  {"Resets are unavailable; none was spent.", "重置暂不可用，未消耗次数。"},
				"rate_limited": {"Rate limited; no reset was spent.", "请求被限流，未消耗次数。"},
				"auth_error":   {"Claude rejected the login; no reset was spent.", "Claude 登录无效，未消耗次数。"},
			}
			switch m, ok := messages[code]; {
			case errors.Is(err, quota.ErrClaudeResetUnknown):
				a.message = a.t("The reset outcome is unknown; quotas were re-read, check them before trying again.", "重置结果未知，已重新查询配额，请确认后再操作。")
			case err != nil:
				a.message = fmt.Sprintf(a.t("Reset failed: %s", "重置失败：%s"), err)
			case ok:
				a.message = a.t(m[0], m[1])
			default:
				a.message = a.resetBlocker(quota.ClaudeReset{Blocker: code})
			}
			a.quotaUI.resetResult = a.message
			a.refreshQuota(true)
		}
	})
}

// resetWindowFull reports whether a window a Claude reset clears is at its
// limit in the latest usage read.
func resetWindowFull(clears []string, windows []quota.Window) bool {
	labels := map[string]string{"five_hour": "5h", "seven_day": "7d", "seven_day_overage_included": "7d"}
	for _, w := range windows {
		for _, c := range clears {
			if labels[c] == w.Label && w.UsedPercent >= 100 {
				return true
			}
		}
	}
	return false
}

// extraLabel names what a provider's extra figure measures; the figures
// differ (money spent, credit left, an unconfirmed overage) and a shared
// "Extra:" label read as the same thing.
func (a *App) extraLabel(r quota.Result) string {
	switch r.ExtraKind {
	case quota.ExtraSpend:
		return fmt.Sprintf(a.t("Extra usage: %s", "额外用量：%s"), r.Extra)
	case quota.ExtraBalance:
		return fmt.Sprintf(a.t("Overage balance: %s", "超额余额：%s"), r.Extra)
	case quota.ExtraOverage:
		return fmt.Sprintf(a.t("Overage: %s", "超额：%s"), r.Extra)
	}
	// Cached results from before ExtraKind carry no meaning.
	return fmt.Sprintf(a.t("Extra: %s", "附加：%s"), r.Extra)
}
