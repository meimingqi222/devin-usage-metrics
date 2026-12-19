package accounts

import "time"

// Shrink the Antigravity handshake pacing for the whole test binary:
// fixture processes respawn in milliseconds, so production pacing only adds
// idle waiting to every test that exercises the hot-switch path.
func init() {
	languageServerSettle = 20 * time.Millisecond
	antigravityPoll = 5 * time.Millisecond
}
