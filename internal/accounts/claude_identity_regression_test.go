package accounts

// Regression tests for the duplicate-account report: identical rows for one
// Claude login. The failure chain was (1) credentialid never reading
// oauthAccount, so every capture keyed on the bare email, and (2) the
// staleness guard trusting .claude.json over the active marker, so a
// switched account inherited the previous login's identity and two profiles
// collapsed onto one stable key.

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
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
	if first[0].StableID != "user@example.com|uuid-1" {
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

// Records already on disk can hold one Claude account in two shapes of the
// old organization-bearing key: the copy this app enriched from .claude.json
// filed as email|org|account, the copy the other device captured straight
// from Claude Code — which keeps organizationUuid inside claudeAiOauth —
// filed as email|account. Neither is a prefix of the other, so they never
// folded and sync listed the same sign-in twice. Repair re-reads both copies
// under the account key and folds them; the active record survives, the
// folded copy leaves a deletion record, and the survivor's own sync key
// must stay free of that tombstone.
func TestRepairFoldsClaudeRecordsFiledPerOrganizationShape(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	email := "same@example.test"
	enriched := map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "access-a", "refreshToken": "refresh-a"},
		"email":         email,
		"oauthAccount": map[string]any{
			"emailAddress": email, "organizationUuid": "org-1", "accountUuid": "acct-1",
		},
	}
	embedded := map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken": "access-b", "refreshToken": "refresh-b",
			"accountUuid": "acct-1", "organizationUuid": "org-1",
		},
		"email": email,
	}
	stableEnriched := email + "|org-1|acct-1"
	stableEmbedded := email + "|acct-1"
	s.mu.Lock()
	var legacy []Profile
	for i, c := range []struct {
		doc    map[string]any
		stable string
	}{{enriched, stableEnriched}, {embedded, stableEmbedded}} {
		p := Profile{ID: profileID("claude", credentialid.Identity{Stable: c.stable}, nil, ""), Provider: "claude", Kind: "file",
			Label: email, Email: email, StableID: c.stable, CreatedAt: int64(i + 1), ModifiedAt: int64(i + 1), Credentials: docHash(c.doc), Imported: true}
		raw, err := json.Marshal(c.doc)
		if err != nil {
			s.mu.Unlock()
			t.Fatal(err)
		}
		if err := writePrivate(s.credentialPath("claude", p.ID), raw); err != nil {
			s.mu.Unlock()
			t.Fatal(err)
		}
		legacy = append(legacy, p)
	}
	s.data.Profiles = append([]Profile(nil), legacy...)
	s.active["claude"] = legacy[0].ID
	err := s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	profiles := s.List()
	if len(profiles) != 1 {
		t.Fatalf("one account is still listed once per capture shape: %+v", profiles)
	}
	kept := profiles[0]
	if kept.ID != legacy[0].ID || kept.StableID != stableEmbedded {
		t.Fatalf("the active record did not survive under the account key: %+v", kept)
	}
	if doc, err := s.ProfileCredential("claude", kept.ID); err != nil ||
		str(obj(doc["claudeAiOauth"])["refreshToken"]) != "refresh-a" {
		t.Fatalf("survivor copy: %v", err)
	}
	if _, err := os.Stat(s.CredentialPath("claude", legacy[1].ID)); !os.IsNotExist(err) {
		t.Fatal("the folded record's copy is still on disk")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.readCredential(kept)
	if err != nil {
		t.Fatal(err)
	}
	if s.data.Deleted[syncIdentity(BackupEntry{Provider: "claude", Credential: doc})] > 0 {
		t.Fatal("the fold tombstoned the account's own sync key")
	}
	// The folded record's ID is the hash of the very email|account key the
	// survivor now claims — the same string as the survivor's sync key — so
	// no deletion record can exist for it without deleting the survivor.
	// None is needed either: both records collapse onto one sync key, the
	// newest copy wins there, and every other device folds its own pair in
	// the same local repair pass.
	if s.data.Deleted["claude/"+legacy[1].ID] != 0 {
		t.Fatal("tombstoning the folded record would retire the survivor everywhere")
	}
}
