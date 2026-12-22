package accounts

// Integration tests for the desktop IDE half of a Devin switch. Everything
// that would touch a real IDE, process table or Devin service is hooked.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/devinide"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// ideHooks replaces the IDE touchpoints and returns what the flow did.
type ideHooks struct {
	refreshed int
	closed    int
	injected  []devinide.SignIn
	launched  int
	launchDir string
	injectErr error
	closeErr  error
	stateDB   string
}

func useIDEHooks(t *testing.T) *ideHooks {
	t.Helper()
	h := &ideHooks{}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "User", "globalStorage", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	h.stateDB = dbPath

	old := []any{devinStateDB, devinFind, devinClose, devinInject, devinLaunch, devinRefresh}
	devinStateDB = func() (string, error) { return h.stateDB, nil }
	devinFind = func(ctx context.Context) devinide.IDEProcess {
		return devinide.IDEProcess{Running: true, PIDs: []int{1}, Exec: "ide"}
	}
	devinClose = func(ctx context.Context, p devinide.IDEProcess) error {
		h.closed++
		return h.closeErr
	}
	devinInject = func(ctx context.Context, dbPath string, in devinide.SignIn) error {
		h.injected = append(h.injected, in)
		return h.injectErr
	}
	devinLaunch = func(ctx context.Context, p devinide.IDEProcess, dir string) error {
		h.launched++
		h.launchDir = dir
		return nil
	}
	devinRefresh = func(ctx context.Context, auth1 string) (DevinIDERefresh, error) {
		h.refreshed++
		return DevinIDERefresh{
			IDEToken:      "devin-session-token$minted",
			SessionToken:  "devin-session-token$fresh",
			Auth1Token:    auth1,
			AccountID:     "account-live",
			OrgID:         "org-live",
			UserStatusB64: "cHJvdG8=",
		}, nil
	}
	t.Cleanup(func() {
		devinStateDB = old[0].(func() (string, error))
		devinFind = old[1].(func(context.Context) devinide.IDEProcess)
		devinClose = old[2].(func(context.Context, devinide.IDEProcess) error)
		devinInject = old[3].(func(context.Context, string, devinide.SignIn) error)
		devinLaunch = old[4].(func(context.Context, devinide.IDEProcess, string) error)
		devinRefresh = old[5].(func(context.Context, string) (DevinIDERefresh, error))
	})
	return h
}

func devinCLIFixture(t *testing.T, home string) {
	t.Helper()
	write(t, home, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$live\"\n")
	write(t, home, ".config/devin/config.json", `{"devin":{"org_id":"org-live"}}`)
}

// An auth1-carrying account switches both stores: the CLI files and the IDE
// injection, in that order. The IDE receives the refreshed session token,
// which is what cockpit-tools writes; the machine-bound ide_token is not a
// local session credential.
func TestDevinIDEAccountSwitchesBothStores(t *testing.T) {
	home := fixture(t)
	devinCLIFixture(t, home)
	hooks := useIDEHooks(t)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	doc := NormalizeDevinDocument(map[string]any{
		"auth1_token":      "auth1_saved",
		"windsurf_api_key": "devin-session-token$saved",
		"org_id":           "org-saved",
		"account_id":       "account-saved",
		"email":            "saved@example.com",
		"name":             "Saved User",
	})
	profile, err := store.Add("devin", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SwitchApp(context.Background(), "devin", profile.ID, live(t, "devin")); err != nil {
		t.Fatal(err)
	}
	if hooks.refreshed != 1 || hooks.closed != 1 || len(hooks.injected) != 1 || hooks.launched != 1 {
		t.Fatalf("refresh/close/inject/launch = %d/%d/%d/%d", hooks.refreshed, hooks.closed, len(hooks.injected), hooks.launched)
	}
	if want := filepath.Dir(filepath.Dir(filepath.Dir(hooks.stateDB))); hooks.launchDir != want {
		t.Fatalf("relaunch targeted %q, want the injected directory %q", hooks.launchDir, want)
	}
	in := hooks.injected[0]
	if in.Token != "devin-session-token$fresh" {
		t.Fatalf("the IDE was injected with %q instead of the refreshed session token", in.Token)
	}
	if in.IDEToken != "devin-session-token$minted" {
		t.Fatalf("the IDE was injected without the refreshed ide_token: %+v", in)
	}
	if in.APIServer != devinAPIServer {
		t.Fatalf("an auth1 login with no saved server injected %q, want %q", in.APIServer, devinAPIServer)
	}
	if in.Name != "Saved User" || in.Email != "saved@example.com" || in.ProtoB64 == "" {
		t.Fatal("the IDE injection lost the account's display fields")
	}
	cred, err := os.ReadFile(filepath.Join(home, ".local/share/devin/credentials.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cred), "devin-session-token$fresh") {
		t.Fatalf("the CLI did not receive the refreshed session token: %s", cred)
	}
	// The refreshed token and auth1 rotation are folded back into the copy.
	saved, err := store.ProfileCredential("devin", profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	if str(saved["auth1_token"]) != "auth1_saved" || str(saved["windsurf_api_key"]) != "devin-session-token$fresh" {
		t.Fatalf("the refreshed tokens were not saved: %+v", saved)
	}
}

// A session-token account switches the desktop IDE too. This is the common
// imported/authorization-code account: no auth1, so the saved session token
// is injected exactly as cockpit-tools does.
func TestDevinSessionAccountSwitchesBothStores(t *testing.T) {
	home := fixture(t)
	devinCLIFixture(t, home)
	hooks := useIDEHooks(t)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	doc := NormalizeDevinDocument(map[string]any{
		"windsurf_api_key": "devin-session-token$saved",
		"org_id":           "org-saved",
		"email":            "saved@example.com",
		"account_id":       "account-saved",
	})
	profile, err := store.Add("devin", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SwitchApp(context.Background(), "devin", profile.ID, live(t, "devin")); err != nil {
		t.Fatal(err)
	}
	if hooks.refreshed != 0 || hooks.closed != 1 || len(hooks.injected) != 1 || hooks.launched != 1 {
		t.Fatalf("refresh/close/inject/launch = %d/%d/%d/%d", hooks.refreshed, hooks.closed, len(hooks.injected), hooks.launched)
	}
	if in := hooks.injected[0]; in.Token != "devin-session-token$saved" {
		t.Fatalf("session account injected with %q", in.Token)
	}
	cred, _ := os.ReadFile(filepath.Join(home, ".local/share/devin/credentials.toml"))
	if !strings.Contains(string(cred), "devin-session-token$saved") {
		t.Fatal("the CLI was not switched")
	}
}

// Switching with no CLI login yet creates the files instead of refusing with
// "sign in first". The desktop IDE is still switched when it is installed.
func TestDevinSwitchCreatesCLIWithoutLiveLogin(t *testing.T) {
	home := fixture(t)
	hooks := useIDEHooks(t)
	if err := os.Remove(hooks.stateDB); err != nil {
		t.Fatal(err)
	}
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	doc := NormalizeDevinDocument(map[string]any{
		"windsurf_api_key": "devin-session-token$first",
		"org_id":           "org-first",
		"email":            "first@example.com",
		"account_id":       "account-first",
	})
	profile, err := store.Add("devin", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	// No live CLI account was discovered and no quota.Account passed in:
	// the store's own CLI location is enough.
	if err := store.SwitchApp(context.Background(), "devin", profile.ID, quota.Account{}); err != nil {
		t.Fatal(err)
	}
	credPath := filepath.Join(home, ".local/share/devin/credentials.toml")
	cfgPath := filepath.Join(home, ".config/devin/config.json")
	if _, err := os.Stat(credPath); err != nil {
		// With no existing CLI file the paths follow the platform config dir.
		base := testConfig(t)
		credPath = filepath.Join(base, "devin", "credentials.toml")
		cfgPath = filepath.Join(base, "devin", "config.json")
	}
	cred, err := os.ReadFile(credPath)
	if err != nil || !strings.Contains(string(cred), "devin-session-token$first") {
		t.Fatalf("the first CLI login was not created: %q %v", cred, err)
	}
	cfg, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(cfg), "org-first") {
		t.Fatalf("the CLI organization was not written: %q %v", cfg, err)
	}
	if hooks.closed != 0 || len(hooks.injected) != 0 {
		t.Fatal("the IDE was touched although none is installed")
	}
	// An auth1 account still renews the CLI's session token with no IDE
	// installed, and the IDE process itself stays untouched.
	devinCLIFixture(t, home)
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	auth1Profile, err := store.Add("devin", NormalizeDevinDocument(map[string]any{
		"auth1_token": "auth1_start", "windsurf_api_key": "devin-session-token$saved",
		"org_id": "org-saved", "email": "saved@example.com", "account_id": "account-saved",
	}), "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SwitchApp(context.Background(), "devin", auth1Profile.ID, live(t, "devin")); err != nil {
		t.Fatal(err)
	}
	// The refresh ran, the IDE half did not.
	if hooks.refreshed != 1 || hooks.closed != 0 {
		t.Fatalf("refresh/close = %d/%d", hooks.refreshed, hooks.closed)
	}
}

// A failed auth1 refresh degrades to the saved session token, as
// cockpit-tools does, so a network hiccup does not make switching impossible.
func TestDevinRefreshFailureFallsBackToSavedToken(t *testing.T) {
	home := fixture(t)
	devinCLIFixture(t, home)
	hooks := useIDEHooks(t)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	fail := errors.New("service down")
	oldRefresh := devinRefresh
	devinRefresh = func(ctx context.Context, auth1 string) (DevinIDERefresh, error) {
		hooks.refreshed++
		return DevinIDERefresh{}, fail
	}
	defer func() { devinRefresh = oldRefresh }()
	doc := NormalizeDevinDocument(map[string]any{
		"auth1_token": "auth1_start", "windsurf_api_key": "devin-session-token$saved",
		"org_id": "org-saved", "email": "saved@example.com", "account_id": "account-saved",
	})
	profile, err := store.Add("devin", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SwitchApp(context.Background(), "devin", profile.ID, live(t, "devin")); err != nil {
		t.Fatal(err)
	}
	if hooks.closed != 1 || len(hooks.injected) != 1 || hooks.injected[0].Token != "devin-session-token$saved" {
		t.Fatal("the fallback did not switch the IDE with the saved session token")
	}
	cred, _ := os.ReadFile(filepath.Join(home, ".local/share/devin/credentials.toml"))
	if !strings.Contains(string(cred), "devin-session-token$saved") {
		t.Fatal("the CLI was not switched")
	}
}

// An injection failure after the CLI write reports the partial state rather
// than pretending nothing happened.
func TestDevinIDEInjectionFailureKeepsTheCLISwitch(t *testing.T) {
	home := fixture(t)
	devinCLIFixture(t, home)
	hooks := useIDEHooks(t)
	hooks.injectErr = errors.New("db locked")
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	doc := NormalizeDevinDocument(map[string]any{
		"auth1_token": "auth1_start", "windsurf_api_key": "devin-session-token$saved",
		"org_id": "org-saved", "email": "saved@example.com", "account_id": "account-saved",
	})
	profile, err := store.Add("devin", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	err = store.SwitchApp(context.Background(), "devin", profile.ID, live(t, "devin"))
	if err == nil || !strings.Contains(err.Error(), "the CLI was switched") {
		t.Fatalf("expected a partial-switch error, got %v", err)
	}
	cred, _ := os.ReadFile(filepath.Join(home, ".local/share/devin/credentials.toml"))
	if !strings.Contains(string(cred), "devin-session-token$fresh") {
		t.Fatal("the CLI switch was rolled back for an IDE-only failure")
	}
}

// No IDE install at all: the state database is absent, so even an
// auth1-carrying account switches the CLI alone.
