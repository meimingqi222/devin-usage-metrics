package accounts

import (
	"context"
	"errors"
	"testing"
)

// Profiles imported before the identity read existed sit in the manifest
// with a raw org|account key and no email. The heal pass names them from
// the live service without touching tokens or the stable key.
func TestHealDevinIdentitiesBackfillsEmail(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	doc := NormalizeDevinDocument(map[string]any{
		"windsurf_api_key": "devin-session-token$saved",
		"org_id":           "org-1",
		"account_id":       "account-1",
	})
	profile, err := s.Add("devin", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	old := devinSessionIdentityOf
	devinSessionIdentityOf = func(ctx context.Context, session string) (string, string, error) {
		if session != "devin-session-token$saved" {
			t.Fatal("the heal looked up the wrong token")
		}
		return "Test User", "user@example.com", nil
	}
	defer func() { devinSessionIdentityOf = old }()

	if healed := s.HealDevinIdentities(context.Background()); healed != 1 {
		t.Fatalf("healed = %d", healed)
	}
	for _, p := range s.List() {
		if p.ID == profile.ID {
			if p.Email != "user@example.com" {
				t.Fatalf("profile email = %q", p.Email)
			}
			if p.Label == p.StableID {
				t.Fatal("label still shows the raw stable key")
			}
		}
	}
	saved, err := s.ProfileCredential("devin", profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	if str(saved["windsurf_api_key"]) != "devin-session-token$saved" {
		t.Fatal("the heal rewrote the token")
	}
	if str(saved["name"]) != "Test User" {
		t.Fatal("the name was not stamped")
	}
	// A second pass is a no-op: the email is already there.
	if healed := s.HealDevinIdentities(context.Background()); healed != 0 {
		t.Fatal("the heal repeated itself")
	}
}

// A rejected token leaves the profile for the next pass rather than
// destroying anything.
func TestHealDevinIdentitiesKeepsRejectedTokens(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	doc := NormalizeDevinDocument(map[string]any{
		"windsurf_api_key": "devin-session-token$dead",
		"org_id":           "org-1",
		"account_id":       "account-1",
	})
	if _, err := s.Add("devin", doc, "file"); err != nil {
		t.Fatal(err)
	}
	old := devinSessionIdentityOf
	devinSessionIdentityOf = func(ctx context.Context, session string) (string, string, error) {
		return "", "", errors.New("token rejected")
	}
	defer func() { devinSessionIdentityOf = old }()
	if healed := s.HealDevinIdentities(context.Background()); healed != 0 {
		t.Fatal("a rejected token must not heal")
	}
	if got := len(s.List()); got == 0 {
		t.Fatal("the profile was destroyed by a failed lookup")
	}
}

// The wrong-field read once stamped synthetic key material into the email
// slot ("edevin-synthetic-apikey$account-…"). That corruption is not an
// identity: the heal must overwrite it rather than skip the profile as
// already named.
func TestHealDevinIdentitiesRepairsCorruptedEmail(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	doc := NormalizeDevinDocument(map[string]any{
		"windsurf_api_key": "devin-session-token$saved",
		"org_id":           "org-1",
		"account_id":       "account-1",
		"email":            "\nedevin-synthetic-apikey$account-1$user-x",
		"name":             "devin.admin\"",
	})
	profile, err := s.Add("devin", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	for i := range s.data.Profiles {
		if s.data.Profiles[i].ID == profile.ID {
			s.data.Profiles[i].Email = "edevin-synthetic-apikey$account-1$user-x"
			s.data.Profiles[i].Label = "edevin-synthetic-apikey$account-1$user-x"
		}
	}
	_ = s.saveLocked()
	s.mu.Unlock()

	old := devinSessionIdentityOf
	devinSessionIdentityOf = func(ctx context.Context, session string) (string, string, error) {
		return "Real User", "real@example.com", nil
	}
	defer func() { devinSessionIdentityOf = old }()

	if healed := s.HealDevinIdentities(context.Background()); healed != 1 {
		t.Fatalf("corrupted identity was skipped: healed = %d", healed)
	}
	for _, p := range s.List() {
		if p.ID == profile.ID {
			if p.Email != "real@example.com" {
				t.Fatalf("email not repaired: %q", p.Email)
			}
			if p.Label != "real@example.com" {
				t.Fatalf("label not repaired: %q", p.Label)
			}
		}
	}
	saved, _ := s.ProfileCredential("devin", profile.ID)
	if str(saved["email"]) != "real@example.com" || str(saved["name"]) != "Real User" {
		t.Fatalf("document not repaired: %q / %q", saved["email"], saved["name"])
	}
}

// Plausibility guards pin what the corruption looked like: whitespace and $
// never appear in real identity strings.
func TestDevinIdentityPlausibility(t *testing.T) {
	for _, bad := range []string{"", "no-at-sign", "edevin-synthetic-apikey$account-x$user-y", "\nlead@example.com", "space in@example.com"} {
		if devinEmailPlausible(bad) {
			t.Fatalf("%q passed as an email", bad)
		}
	}
	if !devinEmailPlausible("user@example.com") {
		t.Fatal("a real email failed the guard")
	}
	if devinNamePlausible("devin.admin\x01") || devinNamePlausible("has$dollar") {
		t.Fatal("corrupted names passed the guard")
	}
	if !devinNamePlausible("Test User") || !devinNamePlausible("") {
		t.Fatal("a real name failed the guard")
	}
}
