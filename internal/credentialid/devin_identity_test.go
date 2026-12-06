package credentialid

import "testing"

// A wrong protobuf field read once stamped raw UserStatus bytes into the email
// slot. That blob is not an identity: keeping it files the account under binary
// noise, labels it with that noise, and syncs the noise to every device.
func TestDevinIdentityIgnoresProtobufNoiseInEmail(t *testing.T) {
	blob := "edevin-synthetic-apikey$account-EXAMPLEnotarealid000$user-EXAMPLEnotarealid0001\x12\x0bdevin.admin\x1a\x0bdevin.admin\"\x0bDevin Admin"
	id := Of("devin", map[string]any{"email": blob, "org_id": "org-x", "account_id": "account-x"})
	if id.Email != "" {
		t.Fatalf("proto noise became an email: %q", id.Email)
	}
	if id.Stable != "org-x|account-x" {
		t.Fatalf("stable = %q, want the org|account key", id.Stable)
	}
	if label := Label("devin", id); label != "org-x|account-x" {
		t.Fatalf("label = %q", label)
	}
}

func TestDevinIdentityKeepsARealAddress(t *testing.T) {
	id := Of("devin", map[string]any{"email": "user@example.test", "org_id": "org-x"})
	if id.Email != "user@example.test" || id.Stable != "user@example.test|org-x" {
		t.Fatalf("identity = %+v", id)
	}
	// A near-miss still has to look like an address.
	for _, bad := range []string{"user", "user@", "@example.test", "user@@example.test", "user example@test"} {
		if got := Of("devin", map[string]any{"email": bad, "org_id": "org-x"}); got.Email != "" {
			t.Fatalf("%q accepted as an address", bad)
		}
	}
}
