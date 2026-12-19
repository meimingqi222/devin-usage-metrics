package syncclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/accounts"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

// Fixture keys use the production master-key shape (unpadded base64url of 32
// bytes) so sync tests exercise the high-entropy envelope path rather than
// the human-password stretch. They are deliberately repetitive — no real key
// looks like this. Human-password envelopes remain covered in the accounts
// package tests and the rotation test below.
const accountTestPassword = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
const accountOtherKey = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"

type accountServerFixture struct {
	mu              sync.Mutex
	objects         map[string][]byte
	writes, deletes int
	capable         bool
	noV2            bool
	failV2          bool
	noDevices       bool
}

func (s *accountServerFixture) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/v1/capabilities":
		if !s.capable {
			http.NotFound(w, r)
			return
		}
		switch {
		case s.noV2:
			io.WriteString(w, `{"account_backups":1}`)
		case s.noDevices:
			io.WriteString(w, `{"account_backups":1,"account_backups_v2":1}`)
		default:
			io.WriteString(w, `{"account_backups":1,"account_backups_v2":1,"account_devices":1}`)
		}
	case r.URL.Path == "/v1/objects":
		names := []string{}
		for name := range s.objects {
			names = append(names, name)
		}
		json.NewEncoder(w).Encode(names)
	case strings.HasPrefix(r.URL.Path, "/v1/objects/"):
		name := strings.TrimPrefix(r.URL.Path, "/v1/objects/")
		if r.Method == "PUT" {
			if s.failV2 && strings.HasPrefix(name, accountV2Prefix) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			s.objects[name], _ = io.ReadAll(r.Body)
			s.writes++
			w.WriteHeader(http.StatusNoContent)
		} else if r.Method == "DELETE" {
			delete(s.objects, name)
			s.deletes++
			w.WriteHeader(http.StatusNoContent)
		} else if raw, ok := s.objects[name]; ok {
			w.Write(raw)
		} else {
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func accountSyncDevice(t *testing.T, base, id string) (*accounts.Store, string) {
	t.Helper()
	setup(t)
	if err := atomic("device.json", []byte(`{"id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(Config{true, base}); err != nil {
		t.Fatal(err)
	}
	if err := saveSession(session{"token", "fixture-user", time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	scope, err := AccountSyncScope()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveAccountSyncConfig(AccountSyncConfig{Enabled: true, Scope: scope}); err != nil {
		t.Fatal(err)
	}
	store := accounts.Open()
	if err := store.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	return store, scope
}

func addSyncAccount(t *testing.T, store *accounts.Store, email, access string) {
	t.Helper()
	_, err := store.Add("claude", map[string]any{"claudeAiOauth": map[string]any{"emailAddress": email, "accessToken": access, "refreshToken": "private-refresh"}}, "file")
	if err != nil {
		t.Fatal(err)
	}
}

func TestAccountSyncWorksWithUsageSyncDisabled(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	server := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer server.Close()
	store, scope := accountSyncDevice(t, server.URL, "independent-sync-device")
	if err := SaveConfig(Config{Enabled: false, APIURL: server.URL}); err != nil {
		t.Fatal(err)
	}
	if current, err := AccountSyncScope(); err != nil || current != scope {
		t.Fatal("disabling usage sync invalidated account sign-in")
	}
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	if ReadConfig().Enabled {
		t.Fatal("account sync enabled usage sync")
	}
	if err := SaveAccountSyncConfig(AccountSyncConfig{}); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); !errors.Is(err, ErrSyncReenabled) {
		t.Fatal("account sync bypassed its own consent")
	}
	if err := saveSession(session{"token", "fixture-user", time.Now().Add(-time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	if _, err := AccountSyncScope(); !errors.Is(err, ErrNotSignedIn) {
		t.Fatal("expired sign-in was accepted")
	}
}

func TestEncryptedAccountSyncTwoDevicesAndWrongPassword(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	first, scope := accountSyncDevice(t, ts.URL, "device-one")
	firstRoot := os.Getenv("APPDATA")
	addSyncAccount(t, first, "first@example.test", "private-first-token")
	if _, err := SyncAccounts(context.Background(), first, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	second, scope := accountSyncDevice(t, ts.URL, "device-two")
	secondRoot := os.Getenv("APPDATA")
	addSyncAccount(t, second, "second@example.test", "private-second-token")
	result, err := SyncAccounts(context.Background(), second, accountTestPassword, scope, "")
	if err != nil || result.Added != 1 || len(second.List()) != 2 {
		t.Fatalf("second device: added=%d error=%v", result.Added, err)
	}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, firstRoot)
	}
	result, err = SyncAccounts(context.Background(), first, accountTestPassword, scope, "")
	if err != nil || result.Added != 1 || len(first.List()) != 2 {
		t.Fatalf("first device: added=%d error=%v", result.Added, err)
	}
	var firstID string
	for _, p := range first.List() {
		if p.Email == "first@example.test" {
			firstID = p.ID
		}
	}
	if err := first.Rename("claude", firstID, "Laptop account"); err != nil {
		t.Fatal(err)
	}
	addSyncAccount(t, first, "first@example.test", "private-updated-token")
	if _, err := SyncAccounts(context.Background(), first, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, secondRoot)
	}
	result, err = SyncAccounts(context.Background(), second, accountTestPassword, scope, "")
	if err != nil || result.Updated != 1 {
		t.Fatalf("updated account not synchronized: %+v %v", result, err)
	}
	for _, p := range second.List() {
		if p.Email == "first@example.test" {
			if p.Name != "Laptop account" {
				t.Fatal("renamed account not synchronized")
			}
			doc, e := second.ProfileCredential(p.Provider, p.ID)
			if e != nil || doc["claudeAiOauth"].(map[string]any)["accessToken"] != "private-updated-token" {
				t.Fatal("updated credential not synchronized")
			}
		}
	}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, firstRoot)
	}
	if err := first.Remove("claude", firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncAccounts(context.Background(), first, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, secondRoot)
	}
	result, err = SyncAccounts(context.Background(), second, accountTestPassword, scope, "")
	if err != nil || result.Removed != 1 || len(second.List()) != 1 {
		t.Fatalf("deleted account not synchronized: %+v %v", result, err)
	}
	cloud.mu.Lock()
	writes := cloud.writes
	for _, raw := range cloud.objects {
		for _, secret := range []string{"private-first-token", "private-second-token", "private-refresh", "@example.test", accountTestPassword} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Error("server received plaintext account data")
			}
		}
	}
	cloud.mu.Unlock()
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, secondRoot)
	}
	if _, err := SyncAccounts(context.Background(), second, accountOtherKey, scope, ""); !errors.Is(err, accounts.ErrBackupPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	cloud.mu.Lock()
	if cloud.writes != writes {
		t.Error("wrong password overwrote a remote backup")
	}
	cloud.mu.Unlock()
	for _, file := range []string{path("account-sync.json"), syncdiag.Path()} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"private-first-token", "private-second-token", "@example.test", accountTestPassword} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Error("local configuration or diagnostics leaked a secret")
			}
		}
	}
}

func TestAccountSyncRequiresConsentScopeAndServerCapability(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "device-one")
	addSyncAccount(t, store, "fixture@example.test", "private-token")
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err == nil || !strings.Contains(err.Error(), "update the sync server") {
		t.Fatalf("old server was accepted: %v", err)
	}
	if err := SaveAccountSyncConfig(AccountSyncConfig{}); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err == nil {
		t.Fatal("sync ran without consent")
	}
	if err := SaveAccountSyncConfig(AccountSyncConfig{Enabled: true, Scope: "other-scope"}); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err == nil {
		t.Fatal("sync crossed server/tenant scope")
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if cloud.writes != 0 {
		t.Fatal("unsupported or unauthorized sync uploaded credentials")
	}
}

func TestSyncAccountsPasswordRotation(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	const newPassword = "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	first, scope := accountSyncDevice(t, ts.URL, "device-one")
	firstRoot := os.Getenv("APPDATA")
	addSyncAccount(t, first, "first@example.test", "private-first-token")
	if _, err := SyncAccounts(context.Background(), first, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	second, scope := accountSyncDevice(t, ts.URL, "device-two")
	secondRoot := os.Getenv("APPDATA")
	addSyncAccount(t, second, "second@example.test", "private-second-token")
	if _, err := SyncAccounts(context.Background(), second, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	// The first device rotates: knowing the old password, it reads every
	// snapshot and publishes sealed with the new one.
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, firstRoot)
	}
	result, err := SyncAccounts(context.Background(), first, newPassword, scope, accountTestPassword)
	if err != nil || result.Unreadable != 0 {
		t.Fatalf("rotation: unreadable=%d error=%v", result.Unreadable, err)
	}
	// A device still on the old password keeps syncing its own data but sees
	// the rotated snapshot as unreadable.
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, secondRoot)
	}
	result, err = SyncAccounts(context.Background(), second, accountTestPassword, scope, "")
	if err != nil || result.Unreadable != 1 || len(second.List()) != 2 {
		t.Fatalf("stale device: unreadable=%d error=%v", result.Unreadable, err)
	}
	// Entering the new password finishes the rotation; the old one still opens
	// this device's own previous snapshot.
	result, err = SyncAccounts(context.Background(), second, newPassword, scope, accountTestPassword)
	if err != nil || result.Unreadable != 0 || len(second.List()) != 2 {
		t.Fatalf("rotation catch-up: unreadable=%d error=%v", result.Unreadable, err)
	}
	// Everything is sealed with the new password now.
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, firstRoot)
	}
	result, err = SyncAccounts(context.Background(), first, newPassword, scope, "")
	if err != nil || result.Unreadable != 0 {
		t.Fatalf("post-rotation: unreadable=%d error=%v", result.Unreadable, err)
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	for _, raw := range cloud.objects {
		if bytes.Contains(raw, []byte(accountTestPassword)) || bytes.Contains(raw, []byte(newPassword)) {
			t.Error("server received a password")
		}
	}
}

// TestSyncAccountsWrongPasswordReportsUnreadable pins that the
// ErrBackupPassword result still carries the unreadable-device count: the
// desktop surfaces it as the legacy-migration offer.
func TestSyncAccountsWrongPasswordReportsUnreadable(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	first, scope := accountSyncDevice(t, ts.URL, "device-one")
	addSyncAccount(t, first, "first@example.test", "private-first-token")
	if _, err := SyncAccounts(context.Background(), first, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	second, scope := accountSyncDevice(t, ts.URL, "device-two")
	addSyncAccount(t, second, "second@example.test", "private-second-token")
	if _, err := SyncAccounts(context.Background(), second, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	// The environment still points at the second device's config dir.
	result, err := SyncAccounts(context.Background(), second, accountOtherKey, scope, "")
	if !errors.Is(err, accounts.ErrBackupPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	if result.Unreadable != 2 {
		t.Fatalf("unreadable=%d, want 2", result.Unreadable)
	}
}

// TestSyncAccountsOwnStaleSnapshotIsNotUnreadable pins that this device's
// own previous snapshot — overwritten later in the same cycle — does not
// count as unreadable while another device's data comes through.
func TestSyncAccountsOwnStaleSnapshotIsNotUnreadable(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "device-one")
	addSyncAccount(t, store, "stale-own@example.test", "private-stale-token")
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	// A foreign device snapshot sealed with a different key.
	foreignRaw, err := accounts.SealBackup(accounts.Backup{Version: 1, Entries: []accounts.BackupEntry{{Provider: "claude", Name: "foreign@example.test", ModifiedAt: time.Now().UnixNano(), Credential: map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "foreign@example.test", "accessToken": "private-foreign-token"}}}}}, accountOtherKey)
	if err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	cloud.objects[accountV1Prefix+strings.Repeat("f", 64)+".json"] = foreignRaw
	cloud.mu.Unlock()
	// This device syncs with the foreign key: its own snapshot, still sealed
	// with the old key, is unreadable but is resealed this same cycle.
	result, err := SyncAccounts(context.Background(), store, accountOtherKey, scope, "")
	if err != nil {
		t.Fatalf("sync with a readable foreign snapshot failed: %v", err)
	}
	if result.Unreadable != 0 {
		t.Fatalf("own stale snapshot counted as unreadable: %d", result.Unreadable)
	}
}

func TestDeleteOwnAccountSnapshotAndUnreadable(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	first, scope := accountSyncDevice(t, ts.URL, "device-one")
	addSyncAccount(t, first, "first@example.test", "private-first-token")
	if _, err := SyncAccounts(context.Background(), first, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	second, scope := accountSyncDevice(t, ts.URL, "device-two")
	addSyncAccount(t, second, "second@example.test", "private-second-token")
	if _, err := SyncAccounts(context.Background(), second, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	stale, err := accounts.SealBackup(accounts.Backup{Version: 1}, "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")
	if err != nil {
		t.Fatal(err)
	}
	staleName := "accounts-v1-" + strings.Repeat("b", 64) + ".json"
	cloud.mu.Lock()
	cloud.objects[staleName] = stale
	cloud.mu.Unlock()
	if dropped, err := DropUnreadableAccountSnapshots(context.Background(), accountTestPassword, ""); err != nil || dropped != 1 {
		t.Fatalf("drop unreadable: dropped=%d err=%v", dropped, err)
	}
	cloud.mu.Lock()
	if _, ok := cloud.objects[staleName]; ok {
		t.Fatal("unreadable snapshot remains")
	}
	kept := len(cloud.objects)
	cloud.mu.Unlock()
	if kept != 4 {
		t.Fatalf("readable snapshots were deleted: %d", kept)
	}
	if err := DeleteAccountSnapshot(context.Background(), "v3-head-deadbeef.json"); err == nil {
		t.Fatal("usage object name was accepted")
	}
	ownNames, err := accountSnapshotNames()
	if err != nil {
		t.Fatal(err)
	}

	if err := DeleteOwnAccountSnapshotIfDisabled(context.Background()); err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	for _, own := range ownNames {
		if _, ok := cloud.objects[own]; !ok {
			t.Fatal("enabled sync still deleted this device snapshot")
		}
	}
	cloud.mu.Unlock()
	if err := SaveAccountSyncConfig(AccountSyncConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteOwnAccountSnapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	for _, own := range ownNames {
		if _, ok := cloud.objects[own]; ok {
			t.Fatal("this device's snapshot remains after DeleteOwn")
		}
	}
	if cloud.deletes < 3 {
		t.Fatalf("expected deletes, got %d", cloud.deletes)
	}
}

func TestDropForeignAccountSnapshots(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	first, scope := accountSyncDevice(t, ts.URL, "device-one")
	addSyncAccount(t, first, "first@example.test", "private-first-token")
	if _, err := SyncAccounts(context.Background(), first, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	second, scope := accountSyncDevice(t, ts.URL, "device-two")
	addSyncAccount(t, second, "second@example.test", "private-second-token")
	if _, err := SyncAccounts(context.Background(), second, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	dropped, err := DropForeignAccountSnapshots(context.Background())
	if err != nil || dropped != 2 {
		t.Fatalf("drop foreign: dropped=%d err=%v", dropped, err)
	}
	ownNames, err := accountSnapshotNames()
	if err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if len(cloud.objects) != 2 {
		t.Fatalf("want 2 snapshots, got %d", len(cloud.objects))
	}
	for _, own := range ownNames {
		if _, ok := cloud.objects[own]; !ok {
			t.Fatal("this device's snapshot was deleted")
		}
	}
}

func TestAccountSyncPublishesV1LegacyAndV2FullSnapshots(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "dual-version-device")
	claudeProfile, err := store.Add("claude", map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "legacy@example.com", "accessToken": "private-claude-access", "refreshToken": "private-claude-refresh"}}, "file")
	if err != nil {
		t.Fatal(err)
	}
	workbuddyProfile, err := store.Add("workbuddy", map[string]any{"email": "workbuddy@example.com", "uid": "workbuddy-user", "access_token": "private-workbuddy-access", "refresh_token": "private-workbuddy-refresh"}, "file")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}

	openBackups := func() (accounts.Backup, accounts.Backup) {
		t.Helper()
		cloud.mu.Lock()
		objects := make(map[string][]byte, len(cloud.objects))
		for name, raw := range cloud.objects {
			objects[name] = append([]byte(nil), raw...)
		}
		cloud.mu.Unlock()
		if len(objects) != 2 {
			t.Fatalf("want one v1 and one v2 object, got %d", len(objects))
		}
		var v1, v2 accounts.Backup
		for name, raw := range objects {
			b, err := accounts.OpenBackup(raw, accountTestPassword)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case strings.HasPrefix(name, accountV1Prefix):
				v1 = b
			case strings.HasPrefix(name, accountV2Prefix):
				v2 = b
			default:
				t.Fatalf("unexpected object %q", name)
			}
		}
		return v1, v2
	}
	providerSet := func(b accounts.Backup) map[string]bool {
		out := map[string]bool{}
		for _, entry := range b.Entries {
			out[entry.Provider] = true
		}
		return out
	}
	v1, v2 := openBackups()
	if got := providerSet(v1); !got["claude"] || got["workbuddy"] || len(got) != 1 {
		t.Fatalf("v1 providers: %+v", got)
	}
	if got := providerSet(v2); !got["claude"] || !got["workbuddy"] || len(got) != 2 {
		t.Fatalf("v2 providers: %+v", got)
	}

	if err := store.Remove("claude", claudeProfile.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Remove("workbuddy", workbuddyProfile.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	v1, v2 = openBackups()
	hasDeleted := func(b accounts.Backup, provider string) bool {
		for key := range b.Deleted {
			if strings.HasPrefix(key, provider+"/") {
				return true
			}
		}
		return false
	}
	if !hasDeleted(v1, "claude") || hasDeleted(v1, "workbuddy") {
		t.Fatalf("v1 tombstones: %+v", v1.Deleted)
	}
	if !hasDeleted(v2, "claude") || !hasDeleted(v2, "workbuddy") {
		t.Fatalf("v2 tombstones: %+v", v2.Deleted)
	}
}

func TestAccountSyncMergesLegacyV1AndNewProviderV2Snapshots(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "mixed-version-device")
	now := time.Now().UnixNano()
	legacy := accounts.Backup{Version: 1, Entries: []accounts.BackupEntry{{Provider: "claude", ModifiedAt: now, Credential: map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "old-client@example.com", "accessToken": "private-old-client-access", "refreshToken": "private-old-client-refresh"}}}}}
	legacyRaw, err := accounts.SealBackup(legacy, accountTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	full := accounts.Backup{Version: 1, Entries: []accounts.BackupEntry{{Provider: "workbuddy", ModifiedAt: now, Credential: map[string]any{"email": "new-client@example.com", "uid": "new-client-user", "access_token": "private-new-client-access", "refresh_token": "private-new-client-refresh"}}}}
	fullRaw, err := accounts.SealBackup(full, accountTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	cloud.objects[accountV1Prefix+strings.Repeat("a", 64)+".json"] = legacyRaw
	cloud.objects[accountV2Prefix+strings.Repeat("b", 64)+".json"] = fullRaw
	cloud.mu.Unlock()

	result, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 2 || len(store.List()) != 2 {
		t.Fatalf("mixed snapshots not imported: %+v error=%v", result, err)
	}
	seen := map[string]bool{}
	for _, p := range store.List() {
		seen[p.Provider] = true
	}
	if !seen["claude"] || !seen["workbuddy"] {
		t.Fatalf("mixed snapshot providers: %+v", seen)
	}

	ownNames, err := accountSnapshotNames()
	if err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	ownV2 := append([]byte(nil), cloud.objects[ownNames[1]]...)
	cloud.mu.Unlock()
	if len(ownV2) == 0 {
		t.Fatal("own v2 snapshot missing")
	}
	published, err := accounts.OpenBackup(ownV2, accountTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	providers := map[string]bool{}
	for _, entry := range published.Entries {
		providers[entry.Provider] = true
	}
	if !providers["claude"] || !providers["workbuddy"] {
		t.Fatalf("republished v2 providers: %+v", providers)
	}
}

func TestAccountSyncDeviceCapCountsVersionedObjectsTogether(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "device-cap-device")
	cloud.mu.Lock()
	for i := 0; i < 65; i++ {
		digest := hash([]byte("foreign-device-" + strconv.Itoa(i)))
		cloud.objects[accountV1Prefix+digest+".json"] = []byte("not encrypted")
		cloud.objects[accountV2Prefix+digest+".json"] = []byte("not encrypted")
	}
	cloud.mu.Unlock()
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); !errors.Is(err, ErrTooManyDevices) {
		t.Fatalf("65 dual-version devices: %v", err)
	}
}

func TestAccountSyncFallsBackToV1OnOlderServer(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true, noV2: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "v1-fallback-device")
	addSyncAccount(t, store, "legacy-fallback@example.com", "private-legacy-fallback")
	if _, err := store.Add("workbuddy", map[string]any{"email": "v2-waiting@example.com", "uid": "v2-waiting-user", "access_token": "private-v2-waiting-access", "refresh_token": "private-v2-waiting-refresh"}, "file"); err != nil {
		t.Fatal(err)
	}
	result, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, "")
	if err != nil {
		t.Fatal(err)
	}
	if !result.V2Unsupported {
		t.Fatal("v1-only server was not reported")
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if len(cloud.objects) != 1 {
		t.Fatalf("fallback wrote %d objects", len(cloud.objects))
	}
	for name, raw := range cloud.objects {
		if !strings.HasPrefix(name, accountV1Prefix) {
			t.Fatalf("fallback wrote unsupported object %q", name)
		}
		b, err := accounts.OpenBackup(raw, accountTestPassword)
		if err != nil {
			t.Fatal(err)
		}
		providers := map[string]bool{}
		for _, entry := range b.Entries {
			providers[entry.Provider] = true
		}
		if !providers["claude"] || providers["workbuddy"] {
			t.Fatalf("fallback v1 providers: %+v", providers)
		}
	}
}

func TestAccountSyncAppliesLegacyMergeWhenRedundantV2WriteFails(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true, failV2: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "legacy-quota-device")
	remote := accounts.Backup{Version: 1, Entries: []accounts.BackupEntry{{Provider: "claude", ModifiedAt: time.Now().UnixNano(), Credential: map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "remote-legacy@example.com", "accessToken": "private-remote-legacy-access", "refreshToken": "private-remote-legacy-refresh"}}}}}
	raw, err := accounts.SealBackup(remote, accountTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	cloud.objects[accountV1Prefix+strings.Repeat("c", 64)+".json"] = raw
	cloud.mu.Unlock()

	result, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Added != 1 || len(store.List()) != 1 {
		t.Fatalf("legacy merge was not applied: %+v", result)
	}
	ownNames, err := accountSnapshotNames()
	if err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if len(cloud.objects[ownNames[0]]) == 0 {
		t.Fatal("legacy snapshot was not written")
	}
	if len(cloud.objects[ownNames[1]]) != 0 {
		t.Fatal("failed redundant v2 snapshot unexpectedly exists")
	}
}

func TestAccountSyncReportsV2WriteFailureWhenItCarriesNewProviders(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true, failV2: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "v2-quota-device")
	if _, err := store.Add("workbuddy", map[string]any{"email": "v2-quota@example.com", "uid": "v2-quota-user", "access_token": "private-v2-quota-access", "refresh_token": "private-v2-quota-refresh"}, "file"); err != nil {
		t.Fatal(err)
	}
	_, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, "")
	var status APIStatusError
	if !errors.As(err, &status) || status.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("new-provider v2 write failure was hidden: %v", err)
	}
}

func TestSyncAccountsMergesIdentityPrecisionOnlyAfterAllDevices(t *testing.T) {
	email := "same@example.test"
	claudeBare := map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "bare-access", "refreshToken": "bare-refresh",
	}}
	claudeOrg := func(org, access string) map[string]any {
		return map[string]any{
			"claudeAiOauth": map[string]any{"emailAddress": email, "accessToken": access, "refreshToken": "refresh-" + org},
			"oauthAccount":  map[string]any{"emailAddress": email, "organizationUuid": org, "accountUuid": "acct-" + org},
		}
	}
	seal := func(provider string, doc map[string]any, modified int64) []byte {
		raw, err := accounts.SealBackup(accounts.Backup{Version: 1, Entries: []accounts.BackupEntry{{Provider: provider, Credential: doc, ModifiedAt: modified}}}, accountTestPassword)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	// Digest order is deliberate: org-1, then the newer bare-email copy, then
	// org-2. Folding while reading would lose org-1's context before org-2 arrives.
	cloud.objects[accountV2Prefix+strings.Repeat("0", 64)+".json"] = seal("claude", claudeOrg("org-1", "org1-access"), 10)
	cloud.objects[accountV2Prefix+strings.Repeat("1", 64)+".json"] = seal("claude", claudeBare, 20)
	cloud.objects[accountV2Prefix+strings.Repeat("2", 64)+".json"] = seal("claude", claudeOrg("org-2", "org2-access"), 30)
	server := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer server.Close()
	store, scope := accountSyncDevice(t, server.URL, "identity-precision-device")
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	profiles := store.List()
	if len(profiles) != 3 {
		t.Fatalf("bare email collapsed into a workspace before all devices were read: %+v", profiles)
	}
	for _, p := range profiles {
		doc, err := store.ProfileCredential(p.Provider, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		access := doc["claudeAiOauth"].(map[string]any)["accessToken"]
		switch p.StableID {
		case email:
			if access != "bare-access" {
				t.Fatalf("bare profile received workspace credential: %+v", p)
			}
		case email + "|acct-org-1":
			if access != "org1-access" {
				t.Fatalf("org-1 profile received another credential: %+v", p)
			}
		case email + "|acct-org-2":
			if access != "org2-access" {
				t.Fatalf("org-2 profile received another credential: %+v", p)
			}
		default:
			t.Fatalf("unexpected profile identity: %+v", p)
		}
	}
}

// TestDropUnreadableWithoutAnyReadableSnapshot pins the pairing semantics:
// the master key cannot be mistyped, so when nothing opens, the snapshots
// are legacy or corrupt by definition and the explicit drop removes them.
func TestDropUnreadableWithoutAnyReadableSnapshot(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	stale, err := accounts.SealBackup(accounts.Backup{Version: 1}, "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB")
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"a", "b"} {
		name := "accounts-v1-" + strings.Repeat(suffix, 64) + ".json"
		cloud.mu.Lock()
		cloud.objects[name] = stale
		cloud.mu.Unlock()
	}
	dropped, err := DropUnreadableAccountSnapshots(context.Background(), accountTestPassword, "")
	if err != nil || dropped != 2 {
		t.Fatalf("drop legacy-only snapshots: dropped=%d err=%v", dropped, err)
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if len(cloud.objects) != 0 {
		t.Fatalf("legacy snapshots remain: %d", len(cloud.objects))
	}
}
