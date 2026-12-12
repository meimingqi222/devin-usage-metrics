package desktop

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// TestTraeCreditsCardFollowsCockpitTools pins the card of an account billed
// in credits: what is left on top, then each pool with what was spent of it
// over a bar, and its packs on a click. A pack's end is not called a reset,
// and the balance is not filed as overage.
func TestTraeCreditsCardFollowsCockpitTools(t *testing.T) {
	a := quotaFixture(t)
	soon := time.Now().Add(5*time.Hour + 15*time.Minute + 30*time.Second).Unix()
	a.accounts = []accountResult{{account: quota.Account{Key: "traecn-1", Provider: "traecn", Label: "cn@example.test"}, result: quota.Result{
		Plan: "免费",
		Credits: &quota.Credits{Remaining: 3012.61, Used: 610.39, Total: 3623, Known: true, Groups: []quota.CreditGroup{{
			Label: "Bonus credits", Used: 610.39, Total: 3623, Remaining: 3012.61, UsedPercent: 16.84,
			Items: []quota.CreditPack{
				{Name: "每月登录赠送", Total: 500, Remaining: 500, ExpiresAt: time.Now().Add(453 * time.Hour).Unix()},
				{Name: "签到奖励", Used: 87.39, Total: 100, Remaining: 12.61, ExpiresAt: soon},
			},
		}}},
		Windows: []quota.Window{{Label: "Bonus credits", UsedPercent: 16.84}},
	}}}
	a.lang = "zh"
	tt := ui.NewTester(a.View, 1240, 780)
	tt.SetScale(2)
	capture(t, tt, "go-quota-trae-credits")
	for _, want := range []string{"剩余积分", "3,012.61", "奖励积分", "(2)", "610.39 / 3,623"} {
		if !tt.HasText(want) {
			t.Fatalf("card lacks %q: %q", want, tt.Texts())
		}
	}
	for _, wrong := range []string{"后重置", "超额余额", "Bonus credits", "签到奖励"} {
		if tt.HasText(wrong) {
			t.Fatalf("card shows %q: %q", wrong, tt.Texts())
		}
	}

	// Opening the pool lists each pack with what was spent of it and when
	// it ends.
	click(t, tt, "奖励积分")
	tt.Frame()
	capture(t, tt, "go-quota-trae-credits-open")
	for _, want := range []string{"每月登录赠送", "0 / 500", "签到奖励", "87.39 / 100", "5小时15分 后到期"} {
		if !tt.HasText(want) {
			t.Fatalf("open pool lacks %q: %q", want, tt.Texts())
		}
	}
	click(t, tt, "奖励积分")
	tt.Frame()
	if tt.HasText("签到奖励") {
		t.Fatalf("the pool did not close: %q", tt.Texts())
	}
}

// An account with no credit limit to count says so instead of showing a
// zero, and an unlimited one is named.
func TestTraeCreditsCardNamesWhatItCannotCount(t *testing.T) {
	a := quotaFixture(t)
	for _, c := range []struct {
		name    string
		credits quota.Credits
		want    string
	}{
		{"unknown", quota.Credits{}, "--"},
		{"unlimited", quota.Credits{Known: true, Unlimited: true}, "Unlimited"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a.accounts = []accountResult{{account: quota.Account{Key: "traecn-1", Provider: "traecn", Label: "cn@example.test"}, result: quota.Result{Credits: &c.credits}}}
			a.lang = "en"
			tt := ui.NewTester(a.View, 1240, 780)
			if !tt.HasText("Credits left") || !tt.HasText(c.want) || !tt.HasText("No record") {
				t.Fatalf("card = %q, want %q", tt.Texts(), c.want)
			}
		})
	}
}
