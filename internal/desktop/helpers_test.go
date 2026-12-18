package desktop

import (
	"os"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

// newTester disables motion unless exporting screenshots so layout and state
// assertions do not rasterize intermediate transition frames under -race.
func newTester(view func(c *ui.Context), width, height int) *ui.Tester {
	if os.Getenv("AUM_SCREENSHOTS") != "" {
		tt := ui.NewTester(view, width, height)
		tt.SetScale(2)
		return tt
	}
	return ui.NewTesterWith(view, width, height, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
}

// waitIdle drains the event queue until no background work is pending, so a
// fixture's directory is removed only after the app stopped writing it. It is
// bounded: a stuck worker must not hang the suite, and the removal after it
// tolerates a late write anyway.
func waitIdle(t testing.TB, a *App) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.drain()
		if len(a.busy) == 0 {
			return
		}
		// post() drops completion callbacks (including delete(a.busy, key))
		// once a.ctx is canceled, so waiting further can only hit the deadline.
		if a.ctx != nil && a.ctx.Err() != nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
}
