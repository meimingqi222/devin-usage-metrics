package accounts

// WorkBuddy and Trae read their sign-in when they start and write it back
// while they run, so a switch written under a running client is overwritten
// on its way out and never loaded. The switch closes the client first, as
// cockpit-tools does, and starts it again only when it was running.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/meimingqi222/devin-usage-metrics/internal/appproc"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

// Hooks so tests never touch a real client. TestMain replaces them for this
// package; the implementations refuse under any test, so a test in another
// package that reaches them fails instead of closing someone's app.
var (
	clientFind   = findClient
	clientClose  = closeClient
	clientLaunch = launchClient
)

func findClient(ctx context.Context, spec appproc.Spec) appproc.Process {
	guardRealMachine("clientFind")
	return appproc.Find(ctx, spec)
}

func closeClient(ctx context.Context, spec appproc.Spec, procs appproc.Process) error {
	guardRealMachine("clientClose")
	return appproc.Close(ctx, spec, procs)
}

func launchClient(ctx context.Context, procs appproc.Process) error {
	guardRealMachine("clientLaunch")
	return appproc.Launch(ctx, procs)
}

// ErrClientStillRunning is what a switch reports when the client would not
// exit: nothing was written.
var ErrClientStillRunning = appproc.ErrStillRunning

// ErrClientExitUnconfirmed is what a switch reports when the machine would
// not say whether the client exited. Nothing was written either: the client
// may still be holding its old sign-in.
var ErrClientExitUnconfirmed = appproc.ErrExitUnconfirmed

// ErrClientReopenFailed marks a relaunch that failed after the switch itself
// succeeded, so the UI can say the account did change.
var ErrClientReopenFailed = errors.New("reopening the client failed")

// SwitchClosesClient reports whether switching this provider's account closes
// its running client, which the UI asks about first.
func SwitchClosesClient(provider string) bool {
	switch provider {
	case "workbuddy", "workbuddyai", "trae", "traecn":
		return true
	}
	return false
}

// firstLogin reports whether a switch may write a store's first sign-in
// because there is none to capture. The Devin CLI always could. A WorkBuddy
// or Trae client that the user signed out in holds nothing either, and its
// saved accounts have to reach it from the login screen. Any other read
// failure is refused: a store that cannot be read may still hold a sign-in.
func firstLogin(provider string, live quota.Account, err error) bool {
	if provider == "devin" && live.CredentialKind() == "devin-cli" {
		return true
	}
	return SwitchClosesClient(provider) && errors.Is(err, quota.ErrSignedOut)
}

// switchDesktopApp stops the client that owns the store, switches it, and
// restarts the client only when it was running: opening an app the user had
// closed would be surprising, and its next start loads the new sign-in either
// way.
func (s *Store) switchDesktopApp(ctx context.Context, provider, id string, live quota.Account) error {
	spec := clientSpec(provider)
	procs := clientFind(ctx, spec)
	syncdiag.Log(ctx, "client_switch_find", "running", procs.Running, "processes", len(procs.PIDs))
	if err := clientClose(ctx, spec, procs); err != nil {
		if err == appproc.ErrStillRunning || err == appproc.ErrExitUnconfirmed {
			return fmt.Errorf("%s %w", spec.Name, err)
		}
		return err
	}
	if err := s.Switch(provider, id, live); err != nil {
		return err
	}
	if !procs.Running {
		return nil
	}
	if err := clientLaunch(ctx, procs); err != nil {
		return fmt.Errorf("%w: the account was switched, but %s did not reopen (%v)", ErrClientReopenFailed, spec.Name, err)
	}
	syncdiag.Log(ctx, "client_switch_relaunched")
	return nil
}

// clientSpec names the client whose default instance reads the store this
// app switches. Other instances of the same executable run with their own
// --user-data-dir and are left alone.
func clientSpec(provider string) appproc.Spec {
	home, _ := os.UserHomeDir()
	switch provider {
	case "workbuddy":
		return appproc.Spec{Name: "WorkBuddy", Exes: []string{"workbuddy"}, DataDirs: configDirs(home, ".workbuddy"),
			Installs: installs("/Applications/WorkBuddy.app/Contents/MacOS/WorkBuddy", "WorkBuddy/WorkBuddy.exe")}
	case "workbuddyai":
		return appproc.Spec{Name: "WorkBuddy AI", Exes: []string{"workbuddyai"}, DataDirs: configDirs(home, ".workbuddy-ai"),
			Installs: installs("/Applications/WorkBuddy AI.app/Contents/MacOS/WorkBuddyAI", "WorkBuddy AI/WorkBuddyAI.exe", "workbuddy-ai/WorkBuddyAI.exe")}
	case "trae":
		return appproc.Spec{Name: "Trae", Exes: []string{"trae"}, DataDirs: onePath(quota.TraeDataDir("trae")),
			Installs: installs("/Applications/Trae.app/Contents/MacOS/Trae", "Trae/Trae.exe")}
	default:
		return appproc.Spec{Name: "Trae CN", Exes: []string{"trae cn"}, DataDirs: onePath(quota.TraeDataDir("traecn")),
			Installs: installs("/Applications/Trae CN.app/Contents/MacOS/Trae CN", "Trae CN/Trae CN.exe")}
	}
}

// configDirs lists a WorkBuddy configuration root and the Electron user-data
// directory under it; a launcher may pass either as --user-data-dir.
func configDirs(home, name string) []string {
	if home == "" {
		return nil
	}
	root := filepath.Join(home, name)
	return []string{root, filepath.Join(root, "app")}
}

func onePath(path string) []string {
	if path == "" {
		return nil
	}
	return []string{path}
}

// installs lists where the executable is expected: the per-user Windows
// install under %LOCALAPPDATA%\Programs, then the macOS bundle.
func installs(mac string, windows ...string) []string {
	var out []string
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		for _, rel := range windows {
			out = append(out, filepath.Join(local, "Programs", filepath.FromSlash(rel)))
		}
	}
	return append(out, filepath.FromSlash(mac))
}
