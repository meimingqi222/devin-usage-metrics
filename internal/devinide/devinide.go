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
	"os"
	"path/filepath"
	"runtime"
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

// StateDB returns the first existing state.vscdb under the candidates,
// or the default location when none exists yet.
func StateDB() (string, error) {
	dirs, err := UserDataDirs()
	if err != nil {
		return "", err
	}
	for _, dir := range dirs {
		p := stateDBPath(dir)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if len(dirs) == 0 {
		return "", errNoHome
	}
	return stateDBPath(dirs[0]), nil
}

func stateDBPath(userDataDir string) string {
	return filepath.Join(userDataDir, "User", "globalStorage", "state.vscdb")
}

// userDataRootForDB maps a state database path back to the user-data root
// that owns it; the encryption key lookup needs the root's Local State.
func userDataRootForDB(dbPath string) string {
	return filepath.Dir(filepath.Dir(filepath.Dir(dbPath)))
}
