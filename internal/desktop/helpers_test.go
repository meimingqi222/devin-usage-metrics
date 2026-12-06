package desktop

import (
	"testing"
	"time"
)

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
		time.Sleep(time.Millisecond)
	}
}
