package desktop

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/devin-usage-metrics/internal/accounts"
)

func (a *App) devinAddAccountForm(c *ui.Context) {
	t := c.Theme()
	busy := a.busy["devin-add"]
	ui.Column(c).Gap(12).Children(func() {
		ui.Row(c).Gap(6).Children(func() {
			oauth := accountButton(c, a.t("Authorization code", "授权码"), a.accountUI.devinMode == "oauth").Disabled(busy)
			if oauth.Clicked() {
				a.accountUI.devinMode = "oauth"
				a.accountUI.devinMessage, a.accountUI.devinErr = "", false
			}
			importButton := accountButton(c, a.t("Token / JSON", "Token / JSON"), a.accountUI.devinMode == "import").Disabled(busy)
			if importButton.Clicked() {
				a.accountUI.devinMode = "import"
				a.accountUI.devinMessage, a.accountUI.devinErr = "", false
			}
			passwordButton := accountButton(c, a.t("Email + password", "邮箱密码"), a.accountUI.devinMode == "password").Disabled(busy)
			if passwordButton.Clicked() {
				a.accountUI.devinMode = "password"
				a.accountUI.devinMessage, a.accountUI.devinErr = "", false
			}
		})

		if a.accountUI.devinMode == "password" {
			ui.Column(c).Gap(8).Children(func() {
				ui.Text(c, a.t(
					"Sign in with the Devin account's email and password. Password login carries the long-lived credential the desktop IDE switch needs.",
					"使用 Devin 账号的邮箱和密码登录。密码登录可拿到桌面 IDE 切换所需的长期凭证。")).FontSize(11).FixedLineHeight(16).TextColor(t.TextMuted)
				emailInput := ui.TextInputBase(c, &a.accountUI.devinEmail).Label(a.t("Email", "邮箱")).FontSize(11).FixedLineHeight(18).Padding(6, 8).Radius(4).FillWidth().Background(ui.Hex("#101014")).Border(1, t.Border).Disabled(busy)
				if emailInput.Focused() {
					emailInput.Border(1, t.Accent)
				}
				passwordInput := ui.TextInputBase(c, &a.accountUI.devinPassword).Label(a.t("Password", "密码")).Password().FontSize(11).FixedLineHeight(18).Padding(6, 8).Radius(4).FillWidth().Background(ui.Hex("#101014")).Border(1, t.Border).Disabled(busy)
				if passwordInput.Focused() {
					passwordInput.Border(1, t.Accent)
				}
				canSubmit := strings.TrimSpace(a.accountUI.devinEmail) != "" && a.accountUI.devinPassword != ""
				button := ui.ButtonBase(c.Key("devin/password")).Label(a.t("Sign in and add", "登录并添加")).FillWidth().Height(34).Radius(5).Background(t.Accent).TextColor(t.AccentText).Disabled(busy || !canSubmit)
				if button.Hovered() && !busy {
					button.Background(t.Accent.Alpha(.85))
				}
				button.Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						if busy {
							ui.Spinner(c).Size(12, 12)
						}
						ui.Text(c, a.t("Sign in and add", "登录并添加")).FontSize(12).FontWeight(600).TextColor(t.AccentText).NoWrap()
					})
				})
				if button.Clicked() {
					a.passwordDevinAccount()
				}
			})
		} else if a.accountUI.devinMode == "import" {
			ui.Column(c).Gap(8).Children(func() {
				ui.Text(c, a.t(
					"Paste a Devin API/session token, a cockpit-tools Windsurf account export, or this app's account JSON. Each account needs an organization ID.",
					"粘贴 Devin API/Session Token、cockpit-tools 的 Windsurf 账号导出，或本应用的账号 JSON。每个账号都需要组织 ID。")).FontSize(11).FixedLineHeight(16).TextColor(t.TextMuted)
				ui.TextArea(c, &a.accountUI.devinInput).Label(a.t("Devin token or JSON", "Devin Token 或 JSON")).MinHeight(120).FillWidth().Disabled(busy)
				input := ui.TextInputBase(c, &a.accountUI.devinOrg).Label(a.t("Organization ID (for a raw token)", "组织 ID（原始 Token 必填）")).Placeholder("org-…").FontSize(11).FixedLineHeight(18).Padding(6, 8).Radius(4).FillWidth().Background(ui.Hex("#101014")).Border(1, t.Border).Disabled(busy)
				if input.Focused() {
					input.Border(1, t.Accent)
				}
				button := ui.ButtonBase(c.Key("devin/import")).Label(a.t("Import Devin accounts", "导入 Devin 账号")).FillWidth().Height(34).Radius(5).Background(t.Accent).TextColor(t.AccentText).Disabled(busy || strings.TrimSpace(a.accountUI.devinInput) == "")
				if button.Hovered() && !busy {
					button.Background(t.Accent.Alpha(.85))
				}
				button.Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						if busy {
							ui.Spinner(c).Size(12, 12)
						}
						ui.Text(c, a.t("Import Devin accounts", "导入 Devin 账号")).FontSize(12).FontWeight(600).TextColor(t.AccentText).NoWrap()
					})
				})
				if button.Clicked() {
					a.importDevinAccounts()
				}
			})
		} else {
			ui.Column(c).Gap(8).Children(func() {
				ui.Text(c, a.t(
					"Open Devin's official authorization page, choose an account, then paste the displayed authorization code below.",
					"打开 Devin 官方授权页并选择账号，然后将页面显示的授权码粘贴到下方。")).FontSize(11).FixedLineHeight(16).TextColor(t.TextMuted)
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.accountUI.devinURL).FontSize(9).TextColor(faint(t)).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(a.accountUI.devinURL)
					if settingsButton(c, a.t("Open", "打开"), false).Clicked() {
						if a.openURL != nil {
							a.openURL(a.accountUI.devinURL)
						} else {
							c.WriteClipboard(a.accountUI.devinURL)
						}
					}
					if settingsButton(c, a.t("Copy link", "复制链接"), false).Clicked() {
						if a.writeClipboard != nil {
							_ = a.writeClipboard(a.accountUI.devinURL)
						} else {
							c.WriteClipboard(a.accountUI.devinURL)
						}
					}
				})
				code := ui.TextInputBase(c, &a.accountUI.devinCode).Label(a.t("Authorization code", "授权码")).Password().FontSize(11).FixedLineHeight(18).Padding(6, 8).Radius(4).FillWidth().Background(ui.Hex("#101014")).Border(1, t.Border).Disabled(busy)
				if code.Focused() {
					code.Border(1, t.Accent)
				}
				button := ui.ButtonBase(c.Key("devin/authorize")).Label(a.t("Add Devin account", "添加 Devin 账号")).FillWidth().Height(34).Radius(5).Background(t.Accent).TextColor(t.AccentText).Disabled(busy || strings.TrimSpace(a.accountUI.devinCode) == "")
				if button.Hovered() && !busy {
					button.Background(t.Accent.Alpha(.85))
				}
				button.Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						if busy {
							ui.Spinner(c).Size(12, 12)
						}
						ui.Text(c, a.t("Add Devin account", "添加 Devin 账号")).FontSize(12).FontWeight(600).TextColor(t.AccentText).NoWrap()
					})
				})
				if button.Clicked() {
					a.authorizeDevinAccount()
				}
			})
		}

		if a.accountUI.devinMessage != "" {
			color := quotaGreen
			if a.accountUI.devinErr {
				color = quotaRose
			}
			ui.Text(c, a.accountUI.devinMessage).FontSize(11).FixedLineHeight(16).TextColor(color)
		}
		ui.Text(c, a.t("Adding an account only saves an isolated copy. It does not switch the current Devin CLI login.", "添加账号只保存独立副本，不会切换当前 Devin CLI 登录。")).FontSize(10).TextColor(faint(t))
	})
}

func (a *App) authorizeDevinAccount() {
	if a.busy["devin-add"] {
		return
	}
	code := strings.TrimSpace(a.accountUI.devinCode)
	if code == "" {
		return
	}
	a.accountUI.devinMessage, a.accountUI.devinErr = "", false
	a.work("devin-add", func() func() {
		doc, err := accounts.ExchangeDevinCode(a.ctx, code)
		if err == nil {
			_, err = a.accountStore.Add("devin", doc, "file")
		}
		return func() {
			if err != nil {
				a.accountUI.devinMessage, a.accountUI.devinErr = err.Error(), true
				return
			}
			a.accountUI.devinCode = ""
			a.accountUI.devinURL = accounts.DevinSignInURL()
			a.accountUI.add = ""
			a.profiles = a.accountStore.List()
			a.accountUI.managerMsg = a.t("Devin account added. It is ready to switch.", "Devin 账号已添加，可以切换了。")
			a.accountUI.managerErr = false
			a.accountChanged()
		}
	})
}

func (a *App) importDevinAccounts() {
	if a.busy["devin-add"] {
		return
	}
	docs, err := accounts.ParseDevinImport(a.accountUI.devinInput, strings.TrimSpace(a.accountUI.devinOrg))
	if err != nil {
		a.accountUI.devinMessage, a.accountUI.devinErr = err.Error(), true
		return
	}
	a.accountUI.devinMessage, a.accountUI.devinErr = "", false
	a.work("devin-add", func() func() {
		// auth1-only documents are expanded by the refresh chain first; then
		// any session token without an email is named by Devin.
		enrichErr := accounts.EnrichDevinAuth1(a.ctx, docs)
		accounts.ResolveDevinIdentities(a.ctx, docs)
		added := 0
		for _, doc := range docs {
			if _, err = a.accountStore.Add("devin", doc, "file"); err != nil {
				break
			}
			added++
		}
		if err == nil {
			err = enrichErr
		}
		return func() {
			a.profiles = a.accountStore.List()
			if err != nil {
				a.accountUI.devinMessage = fmt.Sprintf(a.t("Imported %d account(s), then stopped: %s", "已导入 %d 个账号，随后停止：%s"), added, err)
				a.accountUI.devinErr = true
				if added > 0 {
					a.accountChanged()
				}
				return
			}
			a.accountUI.devinInput, a.accountUI.devinOrg = "", ""
			a.accountUI.add = ""
			a.accountUI.managerMsg = fmt.Sprintf(a.t("Imported %d Devin account(s).", "已导入 %d 个 Devin 账号。"), added)
			a.accountUI.managerErr = false
			a.accountChanged()
		}
	})
}

// passwordDevinAccount signs in with email+password, which is the only flow
// that yields the long-lived auth1 credential the desktop IDE switch needs.
func (a *App) passwordDevinAccount() {
	if a.busy["devin-add"] {
		return
	}
	email := strings.TrimSpace(a.accountUI.devinEmail)
	password := a.accountUI.devinPassword
	if email == "" || password == "" {
		return
	}
	a.accountUI.devinMessage, a.accountUI.devinErr = "", false
	a.work("devin-add", func() func() {
		auth1, err := accounts.LoginDevinPassword(a.ctx, email, password)
		var doc map[string]any
		if err == nil {
			doc = accounts.NormalizeDevinDocument(map[string]any{"auth1_token": auth1, "email": email})
			docs := []map[string]any{doc}
			if enrichErr := accounts.EnrichDevinAuth1(a.ctx, docs); enrichErr != nil {
				err = enrichErr
			}
		}
		if err == nil {
			accounts.ResolveDevinIdentities(a.ctx, []map[string]any{doc})
			_, err = a.accountStore.Add("devin", doc, "file")
		}
		return func() {
			if err != nil {
				a.accountUI.devinMessage, a.accountUI.devinErr = err.Error(), true
				return
			}
			a.accountUI.devinEmail, a.accountUI.devinPassword = "", ""
			a.accountUI.add = ""
			a.profiles = a.accountStore.List()
			a.accountUI.managerMsg = a.t("Devin account added. It is ready to switch, including the desktop IDE.", "Devin 账号已添加，可以切换（含桌面 IDE）。")
			a.accountUI.managerErr = false
			a.accountChanged()
		}
	})
}
