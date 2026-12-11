package accounts

import (
	"os"
	"testing"
	"time"
)

func TestAccountSyncDoesNotRecoverAmbiguousBareEmailWorkspace(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	email := "same@example.test"
	org1, err := s.Add("claude", claudePreciseDoc(email, "org-1", "acct-org-1", "access-org-1", "refresh-org-1"), "file")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("claude", claudePreciseDoc(email, "org-2", "acct-org-2", "access-org-2", "refresh-org-2"), "file"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.CredentialPath("claude", org1.ID)); err != nil {
		t.Fatal(err)
	}
	bareDoc := map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "bare-access", "refreshToken": "bare-refresh",
	}}
	remote := Backup{Version: 1, Entries: []BackupEntry{{Provider: "claude", Credential: bareDoc, ModifiedAt: time.Now().Add(time.Second).UnixNano()}}}
	if _, err := s.ApplySync(remote); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.CredentialPath("claude", org1.ID)); !os.IsNotExist(err) {
		t.Fatalf("ambiguous bare email restored an arbitrary workspace copy: %v", err)
	}
}

func TestAccountSyncExactBareEmailRefreshesDespiteWorkspaces(t *testing.T) {
	fixture(t)
	s := Open()
	if err := s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	email := "same@example.test"
	bare, err := s.Add("claude", map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "old-access", "refreshToken": "shared-refresh",
	}}, "file")
	if err != nil {
		t.Fatal(err)
	}
	for _, org := range []string{"org-1", "org-2"} {
		if _, err := s.Add("claude", claudePreciseDoc(email, org, "acct-"+org, "access-"+org, "refresh-"+org), "file"); err != nil {
			t.Fatal(err)
		}
	}
	remoteDoc := map[string]any{"claudeAiOauth": map[string]any{
		"emailAddress": email, "accessToken": "new-access", "refreshToken": "shared-refresh",
	}}
	remote := Backup{Version: 1, Entries: []BackupEntry{{Provider: "claude", Credential: remoteDoc, ModifiedAt: time.Now().Add(time.Second).UnixNano()}}}
	r, err := s.ApplySync(remote)
	if err != nil {
		t.Fatal(err)
	}
	if r.Updated != 1 {
		t.Fatalf("exact bare-email sign-in did not receive the synced refresh: %+v", r)
	}
	doc, err := s.ProfileCredential("claude", bare.ID)
	if err != nil || str(obj(doc["claudeAiOauth"])["accessToken"]) != "new-access" {
		t.Fatalf("exact bare-email credential stayed stale: %+v %v", doc, err)
	}
}
