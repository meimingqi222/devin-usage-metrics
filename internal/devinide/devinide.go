// Package devinide reads and rewrites the Devin desktop IDE's sign-in.
//
// The IDE is a VS Code fork: its login lives in the globalStorage SQLite
// database under the user-data directory (Devin\User\globalStorage\state.vscdb
// on Windows), split between a plaintext windsurfAuthStatus row and
// safeStorage-encrypted session secrets. The layout and the safeStorage
// schemes mirror what cockpit-tools writes (see docs/agent-notes), validated
// against a live Devin 3.x install.
package devinide

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	authStatusKey       = "windsurfAuthStatus"
	selectedAuthKey     = "codeium.windsurf-windsurf_auth"
	extensionStateKey   = "codeium.windsurf"
	devinAuthStateKey   = "codeium.windsurf-auth"
	windsurfSessionsKey = `secret://{"extensionId":"codeium.windsurf","key":"windsurf_auth.sessions"}`
	devinSessionsKey    = `secret://{"extensionId":"codeium.windsurf-auth","key":"windsurf_auth.sessions"}`
	windsurfServerKey   = `secret://{"extensionId":"codeium.windsurf","key":"windsurf_auth.apiServerUrl"}`
	devinServerKey      = `secret://{"extensionId":"codeium.windsurf-auth","key":"windsurf_auth.apiServerUrl"}`
	onboardingKey       = "windsurfOnboarding"

	defaultAPIServer = "https://server.codeium.com"
)

// UserDataDirs returns the IDE user-data candidates, default install first.
// Devin is the current default; Windsurf covers legacy installs.
func UserDataDirs() ([]string, error) {
	switch runtime.GOOS {
	case "windows":
		appdata := os.Getenv("APPDATA")
		if appdata == "" {
			return nil, errNoHome
		}
		return []string{
			filepath.Join(appdata, "Devin"),
			filepath.Join(appdata, "Windsurf"),
		}, nil
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		base := filepath.Join(home, "Library", "Application Support")
		return []string{filepath.Join(base, "Devin"), filepath.Join(base, "Windsurf")}, nil
	default:
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		base := filepath.Join(home, ".config")
		return []string{filepath.Join(base, "Devin"), filepath.Join(base, "Windsurf")}, nil
	}
}

// StateDB picks the candidate directory the way cockpit-tools does: a
// database carrying a codeium.installationId wins over one carrying only a
// login, which wins over any database at all — not merely the first
// existing one. Picking a fresh empty Devin database over the live Windsurf
// login would inject into a store the IDE never reads.
// userDataDirs is the candidate source, replaced by tests.
var userDataDirs = UserDataDirs

func StateDB() (string, error) {
	dirs, err := userDataDirs()
	if err != nil {
		return "", err
	}
	if len(dirs) == 0 {
		return "", errNoHome
	}
	best, bestScore := -1, 0
	for i, dir := range dirs {
		if score := stateDBScore(stateDBPath(dir)); score > bestScore {
			best, bestScore = i, score
		}
	}
	if best >= 0 {
		return stateDBPath(dirs[best]), nil
	}
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return stateDBPath(dir), nil
		}
	}
	return stateDBPath(dirs[0]), nil
}

// stateDBScore mirrors cockpit-tools' state_db_score: an unreadable
// database still outranks none, an extension state with an installation ID
// is the strongest witness of a live install, and a saved login is next.
func stateDBScore(dbPath string) int {
	if _, err := os.Stat(dbPath); err != nil {
		return 0
	}
	ctx := context.Background()
	db, err := openStateDB(ctx, dbPath, true)
	if err != nil {
		return 10
	}
	defer db.Close()
	score := 10
	if raw, ok, err := readItem(ctx, db, extensionStateKey); err == nil && ok {
		score += 20
		var state map[string]any
		if json.Unmarshal([]byte(raw), &state) == nil {
			if id, ok := state["codeium.installationId"].(string); ok && strings.TrimSpace(id) != "" {
				score += 100
			}
		}
	}
	if _, ok, err := readItem(ctx, db, authStatusKey); err == nil && ok {
		score += 30
	}
	return score
}

func stateDBPath(userDataDir string) string {
	return filepath.Join(userDataDir, "User", "globalStorage", "state.vscdb")
}

// userDataRootForDB maps a state database path back to the user-data root
// that owns it; the encryption key lookup needs the root's Local State.
func userDataRootForDB(dbPath string) string {
	return filepath.Dir(filepath.Dir(filepath.Dir(dbPath)))
}

// UserDataRoot is userDataRootForDB for callers that relaunch the IDE
// against the directory the injection wrote.
func UserDataRoot(dbPath string) string {
	return userDataRootForDB(dbPath)
}
