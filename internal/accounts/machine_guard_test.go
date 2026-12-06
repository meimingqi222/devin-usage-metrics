package accounts

import (
	"context"
	"testing"
)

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
		"sweepOrphans":       func() { sweepOrphanLanguageServers(context.Background(), antigravityApp{}) },
		"waitAntigravity":    func() { waitAntigravityRunning(context.Background(), 0) },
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
