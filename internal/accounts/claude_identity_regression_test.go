package accounts

// Regression tests for the duplicate-account report: identical rows for one
// Claude login. The failure chain was (1) credentialid never reading
// oauthAccount, so every capture keyed on the bare email, and (2) the
// staleness guard trusting .claude.json over the active marker, so a
// switched account inherited the previous login's identity and two profiles
// collapsed onto one stable key.

import (
	"strings"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

// A re-login rotates every token. The capture must resolve back to the
// existing profile through the full identity .claude.json provides instead
// of adding a second row for the same account.
func TestClaudeTokenRotationDoesNotDuplicate(t *testing.T) {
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
	if first[0].StableID != "user@example.com|org-1|uuid-1" {
		t.Fatalf("capture missed the full identity: %+v", first[0])
	}
	// Claude Code rotates both tokens on refresh; the identity file is untouched.
	write(t, h, ".claude/.credentials.json", `{"claudeAiOauth":{"accessToken":"a2","refreshToken":"r2","subscriptionType":"pro"}}`)
	after, err := s.Reconcile(quota.Discover(false))
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 {
		t.Fatalf("token rotation duplicated the account: %+v", after)
	}
	if after[0].ID != first[0].ID {
		t.Fatalf("rotation minted a new profile: %q vs %q", after[0].ID, first[0].ID)
	}
}

// After this app switches Claude, .claude.json still names the previous
// account. The capture of the switched login must not inherit that identity:
// before the guard fix both profiles ended active on one stable key, which
// rendered as the same email twice.
func TestClaudeSwitchDoesNotInheritStaleIdentity(t *testing.T) {
	h := fixture(t)
	write(t, h, ".claude.json", `{"oauthAccount":{"emailAddress":"first@example.com","accountUuid":"uuid-1","organizationUuid":"org-1"}}`)
	write(t, h, ".claude/.credentials.json", `{"claudeAiOauth":{"accessToken":"a1","refreshToken":"r1"}}`)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	second, err := s.Add("claude", map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "a2", "refreshToken": "r2"},
		"email":         "second@example.com",
		"oauthAccount": map[string]any{
			"emailAddress": "second@example.com", "accountUuid": "uuid-2", "organizationUuid": "org-2",
		},
	}, "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Switch("claude", second.ID, live(t, "claude")); err != nil {
		t.Fatal(err)
	}
	after, err := s.Reconcile(quota.Discover(false))
	if err != nil || len(after) != 2 {
		t.Fatalf("reconcile after switch: %+v %v", after, err)
	}
	var active int
	for _, p := range after {
		if p.Active {
			active++
			if p.ID != second.ID {
				t.Fatalf("the wrong profile is active: %+v", p)
			}
			if strings.Contains(p.StableID, "uuid-1") {
				t.Fatalf("switched account inherited the previous identity: %+v", p)
			}
		}
	}
	if active != 1 {
		t.Fatalf("active count = %d, want 1: %+v", active, after)
	}
}
