package syncclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mustDeviceKey(t *testing.T) []byte {
	t.Helper()
	priv, err := GenerateAccountDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func TestWrapMasterKeyRoundTripAndWrongDeviceFails(t *testing.T) {
	priv := mustDeviceKey(t)
	pub, err := AccountPublicKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	master, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := wrapMasterKey(master, pub)
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(MasterKeyString(master))
	for _, part := range [][]byte{wrapped.Ephemeral, wrapped.Nonce, wrapped.Ciphertext} {
		if bytes.Contains(part, raw) || bytes.Contains(part, master) {
			t.Fatal("wrapped key leaks the master key")
		}
	}
	got, err := unwrapMasterKey(priv, wrapped)
	if err != nil || !bytes.Equal(got, master) {
		t.Fatalf("unwrap: %v", err)
	}
	if _, err := unwrapMasterKey(mustDeviceKey(t), wrapped); !errors.Is(err, ErrInvalidAccountDevice) {
		t.Fatalf("wrong device unwrapped: %v", err)
	}
}

func TestAcquireAccountKeyFirstDevicePendingApprovalAndUnwrap(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")

	firstPriv := mustDeviceKey(t)
	first, err := AcquireAccountKey(context.Background(), firstPriv)
	if err != nil {
		t.Fatal(err)
	}
	if first.Key == "" || first.Pairing || len(first.Devices) != 1 || !first.Devices[0].approved() {
		t.Fatalf("first device did not self-enroll approved: %+v", first)
	}
	// Re-acquiring returns the same key without publishing a second object.
	again, err := AcquireAccountKey(context.Background(), firstPriv)
	if err != nil || again.Key != first.Key || len(again.Devices) != 1 {
		t.Fatalf("reacquire: %+v %v", again, err)
	}

	secondPriv := mustDeviceKey(t)
	second, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Pairing || second.Key != "" || len(second.Devices) != 2 {
		t.Fatalf("second device did not enter pending pairing: %+v", second)
	}
	pending := second.Devices[1]
	if pending.approved() {
		t.Fatal("pending device carries a wrapped key")
	}
	// Still pending on the next cycle, and no duplicate object appears.
	secondAgain, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil || !secondAgain.Pairing || len(secondAgain.Devices) != 2 {
		t.Fatalf("pending reacquire: %+v %v", secondAgain, err)
	}
	// Approval against a different public key than the user confirmed fails.
	if err := ApproveAccountDevice(context.Background(), first.Key, pending.ID(), mustPublic(t, firstPriv)); !errors.Is(err, ErrAccountDeviceChanged) {
		t.Fatalf("approval with mismatched fingerprint: %v", err)
	}
	if err := ApproveAccountDevice(context.Background(), first.Key, pending.ID(), pending.PublicKey); err != nil {
		t.Fatal(err)
	}
	joined, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil || joined.Key != first.Key || joined.Pairing {
		t.Fatalf("approved device did not unwrap the master key: %+v %v", joined, err)
	}

	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	for name, raw := range cloud.objects {
		if bytes.Contains(raw, []byte(first.Key)) || bytes.Contains(raw, []byte("private")) {
			t.Fatalf("server object %s leaks key material", name)
		}
	}
}

func mustPublic(t *testing.T, priv []byte) []byte {
	t.Helper()
	pub, err := AccountPublicKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestPairedDevicesSyncWithoutAnyPassword(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	first, scope := accountSyncDevice(t, ts.URL, "device-one")
	firstPriv := mustDeviceKey(t)
	firstKey, err := AcquireAccountKey(context.Background(), firstPriv)
	if err != nil {
		t.Fatal(err)
	}
	addSyncAccount(t, first, "paired@example.test", "private-paired-token")
	if _, err := SyncAccounts(context.Background(), first, firstKey.Key, scope, ""); err != nil {
		t.Fatal(err)
	}

	second, scope := accountSyncDevice(t, ts.URL, "device-two")
	secondPriv := mustDeviceKey(t)
	pending, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil || !pending.Pairing {
		t.Fatalf("second device not pending: %+v %v", pending, err)
	}
	var target AccountDevice
	for _, d := range pending.Devices {
		if !d.approved() {
			target = d
		}
	}
	if err := ApproveAccountDevice(context.Background(), firstKey.Key, target.ID(), target.PublicKey); err != nil {
		t.Fatal(err)
	}
	joined, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil || joined.Key != firstKey.Key {
		t.Fatalf("joined key mismatch: %+v %v", joined, err)
	}
	result, err := SyncAccounts(context.Background(), second, joined.Key, scope, "")
	if err != nil || result.Added != 1 || len(second.List()) != 1 {
		t.Fatalf("paired sync did not import: %+v %v", result, err)
	}
}

func TestRevokeAccountDeviceRotatesMasterKey(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	privs := []struct {
		priv []byte
		key  string
	}{
		{mustDeviceKey(t), ""},
		{mustDeviceKey(t), ""},
	}
	first, err := AcquireAccountKey(context.Background(), privs[0].priv)
	if err != nil {
		t.Fatal(err)
	}
	privs[0].key = first.Key
	for i := 1; i < len(privs); i++ {
		pending, err := AcquireAccountKey(context.Background(), privs[i].priv)
		if err != nil || !pending.Pairing {
			t.Fatalf("device %d not pending: %+v %v", i, pending, err)
		}
		var target AccountDevice
		for _, d := range pending.Devices {
			if !d.approved() {
				target = d
			}
		}
		if err := ApproveAccountDevice(context.Background(), first.Key, target.ID(), target.PublicKey); err != nil {
			t.Fatal(err)
		}
		joined, err := AcquireAccountKey(context.Background(), privs[i].priv)
		if err != nil || joined.Key != first.Key {
			t.Fatalf("device %d joined with wrong key: %+v %v", i, joined, err)
		}
		privs[i].key = joined.Key
	}

	secondPub := mustPublic(t, privs[1].priv)
	secondID := hash(secondPub)
	newKey, err := RevokeAccountDevice(context.Background(), first.Key, secondID)
	if err != nil || newKey == first.Key || newKey == "" {
		t.Fatalf("revoke: newKey=%q err=%v", newKey, err)
	}
	// The surviving device unwraps the rotated master key.
	survivor, err := AcquireAccountKey(context.Background(), privs[0].priv)
	if err != nil || survivor.Key != newKey {
		t.Fatalf("survivor did not rotate: %+v %v", survivor, err)
	}
	// The revoked device is back to pending and cannot reach the new key.
	revoked, err := AcquireAccountKey(context.Background(), privs[1].priv)
	if err != nil || !revoked.Pairing || revoked.Key != "" {
		t.Fatalf("revoked device kept access: %+v %v", revoked, err)
	}
	// Re-approving the pending device wraps the rotated key, not the old one.
	var pendingAgain AccountDevice
	for _, d := range revoked.Devices {
		if !d.approved() {
			pendingAgain = d
		}
	}
	if err := ApproveAccountDevice(context.Background(), newKey, pendingAgain.ID(), pendingAgain.PublicKey); err != nil {
		t.Fatal(err)
	}
	rejoined, err := AcquireAccountKey(context.Background(), privs[1].priv)
	if err != nil || rejoined.Key != newKey {
		t.Fatalf("rejoined device did not get rotated key: %+v %v", rejoined, err)
	}
	// Revoking a merely pending device needs no rotation.
	thirdPriv := mustDeviceKey(t)
	thirdPending, err := AcquireAccountKey(context.Background(), thirdPriv)
	if err != nil || !thirdPending.Pairing {
		t.Fatalf("third device not pending: %+v %v", thirdPending, err)
	}
	var third AccountDevice
	for _, d := range thirdPending.Devices {
		if !d.approved() {
			third = d
		}
	}
	same, err := RevokeAccountDevice(context.Background(), newKey, third.ID())
	if err != nil || same != newKey {
		t.Fatalf("pending revoke rotated the key: %q %v", same, err)
	}
	devices, err := ListAccountDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devices {
		if d.ID() == third.ID() {
			t.Fatal("pending device object remained after revoke")
		}
	}
}

func TestAcquireAccountKeyRequiresDeviceCapability(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true, noDevices: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	if _, err := AcquireAccountKey(context.Background(), mustDeviceKey(t)); !errors.Is(err, ErrServerTooOld) {
		t.Fatalf("old server accepted for pairing: %v", err)
	}
}

func TestListAccountDevicesRejectsSubstitutedPublicKey(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	priv := mustDeviceKey(t)
	if _, err := AcquireAccountKey(context.Background(), priv); err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	for name, raw := range cloud.objects {
		if !strings.HasPrefix(name, accountDevicePrefix) {
			continue
		}
		var d AccountDevice
		if json.Unmarshal(raw, &d) != nil {
			t.Fatal("fixture object unparsable")
		}
		d.PublicKey = mustPublic(t, mustDeviceKey(t))
		tampered, _ := json.Marshal(d)
		cloud.objects[name] = tampered
	}
	cloud.mu.Unlock()
	if _, err := ListAccountDevices(context.Background()); !errors.Is(err, ErrInvalidAccountDevice) {
		t.Fatalf("substituted public key accepted: %v", err)
	}
}

func TestDropAllAccountSnapshots(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "device-one")
	addSyncAccount(t, store, "dropall@example.test", "private-dropall-token")
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	dropped, err := DropAllAccountSnapshots(context.Background())
	if err != nil || dropped != 2 {
		t.Fatalf("drop all: dropped=%d err=%v", dropped, err)
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	for name := range cloud.objects {
		if strings.HasPrefix(name, accountV1Prefix) || strings.HasPrefix(name, accountV2Prefix) {
			t.Fatalf("snapshot %s survived drop-all", name)
		}
	}
}

func TestDeleteOwnAccountDevice(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	priv := mustDeviceKey(t)
	if _, err := AcquireAccountKey(context.Background(), priv); err != nil {
		t.Fatal(err)
	}
	if err := DeleteOwnAccountDevice(context.Background(), priv); err != nil {
		t.Fatal(err)
	}
	devices, err := ListAccountDevices(context.Background())
	if err != nil || len(devices) != 0 {
		t.Fatalf("own device object remained: %+v %v", devices, err)
	}
	if err := DeleteAccountDevice(context.Background(), "not-a-digest"); !errors.Is(err, ErrInvalidAccountDevice) {
		t.Fatalf("bogus device id accepted: %v", err)
	}
}
