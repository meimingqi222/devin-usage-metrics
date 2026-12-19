package appproc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

type killCall struct {
	pid   int
	force bool
}

// fakeMachine stands in for the process table: alive is what both listings
// answer unless the machine is blind, and every kill records itself before
// onKill decides what exits.
type fakeMachine struct {
	alive  []processInfo
	kills  []killCall
	onKill func(pid int, force bool)
	blind  bool
}

func stubMachine(t *testing.T) *fakeMachine {
	t.Helper()
	m := &fakeMachine{}
	oldList, oldAlive, oldKill := list, alive, kill
	list = func(context.Context) []processInfo { return append([]processInfo(nil), m.alive...) }
	alive = func(context.Context) (map[int]string, error) {
		if m.blind {
			return nil, errors.New("no process list")
		}
		names := map[int]string{}
		for _, p := range m.alive {
			names[p.pid] = p.name
		}
		return names, nil
	}
	kill = func(pid int, force bool) {
		m.kills = append(m.kills, killCall{pid, force})
		if m.onKill != nil {
			m.onKill(pid, force)
		}
	}
	t.Cleanup(func() { list, alive, kill = oldList, oldAlive, oldKill })
	return m
}

func (m *fakeMachine) remove(pid int) {
	kept := m.alive[:0]
	for _, p := range m.alive {
		if p.pid != pid {
			kept = append(kept, p)
		}
	}
	m.alive = kept
}

// handOver models the system giving an exited process's number to another
// program.
func (m *fakeMachine) handOver(pid int, name string) {
	m.remove(pid)
	m.alive = append(m.alive, processInfo{pid: pid, name: name})
}

func show(kills []killCall) []string {
	out := make([]string, 0, len(kills))
	for _, k := range kills {
		verb := "ask"
		if k.force {
			verb = "kill"
		}
		out = append(out, strconv.Itoa(k.pid)+" "+verb)
	}
	return out
}

// speedUpClose shrinks the grace periods so escalation can be exercised.
func speedUpClose(t *testing.T) {
	t.Helper()
	old := closeTiming
	closeTiming.grace, closeTiming.forced, closeTiming.poll = 20*time.Millisecond, 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() { closeTiming = old })
}

func exeCommand(exe string, args ...string) string {
	return `"` + exe + `" ` + strings.Join(args, " ")
}

// A client runs as one main process plus helpers, and the same executable
// serves every window set opened with its own --user-data-dir. Only the main
// processes of the default instance own the shared store.
func TestFindSelectsDefaultInstanceMainProcesses(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, ".workbuddy")
	exe := filepath.Join(home, "apps", "WorkBuddy.exe")
	procs := []processInfo{
		{pid: 11, name: "WorkBuddy.exe", path: exe, command: exeCommand(exe, "--new-window")},
		{pid: 12, name: "WorkBuddy.exe", path: exe, command: exeCommand(exe, "--type=renderer")},
		{pid: 13, name: "WorkBuddy.exe", path: exe, command: exeCommand(exe, "--user-data-dir="+filepath.Join(home, "other-instance"))},
		{pid: 14, name: "WorkBuddy.exe", path: exe, command: exeCommand(exe, "--user-data-dir="+filepath.Join(root, "app"))},
		{pid: 15, name: "WorkBuddyHelper.exe", path: filepath.Join(home, "apps", "WorkBuddyHelper.exe"), command: `"helper"`},
		{pid: 16, name: "WorkBuddy.exe", path: exe, command: exeCommand(exe, `--user-data-dir="`+root+`" --new-window`)},
	}
	m := stubMachine(t)
	m.alive = procs
	want := Process{Running: true, PIDs: []int{11, 14, 16}, Exec: exe}
	if runtime.GOOS == "windows" {
		// Directory names compare case-insensitively and separators do not
		// matter, whichever way a launcher spelled the default directory.
		other := strings.ToUpper(filepath.ToSlash(root)) + "/app"
		m.alive = append(m.alive, processInfo{pid: 17, name: "workbuddy.exe", path: exe, command: exeCommand(exe, "--user-data-dir="+other)})
		want.PIDs = append(want.PIDs, 17)
	}
	if got := Find(context.Background(), Spec{Exes: []string{"workbuddy"}, DataDirs: []string{root, filepath.Join(root, "app")}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("Find = %+v, want %+v", got, want)
	}

	// Without a data-dir list every main process counts, as for an app with
	// no separate instances to protect.
	unscoped := Find(context.Background(), Spec{Exes: []string{"workbuddy"}})
	if !unscoped.Running || len(unscoped.PIDs) != len(want.PIDs)+1 {
		t.Fatalf("unscoped Find = %+v", unscoped)
	}
}

// A name with a space is one name, and the base of a path is compared whole
// and without its extension.
func TestNamesExeComparesWholeNames(t *testing.T) {
	spec := Spec{Exes: []string{"trae cn", "trae"}}
	cases := map[string]bool{
		"Trae CN.exe": true,
		filepath.Join("C:", "Apps", "Trae CN", "trae cn.exe"): true,
		"trae": true,
		"/Applications/Trae.app/Contents/MacOS/Trae": true,
		"Trae CN Helper.exe":                         false,
		"TraeCN.exe":                                 false,
		"":                                           false,
	}
	for name, want := range cases {
		if got := spec.namesExe(name); got != want {
			t.Errorf("namesExe(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestUserDataDirReadsItsArgument(t *testing.T) {
	cases := map[string]string{
		`"C:\Apps\App\App.exe" --user-data-dir="C:\a b\app" --type=renderer`: `C:\a b\app`,
		`App.exe --user-data-dir=C:\plain`:                                   `C:\plain`,
		`App.exe --user-data-dir "/opt/user-data/app" --flag`:                `/opt/user-data/app`,
		`App.exe --user-data-dir="C:\unclosed`:                               `C:\unclosed`,
		`App.exe --user-data-dir`:                                            ``,
		`App.exe`:                                                            ``,
		`App.exe --x-user-data-dir=C:\other`:                                 ``,
		`App.exe --user-data-dir-extra=C:\other`:                             ``,
		`App.exe --flag --user-data-dir="C:\last\app"`:                       `C:\last\app`,
	}
	for command, want := range cases {
		if got := userDataDir(command); got != want {
			t.Errorf("userDataDir(%q) = %q, want %q", command, got, want)
		}
	}
}

// The client is asked to exit and only a straggler is killed, told by its
// image name beside its number: the system reuses a number once its process
// is gone. Whatever outlives the kill is reported as still running, and a
// machine that stops answering as unconfirmed — never as closed.
func TestCloseEscalatesOnlyForStragglers(t *testing.T) {
	speedUpClose(t)
	spec := Spec{Exes: []string{"workbuddy"}}
	proc := Process{Running: true, PIDs: []int{11, 12}}
	running := func() []processInfo {
		return []processInfo{{pid: 11, name: "WorkBuddy.exe"}, {pid: 12, name: "WorkBuddy.exe"}}
	}

	t.Run("exits when asked", func(t *testing.T) {
		m := stubMachine(t)
		m.alive = running()
		m.onKill = func(pid int, force bool) {
			if !force {
				m.remove(pid)
			}
		}
		if err := Close(context.Background(), spec, proc); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if got := show(m.kills); !reflect.DeepEqual(got, []string{"11 ask", "12 ask"}) {
			t.Fatalf("kills = %v", got)
		}
	})
	t.Run("straggler is killed", func(t *testing.T) {
		m := stubMachine(t)
		m.alive = running()
		m.onKill = func(pid int, force bool) {
			if pid == 11 || force {
				m.remove(pid)
			}
		}
		if err := Close(context.Background(), spec, proc); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if got := show(m.kills); !reflect.DeepEqual(got, []string{"11 ask", "12 ask", "12 kill"}) {
			t.Fatalf("kills = %v", got)
		}
	})
	t.Run("a reused number is not killed", func(t *testing.T) {
		m := stubMachine(t)
		m.alive = running()
		m.onKill = func(pid int, force bool) {
			if !force && pid == 11 {
				m.handOver(11, "notepad.exe")
			}
		}
		if err := Close(context.Background(), spec, proc); !errors.Is(err, ErrStillRunning) {
			t.Fatalf("Close = %v, want ErrStillRunning", err)
		}
		if got := show(m.kills); !reflect.DeepEqual(got, []string{"11 ask", "12 ask", "12 kill"}) {
			t.Fatalf("kills = %v", got)
		}
	})
	t.Run("outlives the kill", func(t *testing.T) {
		m := stubMachine(t)
		m.alive = []processInfo{{pid: 11, name: "WorkBuddy.exe"}}
		if err := Close(context.Background(), spec, Process{Running: true, PIDs: []int{11}}); !errors.Is(err, ErrStillRunning) {
			t.Fatalf("Close = %v, want ErrStillRunning", err)
		}
		if got := show(m.kills); !reflect.DeepEqual(got, []string{"11 ask", "11 kill"}) {
			t.Fatalf("kills = %v", got)
		}
	})
	t.Run("machine stops answering", func(t *testing.T) {
		m := stubMachine(t)
		m.alive = running()
		m.blind = true
		if err := Close(context.Background(), spec, proc); !errors.Is(err, ErrExitUnconfirmed) {
			t.Fatalf("Close = %v, want ErrExitUnconfirmed", err)
		}
		if got := show(m.kills); !reflect.DeepEqual(got, []string{"11 ask", "12 ask"}) {
			t.Fatalf("kills = %v: nothing may be killed on a guess", got)
		}
	})
	t.Run("not running", func(t *testing.T) {
		m := stubMachine(t)
		m.alive = running()
		if err := Close(context.Background(), spec, Process{}); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if len(m.kills) != 0 {
			t.Fatalf("a closed client was signalled: %v", m.kills)
		}
	})
	t.Run("caller gives up", func(t *testing.T) {
		m := stubMachine(t)
		m.alive = []processInfo{{pid: 11, name: "WorkBuddy.exe"}}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := Close(ctx, spec, Process{Running: true, PIDs: []int{11}}); !errors.Is(err, context.Canceled) {
			t.Fatalf("Close = %v, want the cancellation", err)
		}
	})
}

// The liveness listing is the `tasklist` report: image name, then number.
func TestParseTasklistReadsImageNamesAndNumbers(t *testing.T) {
	report := "\"WorkBuddy.exe\",\"4242\",\"Console\",\"1\",\"312,456 K\"\r\n" +
		"\"Trae CN.exe\",\"4244\",\"Console\",\"1\",\"90,000 K\"\r\n" +
		"\"svchost.exe\",\"no number\",\"Services\",\"0\",\"5,000 K\"\r\n" +
		"\"cut off\"\r\n"
	want := map[int]string{4242: "WorkBuddy.exe", 4244: "Trae CN.exe"}
	if got := parseTasklist([]byte(report)); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseTasklist = %v, want %v", got, want)
	}
}

// A client that is not running has nothing to relaunch unless it is
// installed, and nothing at all to signal.
func TestFindFallsBackToTheInstalledExecutable(t *testing.T) {
	stubMachine(t)
	install := filepath.Join(t.TempDir(), "WorkBuddy.exe")
	if err := os.WriteFile(install, nil, 0600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "Elsewhere", "WorkBuddy.exe")
	got := Find(context.Background(), Spec{Exes: []string{"workbuddy"}, Installs: []string{missing, install}})
	if got.Running || got.Exec != install {
		t.Fatalf("Find = %+v, want the installed executable", got)
	}
	if err := Launch(context.Background(), Process{}); err != nil {
		t.Fatalf("Launch without an executable = %v", err)
	}
}

// One executable can be a desktop app and a background service. A spec names
// the service by its command line, and several specs share one listing: on
// Windows that listing is a PowerShell call, the expensive part of a lookup.
// What each match is told apart by, where the command line cannot, is where
// its executable lives, so a listing reports every main process's path.
func TestFindFiltersByCommandLineFromOneListing(t *testing.T) {
	home := t.TempDir()
	cli := filepath.Join(home, "bin", "codex.exe")
	app := filepath.Join(home, "app", "ChatGPT.exe")
	procs := []processInfo{
		{pid: 21, name: "codex.exe", path: cli, command: exeCommand(cli, "app-server", "--listen", "unix://", "--managed-daemon")},
		{pid: 22, name: "codex.exe", path: cli, command: exeCommand(cli, "app-server", "daemon", "pid-update-loop")},
		{pid: 23, name: "codex.exe", path: cli, command: exeCommand(cli, "--type=renderer")},
		{pid: 24, name: "codex.exe", command: exeCommand(cli, "resume", "--last")},
		{pid: 25, name: "ChatGPT.exe", path: app, command: exeCommand(app)},
		{pid: 26, name: "codex-windows-sandbox-service.exe", command: `sandbox`},
	}
	m := stubMachine(t)
	m.alive = procs
	listings := 0
	oldList := list
	list = func(context.Context) []processInfo {
		listings++
		return append([]processInfo(nil), m.alive...)
	}
	t.Cleanup(func() { list = oldList })

	daemon := Spec{Name: "Codex", Exes: []string{"codex", "chatgpt"}, Command: []string{"app-server", "--managed-daemon"}}
	updater := Spec{Name: "Codex", Exes: []string{"codex"}, Command: []string{"app-server daemon"}}
	any := Spec{Name: "Codex", Exes: []string{"codex", "chatgpt"}}
	got := FindAll(context.Background(), any, daemon, updater)
	want := []Found{
		{Process{Running: true, PIDs: []int{21, 22, 24, 25}, Exec: cli}, map[int]string{21: cli, 22: cli, 24: "", 25: app}},
		{Process{Running: true, PIDs: []int{21}, Exec: cli}, map[int]string{21: cli}},
		{Process{Running: true, PIDs: []int{22}, Exec: cli}, map[int]string{22: cli}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindAll = %+v, want %+v", got, want)
	}
	// Find reports what the first spec found, as it always did.
	if find := Find(context.Background(), any); !reflect.DeepEqual(find, want[0].Process) {
		t.Fatalf("Find = %+v, want %+v", find, want[0].Process)
	}
	if listings != 2 {
		t.Fatalf("process listings: %d, want one per call", listings)
	}
	// A helper never counts, command line or not; a fragment that is missing
	// leaves the process out.
	if (any).isMain(procs[2]) {
		t.Fatal("a helper process counted as a main process")
	}
	if (updater).isMain(procs[0]) || !(updater).isMain(procs[1]) {
		t.Fatal("the updater's two words must stand together")
	}
}
