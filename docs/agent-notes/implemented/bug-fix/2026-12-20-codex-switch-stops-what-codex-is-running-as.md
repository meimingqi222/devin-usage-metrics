# Agent Note: A Codex switch stops what Codex is running as before it writes

Status: implemented

## Problem

Switching a Codex account reported success and changed only this app's display. On the machine this was verified on both saved copies were healthy, so renewing the copy (`2026-12-20-codex-switch-renews-the-saved-copy-or-refuses-it.md`) was not what the switch lacked.

Every Codex process reads `auth.json` once, when it starts, and writes back what it refreshes. Two of them outlive a switch:

- the managed app-server daemon (`codex app-server --managed-daemon`, with its updater), which serves the CLI and editor clients;
- the desktop app, the MSIX package `OpenAI.Codex`, whose window process runs an app-server of its own from inside the package.

A switch written under them reached no client, and a refresh of their own could overwrite it.

## Decision

- One process listing (`appproc.FindAll`) names the daemon by its command line, its updater, the desktop app by its executables being inside the Codex package, and every other `codex` process as a client. Another app that goes by the window's executable name (`ChatGPT.exe`) is none of them.
- The switch stops before writing and asks whenever the app or the daemon is up. The confirmation names exactly what is running: the app is closed and reopened, the daemon is restarted and interrupts open Codex sessions.
- A confirmed switch lists the processes again. The confirmation can stay open for minutes, and a process number from before it may belong to another program by then. The switch acts on what runs now with the consent it was given; something that started since is refused with nothing written.
- `Store.SwitchCodexApp` runs the transaction: renew or refuse the copy while the app is still open, close the app, write, restart the daemon, start the app again and wait for it. An app that was closed for the switch is started again whether or not the write took.
- The app is closed as `appproc.Close` closes any client, and only its window process and the `codex.exe` servers in its package are listed, which is the set cockpit-tools closes. The app only hides its window on a request to exit, so the close runs through the grace period.
- The app is started by its `shell:AppsFolder` entry, which comes from the package's `AppxManifest.xml`: the family from the package directory, and the application whose executable is the window's and that takes no parameters (`Skydive` opens one window of the app). Without an entry the executable is started directly, which runs it without its package identity.
- The daemon is restarted by its own tool, `codex app-server daemon restart`, naming `CODEX_HOME`. On Windows the tool refuses to start a background process from inside a job object that would end it once its launcher exits, and leaves the running daemon alone. This app can be started from such a launcher, so when the direct attempt fails the shell is asked to run the same command from a batch file (`explorer.exe <script>`): Explorer is outside the app's job. The script reports the tool's exit code in a file and drops its output, which may name the account.
- A daemon that does not restart, or an app that does not come back, is reported beside a successful switch. The account did change.
- Codex never goes through the generic switch confirmation: the question about what it is running as is the only one, and it is asked only when something runs.

## Alternatives considered

Killing the daemon's processes after the write. The official command is what cockpit-tools hands its user for this situation, and a forced kill is the same interruption with none of Codex's own bookkeeping (`daemon.pid`, the updater).

Only showing the restart command, as cockpit-tools does on Windows. The switch would report success while the daemon keeps serving the old account until somebody runs it.

Listing every executable in the package for the close. A spec matches by executable name, and the package holds more than can be named. Measured on the reporting machine: ending the window's process and the package's `codex.exe` servers ends `node_repl.exe` and the computer-use helper with them.

## Consequences

A Codex switch with the app or the daemon up takes a confirmation, and about 18 seconds on the reporting machine, 12 of them the app's grace period.

The daemon restart interrupts open Codex CLI and editor sessions. They are counted, and the result tells the user to restart them.

Two small files stay under the user's temp directory: the restart script and its exit code. Neither holds a credential.

The desktop app is recognized by its package family name and its window's executable name. A package that changes either is no longer closed, and the switch then reaches the daemon only.

Closing the app ends it after the grace period, so work that was not saved in it is lost. The confirmation says to save first.

## Verification

- `internal/accounts/codex_service_test.go::TestFindCodexServiceSeparatesDaemonAppAndClients`
- `internal/accounts/codex_service_test.go::TestCodexShellEntry`
- `internal/accounts/codex_service_test.go::TestRestartCodexDaemonAsksCodexsOwnTool`
- `internal/accounts/codex_service_test.go::TestCodexRestartScriptRunsTheToolForTheShell`
- `internal/accounts/codex_service_test.go::TestRestartCodexFromShellReadsTheScriptsAnswer`
- `internal/accounts/codex_service_test.go::TestSwitchCodexAppClosesWritesRestartsAndReopens`
- `internal/accounts/codex_service_test.go::TestSwitchCodexAppReportsWhatStartedSinceTheConfirmation`
- `internal/accounts/codex_service_test.go::TestSwitchCodexAppWhenTheAppWillNotExit`
- `internal/accounts/codex_service_test.go::TestSwitchCodexAppReopensAfterAFailedWrite`
- `internal/accounts/codex_service_test.go::TestSwitchCodexAppAfterTheSwitchStands`
- `internal/appproc/appproc_test.go::TestFindFiltersByCommandLineFromOneListing`
- `internal/desktop/codex_switch_test.go::TestCodexSwitchAsksBeforeStoppingTheAppOrTheService`
- `internal/desktop/codex_switch_test.go::TestCodexConfirmedSwitchSeesWhatRunsNow`
- `internal/desktop/codex_switch_test.go::TestCodexSwitchMessageNamesWhatDidNotWork`
- `internal/desktop/codex_switch_test.go::TestCodexFailedSwitchReopensTheApp`
- `internal/desktop/codex_switch_test.go::TestCodexSwitchWithoutAServiceAsksNothing`

Proved: with the close taken out of `switchCodexApp`, `TestSwitchCodexAppClosesWritesRestartsAndReopens` fails with `outcome = {AppClosed:false AppReopened:false ServiceRestarted:true}`, and `TestSwitchCodexAppWhenTheAppWillNotExit` with `an app that will not exit: {AppClosed:false AppReopened:false ServiceRestarted:true}, <nil>`: the sign-in is written under the running app and success reported, which is the original report.

Also observed on the reporting machine (codex-cli 0.179.0), with the app opened from its Start menu entry: a switch closed it, wrote the sign-in, restarted the daemon (its process ID changed) and reopened it in 18 seconds. The reopened app still held the new sign-in 12 seconds later, and a switch back restored the first account. From an agent's shell, which Windows keeps in a job, the tool answered the launcher error named above and the daemon kept its process ID; the same command run through the shell restarted it, and from Explorer's own context it succeeds directly.
