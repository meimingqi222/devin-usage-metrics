// Package appproc finds, closes and relaunches a desktop app whose sign-in is
// replaced on disk. Such a client reads its login when it starts and writes
// it back while it runs, so it must not be running when its store is switched.
package appproc

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Spec names one desktop app.
type Spec struct {
	// Name is the app as a person reads it, for messages.
	Name string
	// Exes are the main executable names in lower case, without ".exe".
	Exes []string
	// DataDirs are the user-data directories of the default instance. A
	// process started with another --user-data-dir is a separate window set
	// with stores of its own and is left alone. Empty disables the check.
	DataDirs []string
	// Installs are probed for the executable when the app is not running.
	Installs []string
	// Command holds fragments every main process's command line must
	// contain. One executable can serve as a desktop app and as a background
	// service, and only the service's processes matter for some callers.
	// Empty matches any.
	Command []string
}

// Process is what Find saw: whether the app runs, its main process IDs, and
// the executable to relaunch.
type Process struct {
	Running bool
	PIDs    []int
	Exec    string
}

// ErrStillRunning is what Close returns when the app outlives both the
// request to exit and the forced kill that follows it.
var ErrStillRunning = errors.New("is still running; close it and try the switch again")

// ErrExitUnconfirmed is what Close returns when the machine would not say
// whether the app exited. Nothing is killed on a guess, and the caller must
// not write under a client that may still be running.
var ErrExitUnconfirmed = errors.New("may still be running: its exit could not be confirmed; close it and try the switch again")

// errNotGone marks a wait that reached its deadline.
var errNotGone = errors.New("the process did not exit")

// processInfo is the small slice of process state the switch flow needs.
// path is empty where the platform only reports the command line.
type processInfo struct {
	pid     int
	name    string
	path    string
	command string
}

// Machine access, replaced by tests: the full listing, the liveness listing
// without command lines, and ending one process.
var (
	list  = listProcesses
	alive = listAlive
	kill  = terminate
)

// closeTiming is how long the app gets to exit on its own before it is
// killed, and how long the kill gets to take effect.
var closeTiming = struct {
	grace, forced, poll time.Duration
}{8 * time.Second, 4 * time.Second, 250 * time.Millisecond}

// Find locates the running main processes of the app's default instance and
// the executable to relaunch. Helpers (--type= renderer/gpu processes) share
// the executable, so a main process is one whose command line has no --type.
func Find(ctx context.Context, spec Spec) Process {
	return FindAll(ctx, spec)[0].Process
}

// Found is what one spec matched in a listing: the Process Find reports, and
// each main process's executable by its ID. A caller that has to tell two
// processes with the same name apart reads the paths; one is empty where the
// machine hid it.
type Found struct {
	Process
	Paths map[int]string
}

// FindAll answers Find for each spec from one listing of the machine's
// processes: that listing is the expensive part of the lookup.
func FindAll(ctx context.Context, specs ...Spec) []Found {
	procs := list(ctx)
	out := make([]Found, len(specs))
	for i, spec := range specs {
		out[i] = spec.findIn(procs)
	}
	return out
}

func (s Spec) findIn(procs []processInfo) Found {
	var out Found
	for _, p := range procs {
		if !s.isMain(p) {
			continue
		}
		out.Running = true
		out.PIDs = append(out.PIDs, p.pid)
		if out.Exec == "" && p.path != "" {
			out.Exec = p.path
		}
		if out.Paths == nil {
			out.Paths = map[int]string{}
		}
		out.Paths[p.pid] = p.path
	}
	if out.Exec == "" {
		for _, install := range s.Installs {
			if _, err := os.Stat(install); err == nil {
				out.Exec = install
				break
			}
		}
	}
	return out
}

func (s Spec) isMain(p processInfo) bool {
	if !s.namesExe(p.name) && !s.namesExe(p.path) {
		return false
	}
	if strings.Contains(p.command, "--type=") {
		return false
	}
	for _, fragment := range s.Command {
		if !strings.Contains(p.command, fragment) {
			return false
		}
	}
	return s.isDefaultInstance(p.command)
}

func (s Spec) namesExe(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(name)), ".exe")
	for _, exe := range s.Exes {
		if base == exe {
			return true
		}
	}
	return false
}

// isDefaultInstance reports whether a command line belongs to the instance
// whose stores this app switches. No --user-data-dir is the default; an
// explicit one counts only when it names a default directory, as a launcher
// that always passes it does.
func (s Spec) isDefaultInstance(command string) bool {
	if len(s.DataDirs) == 0 {
		return true
	}
	dir := userDataDir(command)
	if dir == "" {
		return true
	}
	for _, data := range s.DataDirs {
		if samePath(dir, data) {
			return true
		}
	}
	return false
}

func samePath(a, b string) bool {
	norm := func(p string) string {
		p = filepath.Clean(filepath.FromSlash(p))
		if runtime.GOOS == "windows" {
			p = strings.ToLower(p)
		}
		return p
	}
	return norm(a) == norm(b)
}

// userDataDir reads the value of --user-data-dir from a command line, ""
// when the flag is absent.
func userDataDir(command string) string {
	const flag = "--user-data-dir"
	for at := 0; ; {
		i := strings.Index(command[at:], flag)
		if i < 0 {
			return ""
		}
		i += at
		// The flag must stand on its own, not be the tail of another argument.
		if i > 0 && command[i-1] != ' ' && command[i-1] != '"' && command[i-1] != '\t' {
			at = i + len(flag)
			continue
		}
		rest := command[i+len(flag):]
		switch {
		case strings.HasPrefix(rest, "="):
			return commandArgument(rest[1:])
		case rest == "" || rest[0] == ' ' || rest[0] == '\t':
			return commandArgument(rest)
		default:
			// Another flag that merely starts with this text.
			at = i + len(flag)
		}
	}
}

// commandArgument reads one argument from the rest of a command line: a
// quoted span, or the text up to the next whitespace. A missing closing
// quote runs to the end of the line.
func commandArgument(rest string) string {
	rest = strings.TrimLeft(rest, " \t")
	if strings.HasPrefix(rest, `"`) {
		if end := strings.Index(rest[1:], `"`); end >= 0 {
			return rest[1 : end+1]
		}
		return strings.TrimRight(rest[1:], `"`)
	}
	if end := strings.IndexAny(rest, " \t"); end >= 0 {
		return rest[:end]
	}
	return rest
}

// Close asks every main process to exit, escalating to a forced kill only for
// the processes that are still the app once the grace period passes: a number
// handed to another program by then must not be killed. It returns once
// nothing of the app is left, ErrStillRunning when a process outlives the
// kill too, and ErrExitUnconfirmed when the machine would not say.
func Close(ctx context.Context, spec Spec, proc Process) error {
	if !proc.Running {
		return nil
	}
	for _, pid := range proc.PIDs {
		kill(pid, false)
	}
	left, err := waitGone(ctx, spec, proc.PIDs, closeTiming.grace)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errNotGone) {
		// Cancelled, or an exit nobody could confirm: a number that may have
		// changed hands is not killed.
		return err
	}
	for _, pid := range left {
		kill(pid, true)
	}
	_, err = waitGone(ctx, spec, proc.PIDs, closeTiming.forced)
	if errors.Is(err, errNotGone) {
		return ErrStillRunning
	}
	return err
}

// waitGone polls until none of the processes is the app any more. It returns
// the ones still running with errNotGone when the deadline passes first,
// ErrExitUnconfirmed when the machine stopped answering until then, or the
// caller's cancellation.
func waitGone(ctx context.Context, spec Spec, pids []int, limit time.Duration) ([]int, error) {
	deadline := time.Now().Add(limit)
	for {
		left, err := alivePIDs(ctx, spec, pids)
		if err == nil && len(left) == 0 {
			return nil, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return left, ctxErr
		}
		if !time.Now().Before(deadline) {
			if err != nil {
				// Unknown is not gone: never report a client closed that may
				// still be writing its sign-in.
				return nil, ErrExitUnconfirmed
			}
			return left, errNotGone
		}
		time.Sleep(closeTiming.poll)
	}
}

// alivePIDs returns which of the processes are still the app's own. The image
// name is checked beside the number because an exited process's PID can be
// handed to an unrelated program.
func alivePIDs(ctx context.Context, spec Spec, pids []int) ([]int, error) {
	running, err := alive(ctx)
	if err != nil {
		return nil, err
	}
	var out []int
	for _, pid := range pids {
		if spec.namesExe(running[pid]) {
			out = append(out, pid)
		}
	}
	return out, nil
}

// listAlive names the running processes by PID. The wait loops call it until
// the app is gone, so it is the lighter listing, without command lines: on
// Windows `tasklist` takes two thirds of the time the PowerShell one does.
// Each call is cut off on its own, so a listing that hangs costs one poll,
// not the switch.
func listAlive(ctx context.Context) (map[int]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if runtime.GOOS == "windows" {
		out, err := exec.CommandContext(ctx, "tasklist", "/FO", "CSV", "/NH").Output()
		if err != nil {
			return nil, err
		}
		return parseTasklist(out), nil
	}
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,comm=").Output()
	if err != nil {
		return nil, err
	}
	names := map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if pid, err := strconv.Atoi(fields[0]); err == nil {
			names[pid] = strings.Join(fields[1:], " ")
		}
	}
	return names, nil
}

// parseTasklist reads the image name and PID of each line of
// `tasklist /FO CSV /NH`.
func parseTasklist(out []byte) map[int]string {
	names := map[int]string{}
	reader := csv.NewReader(bytes.NewReader(out))
	reader.LazyQuotes = true
	for {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil || len(record) < 2 || record[0] == "" {
			continue
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(record[1])); err == nil {
			names[pid] = record[0]
		}
	}
}

func terminate(pid int, force bool) {
	if runtime.GOOS == "windows" {
		args := []string{"/PID", strconv.Itoa(pid), "/T"}
		if force {
			args = append(args, "/F")
		}
		_ = exec.Command("taskkill", args...).Run()
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		if force {
			_ = p.Kill()
		} else {
			_ = p.Signal(os.Interrupt)
		}
	}
}

// Launch restarts the app detached. A missing executable is not an error:
// the switch already succeeded and the user can start the app themselves.
func Launch(ctx context.Context, proc Process) error {
	return LaunchArgs(ctx, proc, nil)
}

// LaunchArgs is Launch with extra arguments, for callers that must bind the
// restart to the store they just wrote (an IDE --user-data-dir).
func LaunchArgs(ctx context.Context, proc Process, args []string) error {
	if proc.Exec == "" {
		return nil
	}
	cmd := exec.Command(proc.Exec, args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	detach(cmd)
	return cmd.Start()
}

// LaunchEntry starts a Store app the way the Start menu does, by its
// AppsFolder entry (package family!application id). A packaged app started
// from its executable alone runs without its package identity, which leaves
// parts of it unusable. Explorer reports a failing exit code even when it
// starts the app, so whether the app came up is for the caller to check.
func LaunchEntry(entry string) {
	if entry == "" {
		return
	}
	cmd := exec.Command("explorer.exe", `shell:AppsFolder\`+entry)
	cmd.Stdout = nil
	cmd.Stderr = nil
	detach(cmd)
	_ = cmd.Start()
}

// OpenInShell has the shell open a file as a double-click in Explorer does.
// The shell starts it outside the caller's process tree, which is how to run
// something from a launcher that keeps what it starts inside a Windows job.
// Explorer reports a failing exit code even when it opens the file, so the
// outcome is for the caller to check.
func OpenInShell(path string) {
	if path == "" {
		return
	}
	cmd := exec.Command("explorer.exe", path)
	cmd.Stdout = nil
	cmd.Stderr = nil
	detach(cmd)
	_ = cmd.Start()
}

type windowsProcessJSON struct {
	ProcessID      int    `json:"ProcessId"`
	Name           string `json:"Name"`
	ExecutablePath string `json:"ExecutablePath"`
	CommandLine    string `json:"CommandLine"`
}

func listProcesses(ctx context.Context) []processInfo {
	if runtime.GOOS == "windows" {
		return listWindowsProcesses(ctx)
	}
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,command=").Output()
	if err != nil {
		return nil
	}
	var procs []processInfo
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, errPID := strconv.Atoi(fields[0])
		if _, errPPID := strconv.Atoi(fields[1]); errPID != nil || errPPID != nil {
			continue
		}
		// The command starts with the executable, which is the only name ps gives.
		procs = append(procs, processInfo{pid: pid, name: fields[2], command: strings.Join(fields[2:], " ")})
	}
	return procs
}

func listWindowsProcesses(ctx context.Context) []processInfo {
	const script = `Get-CimInstance Win32_Process | Select-Object ProcessId,Name,ExecutablePath,CommandLine | ConvertTo-Json -Compress`
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		return nil
	}
	var rows []windowsProcessJSON
	if err := json.Unmarshal(out, &rows); err != nil {
		var one windowsProcessJSON
		if json.Unmarshal(out, &one) != nil || one.ProcessID == 0 {
			return nil
		}
		rows = []windowsProcessJSON{one}
	}
	procs := make([]processInfo, 0, len(rows))
	for _, row := range rows {
		procs = append(procs, processInfo{
			pid:     row.ProcessID,
			name:    row.Name,
			path:    row.ExecutablePath,
			command: row.CommandLine,
		})
	}
	return procs
}
