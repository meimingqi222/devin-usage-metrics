package accounts

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/appproc"
	"github.com/meimingqi222/devin-usage-metrics/internal/devinide"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// TestMain makes the package hermetic. Every hook that reaches the real
// machine — process discovery, quitting and launching a client, the language
// service, the system credential store, the desktop IDE's state database and
// its auth refresh — is replaced with a no-op for the whole package, so a test
// that forgets to stub one cannot quit, relaunch or rewrite the developer's
// editor. The real implementations panic under test (guardRealMachine), which
// catches a path that bypasses these hooks. Tests that need behaviour replace
// the hook themselves and restore this default afterwards.
func TestMain(m *testing.M) {
	// Started with these variables, the test binary is a stand-in for an
	// executable a test has to launch for real: it writes down its CODEX_HOME
	// and exits with the code it was given.
	if target := os.Getenv("AUM_TEST_TOOL_HOME"); target != "" {
		_ = os.WriteFile(target, []byte(os.Getenv("CODEX_HOME")), 0600)
		os.Exit(atoiOr(os.Getenv("AUM_TEST_TOOL_EXIT")))
	}
	findAntigravity = func(context.Context) (antigravityApp, error) { return antigravityApp{}, nil }
	stopAntigravity = func(context.Context, antigravityApp) error { return nil }
	startAntigravity = func(context.Context, antigravityApp) error { return nil }
	languageServers = func(context.Context, antigravityApp) []int { return nil }
	killLanguageServer = func(context.Context, []int) {}
	sweepOrphans = func(context.Context, antigravityApp) {}
	waitAntigravity = func(context.Context, time.Duration) {}
	writeSystemCredential = func(map[string]any) error { return nil }

	devinStateDB = func() (string, error) { return "", errors.New("no desktop IDE in tests") }
	devinFind = func(context.Context) devinide.IDEProcess { return devinide.IDEProcess{} }
	devinClose = func(context.Context, devinide.IDEProcess) error { return nil }
	devinInject = func(context.Context, string, devinide.SignIn) error { return nil }
	devinLaunch = func(context.Context, devinide.IDEProcess, string) error { return nil }
	devinRefresh = func(context.Context, string) (DevinIDERefresh, error) {
		return DevinIDERefresh{}, errors.New("no auth issuer in tests")
	}

	clientFind = func(context.Context, appproc.Spec) appproc.Process { return appproc.Process{} }
	clientFindAll = func(_ context.Context, specs ...appproc.Spec) []appproc.Found {
		return make([]appproc.Found, len(specs))
	}
	clientClose = func(context.Context, appproc.Spec, appproc.Process) error { return nil }
	clientLaunch = func(context.Context, appproc.Process) error { return nil }
	codexAppLaunch = func(CodexApp) {}
	codexDaemonRestart = func(context.Context, CodexService) error { return nil }
	shellOpen = func(string) {}
	renewCodexCopy = func(context.Context, quota.Account) error {
		return errors.New("no Codex issuer in tests")
	}
	// Retry and poll waits keep their production durations in the binary;
	// tests only need the state machine, not the wall-clock gaps.
	devinAuth1RetryDelay = 0
	tencentLoginPollInterval = 5 * time.Millisecond

	os.Exit(m.Run())
}

func atoiOr(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 1
	}
	return n
}
