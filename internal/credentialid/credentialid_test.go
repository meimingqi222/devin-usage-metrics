package credentialid

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func jwt(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	return "x." + base64.RawURLEncoding.EncodeToString(b) + ".y"
}

// A flat organizationUuid is the oldest shape the enrichment era stamped;
// it must stay out of the key like every other organization field, so this
// document keys on the bare email and still prefix-merges upward.
func TestClaudeFlatOrganizationStaysOutOfTheKey(t *testing.T) {
	doc := map[string]any{
		"claudeAiOauth":    map[string]any{"emailAddress": "a@example.com", "subscriptionType": "max"},
		"organizationUuid": "org-1",
	}
	got := Of("claude", doc)
	if got.Stable != "a@example.com" || got.Email != "a@example.com" || got.Plan != "max" {
		t.Fatalf("claude identity: %+v", got)
	}
}

func TestCodexIdentityUsesWorkspace(t *testing.T) {
	doc := map[string]any{"tokens": map[string]any{
		"id_token": jwt(map[string]any{
			"email":                       "a@example.com",
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-1", "chatgpt_plan_type": "pro"},
		}),
	}}
	got := Of("codex", doc)
	if got.Stable != "a@example.com|acct-1" || got.Plan != "pro" {
		t.Fatalf("codex identity: %+v", got)
	}
}

func TestAntigravityNestedToken(t *testing.T) {
	doc := map[string]any{"token": map[string]any{
		"id_token": jwt(map[string]any{"email": "g@example.com", "sub": "sub-1"}),
	}}
	got := Of("antigravity", doc)
	if got.Stable != "g@example.com|sub-1" || got.Email != "g@example.com" {
		t.Fatalf("antigravity identity: %+v", got)
	}
}

func TestNicknameLabelsAccount(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		doc        map[string]any
		wantStable string
		wantLabel  string
	}{
		{
			name:       "workbuddy nickname",
			provider:   "workbuddy",
			doc:        map[string]any{"uid": "c1de41bc-22d6-4f00-9a00-000000000000", "nickname": "test-nick"},
			wantStable: "c1de41bc-22d6-4f00-9a00-000000000000",
			wantLabel:  "test-nick",
		},
		{
			name:       "codebuddy nickname",
			provider:   "codebuddy",
			doc:        map[string]any{"uid": "u-1", "nickname": "buddy"},
			wantStable: "u-1",
			wantLabel:  "buddy",
		},
		{
			name:       "trae nickname",
			provider:   "trae",
			doc:        map[string]any{"user_id": "0000000000000001", "nickname": "用户123"},
			wantStable: "0000000000000001",
			wantLabel:  "用户123",
		},
		{
			name:       "email wins over nickname",
			provider:   "workbuddy",
			doc:        map[string]any{"uid": "u-1", "nickname": "buddy", "email": "a@example.com"},
			wantStable: "a@example.com|u-1",
			wantLabel:  "a@example.com",
		},
		{
			name:       "no nickname falls back to stable",
			provider:   "traecn",
			doc:        map[string]any{"user_id": "0000000000000001"},
			wantStable: "0000000000000001",
			wantLabel:  "0000000000000001",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := Of(tc.provider, tc.doc)
			if id.Stable != tc.wantStable {
				t.Fatalf("stable: got %q want %q", id.Stable, tc.wantStable)
			}
			if got := Label(tc.provider, id); got != tc.wantLabel {
				t.Fatalf("label: got %q want %q", got, tc.wantLabel)
			}
		})
	}
}

func TestAntigravityKeychainWrapperUsesTopLevelIDToken(t *testing.T) {
	doc := map[string]any{
		"token":       map[string]any{"access_token": "a", "refresh_token": "r"},
		"id_token":    jwt(map[string]any{"email": "g@example.com", "sub": "sub-1"}),
		"auth_method": "consumer",
	}
	got := Of("antigravity", doc)
	if got.Stable != "g@example.com|sub-1" || got.Email != "g@example.com" {
		t.Fatalf("antigravity keychain identity: %+v", got)
	}
}
