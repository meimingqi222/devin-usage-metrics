package desktop

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// Skip full stop-the-world OS page scavenging after every short-lived test worker.
	freeOSMemory = func() {}
	os.Exit(m.Run())
}
