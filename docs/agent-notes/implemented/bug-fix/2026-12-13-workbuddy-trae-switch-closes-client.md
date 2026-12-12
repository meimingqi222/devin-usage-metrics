# Agent Note: WorkBuddy and Trae switch where the client reads, with the client closed

Status: implemented

## Problem

Switching a WorkBuddy or Trae account reported success within milliseconds and changed nothing the client did. Three causes met:

- WorkBuddy 5.13 copies its login out of the shared CodeBuddy auth directory into its own configuration root (`~/.workbuddy/auth/`) and leaves a `.migrated` marker beside the copy. From then on it reads and writes only that file. Discovery and the switch kept using the shared file, so the account shown as in use was a stale one and every switch landed in a file the client no longer loads.
- The switch only wrote the store and read it back. A running client keeps its sign-in in memory and writes it back on exit, so it either overwrote the switch or never loaded it. cockpit-tools closes the client first and starts it again; this repository did neither.
- Signing out in the client made it worse. A logout deletes the login file, and a switch needed a live account to start from, so the UI stopped at "sign in to this agent first" and the saved accounts could not log the client back in. Only the Devin CLI could be given a first login.

## Decision

- `workBuddyAuthPath` resolves the file the installed client loads: the copy under `~/.workbuddy/auth/` (`~/.workbuddy-ai/` for the AI build) when it or its `.migrated` or `.logged-out` marker exists, else the shared file. One function feeds discovery, the read and the write, so they cannot disagree. The markers count on their own: signed out, the copy is gone, and the client still resolves to that file and will not read the shared one again.
- A signed-out client is logged back in from a saved account. `quota.ErrSignedOut` is reported only by a store that holds nothing (no login file, WorkBuddy's logout marker, a Trae storage with no account material in it), `ClientStoreAccount` names that store as `DevinCLIStoreAccount` names the CLI's, and `Store.Switch` writes its first login as it always could for the CLI: nothing to capture, nothing to compare against. Any other read failure is refused, because a store that cannot be read may still hold a login.
- `Store.SwitchApp` routes WorkBuddy, WorkBuddy AI, Trae and Trae CN through `switchDesktopApp`: find the client, close it, write and verify, then relaunch it only when it was running.
- `internal/appproc` is the process helper every client switch shares; the Devin IDE delegates to it with its messages unchanged. Only main processes (no `--type=`) of the default instance are touched, because a process with another `--user-data-dir` is a separate window set with stores of its own.
- The forced kill after the grace period targets only the processes that are still the app. A process is recognised by its image name beside its number, because the system hands an exited process's number to another program; the number alone would kill that program.
- A machine that stops answering the process listing is neither believed nor ignored: nothing is killed on a guess and nothing is written, and the switch ends with `ErrExitUnconfirmed` instead of `ErrStillRunning`, so the message does not call a client "still running" that may well have closed.
- Nothing is written while the client will not exit: it would write its own sign-in back over the switch.
- The desktop asks before a switch that can close a client. The client hooks refuse under `go test` in every package, not only in their own, so a test elsewhere that reaches them fails instead of closing someone's app.

## Alternatives considered

Relaunching the client after every switch, as cockpit-tools does. Someone who had closed the app would get a window they did not ask for, and the next start loads the new sign-in anyway. This is the rule the Devin IDE switch already follows here.

Writing the shared file as well, to keep both copies equal. After the migration nothing reads it, and a second writer is a second way to be wrong.

## Consequences

A switch now closes a running WorkBuddy or Trae, so the UI confirms first and unsaved work in that client is at the same risk as in a normal quit. A client that ignores the exit request is killed after eight seconds. A Trae token is not refreshed before the switch (cockpit-tools refreshes it); an expired access token beside a live refresh token is left to the client to renew. Exit is detected from the lighter process listing (`tasklist` on Windows, about two thirds of the time the command-line listing takes), each call cut off after five seconds.

A signed-out client is reopened only if it was running, on its login screen; one that was closed stays closed and loads the restored account on its next start. Signing out may also have revoked that account's tokens on the server, in which case a saved copy of the account that was logged out can be rejected again after it is written. This app does not detect that and cannot repair it; signing in once in the client refreshes the copy.

## Verification

- `internal/quota/workbuddy_path_test.go::TestWorkBuddyAuthPathFollowsTheMigratedLoginFile`
- `internal/quota/workbuddy_path_test.go::TestWorkBuddyDiscoveryUsesTheMigratedLoginFile`
- `internal/accounts/desktop_app_test.go::TestDesktopAppSwitchClosesTheClientBeforeWriting`
- `internal/accounts/desktop_app_test.go::TestDesktopAppSwitchLeavesAClosedClientClosed`
- `internal/accounts/desktop_app_test.go::TestDesktopAppSwitchRefusesWhileTheClientStaysRunning`
- `internal/accounts/desktop_app_test.go::TestWorkBuddySwitchLandsInTheMigratedLoginFile`
- `internal/appproc/appproc_test.go::TestFindSelectsDefaultInstanceMainProcesses`
- `internal/appproc/appproc_test.go::TestCloseEscalatesOnlyForStragglers` (`a reused number is not killed`, `machine stops answering`)
- `internal/appproc/appproc_test.go::TestParseTasklistReadsImageNamesAndNumbers`
- `internal/desktop/account_ux_test.go::TestSwitchErrorsReadInChinese`
- `internal/quota/client_store_test.go::TestOnlyAnEmptyStoreSaysSignedOut`
- `internal/quota/client_store_test.go::TestClientStoreAccountNamesTheSignedOutStore`
- `internal/accounts/desktop_app_test.go::TestDesktopAppSwitchLogsASignedOutClientBackIn`
- `internal/accounts/desktop_app_test.go::TestDesktopAppSwitchRefusesAStoreItCannotRead`
- `internal/accounts/desktop_app_test.go::TestFirstLoginIsOnlyForAnEmptyStore`
- `internal/desktop/account_ux_test.go::TestSwitchReachesASignedOutClientsStore`

Proved: with `workBuddyAuthPath` restored to the shared file alone, `TestWorkBuddyAuthPathFollowsTheMigratedLoginFile`, `TestWorkBuddyDiscoveryUsesTheMigratedLoginFile` and `TestWorkBuddySwitchLandsInTheMigratedLoginFile` fail, the last two reporting the abandoned shared file's account as the one in use. With `switchDesktopApp` writing before it closes the client, `TestDesktopAppSwitchClosesTheClientBeforeWriting` fails for both clients with `the store was switched before the client closed`. With the image-name check removed from the liveness poll, `a reused number is not killed` fails with `kills = [11 ask 12 ask 11 kill 12 kill]`; with an unanswered listing read as gone, `machine stops answering` fails with `Close = <nil>`; with `ErrExitUnconfirmed` no longer wrapped with the client's name, the `exit unconfirmed` case of `TestDesktopAppSwitchRefusesWhileTheClientStaysRunning` fails with `the refusal does not name the client`.

With `firstLogin` back to the Devin CLI alone, `TestDesktopAppSwitchLogsASignedOutClientBackIn` fails for both clients with `read the current sign-in: … is signed out`; without the store fallback in `switchSource`, `TestSwitchReachesASignedOutClientsStore` fails with `Sign in to this agent first; no live account was detected.`; with either reader no longer wrapping `ErrSignedOut`, `TestOnlyAnEmptyStoreSaysSignedOut` fails for that client; with the logout marker dropped from `workBuddyAuthPath`, `TestWorkBuddyAuthPathFollowsTheMigratedLoginFile` fails.

Also run, outside the suite: on a copy of two real saved WorkBuddy accounts in a temporary home, each rebuilt an encrypted login from the signed-out state, with the client's own key material, and read back as its own uid and tokens.
