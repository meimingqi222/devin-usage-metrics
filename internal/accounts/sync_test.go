package accounts

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

func syncStore(t *testing.T) (*Store, Profile) {
	t.Helper()
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	p, err := s.Add("claude", backupFixture().Entries[0].Credential, "file")
	if err != nil {
		t.Fatal(err)
	}
	return s, p
}

func TestAccountSyncUpdatesNamesCredentialsAndDeletions(t *testing.T) {
	s, p := syncStore(t)
	old, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	remote, _ := s.Snapshot()
	remote.Entries[0].Name = "Renamed on laptop"
	remote.Entries[0].NameModifiedAt = time.Now().Add(time.Second).UnixNano()
	remote.Entries[0].ModifiedAt = time.Now().Add(time.Second).UnixNano()
	obj(remote.Entries[0].Credential["claudeAiOauth"])["accessToken"] = "remote-new-token"
	r, err := s.ApplySync(remote)
	if err != nil || r.Updated != 1 {
		t.Fatalf("update: %+v %v", r, err)
	}
	doc, err := s.ProfileCredential(p.Provider, p.ID)
	if err != nil || str(obj(doc["claudeAiOauth"])["accessToken"]) != "remote-new-token" {
		t.Fatal("remote token update was not applied")
	}
	profiles := s.List()
	if len(profiles) != 1 || profiles[0].Name != "Renamed on laptop" || profiles[0].Active {
		t.Fatal("name update or actual active-account detection failed")
	}
	deleted := Backup{Version: 1, Deleted: map[string]int64{backupIdentity(remote.Entries[0]): time.Now().Add(2 * time.Second).UnixNano()}}
	r, err = s.ApplySync(deleted)
	if err != nil || r.Removed != 1 || len(s.List()) != 0 {
		t.Fatalf("delete: %+v %v", r, err)
	}
	if _, err := os.Stat(s.CredentialPath(p.Provider, p.ID)); !os.IsNotExist(err) {
		t.Fatal("deleted saved credential file remains")
	}
	s = Open()
	r, err = s.ApplySync(old)
	if err != nil || r.Added != 0 || len(s.List()) != 0 {
		t.Fatal("an offline stale device resurrected a deleted account")
	}
}

func TestAccountSyncProtectsTheLiveSignIn(t *testing.T) {
	s, p := syncStore(t)
	s.active[p.Provider] = p.ID
	live := filepath.Join(os.Getenv("HOME"), ".claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(live), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, []byte("live-agent-credential-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(s.CredentialPath(p.Provider, p.ID))
	remote, _ := s.Snapshot()
	remote.Entries[0].ModifiedAt = time.Now().Add(time.Second).UnixNano()
	obj(remote.Entries[0].Credential["claudeAiOauth"])["accessToken"] = "new-remote-token"
	r, err := s.ApplySync(remote)
	if err != nil || r.Protected != 1 {
		t.Fatalf("protection: %+v %v", r, err)
	}
	after, _ := os.ReadFile(s.CredentialPath(p.Provider, p.ID))
	if !bytes.Equal(before, after) {
		t.Fatal("current account backup was replaced during a live session")
	}
	remote.Deleted = map[string]int64{backupIdentity(remote.Entries[0]): time.Now().Add(2 * time.Second).UnixNano()}
	r, err = s.ApplySync(remote)
	if err != nil || r.Protected != 1 || len(s.List()) != 1 {
		t.Fatal("remote deletion removed the currently used account")
	}
	actual, _ := os.ReadFile(live)
	if string(actual) != "live-agent-credential-fixture" {
		t.Fatal("sync wrote the agent's live sign-in")
	}
	delete(s.active, p.Provider)
	r, err = s.ApplySync(remote)
	if err != nil || r.Removed != 1 {
		t.Fatal("deletion did not finish after switching away from the account")
	}
}

func TestAccountSyncMergesConcurrentRenameAndTokenRefresh(t *testing.T) {
	base := backupFixture()
	rename := backupFixture()
	rename.Entries[0].Name = "Laptop"
	rename.Entries[0].NameModifiedAt = 300
	refresh := backupFixture()
	refresh.Entries[0].ModifiedAt = 400
	obj(refresh.Entries[0].Credential["claudeAiOauth"])["accessToken"] = "refreshed"
	a := MergeSync(base, rename, refresh)
	b := MergeSync(refresh, rename, base)
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	if !bytes.Equal(aj, bj) {
		t.Fatal("merge depends on device listing order")
	}
	for _, e := range a.Entries {
		if e.Provider == "claude" && (e.Name != "Laptop" || str(obj(e.Credential["claudeAiOauth"])["accessToken"]) != "refreshed") {
			t.Fatal("concurrent rename or refresh was lost")
		}
	}
}

// TestQuotaDiscoveryRestoresDeletedLiveAccountAndSyncKeepsIt pins the
// tombstone rule: a deletion stops sync from filing a removed copy back,
// but it must not hide the sign-in this device still uses. The refresh
// re-adds that account and drops the tombstone, and the profile's stamp
// then outranks the stale deletion snapshot so sync cannot retire it again.
func TestQuotaDiscoveryRestoresDeletedLiveAccountAndSyncKeepsIt(t *testing.T) {
	s, p := syncStore(t)
	doc, err := s.ProfileCredential(p.Provider, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(doc)
	write(t, os.Getenv("HOME"), ".claude/.credentials.json", string(raw))
	if err := s.RemoveAll(); err != nil {
		t.Fatal(err)
	}
	deleted, _ := s.Snapshot()
	s = Open()
	profiles, err := s.Reconcile(quota.Discover(false))
	if err != nil || len(profiles) != 1 {
		t.Fatalf("quota discovery did not restore the live account: %+v %v", profiles, err)
	}
	if len(s.data.Deleted) != 0 {
		t.Fatalf("the tombstone survived the live login: %v", s.data.Deleted)
	}
	if _, err := s.Add(p.Provider, doc, p.Kind); err != nil {
		t.Fatal(err)
	}
	r, err := s.ApplySync(deleted)
	if err != nil || r.Removed != 0 || len(s.List()) != 1 {
		t.Fatalf("a stale deletion snapshot retired the restored account: %+v %v", r, err)
	}
}

// TestRemoveAllKeepsTheAccountInUse pins the occupied-account rule: the
// sign-in an agent holds is captured again by the next refresh, so removing
// its copy would only undo itself. Everything else goes, with a tombstone.
func TestRemoveAllKeepsTheAccountInUse(t *testing.T) {
	h := fixture(t)
	write(t, h, ".claude/.credentials.json", claudeDoc("live@example.com", "org-1", "a1", "r1"))
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reconcile(quota.Discover(false)); err != nil {
		t.Fatal(err)
	}
	var spareDoc map[string]any
	if err := json.Unmarshal([]byte(claudeDoc("spare@example.com", "org-2", "a2", "r2")), &spareDoc); err != nil {
		t.Fatal(err)
	}
	spare, err := s.Add("claude", spareDoc, "file")
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.Reconcile(quota.Discover(false))
	if err != nil || len(live) != 2 {
		t.Fatalf("setup: %+v %v", live, err)
	}
	inUse := ""
	for _, p := range live {
		if p.Active {
			inUse = p.ID
		}
	}
	if inUse == "" || inUse == spare.ID {
		t.Fatalf("no live account bound: %+v", live)
	}
	if err := s.RemoveAll(); err != nil {
		t.Fatal(err)
	}
	kept := s.List()
	if len(kept) != 1 || kept[0].ID != inUse {
		t.Fatalf("remove all did not keep the account in use: %+v", kept)
	}
	if _, err := os.Stat(s.CredentialPath("claude", spare.ID)); !os.IsNotExist(err) {
		t.Fatal("the spare account's saved copy survived")
	}
	if s.data.Deleted["claude/"+spare.ID] == 0 {
		t.Fatal("the removed account was not tombstoned for sync")
	}
}

func TestAccountSyncStableIdentityAndReadd(t *testing.T) {
	opaque := Backup{Version: 1, Entries: []BackupEntry{
		{Provider: "codex", ModifiedAt: 1, Credential: map[string]any{"tokens": map[string]any{"access_token": "one"}}},
		{Provider: "codex", ModifiedAt: 2, Credential: map[string]any{"tokens": map[string]any{"access_token": "two"}}},
	}}
	if n := len(MergeBackups(opaque).Entries); n != 2 {
		t.Fatalf("file merge dropped opaque credentials: %d", n)
	}

	s, first := syncStore(t)
	second, err := s.Add("claude", map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "other@example.test", "accessToken": "other-access", "refreshToken": "other-refresh"}}, "file")
	if err != nil {
		t.Fatal(err)
	}
	local, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var remoteEntries []BackupEntry
	for _, e := range local.Entries {
		if e.Provider == first.Provider && str(obj(e.Credential["claudeAiOauth"])["emailAddress"]) == first.Email {
			remoteEntries = append(remoteEntries, e)
		}
	}
	r, err := s.ApplySync(Backup{Version: 1, Entries: remoteEntries})
	if err != nil || r.Removed != 0 || len(s.List()) != 2 {
		t.Fatalf("absence deleted an account the user never removed: %+v %v", r, err)
	}

	if err := s.Remove("claude", second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("claude", map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "other@example.test", "accessToken": "restored-access", "refreshToken": "other-refresh"}}, "file"); err != nil {
		t.Fatal(err)
	}
	stale := Backup{Version: 1, Deleted: map[string]int64{syncIdentity(BackupEntry{Provider: "claude", Credential: map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "other@example.test", "accessToken": "other-access", "refreshToken": "other-refresh"}}}): 1}}
	r, err = s.ApplySync(stale)
	if err != nil || r.Removed != 0 {
		t.Fatalf("re-added account lost to an older tombstone: %+v %v", r, err)
	}
	found := false
	for _, p := range s.List() {
		if p.Email == "other@example.test" {
			found = true
		}
	}
	if !found {
		t.Fatal("re-added account was not kept")
	}
}

func TestAccountSyncMatchesStableIdentity(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	p, err := s.Add("codex", map[string]any{"tokens": map[string]any{"access_token": "one"}}, "file")
	if err != nil {
		t.Fatal(err)
	}
	s.data.Profiles[0].StableID = "codex@example.test"
	s.data.Profiles[0].Email = "codex@example.test"
	before, err := s.Snapshot()
	if err != nil || len(before.Entries) != 1 {
		t.Fatalf("file snapshot: %v", err)
	}
	if len(Syncable(before).Entries) != 0 {
		t.Fatal("sync snapshot published an account without a stable identity claim")
	}
	remote := Backup{Version: 1, Entries: []BackupEntry{{
		Provider:   "codex",
		ModifiedAt: time.Now().Add(time.Second).UnixNano(),
		Credential: map[string]any{"tokens": map[string]any{"access_token": "two"}, "email": "codex@example.test"},
	}}}
	r, err := s.ApplySync(remote)
	if err != nil || r.Added != 0 || r.Updated != 1 || len(s.List()) != 1 {
		t.Fatalf("stable identity was not matched in place: %+v %v", r, err)
	}
	doc, err := s.ProfileCredential("codex", p.ID)
	if err != nil || str(obj(doc["tokens"])["access_token"]) != "two" {
		t.Fatal("matched account did not take the newer credential")
	}
}

// An agent can blank a saved copy's identity fields (Claude does when it signs
// out), leaving this device unable to derive the record's sync key. The
// incoming entry still derives the same profile ID, so the sync must adopt it
// instead of calling the copy's own file a foreign conflict and telling the
// user to restart.
func TestAccountSyncAdoptsClaimlessCopyOfTheSameRecord(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	blanked, err := s.Add("claude", map[string]any{
		"claudeAiOauth": map[string]any{"emailAddress": "blank@example.test", "accessToken": "old", "refreshToken": "old-r"},
	}, "file")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.Add("claude", map[string]any{
		"claudeAiOauth": map[string]any{"emailAddress": "other@example.test", "accessToken": "a2", "refreshToken": "r2"},
	}, "file")
	if err != nil {
		t.Fatal(err)
	}
	s.active["claude"] = other.ID // the blanked copy is not the one in use
	if err := os.WriteFile(s.CredentialPath("claude", blanked.ID), []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":""}}`), 0600); err != nil {
		t.Fatal(err)
	}
	remote := Backup{Version: 1, Entries: []BackupEntry{{
		Provider:   "claude",
		ModifiedAt: time.Now().Add(time.Minute).UnixNano(),
		Credential: map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "blank@example.test", "accessToken": "new", "refreshToken": "new-r"}},
	}}}
	r, err := s.ApplySync(remote)
	if err != nil {
		t.Fatalf("claimless copy was treated as a conflict: %v", err)
	}
	if r.Updated != 1 || r.Added != 0 || len(s.List()) != 2 {
		t.Fatalf("result %+v, profiles %d", r, len(s.List()))
	}
	doc, err := s.ProfileCredential("claude", blanked.ID)
	if err != nil || str(obj(doc["claudeAiOauth"])["accessToken"]) != "new" {
		t.Fatal("adopted record did not take the incoming credential")
	}
}

// A file at the incoming entry's path that no saved record claims is a leftover
// from an interrupted import, not a saved copy in use: keep it aside and let
// the entry have the ID instead of failing the whole sync.
func TestAccountSyncTakesOverAnOrphanFile(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	remote := Backup{Version: 1, Entries: []BackupEntry{{
		Provider:   "claude",
		ModifiedAt: time.Now().UnixNano(),
		Credential: map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "orphan@example.test", "accessToken": "new", "refreshToken": "new-r"}},
	}}}
	id := credentialid.Of("claude", remote.Entries[0].Credential)
	path := s.credentialPath("claude", profileID("claude", id, remote.Entries[0].Credential, docHash(remote.Entries[0].Credential)))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessToken":"leftover"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := s.ApplySync(remote)
	if err != nil {
		t.Fatalf("orphan file failed the sync: %v", err)
	}
	if r.Added != 1 {
		t.Fatalf("result %+v", r)
	}
	doc, err := s.ProfileCredential("claude", s.List()[0].ID)
	if err != nil || str(obj(doc["claudeAiOauth"])["accessToken"]) != "new" {
		t.Fatal("orphan file was not replaced by the incoming record")
	}
	if matches, _ := filepath.Glob(path + ".orphan-*"); len(matches) != 1 {
		t.Fatalf("orphan file was not kept aside: %v", matches)
	}
}

// A saved record whose own copy is unreadable has no sync key, so an incoming
// entry deriving its ID used to be filed as a second record under the same ID:
// the list then shows one account twice and one row hides the other.
func TestAccountSyncRestoresAnUnreadableRecordInsteadOfDuplicatingIt(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	p, err := s.Add("claude", map[string]any{
		"claudeAiOauth": map[string]any{"emailAddress": "lost@example.test", "accessToken": "old", "refreshToken": "old-r"},
	}, "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.CredentialPath("claude", p.ID)); err != nil {
		t.Fatal(err)
	}
	remote := Backup{Version: 1, Entries: []BackupEntry{{
		Provider:   "claude",
		ModifiedAt: time.Now().Add(time.Minute).UnixNano(),
		Credential: map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "lost@example.test", "accessToken": "new", "refreshToken": "new-r"}},
	}}}
	r, err := s.ApplySync(remote)
	if err != nil {
		t.Fatalf("restoring an unreadable record: %v", err)
	}
	if r.Added != 0 || r.Updated != 1 {
		t.Fatalf("result %+v", r)
	}
	seen := map[string]int{}
	for _, profile := range s.List() {
		seen[profile.Provider+"/"+profile.ID]++
	}
	for key, count := range seen {
		if count != 1 {
			t.Fatalf("%s is listed %d times", key, count)
		}
	}
	doc, err := s.ProfileCredential("claude", p.ID)
	if err != nil || str(obj(doc["claudeAiOauth"])["accessToken"]) != "new" {
		t.Fatal("restored record did not take the incoming credential")
	}
}

// A device that stamped raw UserStatus bytes into the email slot syncs that
// blob. It cannot name an account: filing it creates a record nothing can
// match, and every retry repeats it (the observed loop produced a fresh
// orphaned file on each auto-sync).
func TestAccountSyncIgnoresAnEntryWhoseIdentityIsBinaryNoise(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	noise := "edevin-synthetic-apikey$account-EXAMPLEnotarealid000\x12\x0bdevin.admin\x1a\x0bDevin Admin"
	entry := BackupEntry{
		Provider:   "devin",
		ModifiedAt: time.Now().UnixNano(),
		Credential: map[string]any{"email": noise, "org_id": "org-team", "account_id": "account-one", "windsurf_api_key": "devin-session-token$one"},
	}
	if got := Syncable(Backup{Version: 1, Entries: []BackupEntry{entry}}).Entries; len(got) != 0 {
		t.Fatalf("a binary identity was published: %d entries", len(got))
	}
	r, err := s.ApplySync(Backup{Version: 1, Entries: []BackupEntry{entry}})
	if err != nil {
		t.Fatalf("poisoned entry failed the sync: %v", err)
	}
	if r.Added != 0 || len(s.List()) != 0 {
		t.Fatalf("result %+v, profiles %d", r, len(s.List()))
	}
	if files, _ := filepath.Glob(filepath.Join(s.dir, "accounts", "*", "*.json*")); len(files) != 0 {
		t.Fatalf("poisoned entry wrote files: %v", files)
	}
}

func claudePreciseDoc(email, org, account, access, refresh string) map[string]any {
	return map[string]any{
		"claudeAiOauth": map[string]any{
			"emailAddress": email, "accessToken": access,
			"refreshToken": refresh, "subscriptionType": "max",
		},
		"oauthAccount": map[string]any{
			"emailAddress": email, "organizationUuid": org, "accountUuid": account,
		},
	}
}

func TestMergeSyncFoldsIdentityPrecision(t *testing.T) {
	email := "same@example.test"
	bare := map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "old-access", "refreshToken": "old-refresh",
	}}
	rich := claudePreciseDoc(email, "org-1", "acct-1", "new-access", "new-refresh")
	merged := MergeSync(
		Backup{Version: 1, Entries: []BackupEntry{{Provider: "claude", Credential: bare, ModifiedAt: 10}}},
		Backup{Version: 1, Entries: []BackupEntry{{Provider: "claude", Credential: rich, ModifiedAt: 20}}},
	)
	if len(merged.Entries) != 1 {
		t.Fatalf("identity precision forked the account: %+v", merged.Entries)
	}
	if got := str(obj(merged.Entries[0].Credential["claudeAiOauth"])["accessToken"]); got != "new-access" {
		t.Fatalf("newer credential lost in precision merge: %q", got)
	}
}

func TestMergeSyncKeepsAmbiguousBareEmailSeparate(t *testing.T) {
	email := "same@example.test"
	bare := map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "bare-access", "refreshToken": "bare-refresh",
	}}
	org1 := claudePreciseDoc(email, "org-1", "acct-1", "access-1", "refresh-1")
	org2 := claudePreciseDoc(email, "org-2", "acct-2", "access-2", "refresh-2")
	merged := MergeSync(Backup{Version: 1, Entries: []BackupEntry{
		{Provider: "claude", Credential: bare, ModifiedAt: 10},
		{Provider: "claude", Credential: org1, ModifiedAt: 20},
		{Provider: "claude", Credential: org2, ModifiedAt: 30},
	}})
	if len(merged.Entries) != 3 {
		t.Fatalf("ambiguous bare email was merged without enough evidence: %+v", merged.Entries)
	}
}

func TestAccountSyncMatchesMorePreciseIdentityWithoutDuplicating(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	email := "same@example.test"
	bare := map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "old-access", "refreshToken": "old-refresh",
	}}
	p, err := s.Add("claude", bare, "file")
	if err != nil {
		t.Fatal(err)
	}
	rich := claudePreciseDoc(email, "org-1", "acct-1", "new-access", "new-refresh")
	remote := Backup{Version: 1, Entries: []BackupEntry{{Provider: "claude", Credential: rich, ModifiedAt: time.Now().Add(time.Second).UnixNano()}}}
	r, err := s.ApplySync(remote)
	if err != nil {
		t.Fatal(err)
	}
	if r.Added != 0 || r.Updated != 1 {
		t.Fatalf("precise identity should update the local copy, not add another: %+v", r)
	}
	profiles := s.List()
	if len(profiles) != 1 {
		t.Fatalf("precise identity duplicated the account: %+v", profiles)
	}
	if profiles[0].StableID != email+"|acct-1" {
		t.Fatalf("profile did not adopt richer identity: %+v", profiles[0])
	}
	doc, err := s.ProfileCredential(p.Provider, p.ID)
	if err != nil || str(obj(doc["claudeAiOauth"])["accessToken"]) != "new-access" {
		t.Fatalf("local credential was not replaced in place: %+v %v", doc, err)
	}
}

func TestAccountSyncProtectsActiveAcrossIdentityPrecision(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	email := "same@example.test"
	bare := map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "local-access", "refreshToken": "local-refresh",
	}}
	p, err := s.Add("claude", bare, "file")
	if err != nil {
		t.Fatal(err)
	}
	s.active[p.Provider] = p.ID
	rich := claudePreciseDoc(email, "org-1", "acct-1", "remote-access", "remote-refresh")
	remote := Backup{Version: 1, Entries: []BackupEntry{{Provider: "claude", Credential: rich, ModifiedAt: time.Now().Add(time.Second).UnixNano()}}}
	r, err := s.ApplySync(remote)
	if err != nil {
		t.Fatal(err)
	}
	if r.Protected != 1 || r.Added != 0 {
		t.Fatalf("active local sign-in was not protected across identity precision: %+v", r)
	}
	if len(s.List()) != 1 {
		t.Fatalf("protected remote copy became a duplicate: %+v", s.List())
	}
	doc, err := s.ProfileCredential(p.Provider, p.ID)
	if err != nil || str(obj(doc["claudeAiOauth"])["accessToken"]) != "local-access" {
		t.Fatalf("active local credential was replaced: %+v %v", doc, err)
	}
}

// One Devin account signed in on two devices. Each CLI minted its own session
// token and kept whichever organization it had selected, so under an
// organization-scoped key the two copies were different accounts and every
// sync filed the other device's copy as a second row under the same email.
func TestAccountSyncMergesDevinLoginCapturedInDifferentOrganizations(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	email := "same@example.test"
	here, err := s.Add("devin", NormalizeDevinDocument(map[string]any{
		"windsurf_api_key": "devin-session-token$here", "org_id": "org-a", "email": email,
	}), "file")
	if err != nil {
		t.Fatal(err)
	}
	local, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	there := Syncable(Backup{Version: 1, Entries: []BackupEntry{{Provider: "devin", ModifiedAt: time.Now().Add(time.Second).UnixNano(),
		Credential: NormalizeDevinDocument(map[string]any{"windsurf_api_key": "devin-session-token$there", "org_id": "org-b", "email": email})}}})
	merged := MergeSync(Syncable(local), there)
	if len(merged.Entries) != 1 {
		t.Fatalf("one account merged into %d entries: %+v", len(merged.Entries), merged.Entries)
	}
	r, err := s.ApplySync(merged)
	if err != nil {
		t.Fatal(err)
	}
	if r.Added != 0 || r.Updated != 1 {
		t.Fatalf("the other device's copy became another account: %+v", r)
	}
	if profiles := s.List(); len(profiles) != 1 || profiles[0].ID != here.ID {
		t.Fatalf("profiles after sync: %+v", profiles)
	}
	doc, err := s.ProfileCredential("devin", here.ID)
	if err != nil || quota.DevinAPIKey(doc) != "devin-session-token$there" || quota.DevinOrg(doc) != "org-b" {
		t.Fatalf("the newer sign-in was not applied in place: %v", err)
	}
}

// One Claude account signed in on two devices. This device's copy was
// enriched from .claude.json and carries the organization in oauthAccount;
// the other device captured Claude Code's own file, which keeps
// organizationUuid inside claudeAiOauth. Under the organization-bearing key
// the two shapes keyed email|org|account beside email|account — and a third
// device with another organization selected keyed differently again — so
// the sync merge and the local fold both kept them as two accounts and the
// roster listed one sign-in twice. The organization is the capturing
// device's state, not a claim of who signed in.
func TestAccountSyncMergesClaudeLoginCapturedInDifferentOrganizationShapes(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	email := "same@example.test"
	here, err := s.Add("claude", map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "access-here", "refreshToken": "refresh-here", "subscriptionType": "max"},
		"email":         email,
		"oauthAccount": map[string]any{
			"emailAddress": email, "organizationUuid": "org-a", "accountUuid": "acct-1",
		},
	}, "file")
	if err != nil {
		t.Fatal(err)
	}
	local, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	there := Syncable(Backup{Version: 1, Entries: []BackupEntry{{Provider: "claude", ModifiedAt: time.Now().Add(time.Second).UnixNano(),
		Credential: map[string]any{
			"claudeAiOauth": map[string]any{
				"accessToken": "access-there", "refreshToken": "refresh-there",
				"emailAddress": email, "accountUuid": "acct-1", "organizationUuid": "org-b",
			},
		}}}})
	merged := MergeSync(Syncable(local), there)
	if len(merged.Entries) != 1 {
		t.Fatalf("one account merged into %d entries: %+v", len(merged.Entries), merged.Entries)
	}
	r, err := s.ApplySync(merged)
	if err != nil {
		t.Fatal(err)
	}
	if r.Added != 0 || r.Updated != 1 {
		t.Fatalf("the other device's copy became another account: %+v", r)
	}
	if profiles := s.List(); len(profiles) != 1 || profiles[0].ID != here.ID {
		t.Fatalf("profiles after sync: %+v", profiles)
	}
	doc, err := s.ProfileCredential("claude", here.ID)
	if err != nil || str(obj(doc["claudeAiOauth"])["refreshToken"]) != "refresh-there" {
		t.Fatalf("the newer sign-in was not applied in place: %v", err)
	}
}
