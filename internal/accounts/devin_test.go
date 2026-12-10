package accounts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

func TestDevinCaptureAddAndSwitch(t *testing.T) {
	h := fixture(t)
	write(t, h, ".local/share/devin/credentials.toml", "other = \"keep\"\nwindsurf_api_key = \"devin-session-token$one\"\n")
	write(t, h, ".config/devin/config.json", `{"other":42,"devin":{"org_id":"org-one","keep":true}}`)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	first, err := store.Reconcile(quota.Discover(false))
	if err != nil || len(first) != 1 || !first[0].Active || !first[0].Writable {
		t.Fatalf("first capture: %+v %v", first, err)
	}
	secondDoc := NormalizeDevinDocument(map[string]any{
		"windsurf_api_key": "devin-session-token$two",
		"org_id":           "org-two",
		"account_id":       "account-two",
		"email":            "two@example.com",
	})
	second, err := store.Add("devin", secondDoc, "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Switch("devin", second.ID, live(t, "devin")); err != nil {
		t.Fatal(err)
	}
	cred, err := os.ReadFile(filepath.Join(h, ".local/share/devin/credentials.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cred), `devin-session-token$two`) || !strings.Contains(string(cred), `other = "keep"`) {
		t.Fatalf("CLI credential was not switched safely: %s", cred)
	}
	cfg, err := os.ReadFile(filepath.Join(h, ".config/devin/config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if json.Unmarshal(cfg, &config) != nil || config["other"] != float64(42) || config["devin"].(map[string]any)["org_id"] != "org-two" || config["devin"].(map[string]any)["keep"] != true {
		t.Fatalf("CLI config was not switched safely: %s", cfg)
	}
	after, err := store.Reconcile(quota.Discover(false))
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range after {
		if profile.ID == second.ID && !profile.Active {
			t.Fatalf("switched profile is not active: %+v", after)
		}
	}
	manifest, err := os.ReadFile(filepath.Join(testConfig(t), "devin-usage-metrics", "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifest), "devin-session-token$") {
		t.Fatalf("manifest contains a token: %s", manifest)
	}
}

// Every member of an organization shares its org ID, so a token pasted with
// only that ID names no account of its own: the second login must stay its
// own account instead of filing over the first one.
// A named account in the same organization reads back from the CLI as bare
// tokens: the refresh must keep it in use and leave its neighbor's copy alone.
// Signing in through the CLI itself leaves a token no saved copy holds. The
// CLI's files are its real login, so that token is another account and the
// one in use, never a refresh of the account switched to before.
func TestDevinExternalLoginBecomesItsOwnAccount(t *testing.T) {
	h := fixture(t)
	write(t, h, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$one\"\n")
	write(t, h, ".config/devin/config.json", `{"devin":{"org_id":"org-team"}}`)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	write(t, h, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$three\"\n")
	after, err := store.Reconcile(quota.Discover(false))
	if err != nil || len(after) != 2 {
		t.Fatalf("the CLI's own sign-in did not become an account: %+v %v", after, err)
	}
	for _, p := range after {
		saved, err := store.ProfileCredential("devin", p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if token := quota.DevinAPIKey(saved); token == "devin-session-token$three" {
			if !p.Active {
				t.Fatalf("the CLI's own sign-in is not the account in use: %+v", p)
			}
		} else if token != "devin-session-token$one" || p.Active {
			t.Fatalf("the account signed in before was overwritten or still counts as in use: %+v", p)
		}
	}
}

// The CLI keeps only the sign-in, and every refresh or switch files what it
// reads back into the saved copy. A named account must keep what names it:
// reduced to the bare token it loses its identity, and left with only the
// email it no longer matches its own record, so switching to it is refused.
func TestDevinNamedAccountSurvivesSwitchingAwayAndBack(t *testing.T) {
	h := fixture(t)
	write(t, h, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$one\"\n")
	write(t, h, ".config/devin/config.json", `{"devin":{"org_id":"org-team"}}`)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	first, err := store.Reconcile(quota.Discover(false))
	if err != nil || len(first) != 1 {
		t.Fatalf("first capture: %+v %v", first, err)
	}
	named, err := store.Add("devin", NormalizeDevinDocument(map[string]any{"windsurf_api_key": "devin-session-token$two", "org_id": "org-team", "account_id": "account-two", "email": "two@example.com"}), "file")
	if err != nil {
		t.Fatal(err)
	}
	switchTo := func(id string) {
		t.Helper()
		if err := store.Switch("devin", id, live(t, "devin")); err != nil {
			t.Fatalf("switch to %s: %v", id, err)
		}
		if _, err := store.Reconcile(quota.Discover(false)); err != nil {
			t.Fatal(err)
		}
	}
	switchTo(named.ID)
	// Someone signs in through the CLI itself, then the named account is
	// chosen again from the list.
	write(t, h, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$three\"\n")
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	switchTo(named.ID)
	switchTo(first[0].ID)
	switchTo(named.ID)
	saved, err := store.ProfileCredential("devin", named.ID)
	if err != nil || credentialid.Of("devin", saved).Stable != "two@example.com|org-team|account-two" {
		t.Fatalf("the named account's copy lost what names it: %v", err)
	}
	for _, p := range store.List() {
		if p.ID != named.ID && p.Active {
			t.Fatalf("another account counts as in use after switching back: %+v", p)
		}
	}
}

// A named Devin account travels to other devices like every saved account,
// keyed by who it is; a login nobody named stays on its own device.
func TestDevinNamedAccountSyncsAndSwitchesElsewhere(t *testing.T) {
	h := fixture(t)
	write(t, h, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$one\"\n")
	write(t, h, ".config/devin/config.json", `{"devin":{"org_id":"org-team"}}`)
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add("devin", map[string]any{"windsurf_api_key": "devin-session-token$three", "org_id": "org-team"}, "file"); err != nil {
		t.Fatal(err)
	}
	named, err := store.Add("devin", NormalizeDevinDocument(map[string]any{"windsurf_api_key": "devin-session-token$two", "org_id": "org-team", "account_id": "account-two", "email": "two@example.com"}), "file")
	if err != nil {
		t.Fatal(err)
	}
	local, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	synced := Syncable(local)
	if err := validateBackup(synced); err != nil || len(synced.Entries) != 1 || credentialid.Of("devin", synced.Entries[0].Credential).Email != "two@example.com" {
		t.Fatalf("only the named account may sync: %+v %v", synced.Entries, err)
	}

	// The same CLI on another device: its own sign-in is captured, then the
	// named account arrives and can be switched to. Darwin's UserConfigDir is
	// rooted in HOME rather than XDG_CONFIG_HOME, so the device needs a full
	// home directory, not only platform-specific config variables.
	otherHome := filepath.Join(h, "other-home")
	write(t, otherHome, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$one\"\n")
	write(t, otherHome, ".config/devin/config.json", `{"devin":{"org_id":"org-team"}}`)
	t.Setenv("HOME", otherHome)
	t.Setenv("USERPROFILE", otherHome)
	t.Setenv("APPDATA", filepath.Join(h, "other-appdata"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, "other-config"))
	other := Open()
	if err := other.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	if r, err := other.ApplySync(synced); err != nil || r.Added != 1 {
		t.Fatalf("sync: %+v %v", r, err)
	}
	if profiles := other.List(); len(profiles) != 2 {
		t.Fatalf("profiles after sync: %+v", profiles)
	}
	if err := other.Switch("devin", named.ID, live(t, "devin")); err != nil {
		t.Fatal(err)
	}
	if token := devinCLIToken(otherHome); token != "devin-session-token$two" {
		t.Fatal("the synced account did not switch the CLI")
	}
}

// A web-cookie record only ever answered quota queries. It stays a quota
// card and never becomes a saved account, which would sit in the list as in
// use with no way to remove it.
func TestDevinCookieRecordStaysQuotaOnly(t *testing.T) {
	fixture(t)
	write(t, testConfig(t), "devin-usage-metrics/quota-accounts.json", `{"devin":[{"label":"web@example.com","cookie":"session=fake","org_id":"org-web"}]}`)
	if card := live(t, "devin"); card.Writable() {
		t.Fatalf("a cookie record claims it can switch the CLI: %+v", card)
	}
	store := Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	profiles, err := store.Reconcile(quota.Discover(false))
	if err != nil || len(profiles) != 0 {
		t.Fatalf("a cookie record became a saved account: %+v %v", profiles, err)
	}
	if _, err := store.Add("devin", map[string]any{"cookie": "session=fake", "org_id": "org-web"}, "file"); err == nil {
		t.Fatal("a cookie record was saved as a switchable account")
	}
}

func TestParseDevinImportFormats(t *testing.T) {
	docs, err := ParseDevinImport(`[{"github_access_token":"devin-session-token$one","devin_org_id":"org-one","github_email":"one@example.com","devin_account_id":"account-one"},{"windsurf_api_key":"devin-session-token$two","org_id":"org-two"}]`, "")
	if err != nil || len(docs) != 2 {
		t.Fatalf("cockpit import: %+v %v", docs, err)
	}
	if docs[0]["email"] != "one@example.com" || docs[0]["account_id"] != "account-one" || quota.DevinAPIKey(docs[1]) != "devin-session-token$two" {
		t.Fatalf("import was not normalized: %+v", docs)
	}
	raw, err := ParseDevinImport("devin-session-token$raw", "org-raw")
	if err != nil || len(raw) != 1 || quota.DevinOrg(raw[0]) != "org-raw" {
		t.Fatalf("raw import: %+v %v", raw, err)
	}
	if _, err := ParseDevinImport(`{"cookie":"session=fake","org_id":"org"}`, ""); err == nil {
		t.Fatal("cookie-only import must not claim it can switch the CLI")
	}
}

// A pasted token carries no name. Devin is asked whom the session belongs to,
// as cockpit-tools does for every account it adds, so the account is listed
// under its email and can sync; an unreachable service only leaves it unnamed.
func TestResolveDevinIdentities(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Auth-Token") {
		case "devin-session-token$named":
			fmt.Fprint(w, `{"name":"Two","userId":"user-2","email":"two@example.com"}`)
		case "devin-session-token$rejected":
			http.Error(w, "denied", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldIdentity := devinIdentityURL
	devinIdentityURL = server.URL + "/GetCurrentUserName"
	defer func() { devinIdentityURL = oldIdentity }()

	named, err := ParseDevinImport("devin-session-token$named", "org-team")
	if err != nil {
		t.Fatal(err)
	}
	named = append(named, NormalizeDevinDocument(map[string]any{"windsurf_api_key": "devin-session-token$rejected", "org_id": "org-team"}))
	named = append(named, NormalizeDevinDocument(map[string]any{"windsurf_api_key": "devin-session-token$listed", "org_id": "org-team", "email": "listed@example.com"}))
	named = append(named, NormalizeDevinDocument(map[string]any{"windsurf_api_key": "sk-ws-legacy", "org_id": "org-team"}))
	ResolveDevinIdentities(context.Background(), named)
	if named[0]["email"] != "two@example.com" || named[0]["name"] != "Two" || credentialid.Of("devin", named[0]).Stable != "two@example.com|org-team" {
		t.Fatalf("the pasted token was not named: email=%v name=%v stable=%q", named[0]["email"], named[0]["name"], credentialid.Of("devin", named[0]).Stable)
	}
	// Rejected, already named and foreign-kind tokens are left as they came.
	for i, doc := range [3]map[string]any{named[1], named[2], named[3]} {
		if email, name := doc["email"], doc["name"]; (email != nil && email != "listed@example.com") || name != nil {
			t.Fatalf("account %d gained an identity Devin did not give it: email=%v name=%v", i+1, email, name)
		}
	}
	if credentialid.Of("devin", named[1]).Stable != "" || credentialid.Of("devin", named[3]).Stable != "" {
		t.Fatalf("an unnamed account must carry no identity: %q %q", credentialid.Of("devin", named[1]).Stable, credentialid.Of("devin", named[3]).Stable)
	}
}

func devinCLIToken(home string) string {
	b, err := os.ReadFile(filepath.Join(home, ".local/share/devin/credentials.toml"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "windsurf_api_key" {
			return strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	return ""
}

func TestExchangeDevinCode(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "ExchangeDevinCode"):
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["code"] != "code-1" {
				t.Error("exchange code")
			}
			fmt.Fprint(w, `{"sessionToken":"devin-session-token$session","accountId":"account-1","primaryOrgId":"org-1"}`)
		case strings.HasSuffix(r.URL.Path, "GetCurrentUserName"):
			if r.Header.Get("X-Auth-Token") != "devin-session-token$session" {
				t.Error("identity token")
			}
			fmt.Fprint(w, `{"name":"one@example.com","userId":"user-1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldExchange, oldIdentity := devinExchangeURL, devinIdentityURL
	devinExchangeURL, devinIdentityURL = server.URL+"/ExchangeDevinCode", server.URL+"/GetCurrentUserName"
	defer func() { devinExchangeURL, devinIdentityURL = oldExchange, oldIdentity }()
	doc, err := ExchangeDevinCode(context.Background(), "code-1")
	if err != nil {
		t.Fatal(err)
	}
	if doc["email"] != "one@example.com" || doc["account_id"] != "account-1" || doc["org_id"] != "org-1" || !quota.DevinCLIAccount(doc) {
		t.Fatalf("unexpected authorization document: %+v", doc)
	}
}

// One organization holding two accounts: the identity rule is that each saved
// copy keeps its own login, whether the account is bare-tokened or named.
func TestDevinSameOrgAccountsStayDistinct(t *testing.T) {
	t.Run("bare tokens", func(t *testing.T) {
		h := fixture(t)
		write(t, h, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$one\"\n")
		write(t, h, ".config/devin/config.json", `{"devin":{"org_id":"org-team"}}`)
		store := Open()
		if err := store.SetEnabled(true); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Reconcile(quota.Discover(false)); err != nil {
			t.Fatal(err)
		}
		second, err := store.Add("devin", map[string]any{"windsurf_api_key": "devin-session-token$two", "org_id": "org-team"}, "file")
		if err != nil {
			t.Fatal(err)
		}
		if profiles := store.List(); len(profiles) != 2 {
			t.Fatalf("two accounts in one organization became one: %+v", profiles)
		}
		if err := store.Switch("devin", second.ID, live(t, "devin")); err != nil {
			t.Fatal(err)
		}
		if token := devinCLIToken(h); token != "devin-session-token$two" {
			t.Fatal("the CLI was not switched to the second account")
		}
		after, err := store.Reconcile(quota.Discover(false))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range after {
			saved, err := store.ProfileCredential("devin", p.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The first login was saved again on the way out, so both copies
			// survive and only the account switched to reads as in use.
			want := "devin-session-token$one"
			if p.ID == second.ID {
				want = "devin-session-token$two"
				if !p.Active {
					t.Fatalf("the account switched to is not in use: %+v", p)
				}
			} else if p.Active {
				t.Fatalf("another account took over after the switch: %+v", p)
			}
			if quota.DevinAPIKey(saved) != want {
				t.Fatalf("account %s does not hold its own login", p.ID)
			}
		}
	})
	t.Run("named account stays active", func(t *testing.T) {
		h := fixture(t)
		write(t, h, ".local/share/devin/credentials.toml", "windsurf_api_key = \"devin-session-token$one\"\n")
		write(t, h, ".config/devin/config.json", `{"devin":{"org_id":"org-team"}}`)
		store := Open()
		if err := store.SetEnabled(true); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Reconcile(quota.Discover(false)); err != nil {
			t.Fatal(err)
		}
		secondDoc := NormalizeDevinDocument(map[string]any{"windsurf_api_key": "devin-session-token$two", "org_id": "org-team", "account_id": "account-two", "name": "Two"})
		second, err := store.Add("devin", secondDoc, "file")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Switch("devin", second.ID, live(t, "devin")); err != nil {
			t.Fatal(err)
		}
		after, err := store.Reconcile(quota.Discover(false))
		if err != nil || len(after) != 2 {
			t.Fatalf("accounts after the switch: %+v %v", after, err)
		}
		for _, p := range after {
			if p.Active != (p.ID == second.ID) {
				t.Fatalf("wrong account in use: %+v", p)
			}
			saved, err := store.ProfileCredential("devin", p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[string]string{second.ID: "devin-session-token$two"}[p.ID]; want != "" && quota.DevinAPIKey(saved) != want {
				t.Fatalf("account %s lost its login", p.ID)
			} else if want == "" && quota.DevinAPIKey(saved) != "devin-session-token$one" {
				t.Fatalf("the first account's login was overwritten")
			}
		}
	})
}
