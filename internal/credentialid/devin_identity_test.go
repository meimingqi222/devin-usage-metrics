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
	if id.Stable != "account-x" {
		t.Fatalf("stable = %q, want the account key", id.Stable)
	}
	if label := Label("devin", id); label != "account-x" {
		t.Fatalf("label = %q", label)
	}
}

func TestDevinIdentityKeepsARealAddress(t *testing.T) {
	id := Of("devin", map[string]any{"email": "user@example.test", "org_id": "org-x"})
	if id.Email != "user@example.test" || id.Stable != "user@example.test" {
		t.Fatalf("identity = %+v", id)
	}
	// A near-miss still has to look like an address.
	for _, bad := range []string{"user", "user@", "@example.test", "user@@example.test", "user example@test"} {
		if got := Of("devin", map[string]any{"email": bad, "org_id": "org-x"}); got.Email != "" {
			t.Fatalf("%q accepted as an address", bad)
		}
	}
}

// One account signs in on two devices. Each CLI minted its own session token
// and kept whichever organization it had selected, so the same login reached
// sync as email|org-a and email|org-b and listed twice. The organization is
// the capturing device's state, not a claim of the login.
func TestDevinIdentityIgnoresTheOrganization(t *testing.T) {
	here := Of("devin", map[string]any{"windsurf_api_key": "devin-session-token$one", "email": "user@example.test", "org_id": "org-a"})
	there := Of("devin", map[string]any{"windsurf_api_key": "devin-session-token$two", "email": "user@example.test", "org_id": "org-b"})
	if here.Stable == "" || here.Stable != there.Stable {
		t.Fatalf("one account keyed differently per organization: %q vs %q", here.Stable, there.Stable)
	}
	// Two accounts in one organization are still told apart, by who signed in.
	other := Of("devin", map[string]any{"windsurf_api_key": "devin-session-token$three", "email": "colleague@example.test", "org_id": "org-a"})
	if other.Stable == here.Stable {
		t.Fatalf("two accounts in one organization share the key %q", other.Stable)
	}
	// The account ID still extends the key when a document carries it.
	if got := Of("devin", map[string]any{"email": "user@example.test", "account_id": "acct-1", "org_id": "org-b"}).Stable; got != "user@example.test|acct-1" {
		t.Fatalf("stable = %q, want email|account", got)
	}
}
