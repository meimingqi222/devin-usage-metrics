package accounts

import (
	"os"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
)

func TestAccountSyncDoesNotRecoverAmbiguousBareEmailWorkspace(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	email := "same@example.test"
	for _, org := range []string{"org-1", "org-2"} {
		if _, err := s.Add("claude", claudePreciseDoc(email, org, "acct-"+org, "access-"+org, "refresh-"+org), "file"); err != nil {
			t.Fatal(err)
		}
	}
	bareDoc := map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "bare-access", "refreshToken": "bare-refresh",
	}}
	bareID := profileID("claude", credentialid.Of("claude", bareDoc), bareDoc, docHash(bareDoc))
	bareProfile := Profile{ID: bareID, Provider: "claude", Kind: "file", Label: email, Email: email, StableID: email, CreatedAt: 1, ModifiedAt: 1}
	s.mu.Lock()
	s.data.Profiles = append(s.data.Profiles, bareProfile)
	if err := s.saveLocked(); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	remote := Backup{Version: 1, Entries: []BackupEntry{{Provider: "claude", Credential: bareDoc, ModifiedAt: time.Now().Add(time.Second).UnixNano()}}}
	if _, err := s.ApplySync(remote); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.CredentialPath("claude", bareID)); !os.IsNotExist(err) {
		t.Fatalf("ambiguous bare email restored an arbitrary workspace copy: %v", err)
	}
}
