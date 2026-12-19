package desktop

import (
	"context"
	"os"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/accounts"
)

func TestMain(m *testing.M) {
	// Skip full stop-the-world OS page scavenging after every short-lived test worker.
	freeOSMemory = func() {}
	// A Codex switch asks whether its desktop app or its background service
	// is running, and stops them once the user agrees. Tests never list the
	// machine's processes or touch Codex: the listing answers that nothing is
	// running, so the switch itself never reaches the machine either.
	codexService = func(context.Context) accounts.CodexService { return accounts.CodexService{} }
	os.Exit(m.Run())
}
