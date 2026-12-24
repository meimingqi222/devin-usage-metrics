package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/configfile"
)

// All credentials and secure stores are local, synthetic test doubles.
func switchCodexSyntheticStore(t *testing.T) string {
	t.Helper()
	fixtureHome(t)
	base := homePath(".codex")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	oldRead, oldWrite := codexSecureRead, codexSecureWrite
	oldJSONWrite, oldConfigWrite := codexJSONWrite, codexConfigWrite
	t.Cleanup(func() {
		codexSecureRead, codexSecureWrite = oldRead, oldWrite
		codexJSONWrite, codexConfigWrite = oldJSONWrite, oldConfigWrite
	})
	codexSecureRead = func(string) (object, bool, error) { return nil, false, nil }
	codexSecureWrite = func(string, object) error { return errors.New("unexpected secure write") }
	return base
}

func useSyntheticKeyring(t *testing.T) (base string, saved *object) {
	t.Helper()
	base = switchCodexSyntheticStore(t)
	var doc object
	codexSecureRead = func(string) (object, bool, error) { return doc, doc != nil, nil }
	codexSecureWrite = func(_ string, value object) error {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, &doc)
	}
	return base, &doc
}

func syntheticSwitchAccount(base string) Account {
	return ProfileAccount("codex-local", "codex", "", filepath.Join(base, "auth.json"))
}

func syntheticSwitchConfig(t *testing.T, base, text string) string {
	t.Helper()
	path := filepath.Join(base, "config.toml")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodexSwitchReconcilesEffectiveAuthConfig(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	configPath := syntheticSwitchConfig(t, base, "model = \"gpt-5\"\ncli_auth_credentials_store = \"file\" # keep this comment\nforced_login_method = \"api\"\n\n[features]\nfeature_a = true\nforced_login_method = \"leave-this-table-alone\"\n")
	account := syntheticSwitchAccount(base)
	selected := object{"auth_mode": "chatgpt", "tokens": object{
		"account_id": "fixture-account", "access_token": "fixture-access", "refresh_token": "fixture-refresh",
	}}
	if err := account.WriteCodexSwitch(selected); err != nil {
		t.Fatal(err)
	}
	got, err := account.CredentialDoc()
	if err != nil || !reflect.DeepEqual(got, selected) {
		t.Fatalf("selected nested OAuth document is not effective: %v", err)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`model = "gpt-5"`, `cli_auth_credentials_store = "file" # keep this comment`, `forced_login_method = "chatgpt"`, "feature_a = true\n", `forced_login_method = "leave-this-table-alone"`} {
		if !bytes.Contains(raw, []byte(fragment)) {
			t.Fatalf("required config or unrelated setting missing")
		}
	}
}

func TestCodexSwitchAPIKeyUsesConfiguredSecureStore(t *testing.T) {
	base, saved := useSyntheticKeyring(t)
	if runtime.GOOS == "darwin" {
		if err := SetKeychainAllowed(true); err != nil {
			t.Fatal(err)
		}
	}
	configPath := syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"keyring\"\nforced_login_method = \"chatgpt\"\nmodel = \"gpt-5\"\n")
	wrong := object{"OPENAI_API_KEY": "leftover-fixture"}
	if err := atomicWrite(filepath.Join(base, "auth.json"), wrong); err != nil {
		t.Fatal(err)
	}
	selected := object{"OPENAI_API_KEY": "synthetic-fixture-key", "auth_mode": "apikey"}
	account := syntheticSwitchAccount(base)
	if err := account.WriteCodexSwitch(selected); err != nil {
		t.Fatal(err)
	}
	if *saved == nil || !reflect.DeepEqual(*saved, selected) {
		t.Fatal("the configured secure store did not retain the selected credential")
	}
	if _, err := os.Stat(filepath.Join(base, "auth.json")); !os.IsNotExist(err) {
		t.Fatal("stale file still masks the secure login")
	}
	mode, forced, err := codexLoginConfig(mustFixtureFile(t, configPath))
	if err != nil || mode != "keyring" || forced != "api" {
		t.Fatalf("API-key login settings not verified: %q %q %v", mode, forced, err)
	}
}

func TestCodexSwitchQuotedLoginSettingsPreserveOtherConfig(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	path := syntheticSwitchConfig(t, base, "model = \"gpt-5\"\n\"forced_login_method\" = 'api' # retain\ncli_auth_credentials_store = \"file\"\n[[arrays]]\nforced_login_method = \"keep-array\"\n[\"quoted]section\"]\nforced_login_method = \"keep-quoted\"\n")
	account := syntheticSwitchAccount(base)
	if err := account.WriteCodexSwitch(object{"tokens": object{"access_token": "fixture"}}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustFixtureFile(t, path), []byte("model = \"gpt-5\"\n\"forced_login_method\" = \"chatgpt\" # retain\ncli_auth_credentials_store = \"file\"\n[[arrays]]\nforced_login_method = \"keep-array\"\n[\"quoted]section\"]\nforced_login_method = \"keep-quoted\"\n")) {
		t.Fatal("quoted root setting or unrelated configuration was not preserved")
	}
}

func TestCodexSwitchConfigFailureLeavesAuthUntouched(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	syntheticSwitchConfig(t, base, "forced_login_method = \"api\"\n")
	account := syntheticSwitchAccount(base)
	before := object{"tokens": object{"access_token": "original-fixture"}}
	if err := atomicWrite(filepath.Join(base, "auth.json"), before); err != nil {
		t.Fatal(err)
	}
	codexConfigWrite = func(string, string) error { return errors.New("synthetic denied write") }
	if err := account.WriteCodexSwitch(object{"tokens": object{"access_token": "selected-fixture"}}); err == nil || !strings.Contains(err.Error(), "config.toml") {
		t.Fatalf("configuration write failure reported success: %v", err)
	}
	got, err := account.CredentialDoc()
	if err != nil || !reflect.DeepEqual(got, before) {
		t.Fatalf("config failure changed the original login: %v", err)
	}
}

func TestCodexSwitchReadBackLosesSelectedAccount(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	path := syntheticSwitchConfig(t, base, "forced_login_method = \"api\"\n")
	codexConfigWrite = func(string, string) error { return nil }
	if err := syntheticSwitchAccount(base).WriteCodexSwitch(object{"tokens": object{"access_token": "selected-fixture"}}); err == nil || !strings.Contains(err.Error(), "did not retain") {
		t.Fatalf("silent config loss was not verified: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "auth.json")); !os.IsNotExist(err) {
		t.Fatal("verification failed after changing the login")
	}
	if string(mustFixtureFile(t, path)) != "forced_login_method = \"api\"\n" {
		t.Fatal("failure silently changed the original config")
	}
}

func TestCodexSwitchRefusesInvalidLoginConfigWithoutWriting(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"ephemeral\"\n")
	if err := syntheticSwitchAccount(base).WriteCodexSwitch(object{"tokens": object{"access_token": "fixture"}}); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unsupported login config was overwritten: %v", err)
	}
}

func TestCodexSwitchCredentialWriteLosesAccountRestoresConfig(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	path := syntheticSwitchConfig(t, base, "forced_login_method = \"api\"\n")
	oldJSONWrite := codexJSONWrite
	codexJSONWrite = func(path string, _ any) error {
		return oldJSONWrite(path, object{"tokens": object{"access_token": "wrong-fixture"}})
	}
	if err := syntheticSwitchAccount(base).WriteCodexSwitch(object{"tokens": object{"access_token": "selected-fixture"}}); err == nil || !strings.Contains(err.Error(), "different account") {
		t.Fatalf("lost credential write reported success: %v", err)
	}
	if string(mustFixtureFile(t, path)) != "forced_login_method = \"api\"\n" {
		t.Fatal("failed verification did not restore the original config")
	}
}

func TestCodexSwitchPreservesConcurrentConfigEditOnFailure(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	path := syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"file\"\nforced_login_method = \"api\"\n")
	newer := "cli_auth_credentials_store = \"file\"\nforced_login_method = \"api\"\nmodel = \"user-newer-edit\"\n"
	codexJSONWrite = func(path string, doc any) error {
		if err := atomicWrite(path, doc); err != nil {
			return err
		}
		return os.WriteFile(codexConfigFile(base), []byte(newer), 0600)
	}
	if err := syntheticSwitchAccount(base).WriteCodexSwitch(object{"tokens": object{"access_token": "fixture"}}); err == nil {
		t.Fatal("an unrelated config edit during the switch was silently accepted")
	}
	if string(mustFixtureFile(t, path)) != newer {
		t.Fatalf("rollback overwrote unrelated newer configuration: %q", mustFixtureFile(t, path))
	}
}

func TestCodexSwitchUnsetStorePreservesEffectiveFile(t *testing.T) {
	base, saved := useSyntheticKeyring(t)
	*saved = object{"tokens": object{"access_token": "previous-fixture"}}
	selected := object{"tokens": object{"access_token": "selected-fixture"}}
	account := syntheticSwitchAccount(base)
	if err := atomicWrite(filepath.Join(base, "auth.json"), object{"tokens": object{"access_token": "stale-file-fixture"}}); err != nil {
		t.Fatal(err)
	}
	if err := account.WriteCodexSwitch(selected); err != nil {
		t.Fatal(err)
	}
	got, err := account.CredentialDoc()
	if err != nil || !reflect.DeepEqual(got, selected) {
		t.Fatalf("account-layer file read after unset-mode switch failed: %v", err)
	}
	visible, err := readEffectiveCodexAuth(account, true)
	if err != nil || !reflect.DeepEqual(visible, selected) {
		t.Fatal("old keyring credential masks the selected file login without an explicit store setting")
	}
	if *saved == nil {
		t.Fatal("an unset legacy keyring entry should not be overwritten")
	}
	_, forced, err := codexConfiguredLogin(base)
	if err != nil || forced != "" {
		t.Fatalf("an unrelated login policy should not be introduced without config: %q %v", forced, err)
	}
}

func TestCodexSwitchRefusesConcurrentPolicyWithoutInitialRewrite(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	path := syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"file\"\nforced_login_method = \"chatgpt\"\n")
	codexJSONWrite = func(path string, doc any) error {
		if err := atomicWrite(path, doc); err != nil {
			return err
		}
		return os.WriteFile(codexConfigFile(base), []byte("cli_auth_credentials_store = \"file\"\nforced_login_method = \"api\"\n"), 0600)
	}
	if err := syntheticSwitchAccount(base).WriteCodexSwitch(object{"tokens": object{"access_token": "fixture"}}); err == nil {
		t.Fatal("a concurrent conflicting login policy falsely counted as success")
	}
	if !strings.Contains(string(mustFixtureFile(t, path)), `forced_login_method = "api"`) {
		t.Fatal("the user’s concurrent policy edit was overwritten")
	}
}

func TestCodexQuotaRefreshDoesNotChangeLoginConfig(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	path := syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"file\"\nforced_login_method = \"api\"\n")
	original := mustFixtureFile(t, path)
	if err := syntheticSwitchAccount(base).WriteCredential(object{"tokens": object{"access_token": "refreshed-fixture"}}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustFixtureFile(t, path), original) {
		t.Fatal("ordinary quota refresh rewrote login policy")
	}
}

func TestCodexAutoFallbackPreservesFile(t *testing.T) {
	base, saved := useSyntheticKeyring(t)
	config := syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"auto\"\n")
	*saved = nil
	codexSecureWrite = func(string, object) error { return errors.New("synthetic keychain unavailable") }
	selected := object{"tokens": object{"access_token": "selected-fixture"}}
	if err := syntheticSwitchAccount(base).WriteCodexSwitch(selected); err != nil {
		t.Fatal(err)
	}
	got, err := readDoc(filepath.Join(base, "auth.json"))
	if err != nil || !reflect.DeepEqual(got, selected) {
		t.Fatal("auto keychain refusal did not retain auth.json fallback")
	}
	if mode, _, err := codexConfiguredLogin(base); err != nil || mode != "auto" {
		t.Fatal("auto fallback silently rewrote the store mode")
	}
	_ = config
}

func TestCodexAuthStorePrecedenceAndRefreshIdentity(t *testing.T) {
	base, saved := useSyntheticKeyring(t)
	syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"auto\"\n")
	secure := object{"tokens": object{"refresh_token": "refresh-only-fixture"}}
	*saved = secure
	if err := atomicWrite(filepath.Join(base, "auth.json"), object{"tokens": object{"access_token": "leftover-file-fixture"}}); err != nil {
		t.Fatal(err)
	}
	got, err := readEffectiveCodexAuth(syntheticSwitchAccount(base), true)
	if err != nil || !reflect.DeepEqual(got, secure) {
		t.Fatal("refresh-only secure credential was mistaken for an empty login")
	}
}

func TestCodexAutoOldSecureLoginCannotHideBehindFile(t *testing.T) {
	base, saved := useSyntheticKeyring(t)
	syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"auto\"\n")
	*saved = object{"tokens": object{"access_token": "old-secure-fixture"}}
	selected := object{"tokens": object{"access_token": "selected-file-fixture"}}
	if err := codexJSONWrite(codexAuthPath(base), selected); err != nil {
		t.Fatal(err)
	}
	codexSecureWrite = func(string, object) error { return errors.New("synthetic secure write refused") }
	if err := syntheticSwitchAccount(base).WriteCodexSwitch(selected); err == nil {
		t.Fatal("auto fallback accepted auth.json while a different secure account remained visible")
	}
}

func TestCodexMultilineStringsDoNotHideLoginPolicy(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	path := syntheticSwitchConfig(t, base, `
cli_auth_credentials_store = "file"
basic = """[fake.basic]
# [commented.table]
forced_login_method = "verbatim-chatgpt"
"""
literal = '''[[fake.literal]]
forced_login_method = "verbatim-api"
cli_auth_credentials_store = "keyring"
'''
forced_login_method = "api"
["quoted-table"]
forced_login_method = "unchanged-in-table"
`)
	account := syntheticSwitchAccount(base)
	selected := object{"tokens": object{"access_token": "selected-fixture"}}
	if err := account.WriteCodexSwitch(selected); err != nil {
		t.Fatal(err)
	}
	raw := string(mustFixtureFile(t, path))
	for _, text := range []string{`forced_login_method = "verbatim-chatgpt"`, `forced_login_method = "verbatim-api"`, `forced_login_method = "unchanged-in-table"`, `cli_auth_credentials_store = "keyring"`} {
		if !strings.Contains(raw, text) {
			t.Fatal("multiline text or a table setting was treated as a root policy")
		}
	}
	_, forced, err := codexConfiguredLogin(base)
	if err != nil || forced != "chatgpt" {
		t.Fatalf("multiline text hid the root policy from read back: %q %v", forced, err)
	}
}

func TestCodexSwitchSerializesConfigAcrossProcesses(t *testing.T) {
	base := switchCodexSyntheticStore(t)
	path := syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"file\"\n")
	locked := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = configfile.WithLock(path, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	writeTried := make(chan struct{})
	codexConfigWrite = func(path, text string) error {
		close(writeTried)
		return atomicWriteBytes(path, []byte(text), ".codex-config-*")
	}
	done := make(chan error, 1)
	go func() {
		done <- syntheticSwitchAccount(base).WriteCodexSwitch(object{"tokens": object{"access_token": "fixture"}})
	}()
	select {
	case <-writeTried:
		close(release)
		<-done
		t.Fatal("config write started while another process held the config lock")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCodexLoadHonorsKeychainConsent(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS keychain consent")
	}
	base := switchCodexSyntheticStore(t)
	syntheticSwitchConfig(t, base, "cli_auth_credentials_store = \"keyring\"\n")
	reads := 0
	codexSecureRead = func(string) (object, bool, error) {
		reads++
		return object{"tokens": object{"access_token": "synthetic-fixture"}}, true, nil
	}
	if _, _, err := loadAccountSource(syntheticSwitchAccount(base)); err == nil && reads != 0 {
		t.Fatal("quota loading read the keychain without consent")
	}
}

func mustFixtureFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
