package accounts

// Codex as it runs on a machine. Every Codex process reads its sign-in when
// it starts and writes it back while it runs, so a switch has to stop what is
// running before it writes: the desktop app, which keeps an app-server of its
// own, and the managed app-server daemon every other client connects to. As
// cockpit-tools does, the app is closed before the sign-in is committed and
// started again after, and the daemon is restarted.

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/appproc"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

// CodexApp is the desktop app as it is running.
type CodexApp struct {
	// Open says the app is running, with its processes: the window's own and
	// the servers it keeps in its package.
	Open bool
	PIDs []int
	// Exec is the window's executable. Entry is how the Start menu starts the
	// app, empty when the package does not say.
	Exec, Entry string
}

// CodexService is what Codex is running as on this machine.
type CodexService struct {
	// Running says the managed app-server daemon is up, with its process
	// IDs and the codex executable that manages it.
	Running bool
	PIDs    []int
	Exec    string
	// Clients counts the Codex processes that are neither the daemon nor the
	// desktop app: a terminal session, an editor's own app-server. Each read
	// the sign-in when it started.
	Clients int
	// App is the desktop app.
	App CodexApp
}

// Machine access for a Codex switch, replaced by tests.
var (
	// clientFindAll is the process listing.
	clientFindAll = appproc.FindAll
	// codexAppLaunch starts the desktop app again.
	codexAppLaunch = launchCodexApp
	// codexDaemonRestart has Codex's own command line tool restart its
	// daemon, which then reads the sign-in just written.
	codexDaemonRestart = restartCodexService
	// shellOpen has the shell open a file, outside this process's tree.
	shellOpen = appproc.OpenInShell
)

// FindCodexService looks for Codex's managed app-server daemon, its desktop
// app and the clients beside them, from one listing. Each of them keeps the
// sign-in it read when it started, and every client that connects to the
// daemon is served from what the daemon read: none sees a switch until it
// restarts.
func FindCodexService(ctx context.Context) CodexService {
	// Every codex process: the daemon and its updater, the app's own servers,
	// a terminal session, an editor's app-server.
	every := appproc.Spec{Name: "Codex", Exes: []string{"codex"}}
	// The app's window process. Another app can go by the same executable
	// name, so only one inside the Codex package counts.
	window := appproc.Spec{Name: "Codex", Exes: []string{"chatgpt"}}
	// The daemon is told by its command line; when that process's path cannot
	// be read, the restart falls back to the tool Codex installs under the
	// CODEX_HOME the sign-in was written to.
	daemon := appproc.Spec{Name: "Codex", Exes: []string{"codex"},
		Command:  []string{"app-server", "--managed-daemon"},
		Installs: []string{filepath.Join(quota.CodexHome(), "packages", "app-server-daemon", "current", "bin", codexExeName())}}
	// The daemon's updater is the service's own process, not a client. Its
	// two words are one fragment: the daemon's own line says --managed-daemon.
	updater := appproc.Spec{Name: "Codex", Exes: []string{"codex"}, Command: []string{"app-server daemon"}}
	found := clientFindAll(ctx, every, window, daemon, updater)
	service := CodexService{Running: found[2].Running, PIDs: found[2].PIDs, Exec: found[2].Exec}
	own := map[int]bool{}
	for _, pid := range append(append([]int(nil), found[2].PIDs...), found[3].PIDs...) {
		own[pid] = true
	}
	// The window's process goes first, its servers after it.
	for _, pid := range found[1].PIDs {
		if inCodexPackage(found[1].Paths[pid]) {
			service.App.Open = true
			if service.App.Exec == "" {
				service.App.Exec = found[1].Paths[pid]
			}
			service.App.PIDs = append(service.App.PIDs, pid)
		}
	}
	for _, pid := range found[0].PIDs {
		switch {
		case inCodexPackage(found[0].Paths[pid]):
			service.App.PIDs = append(service.App.PIDs, pid)
		case own[pid]:
		default:
			service.Clients++
		}
	}
	if service.App.Open {
		service.App.Entry = codexShellEntry(service.App.Exec)
	}
	return service
}

// inCodexPackage reports whether an executable belongs to the Codex desktop
// app's package. The package family name is what the store installs the app
// under, whatever the version.
func inCodexPackage(path string) bool {
	return strings.Contains(strings.ToLower(filepath.ToSlash(path)), "windowsapps/openai.codex_")
}

func codexExeName() string {
	if runtime.GOOS == "windows" {
		return "codex.exe"
	}
	return "codex"
}

// appxManifest is the part of an MSIX manifest that names the applications in
// a package. A package can list several of them for one executable.
type appxManifest struct {
	Applications struct {
		Application []struct {
			ID         string     `xml:"Id,attr"`
			Executable string     `xml:"Executable,attr"`
			Other      []xml.Attr `xml:",any,attr"`
		} `xml:"Application"`
	} `xml:"Applications"`
}

// codexShellEntry names the app's entry in the shell's AppsFolder, its
// package family and application id. Of the applications the package lists
// for the window's executable, the one that takes no parameters is the app
// itself; the others open a particular window of it.
func codexShellEntry(exe string) string {
	root := packageRoot(exe)
	if root == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(root, "AppxManifest.xml"))
	var manifest appxManifest
	if err != nil || xml.Unmarshal(raw, &manifest) != nil {
		return ""
	}
	family := packageFamily(root)
	var ids []string
	for _, app := range manifest.Applications.Application {
		// Package paths are Windows paths, which do not depend on case.
		if app.ID == "" || family == "" || !strings.EqualFold(filepath.Join(root, filepath.FromSlash(app.Executable)), filepath.Clean(exe)) {
			continue
		}
		opensOneWindow := slices.ContainsFunc(app.Other, func(a xml.Attr) bool {
			return strings.HasSuffix(a.Name.Local, "Parameters") && a.Value != ""
		})
		if !opensOneWindow {
			ids = append(ids, app.ID)
		}
	}
	// Two candidates say nothing about which one the Start menu opens.
	if len(ids) == 1 {
		return family + "!" + ids[0]
	}
	return ""
}

// packageRoot is the directory holding a packaged app's manifest: its
// executable sits a level or two below it.
func packageRoot(exe string) string {
	for dir := filepath.Dir(exe); dir != ""; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "AppxManifest.xml")); err == nil {
			return dir
		}
		if filepath.Dir(dir) == dir {
			return ""
		}
	}
	return ""
}

// packageFamily reads the family out of a package directory, which the store
// names name_version_architecture__publisher id.
func packageFamily(root string) string {
	name, publisher, ok := strings.Cut(filepath.Base(root), "__")
	if !ok {
		return ""
	}
	publisher, _, _ = strings.Cut(publisher, "_")
	name, _, _ = strings.Cut(name, "_")
	return name + "_" + publisher
}

// errCodexStarted is what a switch reports when Codex is running something
// the confirmation never offered to stop: nothing was written.
var errCodexStarted = errors.New("Codex started after the confirmation; try the switch again")

// errCodexToolMissing is what a restart reports when no codex executable was
// found to ask.
var errCodexToolMissing = errors.New("Codex's command line tool was not found; run codex app-server daemon restart yourself")

// errCodexServiceRestart is what a restart reports when Codex's tool did not
// restart its daemon.
var errCodexServiceRestart = errors.New("Codex did not restart its background service; run codex app-server daemon restart yourself")

// errCodexReopen marks a desktop app that did not come back.
var errCodexReopen = errors.New("the desktop app did not come back")

// CodexConsent is what the user agreed to before a switch that found Codex
// running: closing the desktop app and restarting the daemon both interrupt
// work in progress.
type CodexConsent struct {
	App     bool
	Service bool
}

// CodexSwitchOutcome is what a Codex switch did to what Codex was running as.
type CodexSwitchOutcome struct {
	// AppClosed says the desktop app was open and got closed, and
	// AppReopened that it is back up.
	AppClosed, AppReopened bool
	// ServiceRestarted says the daemon was running and was restarted, so it
	// reads the sign-in just written.
	ServiceRestarted bool
}

// codexReopenWait and codexReopenPoll pace the wait for the desktop app to
// come back: it takes a few seconds to show up once it is started.
// codexShellWait and codexShellPoll pace the wait for the shell's answer to
// the restart script.
var (
	codexReopenWait = 10 * time.Second
	codexReopenPoll = 500 * time.Millisecond
	codexShellWait  = 15 * time.Second
	codexShellPoll  = 100 * time.Millisecond
)

// SwitchCodexApp switches Codex's sign-in and stops what would keep the old
// one. running is what FindCodexService sees right now; something that
// started since the user confirmed is left alone and reported. A copy that
// ran out is renewed or refused while the app is still open, and an app that
// was closed for the switch is started again whether or not the write took.
func (s *Store) SwitchCodexApp(ctx context.Context, id string, live quota.Account, running CodexService, consent CodexConsent) (CodexSwitchOutcome, error) {
	ctx = syncdiag.WithFields(syncdiag.WithRun(ctx), "provider", "codex", "target_profile", diagnosticRef(id))
	started := time.Now()
	syncdiag.Log(ctx, "account_switch_start", "source_kind", live.CredentialKind(), "app_open", running.App.Open, "service_running", running.Running)
	out, err := s.switchCodexApp(ctx, id, live, running, consent)
	syncdiag.Log(ctx, "account_switch_end", "elapsed_ms", time.Since(started).Milliseconds(),
		"app_closed", out.AppClosed, "app_reopened", out.AppReopened, "service_restarted", out.ServiceRestarted, "error", DiagnosticErrorCode(err))
	return out, err
}

func (s *Store) switchCodexApp(ctx context.Context, id string, live quota.Account, running CodexService, consent CodexConsent) (CodexSwitchOutcome, error) {
	var out CodexSwitchOutcome
	if err := s.prepareCodex(ctx, "codex", id); err != nil {
		return out, err
	}
	if running.App.Open && !consent.App || running.Running && !consent.Service {
		return out, errCodexStarted
	}
	if running.App.Open {
		spec := appproc.Spec{Name: "Codex", Exes: []string{"codex", "chatgpt"}}
		if err := clientClose(ctx, spec, appproc.Process{Running: true, PIDs: running.App.PIDs}); err != nil {
			if errors.Is(err, appproc.ErrStillRunning) || errors.Is(err, appproc.ErrExitUnconfirmed) {
				return out, fmt.Errorf("Codex %w", err)
			}
			return out, err
		}
		out.AppClosed = true
	}
	err := s.SwitchContext(ctx, "codex", id, live)
	if err == nil && running.Running {
		// Not the switch's own failure if it does not: the account did
		// change, and the user is told to restart the daemon by hand.
		if codexDaemonRestart(ctx, running) == nil {
			out.ServiceRestarted = true
		}
	}
	if out.AppClosed {
		reopenErr := reopenCodexApp(ctx, running.App)
		out.AppReopened = reopenErr == nil
		syncdiag.Log(ctx, "codex_app_reopen", "error", DiagnosticErrorCode(reopenErr))
	}
	return out, err
}

// reopenCodexApp starts the desktop app again and waits for it to show up.
func reopenCodexApp(ctx context.Context, app CodexApp) error {
	codexAppLaunch(app)
	deadline := time.Now().Add(codexReopenWait)
	for {
		time.Sleep(codexReopenPoll)
		if FindCodexService(ctx).App.Open {
			return nil
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return errCodexReopen
		}
	}
}

func launchCodexApp(app CodexApp) {
	guardRealMachine("codexAppLaunch")
	if app.Entry != "" {
		appproc.LaunchEntry(app.Entry)
		return
	}
	// Without the package's entry the executable still starts the app.
	_ = appproc.Launch(context.Background(), appproc.Process{Exec: app.Exec})
}

// restartCodexService has Codex's own command line tool restart its daemon.
// The tool refuses to start a background process from inside a Windows job
// that would end it once its launcher exits, and leaves the running daemon
// alone. This app can be started from such a launcher, so when the direct
// attempt fails the shell is asked to run the same command: Explorer is not
// inside the app's job.
func restartCodexService(ctx context.Context, service CodexService) error {
	guardRealMachine("codexDaemonRestart")
	started := time.Now()
	err := restartCodexDaemon(ctx, service.Exec, exec.CommandContext, func(cmd *exec.Cmd) error { return cmd.Run() })
	if err != nil && !errors.Is(err, errCodexToolMissing) && runtime.GOOS == "windows" {
		err = restartCodexFromShell(ctx, filepath.Join(os.TempDir(), "devin-usage-metrics"), service.Exec, quota.CodexHome())
	}
	syncdiag.Log(ctx, "codex_service_restart", "elapsed_ms", time.Since(started).Milliseconds(), "error", DiagnosticErrorCode(err))
	return err
}

// restartCodexFromShell has the shell run the restart script and reads the
// exit code the script reports.
func restartCodexFromShell(ctx context.Context, dir, exe, home string) error {
	script, exitFile, err := codexRestartScript(dir, exe, home)
	if err != nil {
		return errCodexServiceRestart
	}
	shellOpen(script)
	deadline := time.Now().Add(codexShellWait)
	for {
		if code, err := os.ReadFile(exitFile); err == nil {
			// An empty file is one the script is still writing.
			switch strings.TrimSpace(string(code)) {
			case "0":
				return nil
			case "":
			default:
				return errCodexServiceRestart
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return errCodexServiceRestart
		}
		time.Sleep(codexShellPoll)
	}
}

// codexRestartScript writes the batch file the shell runs, and names the file
// the script reports the tool's exit code in: the shell starts the script
// outside this process, so its result cannot come back any other way. The
// tool's own output is dropped there; it may name the account.
func codexRestartScript(dir, exe, home string) (script, exitFile string, err error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	script, exitFile = filepath.Join(dir, "codex-daemon-restart.cmd"), filepath.Join(dir, "codex-daemon-restart.exit")
	// A code left by an earlier run must not pass for this one's.
	if err := os.Remove(exitFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	var b strings.Builder
	b.WriteString("@echo off\r\n")
	if home != "" {
		// The daemon belongs to a CODEX_HOME. The shell's environment need not
		// name the one this process was started with.
		fmt.Fprintf(&b, "set \"CODEX_HOME=%s\"\r\n", batchPath(home))
	}
	fmt.Fprintf(&b, "\"%s\" app-server daemon restart >nul 2>&1\r\n", batchPath(exe))
	// In parentheses, or the redirect would read the number as a handle.
	fmt.Fprintf(&b, "(echo %%ERRORLEVEL%%)>\"%s\"\r\n", batchPath(exitFile))
	if err := os.WriteFile(script, []byte(b.String()), 0600); err != nil {
		return "", "", err
	}
	return script, exitFile, nil
}

// batchPath escapes a path for a batch file, where a per-cent sign starts a
// variable.
func batchPath(path string) string { return strings.ReplaceAll(path, "%", "%%") }

// restartCodexDaemon runs `codex app-server daemon restart`, the command
// cockpit-tools hands its user for the same situation. command builds the
// process and run starts it; the real ones are swapped out under test.
func restartCodexDaemon(ctx context.Context, exe string, command func(context.Context, string, ...string) *exec.Cmd, run func(*exec.Cmd) error) error {
	if exe == "" {
		return errCodexToolMissing
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := command(ctx, exe, "app-server", "daemon", "restart")
	// The daemon belongs to a CODEX_HOME. Name it, rather than trust that
	// this app inherited the same variable the daemon was started with.
	cmd.Env = append(os.Environ(), "CODEX_HOME="+quota.CodexHome())
	cmd.Stdout, cmd.Stderr = nil, nil
	// The daemon's output is not reported: it may name the account.
	if run(cmd) != nil {
		return errCodexServiceRestart
	}
	return nil
}
