package devinide

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// processInfo is the small slice of process state the switch flow needs.
type processInfo struct {
	pid     int
	ppid    int
	name    string
	path    string
	command string
}

// IDEProcess describes a running or installed Devin/Windsurf desktop.
type IDEProcess struct {
	Running bool
	PIDs    []int
	Exec    string // executable to relaunch after the injection
}

// isIDEName matches the desktop executables without matching helpers of
// other VS Code forks.
func isIDEName(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	base = strings.TrimSuffix(base, ".exe")
	return base == "devin" || base == "windsurf"
}

// Find locates the running IDE processes and the executable to relaunch.
// Helpers (--type= renderer/gpu processes) share the executable path, so
// the main process is the one whose command line has no --type flag.
func Find(ctx context.Context) IDEProcess {
	var out IDEProcess
	for _, p := range listProcesses(ctx) {
		if !isIDEName(p.name) && !isIDEName(p.path) {
			continue
		}
		if strings.Contains(p.command, "--type=") {
			continue
		}
		out.Running = true
		out.PIDs = append(out.PIDs, p.pid)
		if out.Exec == "" && p.path != "" {
			out.Exec = p.path
		}
	}
	if out.Exec == "" {
		out.Exec = installedExecutable()
	}
	return out
}

// installedExecutable probes the usual install locations. Windows installs
// per-user under %LOCALAPPDATA%\Programs.
func installedExecutable() string {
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
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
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
	if !procs.Running {
		return nil
	}
	for _, pid := range procs.PIDs {
		terminate(pid, false)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !anyAlive(ctx, procs.PIDs) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	for _, pid := range procs.PIDs {
		terminate(pid, true)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !anyAlive(ctx, procs.PIDs) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errIDERefusesToClose
}

var errIDERefusesToClose = errString("the Devin IDE is still running; close it and try the switch again")

type errString string

func (e errString) Error() string { return string(e) }

func anyAlive(ctx context.Context, pids []int) bool {
	alive := map[int]bool{}
	for _, p := range listProcesses(ctx) {
		alive[p.pid] = true
	}
	for _, pid := range pids {
		if alive[pid] {
			return true
		}
	}
	return false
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

// Launch restarts the IDE detached. A missing executable is not an error:
// the switch already succeeded and the user can start the IDE themselves.
func Launch(ctx context.Context, procs IDEProcess) error {
	guardRealMachine("devinLaunch")
	if procs.Exec == "" {
		return nil
	}
	cmd := exec.Command(procs.Exec)
	cmd.Stdout = nil
	cmd.Stderr = nil
	detach(cmd)
	return cmd.Start()
}

type windowsProcessJSON struct {
	ProcessID       int    `json:"ProcessId"`
	ParentProcessID int    `json:"ParentProcessId"`
	Name            string `json:"Name"`
	ExecutablePath  string `json:"ExecutablePath"`
	CommandLine     string `json:"CommandLine"`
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
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			continue
		}
		procs = append(procs, processInfo{pid: pid, ppid: ppid, name: fields[2], command: strings.Join(fields[2:], " ")})
	}
	return procs
}

func listWindowsProcesses(ctx context.Context) []processInfo {
	const script = `Get-CimInstance Win32_Process | Select-Object ProcessId,ParentProcessId,Name,ExecutablePath,CommandLine | ConvertTo-Json -Compress`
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
			ppid:    row.ParentProcessID,
			name:    row.Name,
			path:    row.ExecutablePath,
			command: row.CommandLine,
		})
	}
	return procs
}
