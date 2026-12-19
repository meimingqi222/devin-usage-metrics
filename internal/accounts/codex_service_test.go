package accounts

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/appproc"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

var daemonTool = filepath.Join("releases", "0.179.0", "bin", "codex.exe")

// codexAppxManifest is the Applications part of the desktop app's package:
// the app itself, a second entry that opens one window of it from the same
// executable, and two helpers of its own.
const codexAppxManifest = `<Package xmlns="http://schemas.microsoft.com/appx/manifest/foundation/windows10"
  xmlns:uap="http://schemas.microsoft.com/appx/manifest/uap/windows10"
  xmlns:uap10="http://schemas.microsoft.com/appx/manifest/uap/windows10/10" IgnorableNamespaces="uap uap10">
  <Identity Name="OpenAI.Codex" ProcessorArchitecture="x64" Version="26.1215.5372.0" Publisher="CN=OpenAI" />
  <Applications>
    <Application Id="App" Executable="app/ChatGPT.exe" EntryPoint="Windows.FullTrustApplication" />
    <Application Id="Skydive" Executable="app/ChatGPT.exe" EntryPoint="Windows.FullTrustApplication" uap10:Parameters="--open-skydive" />
    <Application Id="CodexChromeNativeHost" Executable="app\resources\plugins\chrome\extension-host.exe" EntryPoint="Windows.FullTrustApplication" />
    <Application Id="CodexCoreCommandRunner" Executable="app/resources/codex-command-runner.exe" EntryPoint="Windows.FullTrustApplication" />
  </Applications>
</Package>`

// codexPackage writes the desktop app's package under a temporary WindowsApps
// directory and names its two executables.
func codexPackage(t *testing.T, manifest string) (window, server string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "WindowsApps", "OpenAI.Codex_26.1215.5372.0_x64__2p2nqsd0c76g0")
	for _, dir := range []string{"app", filepath.Join("app", "resources")} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "AppxManifest.xml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "app", "ChatGPT.exe"), filepath.Join(root, "app", "resources", "codex.exe")
}

// stubProc is one process as the listing reports it.
type stubProc struct {
	pid  int
	path string
}

// codexListing is what each spec of the service lookup matches.
type codexListing struct{ every, window, daemon, updater []stubProc }

// stubCodexService answers the one listing the service lookup makes. It
// counts listings.
func stubCodexService(t *testing.T, l codexListing) *int {
	t.Helper()
	listings := 0
	old := clientFindAll
	t.Cleanup(func() { clientFindAll = old })
	clientFindAll = func(_ context.Context, specs ...appproc.Spec) []appproc.Found {
		listings++
		if len(specs) != 4 {
			t.Fatalf("the service lookup asked for %d specs, want 4", len(specs))
		}
		out := make([]appproc.Found, len(specs))
		for i, procs := range [][]stubProc{l.every, l.window, l.daemon, l.updater} {
			found := appproc.Found{Paths: map[int]string{}}
			for _, p := range procs {
				found.Running = true
				found.PIDs = append(found.PIDs, p.pid)
				if found.Exec == "" {
					found.Exec = p.path
				}
				found.Paths[p.pid] = p.path
			}
			out[i] = found
		}
		return out
	}
	return &listings
}

// TestFindCodexServiceSeparatesDaemonAppAndClients: the managed daemon and
// its updater are the service, the processes inside the desktop app's package
// are the app, and every other codex is a client with a sign-in of its own.
// Another app that goes by the window's executable name is none of them. One
// listing answers all of it, and the package's manifest says how the Start
// menu starts the app.
func TestFindCodexServiceSeparatesDaemonAppAndClients(t *testing.T) {
	window, server := codexPackage(t, codexAppxManifest)
	daemon, updater := stubProc{33560, daemonTool}, stubProc{49900, daemonTool}
	session := stubProc{7, `C:\Users\user\AppData\Roaming\npm\codex.exe`}
	servers := []stubProc{{50016, server}, {46432, server}}
	otherApp := stubProc{77, filepath.Join(t.TempDir(), "WindowsApps", "OpenAI.ChatGPT-Desktop_1.0_x64__abcdef", "app", "ChatGPT.exe")}
	listings := stubCodexService(t, codexListing{
		every:   append([]stubProc{daemon, updater, session}, servers...),
		window:  []stubProc{{44616, window}, otherApp},
		daemon:  []stubProc{daemon},
		updater: []stubProc{updater},
	})
	got := FindCodexService(context.Background())
	want := CodexService{Running: true, PIDs: []int{33560}, Exec: daemonTool, Clients: 1,
		App: CodexApp{Open: true, PIDs: []int{44616, 50016, 46432}, Exec: window, Entry: "OpenAI.Codex_2p2nqsd0c76g0!App"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("service = %+v, want %+v", got, want)
	}
	if *listings != 1 {
		t.Fatalf("process listings for one lookup: %d", *listings)
	}

	// Only clients: the daemon is down, a terminal session runs on its own.
	stubCodexService(t, codexListing{every: []stubProc{session}, window: []stubProc{otherApp}})
	if got := FindCodexService(context.Background()); got.Running || got.Exec != "" || got.Clients != 1 || got.App.Open {
		t.Fatalf("clients without a daemon: %+v", got)
	}

	// Nothing runs, and a window whose path the machine hid is nobody's.
	stubCodexService(t, codexListing{})
	if got := FindCodexService(context.Background()); !reflect.DeepEqual(got, CodexService{}) {
		t.Fatalf("nothing is running: %+v", got)
	}
	stubCodexService(t, codexListing{window: []stubProc{{44616, ""}}})
	if got := FindCodexService(context.Background()); !reflect.DeepEqual(got, CodexService{}) {
		t.Fatalf("a process nobody can place was counted: %+v", got)
	}
}

// TestCodexShellEntry: the entry is the package family and the application
// that takes no parameters, whichever of the package's applications was
// actually seen running. A package that leaves the choice open names none.
func TestCodexShellEntry(t *testing.T) {
	window, helper := codexPackage(t, codexAppxManifest)
	if got := codexShellEntry(window); got != "OpenAI.Codex_2p2nqsd0c76g0!App" {
		t.Fatalf("entry = %q", got)
	}
	// A helper of the package is an application of its own.
	if got := codexShellEntry(filepath.Join(filepath.Dir(helper), "codex-command-runner.exe")); got != "OpenAI.Codex_2p2nqsd0c76g0!CodexCoreCommandRunner" {
		t.Fatalf("helper entry = %q", got)
	}
	// The executable is matched without regard to case.
	if got := codexShellEntry(filepath.Join(filepath.Dir(filepath.Dir(window)), "APP", "ChatGPT.Exe")); got != "OpenAI.Codex_2p2nqsd0c76g0!App" {
		t.Fatalf("entry for a path in another case = %q", got)
	}

	two, _ := codexPackage(t, strings.ReplaceAll(codexAppxManifest, `uap10:Parameters="--open-skydive"`, ""))
	if got := codexShellEntry(two); got != "" {
		t.Fatalf("two applications open the same executable, yet the entry is %q", got)
	}
	bare, _ := codexPackage(t, `<Package><Applications><Application Id="App" Executable="app/ChatGPT.exe"/></Applications></Package>`)
	if got := codexShellEntry(bare); got != "OpenAI.Codex_2p2nqsd0c76g0!App" {
		t.Fatalf("entry from a bare manifest = %q", got)
	}
	if got := codexShellEntry(filepath.Join(t.TempDir(), "ChatGPT.exe")); got != "" {
		t.Fatalf("an unpackaged executable has the entry %q", got)
	}
	if got := codexShellEntry(""); got != "" {
		t.Fatalf("no executable has the entry %q", got)
	}
}

// TestFindCodexServiceNamesTheInstalledDaemonTool: the lookup tells the
// daemon by its command line, and when that process's path cannot be read
// the restart falls back to the tool Codex installs under the CODEX_HOME the
// sign-in was written to.
func TestFindCodexServiceNamesTheInstalledDaemonTool(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	old := clientFindAll
	t.Cleanup(func() { clientFindAll = old })
	var specs []appproc.Spec
	clientFindAll = func(_ context.Context, asked ...appproc.Spec) []appproc.Found {
		specs = asked
		return make([]appproc.Found, len(asked))
	}
	FindCodexService(context.Background())
	if len(specs) != 4 {
		t.Fatalf("specs: %d", len(specs))
	}
	every, window, daemon, updater := specs[0], specs[1], specs[2], specs[3]
	// Every Codex instance counts: they all read the same sign-in.
	if !slices.Equal(every.Exes, []string{"codex"}) || len(every.Command) != 0 || len(every.DataDirs) != 0 {
		t.Fatalf("every-process spec: %+v", every)
	}
	if !slices.Equal(window.Exes, []string{"chatgpt"}) || len(window.Command) != 0 {
		t.Fatalf("window spec: %+v", window)
	}
	if !slices.Equal(daemon.Command, []string{"app-server", "--managed-daemon"}) {
		t.Fatalf("the daemon is not told by its command line: %+v", daemon.Command)
	}
	wantTool := filepath.Join(home, "packages", "app-server-daemon", "current", "bin", codexExeName())
	if !slices.Equal(daemon.Installs, []string{wantTool}) {
		t.Fatalf("installed daemon tool: %v, want %s", daemon.Installs, wantTool)
	}
	// One fragment: the daemon's own command line says --managed-daemon.
	if !slices.Equal(updater.Command, []string{"app-server daemon"}) {
		t.Fatalf("updater spec: %+v", updater)
	}
}

// TestRestartCodexDaemonAsksCodexsOwnTool: the restart is Codex's command,
// run against the CODEX_HOME of the sign-in just written. A failure reports
// what to do, never the daemon's output, which may name the account.
func TestRestartCodexDaemonAsksCodexsOwnTool(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	var gotArgs []string
	command := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if name != "the-tool" {
			t.Errorf("executable: %q", name)
		}
		gotArgs = args
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < 40*time.Second {
			t.Errorf("the restart is not cut off in time: %v", deadline)
		}
		return &exec.Cmd{}
	}
	run := func(cmd *exec.Cmd) error {
		if !slices.Contains(cmd.Env, "CODEX_HOME="+home) {
			t.Errorf("CODEX_HOME was not named for the daemon: %d variables", len(cmd.Env))
		}
		return nil
	}
	if err := restartCodexDaemon(context.Background(), "the-tool", command, run); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotArgs, []string{"app-server", "daemon", "restart"}) {
		t.Fatalf("arguments: %v", gotArgs)
	}

	run = func(*exec.Cmd) error { return errors.New("exit status 1: signed in as someone") }
	if err := restartCodexDaemon(context.Background(), "the-tool", command, run); !errors.Is(err, errCodexServiceRestart) || strings.Contains(err.Error(), "someone") {
		t.Fatalf("a failed restart: %v", err)
	}
	if err := restartCodexDaemon(context.Background(), "", command, run); !errors.Is(err, errCodexToolMissing) {
		t.Fatalf("no tool to ask: %v", err)
	}
	for err, code := range map[error]string{
		errCodexToolMissing:    "codex_tool_missing",
		errCodexServiceRestart: "codex_service_restart_failed",
		errCodexStarted:        "codex_started_after_confirm",
		errCodexReopen:         "codex_app_reopen_failed",
	} {
		if got := DiagnosticErrorCode(err); got != code {
			t.Errorf("diagnostic code for %v: %q, want %q", err, got, code)
		}
	}
}

// codexMachine records what a switch did to the machine, in order, with the
// sign-in the live store held at each step, and answers each step as the
// test decides.
type codexMachine struct {
	steps []string
	// appOpen is what a later listing says about the desktop app.
	appOpen bool
	// closeErr and restartErr are what the two steps fail with.
	closeErr, restartErr error
	// closed is what the app was asked to exit as.
	closed appproc.Process
	spec   appproc.Spec
	// launched and restarted are what the two steps were given.
	launched  CodexApp
	restarted CodexService
}

func (m *codexMachine) refresh(t *testing.T, live quota.Account) string {
	t.Helper()
	doc, err := live.CredentialDoc()
	if err != nil {
		t.Fatal(err)
	}
	return str(obj(doc["tokens"])["refresh_token"])
}

// stubCodexSwitch replaces every step of a Codex switch that reaches the
// machine. The reopen wait keeps production durations in the binary unless a
// test shrinks them.
func stubCodexSwitch(t *testing.T, m *codexMachine) {
	t.Helper()
	oldClose, oldLaunch, oldRestart, oldFind := clientClose, codexAppLaunch, codexDaemonRestart, clientFindAll
	t.Cleanup(func() {
		clientClose, codexAppLaunch, codexDaemonRestart, clientFindAll = oldClose, oldLaunch, oldRestart, oldFind
	})
	live := live(t, "codex")
	clientClose = func(_ context.Context, spec appproc.Spec, procs appproc.Process) error {
		m.steps = append(m.steps, "close:"+m.refresh(t, live))
		m.closed, m.spec = procs, spec
		return m.closeErr
	}
	codexDaemonRestart = func(_ context.Context, service CodexService) error {
		m.steps = append(m.steps, "restart:"+m.refresh(t, live))
		m.restarted = service
		return m.restartErr
	}
	codexAppLaunch = func(app CodexApp) {
		m.steps = append(m.steps, "launch:"+app.Entry)
		m.launched = app
	}
	clientFindAll = func(_ context.Context, specs ...appproc.Spec) []appproc.Found {
		m.steps = append(m.steps, "listing")
		out := make([]appproc.Found, len(specs))
		if m.appOpen {
			out[1] = appproc.Found{Process: appproc.Process{Running: true, PIDs: []int{5150}, Exec: appMain}, Paths: map[int]string{5150: appMain}}
		}
		return out
	}
}

var (
	appMain  = filepath.Join("WindowsApps", "OpenAI.Codex_26.1215.5372.0_x64__2p2nqsd0c76g0", "app", "ChatGPT.exe")
	appReady = CodexApp{Open: true, PIDs: []int{44616, 50016}, Exec: appMain, Entry: "OpenAI.Codex_2p2nqsd0c76g0!App"}
	// appRunning is Codex with its app and its daemon both up.
	appRunning = CodexService{Running: true, PIDs: []int{33560}, Exec: daemonTool, App: appReady}
	agreed     = CodexConsent{App: true, Service: true}
)

// freshCodexTarget replaces the fixture's ran-out copy with a fresh sign-in
// of the same account, so no issuer is asked.
func freshCodexTarget(t *testing.T, s *Store) Profile {
	t.Helper()
	return addCodexProfile(t, s, "two@example.test", "fresh-refresh", "")
}

// TestSwitchCodexAppClosesWritesRestartsAndReopens: the app and the daemon
// each keep the sign-in they read when they started, so the app is closed
// with the old sign-in still in place, the switch is written, the daemon is
// restarted on the new sign-in, and the app is started again by its Start
// menu entry and waited for.
func TestSwitchCodexAppClosesWritesRestartsAndReopens(t *testing.T) {
	s, live, _ := codexSwitchFixture(t)
	target := freshCodexTarget(t, s)
	m := &codexMachine{appOpen: true}
	stubCodexSwitch(t, m)

	out, err := s.SwitchCodexApp(context.Background(), target.ID, live, appRunning, agreed)
	if err != nil {
		t.Fatal(err)
	}
	if out != (CodexSwitchOutcome{AppClosed: true, AppReopened: true, ServiceRestarted: true}) {
		t.Fatalf("outcome = %+v", out)
	}
	if want := []string{"close:live-refresh", "restart:fresh-refresh", "launch:OpenAI.Codex_2p2nqsd0c76g0!App", "listing"}; !reflect.DeepEqual(m.steps, want) {
		t.Fatalf("steps = %v, want %v", m.steps, want)
	}
	if !m.closed.Running || !slices.Equal(m.closed.PIDs, appReady.PIDs) || !slices.Equal(m.spec.Exes, []string{"codex", "chatgpt"}) {
		t.Fatalf("the app was asked to exit as %+v with %+v", m.closed, m.spec)
	}
	if m.restarted.Exec != daemonTool || !reflect.DeepEqual(m.launched, appReady) {
		t.Fatalf("restart of %+v, launch of %+v", m.restarted, m.launched)
	}
	if liveCodexRefresh(t, live) != "fresh-refresh" || s.active["codex"] != target.ID {
		t.Fatal("the saved sign-in did not become the one in use")
	}
}

// TestSwitchCodexAppWithTheAppAlone: only the app running means no restart,
// and nothing running means no listing, nothing closed, as before.
func TestSwitchCodexAppWithTheAppAlone(t *testing.T) {
	s, live, _ := codexSwitchFixture(t)
	target := freshCodexTarget(t, s)
	m := &codexMachine{appOpen: true}
	stubCodexSwitch(t, m)
	onlyApp := CodexService{App: appReady}
	out, err := s.SwitchCodexApp(context.Background(), target.ID, live, onlyApp, CodexConsent{App: true})
	if err != nil || out != (CodexSwitchOutcome{AppClosed: true, AppReopened: true}) {
		t.Fatalf("app alone: %+v, %v", out, err)
	}
	if want := []string{"close:live-refresh", "launch:OpenAI.Codex_2p2nqsd0c76g0!App", "listing"}; !reflect.DeepEqual(m.steps, want) {
		t.Fatalf("steps = %v, want %v", m.steps, want)
	}

	m = &codexMachine{}
	stubCodexSwitch(t, m)
	stale := addCodexProfile(t, s, "three@example.test", "third-refresh", "")
	out, err = s.SwitchCodexApp(context.Background(), stale.ID, live, CodexService{}, CodexConsent{})
	if err != nil || out != (CodexSwitchOutcome{}) || len(m.steps) != 0 {
		t.Fatalf("nothing running: %+v, %v, steps %v", out, err, m.steps)
	}
	if liveCodexRefresh(t, live) != "third-refresh" {
		t.Fatal("the saved sign-in did not reach the live store")
	}
}

// TestSwitchCodexAppRefusedCopyClosesNothing: a copy the issuer refuses is
// refused while the app is still open, and nothing else is touched.
func TestSwitchCodexAppRefusedCopyClosesNothing(t *testing.T) {
	s, live, stale := codexSwitchFixture(t)
	stubCodexIssuer(t, func(quota.Account) error { return quota.ErrSignInExpired })
	m := &codexMachine{appOpen: true}
	stubCodexSwitch(t, m)

	out, err := s.SwitchCodexApp(context.Background(), stale.ID, live, appRunning, agreed)
	if !errors.Is(err, errSignInExpired) || out != (CodexSwitchOutcome{}) || len(m.steps) != 0 {
		t.Fatalf("refused copy: %+v, %v, steps %v", out, err, m.steps)
	}
	if liveCodexRefresh(t, live) != "live-refresh" {
		t.Fatal("a refused switch changed the live sign-in")
	}
}

// TestSwitchCodexAppReportsWhatStartedSinceTheConfirmation: the confirmation
// named what was running when it opened. Something that started after it is
// neither closed nor restarted, and nothing is written under it.
func TestSwitchCodexAppReportsWhatStartedSinceTheConfirmation(t *testing.T) {
	s, live, _ := codexSwitchFixture(t)
	target := freshCodexTarget(t, s)
	m := &codexMachine{appOpen: true}
	stubCodexSwitch(t, m)
	for _, consent := range []CodexConsent{{Service: true}, {App: true}, {}} {
		out, err := s.SwitchCodexApp(context.Background(), target.ID, live, appRunning, consent)
		if !errors.Is(err, errCodexStarted) || out != (CodexSwitchOutcome{}) || len(m.steps) != 0 {
			t.Fatalf("consent %+v: %+v, %v, steps %v", consent, out, err, m.steps)
		}
	}
	if liveCodexRefresh(t, live) != "live-refresh" {
		t.Fatal("the live sign-in was written without consent")
	}
	if code := DiagnosticErrorCode(errCodexStarted); code != "codex_started_after_confirm" {
		t.Fatalf("diagnostic code: %q", code)
	}
}

// TestSwitchCodexAppWhenTheAppWillNotExit: an app that outlives the request
// and the kill leaves the sign-in as it was, and is not restarted.
func TestSwitchCodexAppWhenTheAppWillNotExit(t *testing.T) {
	s, live, _ := codexSwitchFixture(t)
	target := freshCodexTarget(t, s)
	m := &codexMachine{closeErr: appproc.ErrStillRunning}
	stubCodexSwitch(t, m)
	out, err := s.SwitchCodexApp(context.Background(), target.ID, live, appRunning, agreed)
	if !errors.Is(err, ErrClientStillRunning) || !strings.HasPrefix(err.Error(), "Codex ") || out != (CodexSwitchOutcome{}) {
		t.Fatalf("an app that will not exit: %+v, %v", out, err)
	}
	if liveCodexRefresh(t, live) != "live-refresh" || len(m.steps) != 1 {
		t.Fatalf("steps = %v: nothing else may happen", m.steps)
	}

	m = &codexMachine{closeErr: appproc.ErrExitUnconfirmed}
	stubCodexSwitch(t, m)
	_, err = s.SwitchCodexApp(context.Background(), target.ID, live, appRunning, agreed)
	if !errors.Is(err, ErrClientExitUnconfirmed) {
		t.Fatalf("an exit nobody could confirm: %v", err)
	}
	if liveCodexRefresh(t, live) != "live-refresh" || len(m.steps) != 1 {
		t.Fatalf("steps = %v: nothing else may happen", m.steps)
	}
}

// TestSwitchCodexAppReopensAfterAFailedWrite: the app was closed for the
// switch, so it is started again when the write fails; the daemon, whose
// sign-in did not change, is not restarted.
func TestSwitchCodexAppReopensAfterAFailedWrite(t *testing.T) {
	s, live, _ := codexSwitchFixture(t)
	target := freshCodexTarget(t, s)
	m := &codexMachine{appOpen: true}
	stubCodexSwitch(t, m)
	// The live store stops being readable once the app is closed.
	path := filepath.Join(os.Getenv("HOME"), ".codex", "auth.json")
	oldClose := clientClose
	clientClose = func(ctx context.Context, spec appproc.Spec, procs appproc.Process) error {
		if err := oldClose(ctx, spec, procs); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		return os.Mkdir(path, 0700)
	}

	out, err := s.SwitchCodexApp(context.Background(), target.ID, live, appRunning, agreed)
	if err == nil || !strings.Contains(err.Error(), "read the current sign-in") {
		t.Fatalf("a write under an unreadable store: %v", err)
	}
	if out != (CodexSwitchOutcome{AppClosed: true, AppReopened: true}) {
		t.Fatalf("outcome = %+v, want the app back and no restart", out)
	}
	if want := []string{"close:live-refresh", "launch:OpenAI.Codex_2p2nqsd0c76g0!App", "listing"}; !reflect.DeepEqual(m.steps, want) {
		t.Fatalf("steps = %v, want %v", m.steps, want)
	}
}

// TestSwitchCodexAppAfterTheSwitchStands: a daemon that will not restart and
// an app that will not come back are reported as such, and neither turns the
// switch into a failure: the account did change.
func TestSwitchCodexAppAfterTheSwitchStands(t *testing.T) {
	s, live, _ := codexSwitchFixture(t)
	target := freshCodexTarget(t, s)
	m := &codexMachine{restartErr: errCodexServiceRestart}
	stubCodexSwitch(t, m)
	out, err := s.SwitchCodexApp(context.Background(), target.ID, live, CodexService{Running: true, Exec: daemonTool}, CodexConsent{Service: true})
	if err != nil || out != (CodexSwitchOutcome{}) || liveCodexRefresh(t, live) != "fresh-refresh" {
		t.Fatalf("a failed restart: %+v, %v", out, err)
	}

	oldWait, oldPoll := codexReopenWait, codexReopenPoll
	codexReopenWait, codexReopenPoll = 30*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { codexReopenWait, codexReopenPoll = oldWait, oldPoll })
	m = &codexMachine{}
	stubCodexSwitch(t, m)
	out, err = s.SwitchCodexApp(context.Background(), target.ID, live, CodexService{App: appReady}, CodexConsent{App: true})
	if err != nil || out != (CodexSwitchOutcome{AppClosed: true}) {
		t.Fatalf("an app that did not come back: %+v, %v", out, err)
	}
	// The close, the launch, then listings until the wait runs out.
	if !strings.HasPrefix(m.steps[0], "close:") || m.steps[1] != "launch:OpenAI.Codex_2p2nqsd0c76g0!App" || len(m.steps) < 4 {
		t.Fatalf("steps = %v", m.steps)
	}
	for _, step := range m.steps[2:] {
		if step != "listing" {
			t.Fatalf("the wait did more than list: %v", m.steps)
		}
	}
}

// fakeCodexTool makes the test binary stand in for Codex's tool: started by
// name, it writes down the CODEX_HOME it was given and exits with the code
// named. A batch file would not do: one batch file that runs another never
// comes back to the line after it.
func fakeCodexTool(t *testing.T, exit int) (exe, seen string) {
	t.Helper()
	seen = filepath.Join(t.TempDir(), "home.txt")
	t.Setenv("AUM_TEST_TOOL_HOME", seen)
	t.Setenv("AUM_TEST_TOOL_EXIT", strconv.Itoa(exit))
	return os.Args[0], seen
}

// TestCodexRestartScriptRunsTheToolForTheShell: the shell cannot hand an exit
// status back, so the script reports it in a file. It runs the tool with the
// CODEX_HOME of the sign-in just written, whatever the shell's own
// environment says, and paths keep the characters a batch file reads another
// way.
func TestCodexRestartScriptRunsTheToolForTheShell(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("a batch file")
	}
	// A space and a per-cent sign in both directories.
	dir := filepath.Join(t.TempDir(), "with space", "100%done")
	home := filepath.Join(dir, "code x%y")
	t.Setenv("CODEX_HOME", "somewhere else")
	for _, exit := range []int{0, 7} {
		tool, seen := fakeCodexTool(t, exit)
		script, exitFile, err := codexRestartScript(dir, tool, home)
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("cmd", "/c", script).CombinedOutput(); err != nil {
			t.Fatalf("the script failed: %v %s", err, out)
		}
		if code, err := os.ReadFile(exitFile); err != nil || strings.TrimSpace(string(code)) != strconv.Itoa(exit) {
			t.Fatalf("exit %d reported as %q (%v)", exit, code, err)
		}
		if got, err := os.ReadFile(seen); err != nil || string(got) != home {
			t.Fatalf("the tool was started with CODEX_HOME %q (%v), want %q", got, err, home)
		}
	}
	// A code left by an earlier run is not the next run's answer.
	if _, exitFile, err := codexRestartScript(dir, filepath.Join(dir, "missing tool.exe"), home); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(exitFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the earlier exit code survived the rewrite: %v", err)
	}
}

// TestRestartCodexFromShellReadsTheScriptsAnswer: only a zero from the
// script's tool is a restart. A failing tool, or a shell that never ran the
// script, is the restart failure the message names.
func TestRestartCodexFromShellReadsTheScriptsAnswer(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("a batch file")
	}
	oldOpen, oldWait, oldPoll := shellOpen, codexShellWait, codexShellPoll
	t.Cleanup(func() { shellOpen, codexShellWait, codexShellPoll = oldOpen, oldWait, oldPoll })
	codexShellWait, codexShellPoll = 10*time.Second, 20*time.Millisecond
	// The shell's answer, as running the script gives it.
	shellOpen = func(path string) {
		if out, err := exec.Command("cmd", "/c", path).CombinedOutput(); err != nil {
			t.Errorf("the script failed: %v %s", err, out)
		}
	}
	for _, tc := range []struct {
		exit int
		ok   bool
	}{{0, true}, {1, false}} {
		tool, _ := fakeCodexTool(t, tc.exit)
		if err := restartCodexFromShell(context.Background(), t.TempDir(), tool, "home"); (err == nil) != tc.ok {
			t.Fatalf("a tool that exits %d: %v", tc.exit, err)
		}
	}

	// A shell that does not answer in time is a failure, not a restart.
	codexShellWait = 60 * time.Millisecond
	shellOpen = func(string) {}
	tool, _ := fakeCodexTool(t, 0)
	if err := restartCodexFromShell(context.Background(), t.TempDir(), tool, "home"); !errors.Is(err, errCodexServiceRestart) {
		t.Fatalf("a silent shell: %v", err)
	}
}
