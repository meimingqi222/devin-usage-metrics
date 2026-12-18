package syncclient

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
// sealed to PublicKey.
type AccountDevice struct {
	Version   int                `json:"version"`
	PublicKey []byte             `json:"public_key"`
	Name      string             `json:"name,omitempty"`
	Created   int64              `json:"created"`
	Wrapped   *AccountWrappedKey `json:"wrapped,omitempty"`
}

func (d AccountDevice) ID() string { return hash(d.PublicKey) }

func (d AccountDevice) ObjectName() string { return accountDevicePrefix + d.ID() + ".json" }

// Fingerprint is the short pairing code shown on both devices before approval:
// the first 64 bits of the public-key digest in hex groups.
func (d AccountDevice) Fingerprint() string {
	h := strings.ToUpper(d.ID())
	parts := make([]string, 0, 4)
	for i := 0; i < 16 && i+4 <= len(h); i += 4 {
		parts = append(parts, h[i:i+4])
	}
	return strings.Join(parts, "-")
}

func (d AccountDevice) approved() bool { return d.Wrapped != nil }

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
	// Key is the master key string for sealing snapshots. Empty while Pairing.
	Key string
	// Pairing means this device's enrollment object exists (or was just
	// published) without a wrapped key: an enrolled device must approve it.
	Pairing bool
	OwnID   string
	Devices []AccountDevice
}

// account-device-key.json holds this device's X25519 private key. It is the
// only long-term secret the pairing model needs locally: losing it enrolls
// this device as new, which an approved device can confirm again. The file
// sits next to the encrypted session store and inherits the same 0600/0700
// permissions; agents already keep sign-in tokens in this directory, so a
// reader of this file owns the accounts either way.
func loadAccountDeviceKey() ([]byte, error) {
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
	priv, err := loadAccountDeviceKey()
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
}

// AcquireAccountKey resolves the master key for one device private key:
//
//   - own object approved: unwraps and returns the master key;
//   - own object pending: publishes nothing, reports Pairing;
//   - no objects yet: this device becomes the first, generates the master
//     key, wraps it to itself and publishes its enrollment object;
//   - other devices exist but not this one: publishes a pending object and
//     reports Pairing.
//
// Two devices racing to be first are settled by enrollment order: after
// publishing, the later one withdraws to a pending object.
func AcquireAccountKey(ctx context.Context, priv []byte) (AccountKeyResult, error) {
	var result AccountKeyResult
	pub, err := AccountPublicKey(priv)
	if err != nil {
		return result, ErrInvalidAccountDevice
	}
	result.OwnID = hash(pub)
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
		result.Key = MasterKeyString(master)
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
	if err := publishAccountDevice(ctx, t, first); err != nil {
		return result, err
	}
	// Settle a simultaneous first enrollment: if another approved device was
	// published earlier, withdraw to pending and let it approve us.
	now, err := listAccountDevices(ctx, t)
	if err != nil {
		return result, err
	}
	for _, d := range now {
		if d.ID() != result.OwnID && d.approved() && accountDeviceLess(d, first) {
			if err := t.delete(ctx, first.ObjectName()); err != nil {
				return result, err
			}
			if err := publishAccountDevice(ctx, t, pending); err != nil {
				return result, err
			}
			result.Devices = now
			result.Pairing = true
			return result, nil
		}
	}
	result.Devices = now
	result.Key = MasterKeyString(master)
	return result, nil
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
		return publishAccountDevice(ctx, t, d)
	}
	return ErrAccountDeviceChanged
}

// RevokeAccountDevice removes one device's enrollment. Revoking an approved
// device rotates the master key: every remaining approved device gets the new
// master wrapped to its key, and the returned string is the new master for
// the caller to re-seal its snapshot with. Revoking a pending device just
// deletes its object and returns the master unchanged.
func RevokeAccountDevice(ctx context.Context, masterStr, id string) (string, error) {
	if _, err := parseMasterKey(masterStr); err != nil {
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
	for _, d := range devices {
		if d.ID() == id || !d.approved() {
			continue
		}
		wrapped, err := wrapMasterKey(next, d.PublicKey)
		if err != nil {
			return "", err
		}
		d.Wrapped = &wrapped
		if err := publishAccountDevice(ctx, t, d); err != nil {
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
	return DeleteAccountDevice(ctx, hash(pub))
}

// DropAllAccountSnapshots deletes every encrypted account snapshot in the
// tenant. It is the explicit escape hatch for forgotten legacy passwords:
// snapshots sealed with a retired password can never be opened again, and
// each device re-uploads its locally saved accounts under the master key.
func DropAllAccountSnapshots(ctx context.Context) (int, error) {
	t, err := accountTransport()
	if err != nil {
		return 0, err
	}
	files, err := t.list(ctx, accountPrefixes...)
	if err != nil {
		return 0, err
	}
	dropped := 0
	for _, name := range files {
		if !validAccountObject(name) {
			return dropped, errors.New("invalid account backup object name")
		}
		if err := t.delete(ctx, name); err != nil {
			return dropped, err
		}
		dropped++
	}
	return dropped, nil
}
