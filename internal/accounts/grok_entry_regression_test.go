package accounts

// Token comparison drives every merge decision. With a polluted auth.json
// (foreign cursor::session beside the real login) tokenPair must read the
// x.ai entry — a random pick compared the wrong tokens and the same account
// either failed to merge or two copies folded into one.

import (
	"testing"
)

func TestGrokTokenPairReadsTheXAIEntry(t *testing.T) {
	doc := map[string]any{
		"cursor::session": map[string]any{
			"refresh_token": "foreign-rt", "key": "foreign-key", "oidc_issuer": "https://cursor.com",
		},
		"https://auth.x.ai::client-1": map[string]any{
			"refresh_token": "real-rt", "key": "real-key", "email": "user@example.com", "oidc_issuer": "https://auth.x.ai",
		},
	}
	access, refresh := tokenPair("grok", doc)
	if access != "real-key" || refresh != "real-rt" {
		t.Fatalf("tokenPair read the foreign entry")
	}
	if !accountDocument("grok", doc) {
		t.Fatal("a document with a valid x.ai entry is an account")
	}
	foreignOnly := map[string]any{
		"cursor::session": map[string]any{"refresh_token": "foreign-rt", "oidc_issuer": "https://cursor.com"},
	}
	if accountDocument("grok", foreignOnly) {
		t.Fatal("a foreign-only document counts as a Grok account")
	}
	if access, refresh := tokenPair("grok", foreignOnly); access != "" || refresh != "" {
		t.Fatal("tokenPair minted tokens from a foreign entry")
	}
}

// The corrupted state this produces on disk: a profile whose stable key
// came from the foreign cursor entry while the document's real entry names
// the same person. repairLocked must re-key it in place — the fold then
// merges it with the correct copy of that account instead of listing the
// person twice.
func TestGrokRepairRekeysForeignStableIDs(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{
		"cursor::session": map[string]any{
			"refresh_token": "foreign-rt", "key": "foreign-key",
			"user_id": "grok|user_FOREIGN", "oidc_issuer": "https://cursor.com",
		},
		"https://auth.x.ai::client-1": map[string]any{
			"refresh_token": "rt", "key": "k",
			"email": "user@example.com", "user_id": "uid-1", "oidc_issuer": "https://auth.x.ai",
		},
		"email": "user@example.com",
	}
	profile, err := s.Add("grok", doc, "file")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the corrupted manifest: the stable key the random extraction
	// once wrote.
	s.mu.Lock()
	for i := range s.data.Profiles {
		if s.data.Profiles[i].ID == profile.ID {
			s.data.Profiles[i].StableID = "grok|user_FOREIGN"
		}
	}
	_ = s.saveLocked()
	s.mu.Unlock()

	s.mu.Lock()
	healed := s.repairLocked()
	var repaired Profile
	for _, p := range s.data.Profiles {
		if p.ID == profile.ID {
			repaired = p
		}
	}
	s.mu.Unlock()
	if !healed {
		t.Fatal("repair saw nothing to fix")
	}
	if repaired.StableID != "user@example.com|uid-1" {
		t.Fatalf("stable key not healed: %q", repaired.StableID)
	}
}
