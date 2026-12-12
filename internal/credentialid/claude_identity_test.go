package credentialid

import "testing"

// Real Claude documents keep the account identity in oauthAccount, the way
// .claude.json writes it — not in claudeAiOauth. The organization is read
// nowhere: it is the workspace a sign-in is used in, not who signed in.
func TestClaudeIdentityReadsOauthAccount(t *testing.T) {
	doc := map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "x", "refreshToken": "y"},
		"oauthAccount": map[string]any{
			"emailAddress": "user@example.com", "accountUuid": "uuid-1", "organizationUuid": "org-1",
		},
	}
	id := Of("claude", doc)
	if id.Email != "user@example.com" {
		t.Fatalf("email = %q", id.Email)
	}
	if id.Stable != "user@example.com|uuid-1" {
		t.Fatalf("stable = %q, want email|account", id.Stable)
	}
	// Claims must agree with Of, or merge-time comparisons diverge from
	// add-time keys.
	claims := Claims("claude", doc)
	if claims.Stable != id.Stable || claims.Email != id.Email {
		t.Fatalf("claims diverge from identity: %+v vs %+v", claims, id)
	}
}

// One account signed in on two devices. This app's copies are enriched
// from .claude.json, where the organization sits in oauthAccount, while
// Claude Code itself writes organizationUuid inside claudeAiOauth and a
// device may have another organization selected. The same login then
// keyed email|org|account beside email|account — neither a prefix of the
// other — and listed twice after a sync. The organization is the
// capturing device's state, not a claim of who signed in, so neither
// shape nor organization may reach the key.
func TestClaudeIdentityIgnoresTheOrganization(t *testing.T) {
	enriched := Of("claude", map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "x", "refreshToken": "y"},
		"oauthAccount": map[string]any{
			"emailAddress": "user@example.com", "accountUuid": "uuid-1", "organizationUuid": "org-a",
		},
	})
	embedded := Of("claude", map[string]any{
		"claudeAiOauth": map[string]any{
			"emailAddress": "user@example.com", "accountUuid": "uuid-1", "organizationUuid": "org-b",
			"accessToken": "x", "refreshToken": "y",
		},
		"email": "user@example.com",
	})
	if enriched.Stable != embedded.Stable {
		t.Fatalf("one account keyed differently per capture shape or organization: %q vs %q", enriched.Stable, embedded.Stable)
	}
	if enriched.Stable != "user@example.com|uuid-1" {
		t.Fatalf("stable = %q, want email|account", enriched.Stable)
	}
	// Two organizations of one person are still told apart — by the
	// account UUID, never by the organization name.
	other := Of("claude", map[string]any{
		"oauthAccount": map[string]any{
			"emailAddress": "user@example.com", "accountUuid": "uuid-2", "organizationUuid": "org-a",
		},
	})
	if other.Stable == enriched.Stable {
		t.Fatalf("two accounts in one organization share the key %q", other.Stable)
	}
}

// Same email under two account UUIDs is two accounts: they must not share
// a stable key, or switching between them collapses the list into one.
func TestClaudeSameEmailDistinctAccounts(t *testing.T) {
	doc := func(org, uuid string) map[string]any {
		return map[string]any{
			"claudeAiOauth": map[string]any{"accessToken": "x", "refreshToken": "y"},
			"oauthAccount": map[string]any{
				"emailAddress": "user@example.com", "accountUuid": uuid, "organizationUuid": org,
			},
		}
	}
	work := Of("claude", doc("org-work", "uuid-work"))
	personal := Of("claude", doc("org-personal", "uuid-personal"))
	if work.Stable == personal.Stable {
		t.Fatalf("two accounts share one stable key: %q", work.Stable)
	}
}

// Legacy documents — tokens plus a flat stamped email, the shape versions
// before the oauthAccount read produced — must keep their bare stable key so
// they still merge with the prefix rule instead of minting a duplicate.
func TestClaudeLegacyEmailOnlyDocument(t *testing.T) {
	doc := map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "x", "refreshToken": "y"},
		"email":         "user@example.com",
	}
	id := Of("claude", doc)
	if id.Stable != "user@example.com" {
		t.Fatalf("legacy stable = %q", id.Stable)
	}
}
