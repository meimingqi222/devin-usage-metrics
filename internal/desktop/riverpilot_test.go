package desktop

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/meimingqi222/devin-usage-metrics/internal/data"
	"github.com/meimingqi222/devin-usage-metrics/internal/model"
)

func TestRiverPilotInstalledAndTrayColor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("RIVER_PILOT_HOME", home)
	path := data.RiverPilotDatabasePath()
	if got, want := path, filepath.Join(home, "threads.sqlite"); got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("synthetic discovery fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if !installedAgents()[model.RiverPilot] {
		t.Fatal("River Pilot was not discovered from its override")
	}
	if got, want := trayAgentColor(model.RiverPilot), ui.Hex("#f97316"); got != want {
		t.Fatalf("tray color = %+v, want %+v", got, want)
	}
}
