package accounts

import (
	"context"
	"reflect"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/appproc"
	"github.com/meimingqi222/devin-usage-metrics/internal/devinide"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// TestEveryMachineHookIsStubbed is the structural half of the guard: TestMain
// replaces every hook that can reach the real machine, so a test that forgets
// its own stub still cannot quit, relaunch or rewrite the developer's editor.
// If someone deletes one of those stubs, the real implementation is back in
// the variable and this fails — the panic guards below only cover the hooks
// whose implementations are allowed to refuse.
func TestEveryMachineHookIsStubbed(t *testing.T) {
	pairs := []struct {
		name string
		hook any
		real any
	}{
		{"findAntigravity", findAntigravity, discoverAntigravity},
		{"stopAntigravity", stopAntigravity, stopAntigravityApp},
		{"startAntigravity", startAntigravity, startAntigravityApp},
		{"languageServers", languageServers, listLanguageServers},
		{"killLanguageServer", killLanguageServer, killPids},
		{"sweepOrphans", sweepOrphans, sweepOrphanLanguageServers},
		{"waitAntigravity", waitAntigravity, waitAntigravityRunning},
		{"writeSystemCredential", writeSystemCredential, quota.WriteAntigravityKeychain},
		{"devinStateDB", devinStateDB, devinide.StateDB},
		{"devinFind", devinFind, devinide.Find},
		{"devinClose", devinClose, devinide.Close},
		{"devinInject", devinInject, devinide.Inject},
		{"devinLaunch", devinLaunch, devinide.Launch},
		{"devinRefresh", devinRefresh, RefreshDevinIDE},
		{"clientFind", clientFind, findClient},
		{"clientClose", clientClose, closeClient},
		{"clientLaunch", clientLaunch, launchClient},
	}
	for _, pair := range pairs {
		if reflect.ValueOf(pair.hook).Pointer() == reflect.ValueOf(pair.real).Pointer() {
			t.Errorf("%s still points at the real implementation; TestMain must stub it", pair.name)
		}
	}
}

// TestRealMachineHooksRefuseToRunUnderTest pins the backstop behind
// TestMain's stubs: the real implementations panic under `go test`, so a path
// that bypasses the package hooks fails loudly instead of quitting or
// relaunching the developer's Antigravity.
func TestRealMachineHooksRefuseToRunUnderTest(t *testing.T) {
	cases := map[string]func(){
		"findAntigravity":    func() { _, _ = discoverAntigravity(context.Background()) },
		"stopAntigravity":    func() { _ = stopAntigravityApp(context.Background(), antigravityApp{}) },
		"startAntigravity":   func() { _ = startAntigravityApp(context.Background(), antigravityApp{}) },
		"killLanguageServer": func() { killPids(context.Background(), nil) },
		"languageServers":    func() { listLanguageServers(context.Background(), antigravityApp{}) },
		"sweepOrphans":       func() { sweepOrphanLanguageServers(context.Background(), antigravityApp{}) },
		"waitAntigravity":    func() { waitAntigravityRunning(context.Background(), 0) },
		"clientFind":         func() { findClient(context.Background(), clientSpec("workbuddy")) },
		"clientClose":        func() { _ = closeClient(context.Background(), appproc.Spec{}, appproc.Process{}) },
		"clientLaunch":       func() { _ = launchClient(context.Background(), appproc.Process{}) },
	}
	for name, call := range cases {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s reached the real machine under test", name)
				}
			}()
			call()
		}()
	}
}
