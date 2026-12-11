package accounts

import "testing"

func TestMergeSyncKeepsTenantScopedSignInsSeparate(t *testing.T) {
	email := "same@example.test"
	personal := map[string]any{
		"email": email, "uid": "uid-1", "access_token": "personal-access", "refresh_token": "personal-refresh",
	}
	enterprise := map[string]any{
		"email": email, "uid": "uid-1", "enterprise_id": "ent-1", "access_token": "enterprise-access", "refresh_token": "enterprise-refresh",
	}
	merged := MergeSync(Backup{Version: 1, Entries: []BackupEntry{
		{Provider: "workbuddy", Credential: personal, ModifiedAt: 10},
		{Provider: "workbuddy", Credential: enterprise, ModifiedAt: 20},
	}})
	if len(merged.Entries) != 2 {
		t.Fatalf("personal and enterprise tenants collapsed: %+v", merged.Entries)
	}
}
