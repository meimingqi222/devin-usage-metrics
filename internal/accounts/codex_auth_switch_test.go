package accounts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// The selected profile is a consequence of the effective client login, not
// the operation itself. In particular the nested tokens must not be hidden
// behind a file/API-key configuration the real Codex client still reads.
func TestSwitchCodexReconcilesClientStoreThenSelectsProfile(t *testing.T) {
	h := fixture(t)
	write(t, h, ".codex/config.toml", "cli_auth_credentials_store = \"file\"\nforced_login_method = \"api\"\nmodel = \"gpt-5\"\n")
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	before := codexSwitchAuthFixture("before@example.test")
	if _, err := s.Add("codex", before, "file"); err != nil {
		t.Fatal(err)
	}
	selected := codexSwitchAuthFixture("selected@example.test")
	target, err := s.Add("codex", selected, "file")
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureMap(t, h, ".codex/auth.json", before)
	var live = quota.ProfileAccount("codex-local", "codex", "", filepath.Join(h, ".codex", "auth.json"))
	if err := s.Switch("codex", target.ID, live); err != nil {
		t.Fatal(err)
	}
	actual, err := live.CredentialDoc()
	if err != nil || docHash(actual) != docHash(selected) {
		t.Fatalf("effective Codex auth store was not restored: %v", err)
	}
	rawConfig, err := os.ReadFile(filepath.Join(h, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawConfig), `forced_login_method = "chatgpt"`) || !strings.Contains(string(rawConfig), `model = "gpt-5"`) {
		t.Fatal("Codex login mode wrong or unrelated config was lost")
	}
	for _, profile := range s.List() {
		if profile.Provider == "codex" && profile.ID == target.ID && !profile.Active {
			t.Fatal("selected profile was not activated after effective switch")
		}
	}
}

func TestSwitchCodexConfigFailureCannotSelectProfile(t *testing.T) {
	var original string
	h := fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	before := codexSwitchAuthFixture("before@example.test")
	_, err := s.Add("codex", before, "file")
	if err != nil {
		t.Fatal(err)
	}
	selected := codexSwitchAuthFixture("selected@example.test")
	target, err := s.Add("codex", selected, "file")
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureMap(t, h, ".codex/auth.json", before)
	live := quota.ProfileAccount("codex-local", "codex", "", filepath.Join(h, ".codex", "auth.json"))
	profiles, err := s.Reconcile([]quota.Account{live})
	if err != nil {
		t.Fatal(err)
	}
	original = ""
	for _, profile := range profiles {
		if profile.Provider == "codex" && profile.Active {
			original = profile.ID
			if original == target.ID {
				t.Fatal("synthetic live and target logins were not distinct")
			}
		}
	}
	config := filepath.Join(h, ".codex", "config.toml")
	if err := os.Mkdir(config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.Switch("codex", target.ID, live); err == nil || !strings.Contains(err.Error(), "config.toml") {
		t.Fatalf("unreadable login config reported switch success: %v", err)
	}
	actual, err := live.CredentialDoc()
	if err != nil || docHash(actual) != docHash(before) {
		t.Fatalf("failed switch changed live auth: %v", err)
	}
	for _, profile := range s.List() {
		if profile.Provider != "codex" {
			continue
		}
		if profile.ID == target.ID && profile.Active || profile.ID == original && !profile.Active {
			t.Fatal("failed effective switch changed selected profile")
		}
	}
}

func codexSwitchAuthFixture(email string) map[string]any {
	return map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{
		"access_token":  jwt(map[string]any{"email": email, "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": email}, "exp": time.Now().Add(time.Hour).Unix()}),
		"refresh_token": "refresh-" + email,
		"account_id":    email,
	}}
}

func writeFixtureMap(t *testing.T, home, path string, doc map[string]any) {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(fmt.Errorf("synthetic fixture: %w", err))
	}
	write(t, home, path, string(raw))
}
