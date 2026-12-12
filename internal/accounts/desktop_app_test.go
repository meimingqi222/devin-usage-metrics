package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/appproc"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// A WorkBuddy or Trae client keeps its sign-in in memory and writes it back
// on exit, so a switch closes the client first and writes only once it is
// gone, then reopens what it closed.

// desktopApp describes one client's store for the tests below.
type desktopApp struct {
	provider string
	exe      string
	relPath  func() string // the store, relative to the fixture home
	write    func(t *testing.T, home, uid, token string)
	target   func(uid, token string) map[string]any
}

var desktopApps = []desktopApp{
	{
		provider: "workbuddy", exe: "workbuddy", relPath: workBuddyAuthRelPath,
		write: func(t *testing.T, home, uid, token string) {
			write(t, home, workBuddyAuthRelPath(), `{"accessToken":"`+token+`","refreshToken":"r-`+uid+`","uid":"`+uid+`","nickname":"`+uid+`"}`)
		},
		target: func(uid, token string) map[string]any {
			return map[string]any{"access_token": token, "refresh_token": "r-" + uid, "uid": uid, "nickname": uid, "expires_at": time.Now().Add(time.Hour).UnixMilli()}
		},
	},
	{
		provider: "traecn", exe: "trae cn", relPath: traeCNStorageRelPath,
		write: func(t *testing.T, home, uid, token string) {
			write(t, home, traeCNStorageRelPath(), traeStorageDocToken(uid, token))
		},
		target: func(uid, token string) map[string]any {
			return map[string]any{"access_token": token, "refresh_token": "r-" + uid, "user_id": uid, "nickname": uid}
		},
	},
}

// signOut leaves the client logged out in the fixture home: a logout in
// WorkBuddy deletes the login and leaves a marker, Trae keeps its storage
// with no account in it.
func (app desktopApp) signOut(t *testing.T, home string) {
	t.Helper()
	if app.provider == "workbuddy" {
		write(t, home, workBuddyAuthRelPath()+".logged-out", "logged out")
		return
	}
	write(t, home, traeCNStorageRelPath(), `{}`)
}

// signedOut reads the client's own store through the handle a switch uses.
func (app desktopApp) signedOut(t *testing.T) bool {
	t.Helper()
	store, ok := quota.ClientStoreAccount(app.provider)
	if !ok {
		t.Fatalf("no %s store on this machine", app.provider)
	}
	_, err := store.CredentialDoc()
	return errors.Is(err, quota.ErrSignedOut)
}

func traeCNStorageRelPath() string {
	switch runtime.GOOS {
	case "darwin":
		return "Library/Application Support/Trae CN/User/globalStorage/storage.json"
	case "windows":
		return "appdata/Trae CN/User/globalStorage/storage.json"
	default:
		return ".config/Trae CN/User/globalStorage/storage.json"
	}
}

// traeStorageDocToken is traeStorageDoc with the token and uid as arguments.
func traeStorageDocToken(uid, token string) string {
	auth, _ := json.Marshal(map[string]any{
		"accessToken": token, "refreshToken": "r-" + uid, "userId": uid,
		"account": map[string]any{"username": uid},
	})
	b, _ := json.Marshal(map[string]any{"iCubeAuthInfo://icube.cloudide": string(auth)})
	return string(b)
}

// storeToken is the access token the client's store currently holds.
func storeToken(t *testing.T, provider string) string {
	t.Helper()
	doc, err := live(t, provider).CredentialDoc()
	if err != nil {
		t.Fatal(err)
	}
	return str(doc["access_token"])
}

// clientScript is what the stubbed client does during a switch.
type clientScript struct {
	procs     appproc.Process
	closeErr  error
	launchErr error
	onClose   func()
	onLaunch  func()
}

// stubClient scripts the client for one test and returns the spec it was
// asked about, restoring the package defaults afterwards.
func stubClient(t *testing.T, script clientScript) *appproc.Spec {
	t.Helper()
	var spec appproc.Spec
	oldFind, oldClose, oldLaunch := clientFind, clientClose, clientLaunch
	clientFind = func(_ context.Context, s appproc.Spec) appproc.Process { spec = s; return script.procs }
	clientClose = func(context.Context, appproc.Spec, appproc.Process) error {
		if script.onClose != nil {
			script.onClose()
		}
		return script.closeErr
	}
	clientLaunch = func(context.Context, appproc.Process) error {
		if script.onLaunch != nil {
			script.onLaunch()
		}
		return script.launchErr
	}
	t.Cleanup(func() { clientFind, clientClose, clientLaunch = oldFind, oldClose, oldLaunch })
	return &spec
}

func TestDesktopAppSwitchClosesTheClientBeforeWriting(t *testing.T) {
	for _, app := range desktopApps {
		t.Run(app.provider, func(t *testing.T) {
			h := fixture(t)
			app.write(t, h, "u-live", "t-live")
			store := Open()
			if err := store.SetEnabled(true); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Reconcile(quota.Discover(false)); err != nil {
				t.Fatal(err)
			}
			target, err := store.Add(app.provider, app.target("u-target", "t-target"), "file")
			if err != nil {
				t.Fatal(err)
			}
			var order []string
			running := appproc.Process{Running: true, PIDs: []int{4242}, Exec: "client.exe"}
			spec := stubClient(t, clientScript{procs: running,
				onClose: func() {
					order = append(order, "close")
					if got := storeToken(t, app.provider); got != "t-live" {
						t.Errorf("the store was switched before the client closed: %q", got)
					}
				},
				onLaunch: func() {
					order = append(order, "launch")
					if got := storeToken(t, app.provider); got != "t-target" {
						t.Errorf("the client was reopened before the store was switched: %q", got)
					}
				}})
			if err := store.SwitchApp(context.Background(), app.provider, target.ID, live(t, app.provider)); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(spec.Exes, []string{app.exe}) {
				t.Fatalf("client executable names = %v", spec.Exes)
			}
			if !reflect.DeepEqual(order, []string{"close", "launch"}) {
				t.Fatalf("switch order = %v", order)
			}
			for _, p := range store.List() {
				if p.Provider == app.provider && p.Active != (p.ID == target.ID) {
					t.Fatalf("wrong account in use after the switch: %+v", p)
				}
			}
		})
	}
}

// A client that was not running stays closed: its next start loads the new
// sign-in, and opening an app the user had closed would be a surprise.
func TestDesktopAppSwitchLeavesAClosedClientClosed(t *testing.T) {
	for _, app := range desktopApps {
		t.Run(app.provider, func(t *testing.T) {
			h := fixture(t)
			app.write(t, h, "u-live", "t-live")
			store := Open()
			if err := store.SetEnabled(true); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Reconcile(quota.Discover(false)); err != nil {
				t.Fatal(err)
			}
			target, err := store.Add(app.provider, app.target("u-target", "t-target"), "file")
			if err != nil {
				t.Fatal(err)
			}
			launched := false
			stubClient(t, clientScript{onLaunch: func() { launched = true }})
			if err := store.SwitchApp(context.Background(), app.provider, target.ID, live(t, app.provider)); err != nil {
				t.Fatal(err)
			}
			if launched {
				t.Fatal("a client that was not running was launched")
			}
			if got := storeToken(t, app.provider); got != "t-target" {
				t.Fatalf("store token = %q", got)
			}
		})
	}
}

// Nothing is written under a client that would not exit, or whose exit the
// machine could not confirm: it would write its own sign-in back over the
// switch. The two refusals are separate errors, so the UI can say which one
// it was, and both name the client.
func TestDesktopAppSwitchRefusesWhileTheClientStaysRunning(t *testing.T) {
	cases := []struct {
		name     string
		closeErr error
		want     error
		other    error
	}{
		{"still running", appproc.ErrStillRunning, ErrClientStillRunning, ErrClientExitUnconfirmed},
		{"exit unconfirmed", appproc.ErrExitUnconfirmed, ErrClientExitUnconfirmed, ErrClientStillRunning},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app := desktopApps[0]
			h := fixture(t)
			app.write(t, h, "u-live", "t-live")
			store := Open()
			if err := store.SetEnabled(true); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Reconcile(quota.Discover(false)); err != nil {
				t.Fatal(err)
			}
			target, err := store.Add(app.provider, app.target("u-target", "t-target"), "file")
			if err != nil {
				t.Fatal(err)
			}
			launched := false
			stubClient(t, clientScript{procs: appproc.Process{Running: true, PIDs: []int{4242}}, closeErr: c.closeErr, onLaunch: func() { launched = true }})
			err = store.SwitchApp(context.Background(), app.provider, target.ID, live(t, app.provider))
			if !errors.Is(err, c.want) || errors.Is(err, c.other) {
				t.Fatalf("SwitchApp = %v, want %v", err, c.want)
			}
			if !strings.HasPrefix(err.Error(), "WorkBuddy ") {
				t.Fatalf("the refusal does not name the client: %q", err)
			}
			if launched {
				t.Fatal("the client was relaunched although the switch was refused")
			}
			if got := storeToken(t, app.provider); got != "t-live" {
				t.Fatalf("the store was written under a running client: %q", got)
			}
		})
	}
}

// A relaunch that fails follows a switch that succeeded: the account did
// change, and the message must not read as a switch that did not happen.
func TestDesktopAppSwitchReportsAFailedReopenAfterSwitching(t *testing.T) {
	app := desktopApps[1]
	h := fixture(t)
	app.write(t, h, "u-live", "t-live")
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	target, err := store.Add(app.provider, app.target("u-target", "t-target"), "file")
	if err != nil {
		t.Fatal(err)
	}
	stubClient(t, clientScript{procs: appproc.Process{Running: true, PIDs: []int{4242}}, launchErr: errors.New("executable not found")})
	err = store.SwitchApp(context.Background(), app.provider, target.ID, live(t, app.provider))
	if !errors.Is(err, ErrClientReopenFailed) {
		t.Fatalf("SwitchApp = %v, want ErrClientReopenFailed", err)
	}
	if got := storeToken(t, app.provider); got != "t-target" {
		t.Fatalf("store token = %q, the switch itself failed", got)
	}
}

// A client the user signed out in has no live account to capture. Its saved
// accounts are what log it back in: the chosen one is written into the empty
// store, and a client open on its login screen is reopened on the account.
func TestDesktopAppSwitchLogsASignedOutClientBackIn(t *testing.T) {
	for _, app := range desktopApps {
		t.Run(app.provider, func(t *testing.T) {
			h := fixture(t)
			app.signOut(t, h)
			store := Open()
			if err := store.SetEnabled(true); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Reconcile(quota.Discover(false)); err != nil {
				t.Fatal(err)
			}
			live, ok := quota.ClientStoreAccount(app.provider)
			if !ok || !app.signedOut(t) {
				t.Fatalf("the signed-out %s store was not found (ok = %v)", app.provider, ok)
			}
			target, err := store.Add(app.provider, app.target("u-target", "t-target"), "file")
			if err != nil {
				t.Fatal(err)
			}
			launched := false
			stubClient(t, clientScript{procs: appproc.Process{Running: true, PIDs: []int{4242}}, onLaunch: func() { launched = true }})
			if err := store.SwitchApp(context.Background(), app.provider, target.ID, live); err != nil {
				t.Fatal(err)
			}
			if !launched {
				t.Fatal("the client was not reopened on the restored account")
			}
			if app.signedOut(t) {
				t.Fatal("the client is still signed out after the switch")
			}
			if got := storeToken(t, app.provider); got != "t-target" {
				t.Fatalf("store token = %q, want the restored account's", got)
			}
			var inUse string
			for _, p := range store.List() {
				if p.Provider == app.provider && p.Active {
					inUse = p.ID
				}
			}
			if inUse != target.ID {
				t.Fatalf("the store names %q as the account in use, want the restored one %q", inUse, target.ID)
			}
		})
	}
}

// A store that cannot be read is not an empty one: it may still hold a
// login. Nothing is written over it and nothing is reported as switched.
func TestDesktopAppSwitchRefusesAStoreItCannotRead(t *testing.T) {
	app := desktopApps[0]
	h := fixture(t)
	write(t, h, workBuddyAuthRelPath(), `{not json`)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	live, ok := quota.ClientStoreAccount(app.provider)
	if !ok {
		t.Fatal("no WorkBuddy store on this machine")
	}
	target, err := store.Add(app.provider, app.target("u-target", "t-target"), "file")
	if err != nil {
		t.Fatal(err)
	}
	launched := false
	stubClient(t, clientScript{procs: appproc.Process{Running: true, PIDs: []int{4242}}, onLaunch: func() { launched = true }})
	err = store.SwitchApp(context.Background(), app.provider, target.ID, live)
	if err == nil || !strings.Contains(err.Error(), "read the current sign-in") {
		t.Fatalf("SwitchApp = %v, want the unreadable store refused", err)
	}
	if launched {
		t.Fatal("the client was reopened although nothing was switched")
	}
	if body, err := os.ReadFile(filepath.Join(h, filepath.FromSlash(workBuddyAuthRelPath()))); err != nil || string(body) != `{not json` {
		t.Fatalf("the unreadable store was rewritten: %q, %v", body, err)
	}
}

// Only a store that says it is empty gets a first login written. The Devin
// CLI always could; no other provider joins them.
func TestFirstLoginIsOnlyForAnEmptyStore(t *testing.T) {
	plain := func(provider string) quota.Account { return quota.Account{Provider: provider} }
	cases := []struct {
		name, provider string
		live           quota.Account
		err            error
		want           bool
	}{
		{"Devin CLI with no login", "devin", quota.DevinCLIStoreAccount(), errors.New("Devin CLI credential is unavailable"), true},
		{"WorkBuddy signed out", "workbuddy", plain("workbuddy"), fmt.Errorf("WorkBuddy is %w", quota.ErrSignedOut), true},
		{"Trae CN signed out", "traecn", plain("traecn"), fmt.Errorf("Trae is %w", quota.ErrSignedOut), true},
		{"WorkBuddy unreadable", "workbuddy", plain("workbuddy"), errors.New("invalid WorkBuddy login JSON"), false},
		{"another provider signed out", "claude", plain("claude"), quota.ErrSignedOut, false},
	}
	for _, c := range cases {
		if got := firstLogin(c.provider, c.live, c.err); got != c.want {
			t.Errorf("%s: firstLogin = %v, want %v", c.name, got, c.want)
		}
	}
}

// WorkBuddy 5.13 reads its login from a copy under its own configuration
// root, not from the shared file the switch used to write.
func TestWorkBuddySwitchLandsInTheMigratedLoginFile(t *testing.T) {
	h := fixture(t)
	own := ".workbuddy/auth/workbuddy-desktop.info"
	write(t, h, own, `{"accessToken":"t-live","refreshToken":"r-live","uid":"u-live","nickname":"u-live"}`)
	write(t, h, own+".migrated", `{"version":1,"result":"copied"}`)
	write(t, h, workBuddyAuthRelPath(), `{"accessToken":"t-stale","refreshToken":"r-stale","uid":"u-stale","nickname":"u-stale"}`)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	profiles, err := store.Reconcile(quota.Discover(false))
	if err != nil {
		t.Fatal(err)
	}
	// The stale shared file names another account; it must not appear as a
	// second login.
	for _, p := range profiles {
		if p.Provider == "workbuddy" && p.StableID == "u-stale" {
			t.Fatalf("the abandoned shared file was captured as an account: %+v", p)
		}
	}
	target := desktopApps[0]
	saved, err := store.Add("workbuddy", target.target("u-target", "t-target"), "file")
	if err != nil {
		t.Fatal(err)
	}
	stubClient(t, clientScript{})
	if err := store.SwitchApp(context.Background(), "workbuddy", saved.ID, live(t, "workbuddy")); err != nil {
		t.Fatal(err)
	}
	if got := storeToken(t, "workbuddy"); got != "t-target" {
		t.Fatalf("migrated copy token = %q", got)
	}
	stale, err := os.ReadFile(filepath.Join(h, filepath.FromSlash(workBuddyAuthRelPath())))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stale), "t-stale") {
		t.Fatalf("the abandoned shared file was rewritten: %s", stale)
	}
}
