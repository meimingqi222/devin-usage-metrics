package data

import (
	"path/filepath"
	"testing"
)

func TestRiverPilotPathDiscovery(t *testing.T) {
	homeDir := t.TempDir()
	// The macOS daemon uses the XDG layout; Application Support remains a
	// fallback candidate the loader only takes when the first is absent.
	darwin := riverPilotCandidates("darwin", homeDir, func(key string) string { return "" })
	wantDarwin := []string{
		filepath.Join(homeDir, ".local", "share", "river-pilot", "threads.sqlite"),
		filepath.Join(homeDir, "Library", "Application Support", "river-pilot", "threads.sqlite"),
	}
	if len(darwin) != len(wantDarwin) {
		t.Fatalf("darwin candidates = %v, want %v", darwin, wantDarwin)
	}
	for i := range darwin {
		if darwin[i] != wantDarwin[i] {
			t.Fatalf("darwin candidates = %v, want %v", darwin, wantDarwin)
		}
	}
	for _, tc := range []struct {
		goos string
		env  map[string]string
		want string
	}{
		{"windows", map[string]string{"LOCALAPPDATA": filepath.Join(homeDir, "AppData", "Local")}, filepath.Join(homeDir, "AppData", "Local", "river-pilot", "threads.sqlite")},
		{"windows", nil, filepath.Join(homeDir, "AppData", "Local", "river-pilot", "threads.sqlite")},
		{"darwin", nil, filepath.Join(homeDir, ".local", "share", "river-pilot", "threads.sqlite")},
		{"darwin", map[string]string{"XDG_DATA_HOME": filepath.Join(homeDir, "xdg")}, filepath.Join(homeDir, "xdg", "river-pilot", "threads.sqlite")},
		{"linux", map[string]string{"XDG_DATA_HOME": filepath.Join(homeDir, "xdg")}, filepath.Join(homeDir, "xdg", "river-pilot", "threads.sqlite")},
		{"linux", nil, filepath.Join(homeDir, ".local", "share", "river-pilot", "threads.sqlite")},
		{"windows", map[string]string{"RIVER_PILOT_HOME": filepath.Join(homeDir, "custom")}, filepath.Join(homeDir, "custom", "threads.sqlite")},
	} {
		if got := riverPilotPathForOS(tc.goos, homeDir, func(key string) string { return tc.env[key] }); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.goos, got, tc.want)
		}
	}
}
