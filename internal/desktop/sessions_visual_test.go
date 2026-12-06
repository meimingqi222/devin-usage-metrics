package desktop

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/devin-usage-metrics/internal/model"
)

func TestAntigravityCLISourceTag(t *testing.T) {
	a := fixture(t)
	a.agent = model.Antigravity
	a.storeLoaded(model.Antigravity, model.Data{Sessions: []model.Session{{Agent: model.Antigravity, Key: "antigravity-cli/x", ID: "x", Source: "cli", Title: "Terminal session", DeviceID: a.localID, DeviceName: "Workstation", LastActivityAt: time.Now().Unix()}}})
	tt := ui.NewTester(func(c *ui.Context) {
		a.theme(c)
		ui.Column(c).Fill().Padding(16).Children(func() { a.sessionsView(c) })
	}, 1080, 732)
	if !tt.HasText("Terminal session") {
		t.Fatalf("missing session row: %v", tt.Texts())
	}
	for _, text := range tt.Texts() {
		if text == "CLI" {
			return
		}
	}
	t.Fatalf("missing CLI source tag: %v", tt.Texts())
}
