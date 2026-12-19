package syncclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/accounts"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncdiag"
)

const (
	accountV1Prefix = "accounts-v1-"
	accountV2Prefix = "accounts-v2-"
)

var accountPrefixes = []string{accountV1Prefix, accountV2Prefix}

// Account sync failures a user can act on. The desktop UI matches these with
// errors.Is; the message text is also the syncdiag error code, so do not reword.
var (
	ErrNotSignedIn    = errors.New("sign in to sync before enabling account sync")
	ErrSyncReenabled  = errors.New("account sync must be enabled again for this server and GitHub account")
	ErrServerTooOld   = errors.New("update the sync server to support encrypted account backups")
	ErrTooManyDevices = errors.New("too many account backup devices")
	ErrTooManyRemote  = errors.New("too many accounts in remote backups")
	ErrSyncAborted    = errors.New("account sync was disabled or its account changed")
)

// AccountSyncConfig stores consent and scope, never the password itself.
type AccountSyncConfig struct {
	Enabled  bool   `json:"enabled"`
	Scope    string `json:"scope,omitempty"`
	Remember bool   `json:"remember,omitempty"`
}

// accountSyncConfigCache keeps the last read or saved consent per file. The
// desktop reads it while drawing every frame, and only this app writes the
// file, so reading the disk each time bought nothing. Keyed by path because
// the config directory can change (tests point it at a fresh one).
var accountSyncConfigCache struct {
	sync.Mutex
	path string
	cfg  AccountSyncConfig
}

func ReadAccountSyncConfig() AccountSyncConfig {
	p := path("account-sync.json")
	cache := &accountSyncConfigCache
	cache.Lock()
	defer cache.Unlock()
	if cache.path == p {
		return cache.cfg
	}
	var c AccountSyncConfig
	raw, err := os.ReadFile(p)
	if err == nil {
		_ = json.Unmarshal(raw, &c)
	}
	cache.path, cache.cfg = p, c
	return c
}

func SaveAccountSyncConfig(c AccountSyncConfig) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	cache := &accountSyncConfigCache
	cache.Lock()
	defer cache.Unlock()
	if err := atomic("account-sync.json", raw); err != nil {
		cache.path = "" // the file's state is unknown; read it again
		return err
	}
	cache.path, cache.cfg = path("account-sync.json"), c
	return nil
}

func accountTransport() (transport, error) {
	c := ReadConfig()
	// Config.Enabled controls usage sync only. Account sync has its own
	// consent in AccountSyncConfig and shares only the server and sign-in.
	base, err := baseURL(c.APIURL)
	if err != nil {
		return transport{}, err
	}
	s, err := loadSession()
	if err != nil || s.Token == "" || s.Expires <= time.Now().Unix() {
		return transport{}, ErrNotSignedIn
	}
	return transport{base, s.Token}, nil
}

func AccountSyncScope() (string, error) {
	t, err := accountTransport()
	if err != nil {
		return "", err
	}
	return t.account(), nil
}

type AccountSyncResult struct {
	accounts.SyncResult
	Devices int
	// Unreadable counts remote devices whose snapshots neither password could
	// open: devices still sealed with a retired password (mid-rotation) or
	// offline and out of date. They are skipped, never merged.
	Unreadable int
	// V2Unsupported means the server only protects v1 snapshots. Legacy-provider
	// sync continues there, while the newer providers wait for a server update.
	V2Unsupported bool
}

// SyncAccounts reconciles encrypted saved accounts across devices. Each device
// publishes its own snapshot; additions, edits and deletions are merged while
// active agent sign-ins are kept out of the write path. prevPassword, when the
// password was just rotated, still opens snapshots sealed with the previous
// one so the rotation publishes a complete merge.
func SyncAccounts(ctx context.Context, store *accounts.Store, password, scope, prevPassword string) (result AccountSyncResult, err error) {
	ctx = context.WithValue(ctx, responseLimitKey{}, accounts.MaxSyncObjectBytes)
	ctx = syncdiag.WithFields(syncdiag.WithRun(ctx), "operation", "account_sync")
	ctx, finish := syncdiag.Stage(ctx, "account_sync")
	defer func() { finish(err) }()
	if err = accounts.CheckBackupPassword(password); err != nil {
		return
	}
	t, err := accountTransport()
	if err != nil {
		return result, err
	}
	consent := ReadAccountSyncConfig()
	if !consent.Enabled || consent.Scope != scope || t.account() != scope {
		return result, ErrSyncReenabled
	}
	if !store.Enabled() {
		return result, accounts.ErrDisabled
	}
	id, err := device()
	if err != nil {
		return result, err
	}
	// Old servers would garbage-collect independent account snapshots. Require
	// explicit retention before sending a single credential byte. A server
	// without account_backups_v2 still serves the original v1 protocol, but the
	// newer providers stay local until it is upgraded.
	raw, _, status, err := t.request(ctx, "GET", "/v1/capabilities", nil, nil)
	if err != nil {
		return result, err
	}
	var capabilities struct {
		AccountBackups   int `json:"account_backups"`
		AccountBackupsV2 int `json:"account_backups_v2"`
	}
	if status != 200 || json.Unmarshal(raw, &capabilities) != nil || capabilities.AccountBackups != 1 {
		return result, ErrServerTooOld
	}
	v2Supported := capabilities.AccountBackupsV2 == 1
	result.V2Unsupported = !v2Supported
	readPrefixes := accountPrefixes
	if !v2Supported {
		readPrefixes = []string{accountV1Prefix}
	}
	files, err := t.list(ctx, readPrefixes...)
	if err != nil {
		return result, err
	}
	devices, err := groupAccountObjects(files)
	if err != nil {
		return result, err
	}
	if len(devices) > 64 {
		return result, ErrTooManyDevices
	}
	var remoteBackups []accounts.Backup
	unreadable := 0
	readable := 0
	ownUnreadable := false
	ownDigest := hash([]byte(id))
	digests := make([]string, 0, len(devices))
	for digest := range devices {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	for _, digest := range digests {
		deviceReadable := false
		names := append([]string(nil), devices[digest]...)
		sort.Strings(names)
		for _, name := range names {
			raw, err := t.get(ctx, name, accounts.MaxSyncObjectBytes)
			if err != nil {
				return result, err
			}
			b, err := accounts.OpenBackup(raw, password)
			if err != nil && prevPassword != "" && prevPassword != password {
				b, err = accounts.OpenBackup(raw, prevPassword)
			}
			if err != nil {
				continue
			}
			deviceReadable = true
			remoteBackups = append(remoteBackups, accounts.Syncable(b))
		}
		if deviceReadable {
			readable++
		} else {
			// A device whose snapshots are all sealed with a password this device
			// does not hold — one that has not received a rotation yet, or a
			// damaged copy — must not abort the cycle, or no device could ever
			// change the password. Skip it and report the count; the guard below
			// still rejects an outright wrong password before publishing anything.
			unreadable++
			if digest == ownDigest {
				ownUnreadable = true
			}
		}
	}
	if ownUnreadable && readable > 0 {
		// This device's own previous snapshot is resealed under the current
		// key later in this same cycle, so it is not unreadable in any
		// actionable sense while another device's data came through.
		unreadable--
	}
	result.Unreadable = unreadable
	if len(devices) > 0 && readable == 0 {
		// Nothing unlocked, including our own previous snapshot: the entered
		// password is simply wrong. Never publish or import in that case.
		return result, accounts.ErrBackupPassword
	}
	if err = ctx.Err(); err != nil {
		return
	}
	// Snapshot before import keeps downloaded credentials' original timestamp.
	// Identity-precision folding is not associative: a bare email is safe only
	// after every workspace from every device is present, so merge the complete
	// set in one call rather than folding device by device.
	local, err := store.Snapshot()
	if err != nil {
		return result, err
	}
	remoteBackups = append(remoteBackups, accounts.Syncable(local))
	merged := accounts.Syncable(accounts.MergeSync(remoteBackups...))
	if len(merged.Entries) > accounts.MaxBackupAccounts {
		return result, ErrTooManyRemote
	}
	legacy := accounts.SyncableV1(merged)
	rawV1, err := accounts.SealBackup(legacy, password)
	if err != nil {
		return result, err
	}
	rawV2, err := accounts.SealBackup(merged, password)
	if err != nil {
		return result, err
	}
	if len(rawV1) > accounts.MaxSyncObjectBytes || len(rawV2) > accounts.MaxSyncObjectBytes {
		return result, errors.New("encrypted account backup exceeds sync size limit")
	}
	if err = ctx.Err(); err != nil {
		return
	}
	consent = ReadAccountSyncConfig()
	current, currentErr := AccountSyncScope()
	if !consent.Enabled || consent.Scope != scope || currentErr != nil || current != scope {
		return result, ErrSyncAborted
	}
	if !store.Enabled() {
		return result, accounts.ErrDisabled
	}
	digest := ownDigest
	legacyComplete := reflect.DeepEqual(legacy, merged)
	uploads := []struct {
		prefix string
		raw    []byte
	}{{accountV1Prefix, rawV1}}
	if v2Supported {
		uploads = append(uploads, struct {
			prefix string
			raw    []byte
		}{accountV2Prefix, rawV2})
	}
	for _, upload := range uploads {
		// v1 first: if the process dies between writes, legacy clients still carry
		// the update and v2 clients merge the newer v1 object on the next read.
		writeErr := t.put(ctx, upload.prefix+digest+".json", upload.raw, nil)
		if writeErr != nil && upload.prefix == accountV2Prefix && legacyComplete {
			// A duplicate v2 object adds no account or tombstone when v1 already
			// covers the merge. Do not let its storage/write failure block the
			// original v1 sync protocol, especially for tenants near object quota.
			syncdiag.Log(ctx, "account_sync_redundant_v2_write_failed", "error", syncdiag.ErrorCode(writeErr))
			continue
		}
		if writeErr != nil {
			err = writeErr
			return
		}
	}
	if err = ctx.Err(); err != nil {
		return
	}
	// Turning off or changing the endpoint during networking prevents a late import.
	consent = ReadAccountSyncConfig()
	current, currentErr = AccountSyncScope()
	if !consent.Enabled || consent.Scope != scope || currentErr != nil || current != scope {
		return result, ErrSyncAborted
	}
	result.SyncResult, err = store.ApplySync(merged)
	result.Devices = len(devices)
	syncdiag.Log(ctx, "account_sync_result", "added", result.Added, "updated", result.Updated, "removed", result.Removed, "protected", result.Protected, "devices", result.Devices, "unreadable", result.Unreadable, "v2_unsupported", result.V2Unsupported, "error", syncdiag.ErrorCode(err))
	return
}

func accountObjectDigest(name string) (string, bool) {
	for _, prefix := range accountPrefixes {
		digest := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
		if name == prefix+digest+".json" && validHash(digest) {
			return digest, true
		}
	}
	return "", false
}

func validAccountObject(name string) bool {
	_, ok := accountObjectDigest(name)
	return ok
}

func groupAccountObjects(files []string) (map[string][]string, error) {
	devices := map[string][]string{}
	for _, name := range files {
		digest, ok := accountObjectDigest(name)
		if !ok {
			return nil, errors.New("invalid account backup object name")
		}
		devices[digest] = append(devices[digest], name)
	}
	return devices, nil
}

func accountSnapshotNames() ([]string, error) {
	id, err := device()
	if err != nil {
		return nil, err
	}
	digest := hash([]byte(id))
	return []string{accountV1Prefix + digest + ".json", accountV2Prefix + digest + ".json"}, nil
}

// DeleteAccountSnapshot removes one encrypted account object in this GitHub
// tenant. Only accounts-v1/v2 object names are accepted; usage objects cannot be
// deleted through this path even if the server were to allow it.
func DeleteAccountSnapshot(ctx context.Context, name string) error {
	if !validAccountObject(name) {
		return errors.New("invalid account backup object name")
	}
	t, err := accountTransport()
	if err != nil {
		return err
	}
	return t.delete(ctx, name)
}

// DeleteOwnAccountSnapshot removes this device's snapshot. Turning account sync
// off calls it so a reinstall does not keep occupying a device slot.
func DeleteOwnAccountSnapshot(ctx context.Context) error {
	names, err := accountSnapshotNames()
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := DeleteAccountSnapshot(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// DeleteOwnAccountSnapshotIfDisabled is the disable-sync path. A late worker
// must not delete a snapshot after the user has already turned sync back on.
func DeleteOwnAccountSnapshotIfDisabled(ctx context.Context) error {
	if ReadAccountSyncConfig().Enabled {
		return nil
	}
	return DeleteOwnAccountSnapshot(ctx)
}

// DropUnreadableAccountSnapshots deletes tenant snapshots neither password can
// open. If nothing opens, the password is treated as wrong and nothing is deleted.
func DropUnreadableAccountSnapshots(ctx context.Context, password, prevPassword string) (dropped int, err error) {
	t, err := accountTransport()
	if err != nil {
		return 0, err
	}
	files, err := t.list(ctx, accountPrefixes...)
	if err != nil {
		return 0, err
	}
	var unreadable []string
	for _, name := range files {
		if !validAccountObject(name) {
			return 0, errors.New("invalid account backup object name")
		}
		raw, getErr := t.get(ctx, name, accounts.MaxSyncObjectBytes)
		if getErr != nil {
			return dropped, getErr
		}
		_, openErr := accounts.OpenBackup(raw, password)
		if openErr != nil && prevPassword != "" && prevPassword != password {
			_, openErr = accounts.OpenBackup(raw, prevPassword)
		}
		if openErr != nil {
			unreadable = append(unreadable, name)
			continue
		}
	}
	for _, name := range unreadable {
		if err := t.delete(ctx, name); err != nil {
			return dropped, err
		}
		dropped++
	}
	return dropped, nil
}

// DropForeignAccountSnapshots deletes every account snapshot except this device's.
// Live devices re-upload on their next sync; it is the way to free the 64-device cap.
func DropForeignAccountSnapshots(ctx context.Context) (dropped int, err error) {
	ownNames, err := accountSnapshotNames()
	if err != nil {
		return 0, err
	}
	own, _ := accountObjectDigest(ownNames[0])
	t, err := accountTransport()
	if err != nil {
		return 0, err
	}
	files, err := t.list(ctx, accountPrefixes...)
	if err != nil {
		return 0, err
	}
	for _, name := range files {
		digest, ok := accountObjectDigest(name)
		if !ok {
			return dropped, errors.New("invalid account backup object name")
		}
		if digest == own {
			continue
		}
		if err := t.delete(ctx, name); err != nil {
			return dropped, err
		}
		dropped++
	}
	return dropped, nil
}
