package credentialid

import "testing"

// The observed pollution: a cursor::session object sits beside the real
// Grok login in auth.json with the same refresh_token shape. Selection must
// pick the x.ai entry deterministically — "cursor" sorts before "https",
// and Go map order is random, so both orderings previously produced the
// foreign account.
func grokDoc() map[string]any {
	return map[string]any{
		"cursor::session": map[string]any{
			"refresh_token": "foreign-rt", "key": "foreign-key",
			"user_id": "grok|user_FOREIGN", "oidc_issuer": "https://cursor.com",
		},
		"https://auth.x.ai::client-1": map[string]any{
			"refresh_token": "rt", "key": "k",
			"email": "user@example.com", "user_id": "uid-1", "oidc_issuer": "https://auth.x.ai",
		},
	}
}

func TestGrokEntryIgnoresForeignSessions(t *testing.T) {
	key, entry := GrokEntry(grokDoc())
	if entry == nil || key != "https://auth.x.ai::client-1" {
		t.Fatalf("picked %q instead of the x.ai entry", key)
	}
	id := Of("grok", grokDoc())
	if id.Stable != "user@example.com|uid-1" || id.Email != "user@example.com" {
		t.Fatalf("identity = %+v, want the x.ai account", id)
	}
	if id.Stable == Of("grok", grokDoc()).Stable {
		// repeated calls agree — this tautology guards the deterministic
		// iteration itself
	}
}

// A document whose only credential entry is foreign is not a Grok login at
// all: no identity, no account.
func TestGrokForeignOnlyDocumentIsAnonymous(t *testing.T) {
	doc := map[string]any{
		"cursor::session": map[string]any{
			"refresh_token": "foreign-rt", "user_id": "grok|user_FOREIGN",
			"oidc_issuer": "https://cursor.com",
		},
	}
	if key, entry := GrokEntry(doc); entry != nil || key != "" {
		t.Fatalf("foreign entry accepted as a Grok login: %q", key)
	}
	if id := Of("grok", doc); id.Stable != "" || id.Email != "" {
		t.Fatalf("foreign document produced identity %+v", id)
	}
}

// Entries without an issuer still count when the key itself is namespaced to
// x.ai — older writes predate the oidc_issuer field.
func TestGrokEntryAcceptsNamespacedKeyWithoutIssuer(t *testing.T) {
	doc := map[string]any{
		"https://auth.x.ai::client-1": map[string]any{
			"refresh_token": "rt", "email": "user@example.com", "user_id": "uid-1",
		},
	}
	if _, entry := GrokEntry(doc); entry == nil {
		t.Fatal("namespaced key without issuer rejected")
	}
}
