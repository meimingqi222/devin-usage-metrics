package accounts

// Claude Code's Windows file store blanks both tokens after a failed
// refresh (anthropics/claude-code#91571): the scopes/subscription skeleton
// survives while the login is gone. The blanked document is not an account,
// but it is also not a different login — there is exactly one Claude login
// per machine. The roster must keep it bound to its profile instead of
// rendering the same email twice.

import (
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"

	"testing"
)

func blankedClaude() string {
	return `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"refreshTokenExpiresAt":1795903056861,"scopes":["user:inference"],"subscriptionType":"pro","rateLimitTier":"default_claude_ai","subscriptionTypeSource":"sign_in"}}`
}

// A blanked live store binds the surviving profile: active stays set and no
// second row appears.
func TestClaudeBlankedStoreBindsTheSurvivingProfile(t *testing.T) {
	h := fixture(t)
	write(t, h, ".claude.json", `{"oauthAccount":{"emailAddress":"user@example.com","accountUuid":"uuid-1","organizationUuid":"org-1"}}`)
	write(t, h, ".claude/.credentials.json", `{"claudeAiOauth":{"accessToken":"a1","refreshToken":"r1","subscriptionType":"pro"}}`)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	first, err := s.Reconcile(quota.Discover(false))
	if err != nil || len(first) != 1 {
		t.Fatalf("first capture: %+v %v", first, err)
	}
	profileID := first[0].ID

	// The client blanks the store after a failed refresh.
	write(t, h, ".claude/.credentials.json", blankedClaude())
	after, err := s.Reconcile(quota.Discover(false))
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 {
		t.Fatalf("blanked store must not mint a second profile: %+v", after)
	}
	if !after[0].Active || after[0].ID != profileID {
		t.Fatalf("profile lost its binding to the live row: %+v", after[0])
	}
	// The empty tokens must never overwrite the last real sign-in.
	saved, err := s.ProfileCredential("claude", profileID)
	if err != nil {
		t.Fatal(err)
	}
	oauth := obj(saved["claudeAiOauth"])
	if str(oauth["refreshToken"]) != "r1" {
		t.Fatal("the blanked document overwrote the saved sign-in")
	}
}

// With no surviving profile the blanked store binds nothing and the active
// record clears, but no profile is created either.
func TestClaudeBlankedStoreWithoutProfileCreatesNothing(t *testing.T) {
	h := fixture(t)
	write(t, h, ".claude/.credentials.json", blankedClaude())
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	after, err := s.Reconcile(quota.Discover(false))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range after {
		if p.Provider == "claude" {
			t.Fatalf("a blanked store must never become a profile: %+v", p)
		}
	}
}

// A signed-out store — no file or no skeleton — is not blanked: /logout
// removes the credential rather than emptying it, and treating a real
// sign-out as a broken login would resurrect deleted accounts.
func TestClaudeBlankedRecognition(t *testing.T) {
	blanked := map[string]any{"claudeAiOauth": map[string]any{
		"accessToken": "", "refreshToken": "", "scopes": []any{"user:inference"},
	}}
	if !claudeBlankedDocument(blanked) {
		t.Fatal("the observed skeleton was not recognized")
	}
	for name, doc := range map[string]map[string]any{
		"missing fields": {"claudeAiOauth": map[string]any{"scopes": []any{"user:inference"}}},
		"real login":     {"claudeAiOauth": map[string]any{"accessToken": "a", "refreshToken": "r"}},
		"no skeleton":    {"claudeAiOauth": map[string]any{"accessToken": "", "refreshToken": ""}},
		"empty document": {},
	} {
		if claudeBlankedDocument(doc) {
			t.Fatalf("%s misread as a blanked store", name)
		}
	}
}
