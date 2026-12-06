package accounts

import (
	"context"
	"testing"
)

// antigravityHooks installs the process stubs an Antigravity switch test needs
// and records what the switch did. Six tests used to repeat the same
// save/restore scaffold; these knobs are the only parts that ever differed.
type antigravityHooks struct {
	QuitErr    error // make the quit fail, as a client that refuses to close
	RespawnPid int   // the supervisor starts this language service after a kill

	stopped, started, killed bool
	system                   map[string]any
}

// useAntigravityHooks stubs process discovery and control for one test. app is
// what discovery reports, serverPids what the language service looks like
// before any kill.
func useAntigravityHooks(t *testing.T, app antigravityApp, serverPids []int) *antigravityHooks {
	t.Helper()
	h := &antigravityHooks{}
	oldFind, oldStop, oldStart, oldServers, oldKill, oldWrite := findAntigravity, stopAntigravity, startAntigravity, languageServers, killLanguageServer, writeSystemCredential
	t.Cleanup(func() {
		findAntigravity, stopAntigravity, startAntigravity, languageServers, killLanguageServer, writeSystemCredential = oldFind, oldStop, oldStart, oldServers, oldKill, oldWrite
	})
	findAntigravity = func(context.Context) (antigravityApp, error) { return app, nil }
	stopAntigravity = func(context.Context, antigravityApp) error { h.stopped = true; return h.QuitErr }
	startAntigravity = func(context.Context, antigravityApp) error { h.started = true; return nil }
	languageServers = func(context.Context, antigravityApp) []int {
		if h.killed && h.RespawnPid != 0 {
			return []int{h.RespawnPid}
		}
		return serverPids
	}
	killLanguageServer = func(context.Context, []int) { h.killed = true }
	writeSystemCredential = func(doc map[string]any) error { h.system = doc; return nil }
	return h
}
