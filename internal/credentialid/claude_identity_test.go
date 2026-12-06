package credentialid

import "testing"

// Real Claude documents keep the account identity in oauthAccount, the way
// .claude.json writes it — not in claudeAiOauth. Two organizations of one
// email are two accounts.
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
	if id.Stable != "user@example.com|org-1|uuid-1" {
		t.Fatalf("stable = %q, want email|org|account", id.Stable)
	}
	// Claims must agree with Of, or merge-time comparisons diverge from
	// add-time keys.
	claims := Claims("claude", doc)
	if claims.Stable != id.Stable || claims.Email != id.Email {
		t.Fatalf("claims diverge from identity: %+v vs %+v", claims, id)
	}
}

// Same email in two organizations is two accounts: they must not share a
// stable key, or switching between them collapses the list into one.
func TestClaudeSameEmailDistinctOrganizations(t *testing.T) {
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
		t.Fatalf("two organizations share one stable key: %q", work.Stable)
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
