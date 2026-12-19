package syncclient

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Account sync no longer asks for a shared password. Each device generates an
// X25519 key pair; a random master key is wrapped (AES-256-GCM under a key
// derived from an ephemeral ECDH exchange) to each enrolled device's public
// key and the wrapped copies are stored as ordinary tenant objects. The
// server only ever holds wrapped keys and sealed snapshots, so it cannot
// decrypt saved accounts. A device enrolls by publishing a pending object;
// an already-enrolled device approves it after the user compares the pairing
// code shown on both screens. Revoking an enrolled device rotates the master
// key and re-wraps it to the remaining devices. The master key string feeds
// the existing password-encrypted snapshot format unchanged.

const (
	accountDevicePrefix   = "accounts-device-"
	accountDeviceDomain   = "aum-account-device-v1"
	maxAccountDeviceBytes = 64 << 10
	maxAccountDevices     = 64
	errInvalidDeviceText  = "invalid account device object"
	// accountSplitBrainWindow (seconds) bounds how far apart two approved
	// enrollment objects may be created and still count as a simultaneous
	// first-enrollment race. Real races land seconds apart; a key rotation
	// rewrites approved objects over a much longer span and must not trip
	// the convergent rule mid-flight.
	accountSplitBrainWindow = 10 * 60
)

var (
	ErrInvalidAccountDevice = errors.New(errInvalidDeviceText)
	// ErrAccountDeviceChanged means the enrollment object changed between the
	// list the user confirmed and the approval write, so the pairing code on
	// screen no longer matches what would be approved.
	ErrAccountDeviceChanged = errors.New("account device enrollment changed; review the new pairing code")
)

type AccountWrappedKey struct {
	Ephemeral  []byte `json:"eph"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ct"`
}

// AccountDevice is one enrolled (or pending) device's public enrollment
// object. It carries no secret: Wrapped, when present, is the master key
// sealed to PublicKey, and Auth proves the wrap was produced under that same
// master key so a forged approval cannot receive a rotated key.
type AccountDevice struct {
	Version   int                `json:"version"`
	PublicKey []byte             `json:"public_key"`
	Name      string             `json:"name,omitempty"`
	Created   int64              `json:"created"`
	Wrapped   *AccountWrappedKey `json:"wrapped,omitempty"`
	Auth      []byte             `json:"auth,omitempty"`
	// Rotated proves this wrap was produced by a holder of the outgoing
	// master key during a rotation; it lets a pinned device accept the new
	// master without asking the user to compare codes again.
	Rotated []byte `json:"rotated,omitempty"`
}

// AccountDeviceID is the enrollment object digest for a device public key —
// the same id AccountDevice.ID derives from PublicKey.
func AccountDeviceID(pub []byte) string { return hash(pub) }

func (d AccountDevice) ID() string { return AccountDeviceID(d.PublicKey) }

func (d AccountDevice) ObjectName() string { return accountDevicePrefix + d.ID() + ".json" }

// Fingerprint is the short pairing code shown on both devices before approval:
// the first 64 bits of the public-key digest in hex groups.
func (d AccountDevice) Fingerprint() string {
	return shortFingerprint(d.ID())
}

// shortFingerprint renders a hex digest as the XXXX-XXXX-XXXX-XXXX code
// users compare across devices.
func shortFingerprint(h string) string {
	h = strings.ToUpper(h)
	parts := make([]string, 0, 4)
	for i := 0; i < 16 && i+4 <= len(h); i += 4 {
		parts = append(parts, h[i:i+4])
	}
	return strings.Join(parts, "-")
}

func (d AccountDevice) approved() bool { return d.Wrapped != nil }

// deviceAuth tags an enrollment object as wrapped under master: an
// HMAC-SHA256 over the device public key keyed by an HKDF of the master, so
// only a holder of the master can produce a tag that verifies().
func deviceAuth(master, pub []byte) []byte {
	key, err := hkdf.Key(sha256.New, master, nil, "aum-account-device-auth-v1", 32)
	if err != nil {
		return nil
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(pub)
	return mac.Sum(nil)
}

// verified reports whether this approved object's wrap carries a valid auth
// tag under master. Approved objects without a tag (only dev builds produced
// them) are tolerated but never trusted with a rotated key.
func (d AccountDevice) verified(master []byte) bool {
	return d.approved() && len(d.Auth) == 32 && hmac.Equal(d.Auth, deviceAuth(master, d.PublicKey))
}

// masterID derives the stable identifier of a master key: rotation proofs
// and the user-facing fingerprint both build on it.
func masterID(master []byte) []byte {
	id, err := hkdf.Key(sha256.New, master, nil, "aum-account-master-id-v1", 32)
	if err != nil {
		return nil
	}
	return id
}

func masterFingerprint(master []byte) string {
	return shortFingerprint(hex.EncodeToString(masterID(master)))
}

// AccountMasterFingerprint renders the sync key code users compare across
// devices before confirming a master key. It is empty when masterStr is not
// a valid master key string.
func AccountMasterFingerprint(masterStr string) string {
	master, err := parseMasterKey(masterStr)
	if err != nil {
		return ""
	}
	return masterFingerprint(master)
}

// rotationProof tags a rewrapped enrollment object as produced by a holder
// of oldMaster rotating to newMaster: an HMAC over the new master's id and
// the device public key, keyed by an HKDF of the outgoing master. Only a
// holder of oldMaster can produce it, so a pinned device can trust the
// rotated key without asking the user to compare codes again.
func rotationProof(oldMaster, newMaster, pub []byte) []byte {
	key, err := hkdf.Key(sha256.New, oldMaster, nil, "aum-account-rotate-v1", 32)
	if err != nil {
		return nil
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(masterID(newMaster))
	mac.Write(pub)
	return mac.Sum(nil)
}

// rotatedTo reports whether this object's wrap carries a valid rotation
// proof from oldMaster to newMaster.
func (d AccountDevice) rotatedTo(oldMaster, newMaster []byte) bool {
	return d.approved() && len(d.Rotated) == 32 && hmac.Equal(d.Rotated, rotationProof(oldMaster, newMaster, d.PublicKey))
}

func accountDeviceLess(a, b AccountDevice) bool {
	if a.Created != b.Created {
		return a.Created < b.Created
	}
	return a.ID() < b.ID()
}

// GenerateAccountDeviceKey returns a fresh device private key (raw X25519
// seed bytes, as produced by crypto/ecdh).
func GenerateAccountDeviceKey() ([]byte, error) {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return k.Bytes(), nil
}

func AccountPublicKey(priv []byte) ([]byte, error) {
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return k.PublicKey().Bytes(), nil
}

func NewMasterKey() ([]byte, error) {
	master := make([]byte, 32)
	if _, err := rand.Read(master); err != nil {
		return nil, err
	}
	return master, nil
}

// MasterKeyString renders master key bytes in the form the sealed-snapshot
// password parameter expects (>= 10 chars by construction).
func MasterKeyString(master []byte) string {
	return base64.RawURLEncoding.EncodeToString(master)
}

func parseMasterKey(s string) ([]byte, error) {
	master, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(master) != 32 {
		return nil, ErrInvalidAccountDevice
	}
	return master, nil
}

func wrapMasterKey(master, pub []byte) (AccountWrappedKey, error) {
	var w AccountWrappedKey
	recipient, err := ecdh.X25519().NewPublicKey(pub)
	if err != nil {
		return w, err
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return w, err
	}
	shared, err := eph.ECDH(recipient)
	if err != nil {
		return w, err
	}
	defer clear(shared)
	info := accountDeviceDomain + string(eph.PublicKey().Bytes()) + string(pub)
	key, err := hkdf.Key(sha256.New, shared, nil, info, 32)
	if err != nil {
		return w, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return w, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return w, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return w, err
	}
	w = AccountWrappedKey{
		Ephemeral:  eph.PublicKey().Bytes(),
		Nonce:      nonce,
		Ciphertext: gcm.Seal(nil, nonce, master, []byte(accountDeviceDomain)),
	}
	return w, nil
}

func unwrapMasterKey(priv []byte, w AccountWrappedKey) ([]byte, error) {
	if len(priv) != 32 || len(w.Ephemeral) != 32 || len(w.Nonce) != 12 || len(w.Ciphertext) != 32+16 {
		return nil, ErrInvalidAccountDevice
	}
	key, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return nil, err
	}
	pub := key.PublicKey().Bytes()
	eph, err := ecdh.X25519().NewPublicKey(w.Ephemeral)
	if err != nil {
		return nil, err
	}
	shared, err := key.ECDH(eph)
	if err != nil {
		return nil, err
	}
	defer clear(shared)
	info := accountDeviceDomain + string(w.Ephemeral) + string(pub)
	derived, err := hkdf.Key(sha256.New, shared, nil, info, 32)
	if err != nil {
		return nil, err
	}
	defer clear(derived)
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	master, err := gcm.Open(nil, w.Nonce, w.Ciphertext, []byte(accountDeviceDomain))
	if err != nil {
		return nil, ErrInvalidAccountDevice
	}
	return master, nil
}

func parseAccountDevice(name string, raw []byte) (AccountDevice, error) {
	var d AccountDevice
	digest, ok := accountObjectDigestOf(name, accountDevicePrefix)
	if !ok || len(raw) > maxAccountDeviceBytes || json.Unmarshal(raw, &d) != nil ||
		d.Version != 1 || len(d.PublicKey) != 32 || d.Created <= 0 ||
		utf8.RuneCountInString(d.Name) > 128 {
		return d, ErrInvalidAccountDevice
	}
	if d.ID() != digest {
		// The object name binds the public key: a server cannot substitute a
		// different key under this name without the digest giving it away.
		return d, ErrInvalidAccountDevice
	}
	if d.Wrapped != nil && (len(d.Wrapped.Ephemeral) != 32 || len(d.Wrapped.Nonce) != 12 || len(d.Wrapped.Ciphertext) != 48) {
		return d, ErrInvalidAccountDevice
	}
	if d.Wrapped == nil && len(d.Auth) > 0 {
		return d, ErrInvalidAccountDevice
	}
	if len(d.Auth) != 0 && len(d.Auth) != 32 {
		return d, ErrInvalidAccountDevice
	}
	if d.Wrapped == nil && len(d.Rotated) > 0 {
		return d, ErrInvalidAccountDevice
	}
	if len(d.Rotated) != 0 && len(d.Rotated) != 32 {
		return d, ErrInvalidAccountDevice
	}
	return d, nil
}

// accountObjectDigestOf is accountObjectDigest generalized to one prefix.
func accountObjectDigestOf(name, prefix string) (string, bool) {
	digest := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
	if name == prefix+digest+".json" && validHash(digest) {
		return digest, true
	}
	return "", false
}

func accountTransportDevices(ctx context.Context) (transport, bool, error) {
	t, err := accountTransport()
	if err != nil {
		return t, false, err
	}
	raw, _, status, err := t.request(ctx, "GET", "/v1/capabilities", nil, nil)
	if err != nil {
		return t, false, err
	}
	var capabilities struct {
		AccountDevices int `json:"account_devices"`
	}
	if status != 200 || json.Unmarshal(raw, &capabilities) != nil || capabilities.AccountDevices != 1 {
		return t, false, ErrServerTooOld
	}
	return t, true, nil
}

// ListAccountDevices returns every enrollment object in this GitHub tenant,
// oldest first. Objects that fail validation are an error, never silently
// skipped: a substituted public key must surface, not enroll quietly.
func ListAccountDevices(ctx context.Context) ([]AccountDevice, error) {
	t, _, err := accountTransportDevices(ctx)
	if err != nil {
		return nil, err
	}
	return listAccountDevices(ctx, t)
}

func listAccountDevices(ctx context.Context, t transport) ([]AccountDevice, error) {
	files, err := t.list(ctx, accountDevicePrefix)
	if err != nil {
		return nil, err
	}
	if len(files) > maxAccountDevices {
		return nil, ErrTooManyDevices
	}
	devices := make([]AccountDevice, 0, len(files))
	for _, name := range files {
		raw, err := t.get(ctx, name, maxAccountDeviceBytes)
		if err != nil {
			return nil, err
		}
		d, err := parseAccountDevice(name, raw)
		if err != nil {
			return nil, err
		}
		devices = append(devices, d)
	}
	sort.Slice(devices, func(i, j int) bool { return accountDeviceLess(devices[i], devices[j]) })
	return devices, nil
}

func publishAccountDevice(ctx context.Context, t transport, d AccountDevice) error {
	if d.Version != 1 || len(d.PublicKey) != 32 {
		return ErrInvalidAccountDevice
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return t.put(ctx, d.ObjectName(), raw, nil)
}

// PublishAccountDevice stores one enrollment object. Callers build it with
// wrapMasterKey for an approved device or with Wrapped nil for a pending one.
func PublishAccountDevice(ctx context.Context, d AccountDevice) error {
	t, err := accountTransport()
	if err != nil {
		return err
	}
	return publishAccountDevice(ctx, t, d)
}

func deviceDisplayName() string {
	name := ""
	if h, err := os.Hostname(); err == nil {
		name = strings.TrimSpace(h)
	}
	if name == "" {
		name = "Device"
	}
	if r := []rune(name); len(r) > 64 {
		name = string(r[:64])
	}
	return name
}

// AccountKeyResult is the outcome of presenting this device's private key to
// the tenant enrollment set.
type AccountKeyResult struct {
	// Key is the master key string for sealing snapshots. Empty while Pairing,
	// and empty while Confirm asks the user to verify the fingerprint first:
	// an unpinned master key is never returned.
	Key string
	// Pairing means this device's enrollment object exists (or was just
	// published) without a wrapped key: an enrolled device must approve it.
	Pairing bool
	OwnID   string
	Devices []AccountDevice
	// Confirm means the unwrapped master key is not pinned locally yet:
	// Fingerprint is the sync key code the user must match on another synced
	// device before this device may seal or upload anything.
	Confirm     bool
	Fingerprint string
}

// account-device-key.json holds this device's X25519 private key. It is the
// only long-term secret the pairing model needs locally: losing it enrolls
// this device as new, which an approved device can confirm again. The file
// sits next to the encrypted session store and inherits the same 0600/0700
// permissions; agents already keep sign-in tokens in this directory, so a
// reader of this file owns the accounts either way.
//
// LoadAccountDeviceKey reads this device's persisted private key without
// creating one. Callers that only need the existing identity — like removing
// the enrollment object — must not generate a fresh key as a side effect.
func LoadAccountDeviceKey() ([]byte, error) {
	raw, err := os.ReadFile(path("account-device-key.json"))
	if err != nil {
		return nil, err
	}
	var stored struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	priv, err := base64.RawURLEncoding.DecodeString(stored.Key)
	if err != nil || len(priv) != 32 {
		return nil, ErrInvalidAccountDevice
	}
	return priv, nil
}

// AccountDeviceKey returns this device's private key, generating and
// persisting it on first use. The key never rotates on its own: its public
// fingerprint is the identity pairing codes compare.
func AccountDeviceKey() ([]byte, error) {
	priv, err := LoadAccountDeviceKey()
	if err == nil {
		return priv, nil
	}
	priv, err = GenerateAccountDeviceKey()
	if err != nil {
		return nil, err
	}
	stored, err := json.Marshal(struct {
		Key string `json:"key"`
	}{base64.RawURLEncoding.EncodeToString(priv)})
	if err != nil {
		return nil, err
	}
	if err := atomic("account-device-key.json", stored); err != nil {
		return nil, err
	}
	return priv, nil
}

// ForgetAccountDeviceKey deletes the persisted private key. Turning account
// sync off calls it together with the enrollment removal, so a re-enabled
// sync pairs as a fresh device instead of resurrecting a stale approval.
func ForgetAccountDeviceKey() {
	_ = os.Remove(path("account-device-key.json"))
	ForgetAccountMasterPins()
}

// account-master.json pins the master key each device ID confirmed, so a
// substituted wrap cannot silently reseal snapshots under an attacker key.
// It sits next to account-device-key.json and inherits its permissions;
// pins are keyed by device ID so several simulated devices in one test
// process do not collide.
func loadMasterPins() (map[string]string, error) {
	raw, err := os.ReadFile(path("account-master.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	var stored struct {
		Pins map[string]string `json:"pins"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	if stored.Pins == nil {
		stored.Pins = map[string]string{}
	}
	return stored.Pins, nil
}

// loadPin returns the master key bytes pinned for ownID, or nil when this
// device never confirmed one. An unreadable or malformed pin file counts as
// no pin: an unverifiable pin must never be trusted.
func loadPin(ownID string) []byte {
	pins, err := loadMasterPins()
	if err != nil {
		return nil
	}
	master, err := parseMasterKey(pins[ownID])
	if err != nil {
		return nil
	}
	return master
}

func savePin(ownID string, master []byte) error {
	pins, err := loadMasterPins()
	if err != nil {
		// A corrupt pin file must not wedge sync: rewrite it from scratch.
		pins = map[string]string{}
	}
	pins[ownID] = MasterKeyString(master)
	raw, err := json.Marshal(struct {
		Pins map[string]string `json:"pins"`
	}{pins})
	if err != nil {
		return err
	}
	return atomic("account-master.json", raw)
}

func clearPin(ownID string) {
	pins, err := loadMasterPins()
	if err != nil {
		return
	}
	if _, ok := pins[ownID]; !ok {
		return
	}
	delete(pins, ownID)
	raw, err := json.Marshal(struct {
		Pins map[string]string `json:"pins"`
	}{pins})
	if err != nil {
		return
	}
	_ = atomic("account-master.json", raw)
}

// ForgetAccountMasterPins removes every pinned master key, e.g. when the
// whole sync tenant is reset.
func ForgetAccountMasterPins() {
	_ = os.Remove(path("account-master.json"))
}

// AcquireAccountKey resolves the master key for one device private key:
//
//   - own object approved: unwraps the master key. A key already pinned for
//     this device — or one proven by a rotation tag from the pinned key —
//     returns directly; anything else asks for one fingerprint confirmation
//     (Confirm) before the key is trusted;
//   - own object pending: publishes nothing, reports Pairing;
//   - no objects yet: this device becomes the first, generates the master
//     key, wraps it to itself, pins it and publishes its enrollment object;
//   - other devices exist but not this one: publishes a pending object and
//     reports Pairing.
//
// Two devices racing to be first are settled by a convergent rule, applied
// right after a first publish and on every approved acquire: when this
// device's approved object and the oldest tagged approved object were
// created within accountSplitBrainWindow of each other, the oldest decides
// the winning master key and a device holding a different one withdraws to
// a pending object. The window keeps mid-rotation rewrites — approved
// objects briefly tagged under different masters — from triggering it.
func AcquireAccountKey(ctx context.Context, priv []byte) (AccountKeyResult, error) {
	var result AccountKeyResult
	pub, err := AccountPublicKey(priv)
	if err != nil {
		return result, ErrInvalidAccountDevice
	}
	result.OwnID = AccountDeviceID(pub)
	t, _, err := accountTransportDevices(ctx)
	if err != nil {
		return result, err
	}
	devices, err := listAccountDevices(ctx, t)
	if err != nil {
		return result, err
	}
	result.Devices = devices
	own := AccountDevice{}
	found := false
	for _, d := range devices {
		if d.ID() == result.OwnID {
			own, found = d, true
		}
	}
	switch {
	case found && own.approved():
		master, err := unwrapMasterKey(priv, *own.Wrapped)
		if err != nil {
			return result, err
		}
		if len(own.Auth) == 0 {
			// Approved before auth tags existed: tag the object under the
			// unwrapped master so rotation and the split-brain rule can
			// trust it, and keep the in-memory list consistent.
			own.Auth = deviceAuth(master, pub)
			if err := publishAccountDevice(ctx, t, own); err != nil {
				return result, err
			}
			for i := range devices {
				if devices[i].ID() == own.ID() {
					devices[i].Auth = own.Auth
				}
			}
		} else if !own.verified(master) {
			return result, ErrInvalidAccountDevice
		}
		if losingAccountDevice(devices, result.OwnID, master) {
			clearPin(result.OwnID)
			now, err := withdrawAccountDevice(ctx, t, pub, result.OwnID)
			if err != nil {
				return result, err
			}
			result.Devices = now
			result.Pairing = true
			return result, nil
		}
		key := MasterKeyString(master)
		pin := loadPin(result.OwnID)
		switch {
		case pin != nil && bytes.Equal(pin, master):
			result.Key = key
		case pin != nil && own.rotatedTo(pin, master):
			// The master rotated under a key this device already pinned:
			// the rotation proof on our own object authorizes the new key.
			if err := savePin(result.OwnID, master); err != nil {
				return result, err
			}
			result.Key = key
		default:
			// First approval, a re-approval, or a master this device cannot
			// trace back to its pin: the user confirms the fingerprint once.
			result.Confirm = true
			result.Fingerprint = masterFingerprint(master)
		}
		return result, nil
	case found:
		result.Pairing = true
		return result, nil
	}
	pending := AccountDevice{Version: 1, PublicKey: pub, Name: deviceDisplayName(), Created: time.Now().Unix()}
	if len(devices) > 0 {
		if err := publishAccountDevice(ctx, t, pending); err != nil {
			return result, err
		}
		result.Devices = append(append([]AccountDevice(nil), devices...), pending)
		result.Pairing = true
		return result, nil
	}
	master, err := NewMasterKey()
	if err != nil {
		return result, err
	}
	wrapped, err := wrapMasterKey(master, pub)
	if err != nil {
		return result, err
	}
	first := pending
	first.Wrapped = &wrapped
	first.Auth = deviceAuth(master, pub)
	if err := publishAccountDevice(ctx, t, first); err != nil {
		return result, err
	}
	// Settle a simultaneous first enrollment against the convergent rule.
	now, err := listAccountDevices(ctx, t)
	if err != nil {
		return result, err
	}
	if losingAccountDevice(now, result.OwnID, master) {
		clearPin(result.OwnID)
		now, err = withdrawAccountDevice(ctx, t, pub, result.OwnID)
		if err != nil {
			return result, err
		}
		result.Devices = now
		result.Pairing = true
		return result, nil
	}
	result.Devices = now
	key := MasterKeyString(master)
	if err := savePin(result.OwnID, master); err != nil {
		return result, err
	}
	result.Key = key
	return result, nil
}

// losingAccountDevice reports whether this device sits in the losing group of
// a simultaneous first enrollment: this device's own approved object and the
// oldest tagged approved object were created within accountSplitBrainWindow
// of each other, and that oldest one carries an auth tag that does not
// verify under this device's master, so this device's group must withdraw.
// Untagged approved objects are ignored, the oldest tagged device itself
// always keeps its key, and pairs created outside the window — like
// survivors observed mid-rotation — never withdraw.
func losingAccountDevice(devices []AccountDevice, ownID string, master []byte) bool {
	var oldest, own *AccountDevice
	for i := range devices {
		d := &devices[i]
		if !d.approved() {
			continue
		}
		if d.ID() == ownID {
			own = d
		}
		if len(d.Auth) == 0 {
			continue
		}
		if oldest == nil || accountDeviceLess(*d, *oldest) {
			oldest = d
		}
	}
	if own == nil || oldest == nil || oldest.ID() == ownID {
		return false
	}
	diff := own.Created - oldest.Created
	if diff < 0 {
		diff = -diff
	}
	if diff > accountSplitBrainWindow {
		return false
	}
	return !oldest.verified(master)
}

// withdrawAccountDevice deletes this device's approved enrollment object and
// republishes the same key as pending, returning the refreshed device list.
func withdrawAccountDevice(ctx context.Context, t transport, pub []byte, ownID string) ([]AccountDevice, error) {
	if err := t.delete(ctx, accountDevicePrefix+ownID+".json"); err != nil {
		return nil, err
	}
	pending := AccountDevice{Version: 1, PublicKey: pub, Name: deviceDisplayName(), Created: time.Now().Unix()}
	if err := publishAccountDevice(ctx, t, pending); err != nil {
		return nil, err
	}
	return listAccountDevices(ctx, t)
}

// ConfirmAccountMaster pins the master key after the user verified its sync
// key code on another synced device. The fingerprint must match what this
// device's approved object currently unwraps to — a mismatch means the
// enrollment changed underneath the confirmation and nothing is pinned.
func ConfirmAccountMaster(ctx context.Context, priv []byte, fingerprint string) (AccountKeyResult, error) {
	var result AccountKeyResult
	pub, err := AccountPublicKey(priv)
	if err != nil {
		return result, ErrInvalidAccountDevice
	}
	result.OwnID = AccountDeviceID(pub)
	t, _, err := accountTransportDevices(ctx)
	if err != nil {
		return result, err
	}
	devices, err := listAccountDevices(ctx, t)
	if err != nil {
		return result, err
	}
	result.Devices = devices
	var own *AccountDevice
	for i := range devices {
		if devices[i].ID() == result.OwnID && devices[i].approved() {
			own = &devices[i]
		}
	}
	if own == nil {
		return result, ErrAccountDeviceChanged
	}
	master, err := unwrapMasterKey(priv, *own.Wrapped)
	if err != nil {
		return result, err
	}
	if len(own.Auth) == 0 {
		// Same repair as AcquireAccountKey: tag the object under the
		// unwrapped master so later rotations can trust it.
		own.Auth = deviceAuth(master, pub)
		if err := publishAccountDevice(ctx, t, *own); err != nil {
			return result, err
		}
	} else if !own.verified(master) {
		return result, ErrInvalidAccountDevice
	}
	key := MasterKeyString(master)
	if masterFingerprint(master) != fingerprint {
		return result, ErrAccountDeviceChanged
	}
	if err := savePin(result.OwnID, master); err != nil {
		return result, err
	}
	result.Key = key
	return result, nil
}

// RejectAccountMaster answers "the sync key codes did not match": the local
// pin is dropped and this device's enrollment returns to pending, so nothing
// sealed under the suspect master is ever uploaded.
func RejectAccountMaster(ctx context.Context, priv []byte) error {
	pub, err := AccountPublicKey(priv)
	if err != nil {
		return ErrInvalidAccountDevice
	}
	ownID := AccountDeviceID(pub)
	clearPin(ownID)
	t, _, err := accountTransportDevices(ctx)
	if err != nil {
		return err
	}
	_, err = withdrawAccountDevice(ctx, t, pub, ownID)
	return err
}

// ApproveAccountDevice wraps the master key to the pending device identified
// by id. expectedPub is the public key whose fingerprint the user confirmed;
// if the stored object no longer carries it, nothing is approved.
func ApproveAccountDevice(ctx context.Context, masterStr, id string, expectedPub []byte) error {
	master, err := parseMasterKey(masterStr)
	if err != nil {
		return err
	}
	t, _, err := accountTransportDevices(ctx)
	if err != nil {
		return err
	}
	devices, err := listAccountDevices(ctx, t)
	if err != nil {
		return err
	}
	for _, d := range devices {
		if d.ID() != id {
			continue
		}
		if len(expectedPub) > 0 && string(d.PublicKey) != string(expectedPub) {
			return ErrAccountDeviceChanged
		}
		if d.approved() {
			return nil
		}
		wrapped, err := wrapMasterKey(master, d.PublicKey)
		if err != nil {
			return err
		}
		d.Wrapped = &wrapped
		d.Auth = deviceAuth(master, d.PublicKey)
		return publishAccountDevice(ctx, t, d)
	}
	return ErrAccountDeviceChanged
}

// RevokeAccountDevice removes one device's enrollment. Revoking an approved
// device rotates the master key: every remaining approved device whose auth
// tag verifies under the outgoing master gets the new master wrapped to its
// key — forged or untagged approved objects are deleted instead of receiving
// it — and each rewrapped object carries a rotation proof so pinned devices
// accept the new master without re-confirming. The returned string is the
// new master for the caller to re-seal its snapshot with, and ownID names
// the caller's device so its object is republished after the others: a
// partial rotation then leaves this device on the old key it can still
// unwrap. Revoking a pending device just deletes its object and returns the
// master unchanged.
func RevokeAccountDevice(ctx context.Context, masterStr, id, ownID string) (string, error) {
	oldMaster, err := parseMasterKey(masterStr)
	if err != nil {
		return "", err
	}
	t, _, err := accountTransportDevices(ctx)
	if err != nil {
		return "", err
	}
	devices, err := listAccountDevices(ctx, t)
	if err != nil {
		return "", err
	}
	var target *AccountDevice
	for i := range devices {
		if devices[i].ID() == id {
			target = &devices[i]
		}
	}
	if target == nil {
		return "", ErrAccountDeviceChanged
	}
	if !target.approved() {
		if err := t.delete(ctx, target.ObjectName()); err != nil {
			return "", err
		}
		return masterStr, nil
	}
	next, err := NewMasterKey()
	if err != nil {
		return "", err
	}
	var own *AccountDevice
	var survivors []AccountDevice
	for i := range devices {
		d := &devices[i]
		if d.ID() == id || !d.approved() {
			continue
		}
		if !d.verified(oldMaster) {
			if err := t.delete(ctx, d.ObjectName()); err != nil {
				return "", err
			}
			continue
		}
		if d.ID() == ownID {
			own = d
		} else {
			survivors = append(survivors, *d)
		}
	}
	rewrap := func(d AccountDevice) error {
		wrapped, err := wrapMasterKey(next, d.PublicKey)
		if err != nil {
			return err
		}
		d.Wrapped = &wrapped
		d.Auth = deviceAuth(next, d.PublicKey)
		d.Rotated = rotationProof(oldMaster, next, d.PublicKey)
		return publishAccountDevice(ctx, t, d)
	}
	for _, d := range survivors {
		if err := rewrap(d); err != nil {
			return "", err
		}
	}
	if own != nil {
		if err := rewrap(*own); err != nil {
			return "", err
		}
	}
	if ownID != "" {
		// The caller generated next itself, so pin it directly instead of
		// relying on the rotation proof surviving the next acquire.
		if err := savePin(ownID, next); err != nil {
			return "", err
		}
	}
	if err := t.delete(ctx, target.ObjectName()); err != nil {
		return "", err
	}
	return MasterKeyString(next), nil
}

// DeleteAccountDevice removes one enrollment object by digest. Only
// well-formed accounts-device names are accepted.
func DeleteAccountDevice(ctx context.Context, id string) error {
	if _, ok := accountObjectDigestOf(accountDevicePrefix+id+".json", accountDevicePrefix); !ok {
		return ErrInvalidAccountDevice
	}
	t, err := accountTransport()
	if err != nil {
		return err
	}
	return t.delete(ctx, accountDevicePrefix+id+".json")
}

// DeleteOwnAccountDevice removes this device's enrollment object. Turning
// account sync off calls it so the device does not linger as approved.
func DeleteOwnAccountDevice(ctx context.Context, priv []byte) error {
	pub, err := AccountPublicKey(priv)
	if err != nil {
		return ErrInvalidAccountDevice
	}
	return DeleteAccountDevice(ctx, AccountDeviceID(pub))
}

// ResetAccountSync deletes every device enrollment object and every account
// snapshot in the tenant: the escape hatch for a tenant whose only approved
// device is gone, where every device would otherwise wait for an approval
// that can never come. This device then founds a fresh sync on its next
// cycle; other devices must pair again. Locally saved accounts are untouched.
func ResetAccountSync(ctx context.Context) (int, error) {
	t, err := accountTransport()
	if err != nil {
		return 0, err
	}
	files, err := t.list(ctx, append([]string{accountDevicePrefix}, accountPrefixes...)...)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, name := range files {
		_, isDevice := accountObjectDigestOf(name, accountDevicePrefix)
		if !validAccountObject(name) && !isDevice {
			return removed, errors.New("invalid account sync object name")
		}
		if err := t.delete(ctx, name); err != nil {
			return removed, err
		}
		removed++
	}
	ForgetAccountMasterPins()
	return removed, nil
}
