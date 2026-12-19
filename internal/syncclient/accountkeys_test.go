package syncclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
	if err != nil || joined.Pairing || joined.Key != "" || !joined.Confirm {
		t.Fatalf("approved device did not ask for fingerprint confirmation: %+v %v", joined, err)
	}
	if joined.Fingerprint != AccountMasterFingerprint(first.Key) {
		t.Fatalf("confirmation fingerprint mismatch: %q want %q", joined.Fingerprint, AccountMasterFingerprint(first.Key))
	}
	confirmed, err := ConfirmAccountMaster(context.Background(), secondPriv, joined.Fingerprint)
	if err != nil || confirmed.Key != first.Key {
		t.Fatalf("confirmation did not pin the master key: %+v %v", confirmed, err)
	}
	pinned, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil || pinned.Key != first.Key || pinned.Confirm {
		t.Fatalf("pinned device still asks for confirmation: %+v %v", pinned, err)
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
	if err != nil || !joined.Confirm {
		t.Fatalf("joined device did not ask for confirmation: %+v %v", joined, err)
	}
	joined, err = ConfirmAccountMaster(context.Background(), secondPriv, joined.Fingerprint)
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
		if err != nil || !joined.Confirm {
			t.Fatalf("device %d did not ask for confirmation: %+v %v", i, joined, err)
		}
		joined, err = ConfirmAccountMaster(context.Background(), privs[i].priv, joined.Fingerprint)
		if err != nil || joined.Key != first.Key {
			t.Fatalf("device %d joined with wrong key: %+v %v", i, joined, err)
		}
		privs[i].key = joined.Key
	}

	secondPub := mustPublic(t, privs[1].priv)
	secondID := AccountDeviceID(secondPub)
	firstID := AccountDeviceID(mustPublic(t, privs[0].priv))
	newKey, err := RevokeAccountDevice(context.Background(), first.Key, secondID, firstID)
	if err != nil || newKey == first.Key || newKey == "" {
		t.Fatalf("revoke: newKey=%q err=%v", newKey, err)
	}
	// The surviving device unwraps the rotated master key: its pin plus the
	// rotation proof on its own object authorizes it without re-confirming.
	survivor, err := AcquireAccountKey(context.Background(), privs[0].priv)
	if err != nil || survivor.Confirm || survivor.Key != newKey {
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
	if err != nil || !rejoined.Confirm {
		t.Fatalf("rejoining device did not ask for confirmation: %+v %v", rejoined, err)
	}
	rejoined, err = ConfirmAccountMaster(context.Background(), privs[1].priv, rejoined.Fingerprint)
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
	same, err := RevokeAccountDevice(context.Background(), newKey, third.ID(), firstID)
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

func TestResetAccountSyncRemovesDevicesAndSnapshots(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	store, scope := accountSyncDevice(t, ts.URL, "device-one")
	// One approved device and one pending device, plus this device's v1+v2
	// snapshots: reset must clear the whole tenant's account sync state.
	founderPriv := mustDeviceKey(t)
	if _, err := AcquireAccountKey(context.Background(), founderPriv); err != nil {
		t.Fatal(err)
	}
	if pending, err := AcquireAccountKey(context.Background(), mustDeviceKey(t)); err != nil || !pending.Pairing {
		t.Fatalf("second device not pending: %+v %v", pending, err)
	}
	addSyncAccount(t, store, "resetall@example.test", "private-resetall-token")
	if _, err := SyncAccounts(context.Background(), store, accountTestPassword, scope, ""); err != nil {
		t.Fatal(err)
	}
	removed, err := ResetAccountSync(context.Background())
	if err != nil || removed != 4 {
		t.Fatalf("reset: removed=%d err=%v", removed, err)
	}
	if pin := loadPin(AccountDeviceID(mustPublic(t, founderPriv))); pin != nil {
		t.Fatal("master key pin survived reset")
	}
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	for name := range cloud.objects {
		if strings.HasPrefix(name, accountDevicePrefix) || strings.HasPrefix(name, accountV1Prefix) || strings.HasPrefix(name, accountV2Prefix) {
			t.Fatalf("account sync object %s survived reset", name)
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

func TestRevokeNeverWrapsToForgedApprovedDevice(t *testing.T) {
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
	pending, err := AcquireAccountKey(context.Background(), privs[1].priv)
	if err != nil || !pending.Pairing {
		t.Fatalf("second device not pending: %+v %v", pending, err)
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
	if _, err := AcquireAccountKey(context.Background(), privs[1].priv); err != nil {
		t.Fatal(err)
	}
	// A forged "approved" object for a third key: Wrapped under a master the
	// revoker does not hold and a random auth tag — it can never verify.
	attackerPriv := mustDeviceKey(t)
	attackerPub := mustPublic(t, attackerPriv)
	forgedMaster, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	forgedWrapped, err := wrapMasterKey(forgedMaster, attackerPub)
	if err != nil {
		t.Fatal(err)
	}
	forgedAuth := make([]byte, 32)
	if _, err := rand.Read(forgedAuth); err != nil {
		t.Fatal(err)
	}
	forged := AccountDevice{Version: 1, PublicKey: attackerPub, Name: "forged", Created: time.Now().Unix(), Wrapped: &forgedWrapped, Auth: forgedAuth}
	if err := PublishAccountDevice(context.Background(), forged); err != nil {
		t.Fatal(err)
	}
	secondID := AccountDeviceID(mustPublic(t, privs[1].priv))
	firstID := AccountDeviceID(mustPublic(t, privs[0].priv))
	newKey, err := RevokeAccountDevice(context.Background(), first.Key, secondID, firstID)
	if err != nil || newKey == "" || newKey == first.Key {
		t.Fatalf("revoke: newKey=%q err=%v", newKey, err)
	}
	// The forged object is deleted, never rewrapped to the new master; even
	// if it remained, its wrap only ever opens the forged master.
	cloud.mu.Lock()
	_, remains := cloud.objects[forged.ObjectName()]
	cloud.mu.Unlock()
	if remains {
		t.Fatal("forged approved object survived revocation")
	}
	got, err := unwrapMasterKey(attackerPriv, forgedWrapped)
	if err != nil || MasterKeyString(got) == newKey {
		t.Fatalf("forged wrap yields the rotated key: %v", err)
	}
}

func TestSplitBrainFirstEnrollmentConverges(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	privA, privB := mustDeviceKey(t), mustDeviceKey(t)
	pubA, pubB := mustPublic(t, privA), mustPublic(t, privB)
	masterA, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	masterB, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapA, err := wrapMasterKey(masterA, pubA)
	if err != nil {
		t.Fatal(err)
	}
	wrapB, err := wrapMasterKey(masterB, pubB)
	if err != nil {
		t.Fatal(err)
	}
	// Two devices both enrolled as "first" before seeing each other: each
	// approved its own master key. A is older, so B's group must yield.
	devA := AccountDevice{Version: 1, PublicKey: pubA, Name: "A", Created: 100, Wrapped: &wrapA, Auth: deviceAuth(masterA, pubA)}
	devB := AccountDevice{Version: 1, PublicKey: pubB, Name: "B", Created: 200, Wrapped: &wrapB, Auth: deviceAuth(masterB, pubB)}
	if err := PublishAccountDevice(context.Background(), devA); err != nil {
		t.Fatal(err)
	}
	if err := PublishAccountDevice(context.Background(), devB); err != nil {
		t.Fatal(err)
	}

	resB, err := AcquireAccountKey(context.Background(), privB)
	if err != nil || !resB.Pairing || resB.Key != "" {
		t.Fatalf("losing device did not withdraw to pending: %+v %v", resB, err)
	}
	devices, err := ListAccountDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devices {
		if d.ID() == devB.ID() && d.approved() {
			t.Fatal("losing device stayed approved")
		}
	}

	resA, err := AcquireAccountKey(context.Background(), privA)
	if err != nil || resA.Pairing || resA.Key != "" || !resA.Confirm {
		t.Fatalf("winning device did not ask for confirmation: %+v %v", resA, err)
	}
	if resA.Fingerprint != AccountMasterFingerprint(MasterKeyString(masterA)) {
		t.Fatalf("winning device fingerprint mismatch: %q", resA.Fingerprint)
	}
	confirmed, err := ConfirmAccountMaster(context.Background(), privA, resA.Fingerprint)
	if err != nil || confirmed.Key != MasterKeyString(masterA) {
		t.Fatalf("winning device did not pin its key: %+v %v", confirmed, err)
	}
}

// A rotation rewrites approved objects one at a time, so for a moment the
// oldest tagged device and a survivor carry auth tags under different
// masters. Created stamps far outside the split-brain window must keep both
// devices on their keys instead of withdrawing to pending.
func TestRotationWindowDoesNotWithdraw(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	privA, privB := mustDeviceKey(t), mustDeviceKey(t)
	pubA, pubB := mustPublic(t, privA), mustPublic(t, privB)
	masterOld, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	masterNext, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapOld, err := wrapMasterKey(masterOld, pubA)
	if err != nil {
		t.Fatal(err)
	}
	wrapNext, err := wrapMasterKey(masterNext, pubB)
	if err != nil {
		t.Fatal(err)
	}
	devA := AccountDevice{Version: 1, PublicKey: pubA, Name: "A", Created: 100, Wrapped: &wrapOld, Auth: deviceAuth(masterOld, pubA)}
	devB := AccountDevice{Version: 1, PublicKey: pubB, Name: "B", Created: 100 + accountSplitBrainWindow*6, Wrapped: &wrapNext, Auth: deviceAuth(masterNext, pubB)}
	if err := PublishAccountDevice(context.Background(), devA); err != nil {
		t.Fatal(err)
	}
	if err := PublishAccountDevice(context.Background(), devB); err != nil {
		t.Fatal(err)
	}

	resB, err := AcquireAccountKey(context.Background(), privB)
	if err != nil || resB.Pairing || !resB.Confirm {
		t.Fatalf("mid-rotation survivor withdrew or skipped confirmation: %+v %v", resB, err)
	}
	confirmedB, err := ConfirmAccountMaster(context.Background(), privB, resB.Fingerprint)
	if err != nil || confirmedB.Key != MasterKeyString(masterNext) {
		t.Fatalf("mid-rotation survivor did not pin its key: %+v %v", confirmedB, err)
	}
	devices, err := ListAccountDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devices {
		if d.ID() == devB.ID() && !d.approved() {
			t.Fatal("mid-rotation survivor lost its approved object")
		}
	}

	resA, err := AcquireAccountKey(context.Background(), privA)
	if err != nil || resA.Pairing || !resA.Confirm {
		t.Fatalf("unrewritten survivor withdrew or skipped confirmation: %+v %v", resA, err)
	}
	confirmedA, err := ConfirmAccountMaster(context.Background(), privA, resA.Fingerprint)
	if err != nil || confirmedA.Key != MasterKeyString(masterOld) {
		t.Fatalf("unrewritten survivor did not pin its key: %+v %v", confirmedA, err)
	}
}

func TestAcquireBackfillsMissingAuth(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	priv := mustDeviceKey(t)
	first, err := AcquireAccountKey(context.Background(), priv)
	if err != nil || first.Key == "" {
		t.Fatalf("first device did not enroll: %+v %v", first, err)
	}
	// Simulate an approval written before auth tags existed.
	devices, err := ListAccountDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var own AccountDevice
	for _, d := range devices {
		if d.ID() == first.OwnID {
			own = d
		}
	}
	own.Auth = nil
	if err := PublishAccountDevice(context.Background(), own); err != nil {
		t.Fatal(err)
	}
	again, err := AcquireAccountKey(context.Background(), priv)
	if err != nil || again.Key != first.Key {
		t.Fatalf("untagged approval did not unwrap: %+v %v", again, err)
	}
	devices, err = ListAccountDevices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devices {
		if d.ID() == own.ID() && len(d.Auth) != 32 {
			t.Fatal("missing auth tag was not backfilled")
		}
	}
}

func TestParseAccountDeviceAuthRules(t *testing.T) {
	priv := mustDeviceKey(t)
	pub := mustPublic(t, priv)
	master, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := wrapMasterKey(master, pub)
	if err != nil {
		t.Fatal(err)
	}
	pending := AccountDevice{Version: 1, PublicKey: pub, Created: 42}
	approved := pending
	approved.Wrapped = &wrapped
	name := pending.ObjectName()
	withAuth := func(d AccountDevice, auth []byte) AccountDevice {
		d.Auth = auth
		return d
	}
	withRotated := func(d AccountDevice, rotated []byte) AccountDevice {
		d.Rotated = rotated
		return d
	}
	for _, tc := range []struct {
		label string
		d     AccountDevice
		ok    bool
	}{
		{"pending without auth", pending, true},
		{"pending with auth", withAuth(pending, deviceAuth(master, pub)), false},
		{"pending with short auth", withAuth(pending, []byte{1, 2, 3, 4, 5}), false},
		{"approved without auth", approved, true},
		{"approved with auth", withAuth(approved, deviceAuth(master, pub)), true},
		{"approved with short auth", withAuth(approved, []byte{1, 2, 3, 4, 5}), false},
		{"approved with long auth", withAuth(approved, make([]byte, 33)), false},
		{"approved with rotated", withRotated(approved, make([]byte, 32)), true},
		{"approved with short rotated", withRotated(approved, []byte{1, 2, 3, 4, 5}), false},
		{"approved with long rotated", withRotated(approved, make([]byte, 33)), false},
		{"pending with rotated", withRotated(pending, make([]byte, 32)), false},
	} {
		raw, err := json.Marshal(tc.d)
		if err != nil {
			t.Fatal(err)
		}
		_, err = parseAccountDevice(name, raw)
		if tc.ok && err != nil {
			t.Fatalf("%s: %v", tc.label, err)
		}
		if !tc.ok && !errors.Is(err, ErrInvalidAccountDevice) {
			t.Fatalf("%s: accepted: %v", tc.label, err)
		}
	}
}

func TestFounderPinsItsMaster(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	priv := mustDeviceKey(t)
	first, err := AcquireAccountKey(context.Background(), priv)
	if err != nil || first.Key == "" || first.Pairing || first.Confirm {
		t.Fatalf("founder did not pin its master: %+v %v", first, err)
	}
	if pin := loadPin(first.OwnID); pin == nil {
		t.Fatal("founder master was not pinned")
	}
	again, err := AcquireAccountKey(context.Background(), priv)
	if err != nil || again.Key != first.Key || again.Confirm {
		t.Fatalf("pinned founder re-acquire asked for confirmation: %+v %v", again, err)
	}
}

func TestApprovedDeviceMustConfirmFingerprint(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	firstPriv, secondPriv := mustDeviceKey(t), mustDeviceKey(t)
	first, err := AcquireAccountKey(context.Background(), firstPriv)
	if err != nil || first.Key == "" {
		t.Fatalf("founder did not enroll: %+v %v", first, err)
	}
	pending, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil || !pending.Pairing {
		t.Fatalf("second device not pending: %+v %v", pending, err)
	}
	var target AccountDevice
	for _, d := range pending.Devices {
		if d.ID() == pending.OwnID {
			target = d
		}
	}
	if err := ApproveAccountDevice(context.Background(), first.Key, target.ID(), target.PublicKey); err != nil {
		t.Fatal(err)
	}
	joined, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil || joined.Pairing || joined.Key != "" || !joined.Confirm {
		t.Fatalf("approved device got the key without confirmation: %+v %v", joined, err)
	}
	want := AccountMasterFingerprint(first.Key)
	if joined.Fingerprint != want || want == "" {
		t.Fatalf("fingerprint mismatch: %q want %q", joined.Fingerprint, want)
	}
	confirmed, err := ConfirmAccountMaster(context.Background(), secondPriv, joined.Fingerprint)
	if err != nil || confirmed.Key != first.Key {
		t.Fatalf("confirmation did not return the master key: %+v %v", confirmed, err)
	}
	if pin := loadPin(confirmed.OwnID); pin == nil {
		t.Fatal("confirmation did not pin the master key")
	}
	again, err := AcquireAccountKey(context.Background(), secondPriv)
	if err != nil || again.Key != first.Key || again.Confirm {
		t.Fatalf("pinned device still asks for confirmation: %+v %v", again, err)
	}
}

func TestServerSubstitutedMasterRequiresConfirmation(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	privA, privB := mustDeviceKey(t), mustDeviceKey(t)
	pubA, pubB := mustPublic(t, privA), mustPublic(t, privB)
	masterReal, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	masterAttacker, err := NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapA, err := wrapMasterKey(masterReal, pubA)
	if err != nil {
		t.Fatal(err)
	}
	wrapB, err := wrapMasterKey(masterReal, pubB)
	if err != nil {
		t.Fatal(err)
	}
	// A is the founder-approved device; B is approved under the same master
	// and already pinned locally. Created stamps sit outside the split-brain
	// window so only the pin check decides.
	devA := AccountDevice{Version: 1, PublicKey: pubA, Name: "A", Created: 100, Wrapped: &wrapA, Auth: deviceAuth(masterReal, pubA)}
	devB := AccountDevice{Version: 1, PublicKey: pubB, Name: "B", Created: 100 + accountSplitBrainWindow*6, Wrapped: &wrapB, Auth: deviceAuth(masterReal, pubB)}
	if err := PublishAccountDevice(context.Background(), devA); err != nil {
		t.Fatal(err)
	}
	if err := PublishAccountDevice(context.Background(), devB); err != nil {
		t.Fatal(err)
	}
	if err := savePin(AccountDeviceID(pubB), masterReal); err != nil {
		t.Fatal(err)
	}
	realFingerprint := AccountMasterFingerprint(MasterKeyString(masterReal))
	attackerFingerprint := AccountMasterFingerprint(MasterKeyString(masterAttacker))

	// The server replaces B's wrap with one under an attacker master. The
	// auth tag verifies because the attacker knows that master.
	wrapAtk, err := wrapMasterKey(masterAttacker, pubB)
	if err != nil {
		t.Fatal(err)
	}
	substituted := AccountDevice{Version: 1, PublicKey: pubB, Name: "B", Created: devB.Created, Wrapped: &wrapAtk, Auth: deviceAuth(masterAttacker, pubB)}
	if err := PublishAccountDevice(context.Background(), substituted); err != nil {
		t.Fatal(err)
	}
	res, err := AcquireAccountKey(context.Background(), privB)
	if err != nil || res.Pairing || res.Key != "" || !res.Confirm {
		t.Fatalf("substituted master was trusted: %+v %v", res, err)
	}
	if res.Fingerprint != attackerFingerprint || res.Fingerprint == realFingerprint {
		t.Fatalf("unexpected confirmation fingerprint: %q", res.Fingerprint)
	}
	// Confirming the real fingerprint must fail: the object now unwraps to
	// the attacker master, not the pinned one.
	if _, err := ConfirmAccountMaster(context.Background(), privB, realFingerprint); !errors.Is(err, ErrAccountDeviceChanged) {
		t.Fatalf("real fingerprint confirmed a substituted master: %v", err)
	}

	// A forged rotation tag does not help either: the proof only verifies
	// under the pinned master for the exact new master id.
	forgedRotated := make([]byte, 32)
	if _, err := rand.Read(forgedRotated); err != nil {
		t.Fatal(err)
	}
	substituted.Rotated = forgedRotated
	if err := PublishAccountDevice(context.Background(), substituted); err != nil {
		t.Fatal(err)
	}
	res, err = AcquireAccountKey(context.Background(), privB)
	if err != nil || res.Pairing || res.Key != "" || !res.Confirm {
		t.Fatalf("forged rotation tag was trusted: %+v %v", res, err)
	}
}

func TestRotationKeepsPinnedDevicesSyncing(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	ctx := context.Background()

	privA := mustDeviceKey(t)
	founder, err := AcquireAccountKey(ctx, privA)
	if err != nil || founder.Key == "" {
		t.Fatalf("founder did not enroll: %+v %v", founder, err)
	}
	master := founder.Key
	ownA := AccountDeviceID(mustPublic(t, privA))

	enrollApproved := func(priv []byte) string {
		t.Helper()
		pending, err := AcquireAccountKey(ctx, priv)
		if err != nil || !pending.Pairing {
			t.Fatalf("device not pending: %+v %v", pending, err)
		}
		var target AccountDevice
		for _, d := range pending.Devices {
			if d.ID() == pending.OwnID {
				target = d
			}
		}
		if err := ApproveAccountDevice(ctx, master, target.ID(), target.PublicKey); err != nil {
			t.Fatal(err)
		}
		return target.ID()
	}
	confirm := func(priv []byte) string {
		t.Helper()
		res, err := AcquireAccountKey(ctx, priv)
		if err != nil || !res.Confirm {
			t.Fatalf("approved device did not ask for confirmation: %+v %v", res, err)
		}
		confirmed, err := ConfirmAccountMaster(ctx, priv, res.Fingerprint)
		if err != nil || confirmed.Key == "" {
			t.Fatalf("confirmation failed: %+v %v", confirmed, err)
		}
		return confirmed.Key
	}

	// B observes every rotation; C, D and E are revocation targets.
	privB, privC, privD, privE := mustDeviceKey(t), mustDeviceKey(t), mustDeviceKey(t), mustDeviceKey(t)
	enrollApproved(privB)
	idC := enrollApproved(privC)
	idD := enrollApproved(privD)
	idE := enrollApproved(privE)
	if got := confirm(privB); got != master {
		t.Fatalf("B pinned the wrong key: %q", got)
	}

	// First rotation while B is online: the rotation proof on B's object
	// carries it to the new master without a fingerprint check.
	next, err := RevokeAccountDevice(ctx, master, idC, ownA)
	if err != nil || next == "" || next == master {
		t.Fatalf("revoke: %q %v", next, err)
	}
	resB, err := AcquireAccountKey(ctx, privB)
	if err != nil || resB.Pairing || resB.Confirm || resB.Key != next {
		t.Fatalf("pinned device did not follow the rotation: %+v %v", resB, err)
	}

	// Two more rotations while B is offline: the pin can only verify the
	// latest hop, so B must confirm the new fingerprint again.
	master = next
	next, err = RevokeAccountDevice(ctx, master, idD, ownA)
	if err != nil {
		t.Fatal(err)
	}
	master = next
	next, err = RevokeAccountDevice(ctx, master, idE, ownA)
	if err != nil {
		t.Fatal(err)
	}
	resB, err = AcquireAccountKey(ctx, privB)
	if err != nil || resB.Pairing || resB.Key != "" || !resB.Confirm {
		t.Fatalf("double rotation did not require confirmation: %+v %v", resB, err)
	}
	if resB.Fingerprint != AccountMasterFingerprint(next) {
		t.Fatalf("confirmation fingerprint mismatch: %q", resB.Fingerprint)
	}
}

func TestRejectAccountMasterWithdraws(t *testing.T) {
	cloud := &accountServerFixture{objects: map[string][]byte{}, capable: true}
	ts := httptest.NewServer(http.HandlerFunc(cloud.serve))
	defer ts.Close()
	accountSyncDevice(t, ts.URL, "device-one")
	ctx := context.Background()
	firstPriv, secondPriv := mustDeviceKey(t), mustDeviceKey(t)
	first, err := AcquireAccountKey(ctx, firstPriv)
	if err != nil || first.Key == "" {
		t.Fatalf("founder did not enroll: %+v %v", first, err)
	}
	pending, err := AcquireAccountKey(ctx, secondPriv)
	if err != nil || !pending.Pairing {
		t.Fatalf("second device not pending: %+v %v", pending, err)
	}
	var target AccountDevice
	for _, d := range pending.Devices {
		if d.ID() == pending.OwnID {
			target = d
		}
	}
	if err := ApproveAccountDevice(ctx, first.Key, target.ID(), target.PublicKey); err != nil {
		t.Fatal(err)
	}
	joined, err := AcquireAccountKey(ctx, secondPriv)
	if err != nil || !joined.Confirm {
		t.Fatalf("approved device did not ask for confirmation: %+v %v", joined, err)
	}
	if _, err := ConfirmAccountMaster(ctx, secondPriv, joined.Fingerprint); err != nil {
		t.Fatal(err)
	}
	ownID := AccountDeviceID(mustPublic(t, secondPriv))
	if loadPin(ownID) == nil {
		t.Fatal("device is not pinned before reject")
	}
	if err := RejectAccountMaster(ctx, secondPriv); err != nil {
		t.Fatal(err)
	}
	if pin := loadPin(ownID); pin != nil {
		t.Fatal("pin survived reject")
	}
	devices, err := ListAccountDevices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devices {
		if d.ID() == ownID && d.approved() {
			t.Fatal("rejected device stayed approved")
		}
	}
	again, err := AcquireAccountKey(ctx, secondPriv)
	if err != nil || !again.Pairing || again.Key != "" {
		t.Fatalf("rejected device did not return to pending: %+v %v", again, err)
	}
}
