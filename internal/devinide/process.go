package devinide

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/appproc"
)

// IDEProcess describes a running or installed Devin/Windsurf desktop.
type IDEProcess = appproc.Process

// Find locates the running IDE processes and the executable to relaunch.
func Find(ctx context.Context) IDEProcess {
	return appproc.Find(ctx, spec())
}

func spec() appproc.Spec {
	return appproc.Spec{Name: "the Devin IDE", Exes: []string{"devin", "windsurf"}, Installs: installedExecutables()}
}

// installedExecutables probes the usual install locations. Windows installs
// per-user under %LOCALAPPDATA%\Programs.
func installedExecutables() []string {
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		if local != "" {
			candidates = append(candidates,
				filepath.Join(local, "Programs", "Devin", "Devin.exe"),
				filepath.Join(local, "Programs", "Windsurf", "Windsurf.exe"),
			)
		}
	case "darwin":
		candidates = append(candidates,
			"/Applications/Devin.app/Contents/MacOS/Devin",
			"/Applications/Windsurf.app/Contents/MacOS/Windsurf",
		)
	default:
		candidates = append(candidates, "/usr/bin/devin", "/usr/bin/windsurf")
	}
	return candidates
}

// guardRealMachine keeps a test from quitting or launching the real editor.
// The accounts package reaches these through variables it stubs in TestMain;
// this is the backstop for a path that calls the implementation directly.
func guardRealMachine(what string) {
	if testing.Testing() {
		panic("devinide: tests must stub " + what + " instead of touching the real editor")
	}
}

// Close asks every IDE main process to exit, escalating to a forced kill
// only for stragglers after the grace period. Returns once nothing named
// like the IDE is left, or an error asking the user to close it manually.
func Close(ctx context.Context, procs IDEProcess) error {
	guardRealMachine("devinClose")
	if err := appproc.Close(ctx, spec(), procs); err != nil {
		if err == appproc.ErrStillRunning || err == appproc.ErrExitUnconfirmed {
			return fmt.Errorf("the Devin IDE %w", err)
		}
		return err
	}
	return nil
}

// Launch restarts the IDE detached. A missing executable is not an error:
// the switch already succeeded and the user can start the IDE themselves.
func Launch(ctx context.Context, procs IDEProcess) error {
	guardRealMachine("devinLaunch")
	return appproc.Launch(ctx, procs)
}
