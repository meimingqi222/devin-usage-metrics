package desktop

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/devin-usage-metrics/internal/accounts"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncclient"
)

type accountBackupUI struct {
	open                          bool
	mode, file, password, confirm string
	message                       string
	preview                       *accounts.Backup
	generation                    uint64
	showPassword                  bool
	// enableSwitching backs the explicit checkbox that appears when account
	// sync needs to turn account switching on; unchecked blocks "Start syncing".
	enableSwitching bool
}

// accountSyncState tracks the pairing-based sync. There is no password any
// more: every cycle re-acquires the master key by unwrapping it with this
// device's private key, so restarts, rotations and revocations are all the
// same code path.
type accountSyncState struct {
	scope, message, detail   string
	failed                   bool
	cancel                   context.CancelFunc
	generation               uint64
	details, dirty           bool
	quotaPending, quotaForce bool
	authRequired             bool
	// pairing means this device published its enrollment object but no
	// approved device has wrapped the master key to it yet. The accounts
	// page shows the pairing code the user compares on the other device.
	pairing                                   bool
	pairingPoll                               bool   // a re-check timer is already scheduled while pairing
	confirming                                bool   // master key acquired but its fingerprint is not confirmed yet
	rejectedMaster                            bool   // the user rejected a mismatched sync key code; kept until a key is confirmed
	confirmFingerprint                        string // sync key code awaiting the user's match
	key                                       string // current master key, held only in memory
	prevKey                                   string // master key held before the last rotation, for one catch-up sync
	keyPriv                                   []byte // this device's private key, held only in memory
	devices                                   []syncclient.AccountDevice
	ownPub                                    []byte
	pendingOff                                bool
	pendingDropUnreadable, pendingDropForeign bool
	pendingReset                              bool   // reset account sync awaiting confirmation
	pendingRejectMaster                       bool   // reject the unconfirmed master key awaiting confirmation
	pendingRevoke                             string // device id awaiting revoke confirmation
	approvePub                                []byte // pending device's key the user is asked to compare
	approveID, approveName                    string
	migration                                 bool // legacy password-sealed snapshots detected
	lastAt                                    time.Time
	result                                    syncclient.AccountSyncResult
}

// accountPairingPollInterval is how often a pairing device re-checks whether
// another device approved it; a variable so tests can shorten it.
var accountPairingPollInterval = 10 * time.Second

// schedulePairingPoll re-runs the sync shortly while this device waits for
// approval. At most one timer is pending; stale ones are dropped by the
// generation check.
func (a *App) schedulePairingPoll() {
	if a.accountSync.pairingPoll {
		return
	}
	a.accountSync.pairingPoll = true
	generation := a.accountSync.generation
	time.AfterFunc(accountPairingPollInterval, func() {
		a.post(func() {
			if generation != a.accountSync.generation {
				return
			}
			a.accountSync.pairingPoll = false
			if !a.accountSync.pairing {
				return
			}
			a.syncAccounts()
		})
	})
}

func (a *App) openAccountBackup(mode string) {
	if a.busy["account-backup"] {
		return
	}
	a.backupUI = accountBackupUI{open: true, mode: mode, enableSwitching: true, generation: a.backupUI.generation + 1}
}

func (a *App) closeAccountBackup() {
	a.backupUI = accountBackupUI{generation: a.backupUI.generation + 1}
}

func (a *App) lockAccountSync() {
	if a.accountSync.cancel != nil {
		a.accountSync.cancel()
	}
	// A quota refresh deferred behind the sync belongs to the quota card,
	// not to the sync: dropping it with the sync state left the card stale
	// until the next manual refresh.
	pending, force := a.accountSync.quotaPending, a.accountSync.quotaForce
	a.accountSync = accountSyncState{generation: a.accountSync.generation + 1}
	if pending {
		a.refreshQuota(force)
	}
}

func (a *App) disableAccountSync() error {
	scope := syncclient.ReadAccountSyncConfig().Scope
	a.lockAccountSync()
	if err := syncclient.SaveAccountSyncConfig(syncclient.AccountSyncConfig{}); err != nil {
		return err
	}
	a.forgetAccountPassword(scope) // cleans up passwords remembered before the pairing model
	a.dropOwnAccountSnapshot()
	a.dropOwnAccountDevice()
	return nil
}

func (a *App) dropOwnAccountSnapshot() {
	if a.busy["account-drop-own"] {
		return
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.work("account-drop-own", func() func() {
		err := syncclient.DeleteOwnAccountSnapshotIfDisabled(ctx)
		return func() {
			if err != nil && !errors.Is(err, syncclient.ErrNotSignedIn) && !errors.Is(err, context.Canceled) {
				a.accountSync.detail = err.Error()
			}
		}
	})
}

// dropOwnAccountDevice removes this device's enrollment object so it stops
// occupying a pairing slot, then forgets the private key: re-enabling sync
// pairs this device as new instead of resurrecting the old approval.
func (a *App) dropOwnAccountDevice() {
	priv := a.accountSync.keyPriv
	if len(priv) == 0 {
		// The in-memory key is gone (fresh process): load the persisted one
		// BEFORE forgetting it — generating a replacement here would delete
		// nothing, since the enrollment object is keyed by the original key.
		if loaded, err := syncclient.LoadAccountDeviceKey(); err == nil {
			priv = loaded
		}
	}
	syncclient.ForgetAccountDeviceKey()
	if len(priv) == 0 {
		return
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.work("account-drop-device", func() func() {
		err := syncclient.DeleteOwnAccountDevice(ctx, priv)
		return func() {
			if err != nil && !errors.Is(err, syncclient.ErrNotSignedIn) && !errors.Is(err, context.Canceled) {
				a.accountSync.detail = err.Error()
			}
		}
	})
}

func (a *App) dropUnreadableAccountSnapshots() {
	if a.busy["account-prune"] || a.accountSync.key == "" {
		return
	}
	key, generation := a.accountSync.key, a.accountSync.generation
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.work("account-prune", func() func() {
		dropped, err := syncclient.DropUnreadableAccountSnapshots(ctx, key, "")
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			if err != nil {
				a.accountSync.message, a.accountSync.detail, a.accountSync.failed = a.accountBackupError(err), a.accountBackupErrorDetail(err), true
				return
			}
			a.accountSync.result.Unreadable = 0
			a.accountSync.migration = false
			if dropped > 0 {
				a.accountSync.message = fmt.Sprintf(a.t("Removed %d unread snapshot(s).", "已移除 %d 个无法解开的快照。"), dropped)
				a.accountSync.failed = false
			}
			a.syncAccounts()
		}
	})
}

func (a *App) dropForeignAccountSnapshots() {
	if a.busy["account-prune"] {
		return
	}
	generation := a.accountSync.generation
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.work("account-prune", func() func() {
		dropped, err := syncclient.DropForeignAccountSnapshots(ctx)
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			if err != nil {
				a.accountSync.message, a.accountSync.detail, a.accountSync.failed = a.accountBackupError(err), a.accountBackupErrorDetail(err), true
				return
			}
			if dropped > 0 {
				a.accountSync.message = fmt.Sprintf(a.t("Removed %d other device snapshot(s).", "已移除 %d 个其他设备的快照。"), dropped)
				a.accountSync.failed = false
			}
			a.syncAccounts()
		}
	})
}

// forgetAccountPassword deletes the legacy remembered sync password. Sync no
// longer uses passwords, but installs from before the pairing model may still
// hold one in the system credential store; dropping it on disable keeps the
// store clean.
func (a *App) forgetAccountPassword(scope string) {
	store := a.accountPasswords
	if store == nil || scope == "" {
		return
	}
	go func() {
		a.accountPasswordMu.Lock()
		defer a.accountPasswordMu.Unlock()
		_ = store.Delete(scope)
	}()
}

func (a *App) accountChanged() {
	a.updateQuotaRoster()
	if a.busy["account-sync"] {
		a.accountSync.dirty = true
	} else {
		a.syncAccounts()
	}
	a.refreshQuota(false)
}

func (a *App) syncAccounts() {
	if a.busy["account-sync"] {
		return
	}
	// A disable confirmation is pending: hold automatic syncs so the dialog
	// cannot be undermined (or dismissed by a state reset) mid-decision.
	if a.accountSync.pendingOff {
		return
	}
	consent := syncclient.ReadAccountSyncConfig()
	if !consent.Enabled || !a.accountStore.Enabled() {
		a.accountSync.dirty = false
		return
	}
	if a.busy["quota"] {
		a.accountSync.dirty = true
		return
	}
	scope, err := syncclient.AccountSyncScope()
	if err != nil {
		a.lockAccountSync()
		a.accountSync.failed, a.accountSync.authRequired = true, errors.Is(err, syncclient.ErrNotSignedIn)
		a.accountSync.message = a.accountBackupError(err)
		return
	}
	if consent.Scope != scope {
		a.lockAccountSync()
		a.accountSync.failed = false
		a.accountSync.message = a.t("The sync account changed. Turn sync off and on again to pair this device with the new account.", "同步账号已更改，请关闭并重新开启同步，与新账号重新配对。")
		return
	}
	generation := a.accountSync.generation
	priv := a.accountSync.keyPriv
	heldKey := a.accountSync.key
	prevKey := a.accountSync.prevKey
	ctx, cancel := context.WithTimeout(a.ctx, syncDeadline)
	a.accountSync.cancel = cancel
	a.accountSync.message, a.accountSync.detail, a.accountSync.failed = "", "", false
	a.accountSync.dirty = false
	a.work("account-sync", func() func() {
		defer cancel()
		// Acquire the device key and resolve the master key in the worker:
		// the unwrap is network-bound, and no password is ever involved.
		if len(priv) == 0 {
			var keyErr error
			priv, keyErr = syncclient.AccountDeviceKey()
			if keyErr != nil {
				return func() {
					if generation != a.accountSync.generation {
						return
					}
					a.accountSync.cancel = nil
					a.accountSync.failed = true
					a.accountSync.message = a.accountBackupError(keyErr)
					a.accountSync.detail = keyErr.Error()
				}
			}
		}
		acquired, err := syncclient.AcquireAccountKey(ctx, priv)
		if err == nil && acquired.Pairing {
			// Waiting for approval on another device: not an error, and there
			// is nothing to merge until the master key arrives.
			return func() {
				if generation != a.accountSync.generation {
					return
				}
				a.accountSync.cancel = nil
				a.accountSync.keyPriv, a.accountSync.ownPub = priv, ownPublicKey(priv)
				a.accountSync.pairing = true
				a.accountSync.confirming, a.accountSync.confirmFingerprint = false, ""
				a.accountSync.key = ""
				a.accountSync.devices = acquired.Devices
				a.schedulePairingPoll()
				if a.accountSync.dirty {
					a.syncAccounts()
				}
			}
		}
		if err == nil && acquired.Confirm {
			// The master key is not pinned locally: the user must match the
			// sync key code on another synced device before this device
			// seals or uploads anything under it.
			return func() {
				if generation != a.accountSync.generation {
					return
				}
				a.accountSync.cancel = nil
				a.accountSync.keyPriv, a.accountSync.ownPub = priv, ownPublicKey(priv)
				a.accountSync.pairing = false
				a.accountSync.confirming = true
				a.accountSync.rejectedMaster = false
				a.accountSync.confirmFingerprint = acquired.Fingerprint
				a.accountSync.key = ""
				a.accountSync.devices = acquired.Devices
				if a.accountSync.dirty {
					a.syncAccounts()
				}
			}
		}
		key := ""
		devices := acquired.Devices
		if err == nil {
			key = acquired.Key
		}
		prev := prevKey
		if prev == "" && heldKey != "" && key != "" && key != heldKey {
			// The master key rotated underneath this device — another device
			// revoked one — so snapshots still sealed with the held key must
			// open on this catch-up sync.
			prev = heldKey
		}
		var result syncclient.AccountSyncResult
		if err == nil {
			result, err = syncclient.SyncAccounts(ctx, a.accountStore, key, scope, prev)
		}
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			a.accountSync.cancel = nil
			a.accountSync.failed = err != nil
			a.accountSync.keyPriv, a.accountSync.ownPub = priv, ownPublicKey(priv)
			a.accountSync.pairing = false
			if key != "" {
				// Hold the key even when the sync itself failed: the legacy
				// migration actions (drop unreadable, import with the old
				// password) both run against it.
				a.accountSync.key = key
			}
			if err != nil {
				// With pairing the master key cannot be mistyped, so this
				// error only fires when every cloud snapshot is pre-pairing
				// legacy data sealed with the retired user password. That
				// is exactly the migration case: offer the one-time
				// import/drop instead of a dead-end failure.
				if errors.Is(err, accounts.ErrBackupPassword) {
					a.accountSync.failed = false
					a.accountSync.migration = true
					a.accountSync.detail = ""
				} else {
					a.accountSync.authRequired = errors.Is(err, syncclient.ErrNotSignedIn)
					if a.accountSync.message == "" {
						a.accountSync.message = a.accountBackupError(err)
					}
					a.accountSync.detail = a.accountBackupErrorDetail(err)
				}
			} else {
				a.accountSync.devices = devices
				a.accountSync.lastAt, a.accountSync.result = time.Now(), result
				a.accountSync.detail = ""
				a.accountSync.prevKey = ""
				a.accountSync.rejectedMaster = false
				// Snapshots this master key cannot open while other devices
				// are enrolled almost always predate pairing: they are sealed
				// with the retired user password. Offer the one-time import.
				a.accountSync.migration = result.Unreadable > 0
				a.profiles = a.accountStore.List()
				if result.Added > 0 || result.Updated > 0 || result.Removed > 0 {
					a.updateQuotaRoster()
					a.accountSync.quotaPending = true
				}
			}
			if a.accountSync.quotaPending {
				force := a.accountSync.quotaForce
				a.accountSync.quotaPending, a.accountSync.quotaForce = false, false
				a.refreshQuota(force)
			} else if a.accountSync.dirty && err == nil {
				a.syncAccounts()
			}
		}
	})
}

func ownPublicKey(priv []byte) []byte {
	pub, err := syncclient.AccountPublicKey(priv)
	if err != nil {
		return nil
	}
	return pub
}

// migrateLegacyPassword runs one sync where the typed legacy password still
// opens the pre-pairing snapshots. The merge reseals everything under the
// master key and the password is discarded — it is never stored.
func (a *App) migrateLegacyPassword(password string) {
	if a.busy["account-sync"] || a.accountSync.key == "" {
		return
	}
	scope := syncclient.ReadAccountSyncConfig().Scope
	key, generation := a.accountSync.key, a.accountSync.generation
	ctx, cancel := context.WithTimeout(a.ctx, syncDeadline)
	a.accountSync.cancel = cancel
	a.accountSync.message, a.accountSync.detail = "", ""
	a.work("account-sync", func() func() {
		defer cancel()
		result, err := syncclient.SyncAccounts(ctx, a.accountStore, key, scope, password)
		defer clear([]byte(password))
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			a.accountSync.cancel = nil
			a.accountSync.failed = err != nil
			if err != nil {
				a.accountSync.message = a.accountBackupError(err)
				a.accountSync.detail = a.accountBackupErrorDetail(err)
			} else {
				a.accountSync.lastAt, a.accountSync.result = time.Now(), result
				a.accountSync.migration = result.Unreadable > 0
				if !a.accountSync.migration {
					a.accountSync.message = a.t("Old snapshots merged; the legacy password is no longer needed anywhere.", "旧快照已并入，以后不再需要旧密码。")
				}
				a.profiles = a.accountStore.List()
				a.updateQuotaRoster()
			}
		}
	})
}

// approvePendingDevice wraps the master key to the pending device whose
// pairing code the user just compared. expectedPub pins the exact key shown
// on screen: if the enrollment object changed since, approval fails closed.
func (a *App) approvePendingDevice() {
	if a.busy["account-approve"] || a.accountSync.key == "" || len(a.accountSync.approvePub) == 0 {
		return
	}
	key, id, expected := a.accountSync.key, a.accountSync.approveID, a.accountSync.approvePub
	generation := a.accountSync.generation
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.accountSync.approveID, a.accountSync.approvePub = "", nil
	a.work("account-approve", func() func() {
		err := syncclient.ApproveAccountDevice(ctx, key, id, expected)
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			if err != nil {
				a.accountSync.message, a.accountSync.detail, a.accountSync.failed = a.accountBackupError(err), a.accountBackupErrorDetail(err), true
				return
			}
			// The new device must match this sync key code on its own screen
			// before it trusts the master key it was just wrapped.
			a.accountSync.message = fmt.Sprintf(a.t("Device approved. On the new device, check that the sync key code is %s.", "已确认新设备。请在新设备上核对同步密钥码 %s。"), syncclient.AccountMasterFingerprint(key))
			a.accountSync.failed = false
			a.syncAccounts()
		}
	})
}

// confirmAccountMaster pins the master key the user just matched against
// another synced device, then resumes syncing under it.
func (a *App) confirmAccountMaster() {
	if a.busy["account-confirm"] || !a.accountSync.confirming || a.accountSync.confirmFingerprint == "" {
		return
	}
	priv, fingerprint, generation := a.accountSync.keyPriv, a.accountSync.confirmFingerprint, a.accountSync.generation
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.work("account-confirm", func() func() {
		if len(priv) == 0 {
			priv, _ = syncclient.LoadAccountDeviceKey()
		}
		acquired, err := syncclient.ConfirmAccountMaster(ctx, priv, fingerprint)
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			if err != nil {
				a.accountSync.message, a.accountSync.detail, a.accountSync.failed = a.accountBackupError(err), a.accountBackupErrorDetail(err), true
				return
			}
			a.accountSync.confirming, a.accountSync.confirmFingerprint = false, ""
			a.accountSync.rejectedMaster = false
			a.accountSync.key = acquired.Key
			a.accountSync.failed = false
			a.syncAccounts()
		}
	})
}

// rejectAccountMaster withdraws this device's enrollment after the user saw
// a mismatched sync key code: the suspect master is dropped and the device
// returns to pending so nothing sealed under it is uploaded.
func (a *App) rejectAccountMaster() {
	if a.busy["account-reject-master"] || !a.accountSync.confirming {
		return
	}
	priv, generation := a.accountSync.keyPriv, a.accountSync.generation
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.work("account-reject-master", func() func() {
		if len(priv) == 0 {
			priv, _ = syncclient.LoadAccountDeviceKey()
		}
		err := syncclient.RejectAccountMaster(ctx, priv)
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			if err != nil {
				a.accountSync.message, a.accountSync.detail, a.accountSync.failed = a.accountBackupError(err), a.accountBackupErrorDetail(err), true
				return
			}
			a.accountSync.confirming, a.accountSync.confirmFingerprint, a.accountSync.key = false, "", ""
			// syncAccounts clears message on start; the flag keeps the reason
			// visible in the pairing status until a key is confirmed.
			a.accountSync.rejectedMaster = true
			a.accountSync.failed = false
			a.syncAccounts()
		}
	})
}

// revokeAccountDevice removes one enrolled device and rotates the master key.
// The new key is resealed to the remaining devices by the server-side copies;
// this device reseals its snapshot on the sync that follows.
func (a *App) revokeAccountDevice(id string) {
	if a.busy["account-revoke"] || a.accountSync.key == "" {
		return
	}
	key, priv, generation := a.accountSync.key, a.accountSync.keyPriv, a.accountSync.generation
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.work("account-revoke", func() func() {
		if len(priv) == 0 {
			priv, _ = syncclient.LoadAccountDeviceKey()
		}
		ownID := ""
		if pub := ownPublicKey(priv); len(pub) > 0 {
			ownID = syncclient.AccountDeviceID(pub)
		}
		next, err := syncclient.RevokeAccountDevice(ctx, key, id, ownID)
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			if err != nil {
				a.accountSync.message, a.accountSync.detail, a.accountSync.failed = a.accountBackupError(err), a.accountBackupErrorDetail(err), true
				return
			}
			// Cloud snapshots are still sealed with the outgoing key until the
			// next sync reseals them: keep it for exactly that catch-up.
			a.accountSync.prevKey = key
			a.accountSync.key = next
			a.accountSync.message = a.t("Device removed and keys rotated.", "设备已移除，密钥已轮换。")
			a.accountSync.failed = false
			a.syncAccounts()
		}
	})
}

// resetAccountSync is the escape hatch for a tenant whose only approved
// device is gone: every device would wait for an approval that can never
// come. It deletes all enrollment objects and cloud snapshots server-side,
// then this device founds a fresh sync on the next cycle. Locally saved
// accounts are untouched.
func (a *App) resetAccountSync() {
	if a.busy["account-reset"] {
		return
	}
	generation := a.accountSync.generation
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	a.work("account-reset", func() func() {
		removed, err := syncclient.ResetAccountSync(ctx)
		return func() {
			if generation != a.accountSync.generation {
				return
			}
			if err != nil {
				a.accountSync.message, a.accountSync.detail, a.accountSync.failed = a.accountBackupError(err), a.accountBackupErrorDetail(err), true
				return
			}
			a.accountSync.key, a.accountSync.prevKey = "", ""
			a.accountSync.rejectedMaster = false
			a.accountSync.pairing, a.accountSync.confirming, a.accountSync.confirmFingerprint = false, false, ""
			a.accountSync.pendingRejectMaster = false
			a.accountSync.devices = nil
			a.accountSync.message = fmt.Sprintf(a.t("Account sync reset; %d cloud object(s) removed. This device starts over.", "账号同步已重置，已删除 %d 个云端对象；本设备将重新开始同步。"), removed)
			a.accountSync.failed = false
			a.syncAccounts()
		}
	})
}

// skippedReason is the per-account text for a record left out of a sync or
// export, phrased with what to do about it.
func (a *App) skippedReason(reason string) string {
	switch reason {
	case accounts.SkipMissingCopy:
		return a.t("No saved sign-in on this device; not synced. Sign in again or remove it.", "本机缺少登录副本，未同步。请重新登录或移除。")
	case accounts.SkipUnreadable:
		return a.t("Saved sign-in is damaged; not synced. Sign in again or remove it.", "登录副本已损坏，未同步。请重新登录或移除。")
	case accounts.SkipInvalidName:
		return a.t("Name too long; not synced. Rename it.", "名称过长，未同步。请重命名。")
	}
	return a.t("Not synced.", "未同步。")
}

func (a *App) skippedNames(skipped []accounts.SkippedAccount) string {
	names := make([]string, 0, len(skipped))
	for _, s := range skipped {
		names = append(names, s.Label)
	}
	return strings.Join(names, ", ")
}

// skippedFor finds the last sync's report for one saved record.
func (a *App) skippedFor(provider, id string) (accounts.SkippedAccount, bool) {
	for _, s := range a.accountSync.result.Skipped {
		if s.Provider == provider && s.ProfileID == id {
			return s, true
		}
	}
	return accounts.SkippedAccount{}, false
}

// accountBackupError maps account-sync and backup errors to an actionable,
// translated message. Match by errors.Is; the sentinel message text doubles as
// the syncdiag error code. Unknown errors pass through raw, and
// accountBackupErrorDetail exposes the underlying text for bug reports.
func (a *App) accountBackupError(err error) string {
	if err == nil {
		return ""
	}
	var status syncclient.APIStatusError
	switch {
	case errors.Is(err, accounts.ErrBackupPassword):
		return a.t("The password did not unlock your accounts. Enter the password used on your other devices.", "密码无法解锁云端账号，请输入其他设备使用的同步密码。")
	case errors.Is(err, accounts.ErrShortPassword):
		return a.t("Use a password of at least 10 characters.", "请使用至少 10 个字符的口令。")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, syncclient.ErrTransport):
		return a.t("Could not reach the sync server. Your password is kept, and syncing retries automatically.", "暂时无法连接同步服务器；密码已保留，稍后会自动重试。")
	case errors.Is(err, syncclient.ErrNotSignedIn):
		return a.t("Your GitHub sync sign-in has expired. Sign in to GitHub again in Settings to continue.", "GitHub 同步登录已失效，请前往设置重新登录 GitHub。")
	case errors.Is(err, syncclient.ErrSyncReenabled), errors.Is(err, syncclient.ErrSyncAborted):
		return a.t("Account sync stopped because it was turned off or its account changed.", "同步已停止：账号同步被关闭或账号发生变更。")
	case errors.Is(err, syncclient.ErrAccountDeviceChanged):
		return a.t("The device enrollment changed while you reviewed it. Check the new pairing code before approving.", "设备配对信息在你核对时发生了变化，请重新核对配对码后再确认。")
	case errors.Is(err, syncclient.ErrInvalidAccountDevice):
		return a.t("A device enrollment on the server is corrupted. Remove it and pair again.", "服务器上的设备配对信息已损坏，请移除后重新配对。")
	case errors.Is(err, syncclient.ErrServerTooOld):
		return a.t("Update your sync server to use encrypted account sync.", "请先升级同步服务器，再使用加密账号同步。")
	case errors.Is(err, syncclient.ErrTooManyDevices):
		return a.t("Too many devices are syncing accounts (up to 64). Remove other devices' snapshots in Account sync details.", "同步账号的设备太多（最多 64 台），请在账号同步详情中移除其他设备的快照。")
	case errors.Is(err, syncclient.ErrTooManyRemote), errors.Is(err, accounts.ErrTooManySavedAccounts):
		return a.t("Too many saved accounts to sync (up to 512).", "要同步的账号太多（最多 512 个）。")
	case errors.Is(err, accounts.ErrBackupFileConflict):
		return a.t("A saved account file conflicts with the incoming change. Restart the app and sync again.", "保存的账号文件与同步内容冲突，请重启应用后再次同步。")
	case errors.Is(err, accounts.ErrDisabled):
		return a.t("Enable account switching to sync accounts.", "请先开启账号切换，才能同步账号。")
	case errors.As(err, &status):
		return a.t("The sync server reported a problem. Syncing retries automatically.", "同步服务器出现问题，稍后会自动重试。")
	default:
		return err.Error()
	}
}

// accountBackupErrorDetail returns the raw error text when it carries more
// information than the friendly message: wrapped causes worth a bug report.
// Bare sentinels and passthrough text need no second line.
func (a *App) accountBackupErrorDetail(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	if _, ok := err.(syncclient.APIStatusError); ok {
		return ""
	}
	for _, sentinel := range []error{
		accounts.ErrBackupPassword, accounts.ErrShortPassword, accounts.ErrTooManySavedAccounts,
		accounts.ErrBackupFileConflict, accounts.ErrDisabled,
		syncclient.ErrNotSignedIn, syncclient.ErrSyncReenabled, syncclient.ErrServerTooOld,
		syncclient.ErrTooManyDevices, syncclient.ErrTooManyRemote, syncclient.ErrSyncAborted, syncclient.ErrTransport,
	} {
		if msg == sentinel.Error() {
			return ""
		}
	}
	if msg == a.accountBackupError(err) {
		return ""
	}
	return msg
}

// relativeSyncTime renders a past timestamp honestly for an always-running
// tray app: "3 days ago" where a bare "14:05" would read as current.
func (a *App) relativeSyncTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	hours := int(d.Hours())
	switch {
	case d < time.Minute:
		return a.t("just now", "刚刚")
	case d < time.Hour:
		return fmt.Sprintf(a.t("%d min ago", "%d 分钟前"), int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf(a.t("%d hr ago", "%d 小时前"), hours)
	default:
		return fmt.Sprintf(a.t("%d days ago", "%d 天前"), hours/24)
	}
}

// fullSyncTime is the absolute timestamp shown on hover over a relative one.
func fullSyncTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02 15:04")
}

// accountSyncStatus is the semantic sync state shared by the settings section
// and the accounts manager row, so the two surfaces never drift apart. Settings
// layers its own preconditions (sign-in, unsaved endpoint) on top.
type accountSyncStatus struct {
	enabled                       bool
	syncing, restoring, preparing bool
	pairing                       bool // enabled, waiting for another device to approve this one
	confirming                    bool // enabled, master key acquired but its fingerprint is not confirmed yet
	rejected                      bool // pairing again after the user rejected a mismatched sync key code
	migration                     bool // legacy password-sealed snapshots still unread
	failed                        bool
	message, detail               string // failure or notice text overriding the default status
	lastAt                        time.Time
	result                        syncclient.AccountSyncResult
}

func (a *App) accountSyncStatus() accountSyncStatus {
	cfg := syncclient.ReadAccountSyncConfig()
	s := accountSyncStatus{
		enabled:    cfg.Enabled,
		pairing:    cfg.Enabled && a.accountSync.pairing,
		confirming: cfg.Enabled && a.accountSync.confirming,
		rejected:   cfg.Enabled && a.accountSync.rejectedMaster,
		migration:  cfg.Enabled && a.accountSync.migration,
		lastAt:     a.accountSync.lastAt,
		result:     a.accountSync.result,
	}
	switch {
	case !cfg.Enabled:
	case a.busy["account-sync"]:
		s.syncing = true
	case a.accountSync.dirty && a.busy["quota"]:
		s.preparing = true
	}
	if a.accountSync.message != "" {
		s.message, s.detail = a.accountSync.message, a.accountSync.detail
		s.failed = a.accountSync.failed
	}
	return s
}

// openSettings shows the settings dialog directly on a tab; a cold open always
// lands on "sync", so callers pass the tab they mean.
func (a *App) openSettings(tab string) {
	a.settings = true
	a.settingsUI.open = true
	a.settingsUI.tab = tab
	a.settingsUI.apiURL = syncclient.ReadConfig().APIURL
}

func (a *App) chooseAccountBackupFile() {
	if a.accountBackupFile == nil {
		return
	}
	save, generation, choose := a.backupUI.mode == "export", a.backupUI.generation, a.accountBackupFile
	title := a.t("Import encrypted accounts", "导入加密账号")
	if save {
		title = a.t("Export encrypted accounts", "导出加密账号")
	}
	a.work("account-backup", func() func() {
		file, err := choose(save, title)
		return func() {
			if generation != a.backupUI.generation {
				return
			}
			if err != nil {
				a.backupUI.message = a.t("Could not choose a backup file.", "无法选择备份文件。")
			} else if file != "" {
				a.backupUI.file, a.backupUI.preview = file, nil
			}
		}
	})
}

func (a *App) runAccountBackup() {
	if a.busy["account-backup"] {
		return
	}
	draft := a.backupUI
	if draft.mode == "sync" {
		if !a.accountStore.Enabled() {
			if err := a.accountStore.SetEnabled(true); err != nil {
				a.backupUI.message = err.Error()
				return
			}
		}
		scope, err := syncclient.AccountSyncScope()
		if err == nil {
			err = syncclient.SaveAccountSyncConfig(syncclient.AccountSyncConfig{Enabled: true, Scope: scope})
		}
		if err != nil {
			a.accountSync.authRequired = errors.Is(err, syncclient.ErrNotSignedIn)
			a.backupUI.message = a.accountBackupError(err)
			return
		}
		a.lockAccountSync()
		a.accountSync.scope = scope
		a.closeAccountBackup()
		// The first sync acquires the master key: it self-enrolls as the
		// first device, joins as pending when other devices exist, or
		// re-unwraps the key this device already holds.
		a.syncAccounts()
		return
	}
	if draft.file == "" {
		return
	}
	a.work("account-backup", func() func() {
		var preview accounts.Backup
		var added, kept int
		var err error
		var skipped []accounts.SkippedAccount
		switch {
		case draft.mode == "export":
			var b accounts.Backup
			b, err = a.accountStore.Snapshot()
			if err == nil {
				err = accounts.WriteBackupFile(draft.file, b, draft.password)
			}
			if err == nil {
				skipped = a.accountStore.Unsyncable()
			}
		case draft.preview == nil:
			preview, err = accounts.ReadBackupFile(draft.file, draft.password)
		default:
			added, kept, err = a.accountStore.ImportBackup(*draft.preview)
		}
		return func() {
			if draft.generation != a.backupUI.generation {
				return
			}
			if err != nil {
				a.backupUI.message = a.accountBackupError(err)
				return
			}
			if draft.mode == "import" && draft.preview == nil {
				a.backupUI.preview, a.backupUI.password = &preview, ""
				a.backupUI.message = ""
				return
			}
			a.profiles = a.accountStore.List()
			a.closeAccountBackup()
			if draft.mode == "export" {
				a.message = a.t("Encrypted account backup saved.", "已保存加密账号备份。")
				if len(skipped) > 0 {
					a.message += " " + fmt.Sprintf(a.t("%d account(s) left out: %s", "%d 个账号未导出：%s"), len(skipped), a.skippedNames(skipped))
				}
			} else {
				a.message = fmt.Sprintf(a.t("Imported %d accounts; kept %d existing accounts.", "已导入 %d 个账号，保留本机已有的 %d 个账号。"), added, kept)
				a.accountChanged()
			}
		}
	})
}

func (a *App) accountSyncSettings(c *ui.Context) {
	cfg := syncclient.ReadAccountSyncConfig()
	signedIn := syncclient.SessionLabel() != ""
	ready := signedIn && !a.accountSync.authRequired
	st := a.accountSyncStatus()
	ui.Column(c).Gap(8).BorderWidth(1, 0, 0, 0).BorderColor(c.Theme().Border).Padding(10, 14).Children(func() {
		syncing := st.syncing || st.restoring || st.preparing
		status := a.t("Keep your saved accounts up to date across devices.", "自动同步各设备上的账号，新增、修改和删除都会同步。")
		switch {
		case !signedIn:
			status = a.t("Sign in to GitHub in Settings › Sync & Devices to sync accounts.", "先在 设置 › 多设备同步 中登录 GitHub，即可同步账号。")
		case st.syncing:
			status = a.t("Syncing accounts…", "正在同步账号…")
		case st.restoring:
			status = a.t("Starting automatic sync…", "正在恢复自动同步…")
		case st.preparing:
			status = a.t("Preparing account sync…", "正在准备同步账号…")
		case st.failed:
			status = st.message
		case st.confirming:
			status = a.t("Check the sync key code: open the accounts page on any synced device and confirm only if both match.", "请核对同步密钥码：在任一已同步设备的账号页查看，两边一致后再确认。")
		case st.pairing && st.rejected:
			status = a.t("Sync key code did not match; this device left pairing and will not upload accounts. Check the sync service, then pair again.", "同步密钥码不一致：本设备已退出配对且不会上传账号。请检查同步服务后重新配对。")
		case st.pairing:
			status = a.t("This device is waiting for approval. Open the accounts page on one of your other devices and confirm it.", "本设备正在等待确认：在其他任一已同步设备上打开账号页批准它。")
		case st.message != "":
			status = st.message
		case st.enabled && !st.lastAt.IsZero():
			status = fmt.Sprintf(a.t("%d accounts synced · %d devices · %s", "已同步 %d 个账号 · 来自 %d 台设备 · %s"), st.result.Total, st.result.Devices, a.relativeSyncTime(st.lastAt))
			if n := len(st.result.Skipped); n > 0 {
				status += fmt.Sprintf(a.t(" · %d account(s) not synced", " · %d 个账号未同步"), n)
			}
			if st.result.V2Unsupported {
				status += a.t(" · update the sync server for new providers", " · 升级同步服务后才能同步新 Provider")
			}
		}
		color := c.Theme().TextMuted
		if st.failed {
			color = quotaRose
		} else if st.pairing || st.confirming || st.migration {
			color = quotaAmber
		} else if st.enabled && !st.lastAt.IsZero() && (len(st.result.Skipped) > 0 || st.result.V2Unsupported) {
			color = quotaAmber
		}

		ui.Row(c).AlignItems(ui.Center).Gap(12).Children(func() {
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, a.t("Account sync", "账号同步")).FontSize(12).FontWeight(600).TextColor(c.Theme().Text)
				statusRow := ui.Row(c).Gap(6).AlignItems(ui.Center).Label(status)
				if st.enabled && !st.lastAt.IsZero() {
					statusRow.Label(status + " · " + a.t("Last sync ", "上次同步 ") + fullSyncTime(st.lastAt))
				}
				statusRow.Children(func() {
					if syncing {
						ui.Spinner(c).Size(11, 11)
					}
					ui.Text(c, status).FontSize(10.5).TextColor(color).SingleLine().Ellipsis("…")
				})
			})

			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if !signedIn || a.accountSync.authRequired {
					if accountButton(c, a.t("Open sync settings", "打开同步设置"), false).Clicked() {
						a.openSettings("sync")
					}
				}
				if cfg.Enabled && ready {
					label := a.t("Sync now", "立即同步")
					if st.pairing {
						label = a.t("Check approval", "检查确认状态")
					} else if st.failed {
						label = a.t("Retry", "重试")
					}
					if accountButton(c, label, false).Disabled(syncing).Clicked() {
						a.syncAccounts()
					}
					if accountButton(c, a.t("Details", "详情"), false).Clicked() {
						a.accountSync.details = !a.accountSync.details
					}
				}
				enabled := cfg.Enabled
				ui.Switch(c, &enabled).Label(a.t("Account sync", "账号同步")).Disabled(!ready && !cfg.Enabled)
				if enabled != cfg.Enabled {
					if enabled {
						a.openAccountBackup("sync")
					} else {
						// Disabling also removes this device's pairing enrollment;
						// confirm before it happens instead of doing it silently.
						a.accountSync.pendingOff = true
					}
				}
			})
		})

		if st.failed && st.detail != "" {
			ui.Text(c, st.detail).FontSize(10).TextColor(faint(c.Theme())).SingleLine().Ellipsis("…")
		}
		// Pairing in progress on THIS device: show the code the other device
		// will compare against its own approval prompt.
		if st.pairing && len(a.accountSync.ownPub) > 0 {
			own := syncclient.AccountDevice{Version: 1, PublicKey: a.accountSync.ownPub, Created: 1}
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.t("Pairing code for this device:", "本设备配对码：")).FontSize(10.5).TextColor(c.Theme().TextMuted)
				ui.Text(c, own.Fingerprint()).FontSize(11).FontWeight(600).TextColor(quotaAmber)
				ui.Spacer(c)
				if accountButton(c, a.t("Reset account sync", "重置账号同步"), false).Disabled(a.busy["account-reset"]).Clicked() {
					a.accountSync.pendingReset = true
				}
			})
		}
		// Master key fingerprint awaiting the user's out-of-band match: the
		// code must equal the one on any already-synced device before this
		// device seals or uploads anything.
		if st.confirming {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.t("Sync key code:", "同步密钥码：")).FontSize(10.5).TextColor(c.Theme().TextMuted)
				ui.Text(c, a.accountSync.confirmFingerprint).FontSize(11).FontWeight(600).TextColor(quotaAmber)
				ui.Spacer(c)
				if accountButton(c, a.t("They match, start syncing", "一致，开始同步"), true).Disabled(a.busy["account-confirm"]).Clicked() {
					a.confirmAccountMaster()
				}
				if accountButton(c, a.t("They don't match", "不一致"), false).Disabled(a.busy["account-reject-master"]).Clicked() {
					a.accountSync.pendingRejectMaster = true
				}
			})
		}
		// Legacy migration: password-sealed snapshots survived the upgrade.
		if st.migration {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, fmt.Sprintf(a.t("%d snapshot(s) still use the retired sync password.", "%d 个快照仍使用已淘汰的同步密码。"), st.result.Unreadable)).FontSize(10.5).TextColor(quotaAmber).Grow(1)
				if accountButton(c, a.t("Import with old password", "用旧密码导入"), false).Disabled(syncing).Clicked() {
					a.backupUI = accountBackupUI{open: true, mode: "migrate", enableSwitching: true, generation: a.backupUI.generation + 1}
				}
				if accountButton(c, a.t("Drop them", "移除旧快照"), false).Disabled(a.busy["account-prune"]).Clicked() {
					a.accountSync.pendingDropUnreadable = true
				}
			})
		}
		if cfg.Enabled && a.accountSync.details {
			ui.Column(c).Gap(4).Padding(8, 10).Radius(4).Background(ui.Hex("#11131a")).Border(1, c.Theme().Border).Children(func() {
				if !st.lastAt.IsZero() {
					r := st.result
					ui.Text(c, fmt.Sprintf(a.t("Last sync: %d added, %d updated, %d removed, from %d devices.", "上次同步：新增 %d 个，更新 %d 个，删除 %d 个，来自 %d 台设备。"), r.Added, r.Updated, r.Removed, r.Devices)).FontSize(10.5).TextColor(faint(c.Theme()))
					if r.Protected > 0 {
						ui.Text(c, a.t("Accounts currently in use were left untouched. They will update after you switch accounts.", "正在使用的账号保持原登录，切换后会继续同步更新。")).FontSize(10.5).TextColor(c.Theme().TextMuted)
					}
				}
				if st.result.V2Unsupported {
					ui.Text(c, a.t("This server still uses the v1 account protocol. Devin, Claude Code, Codex, Antigravity and Grok keep syncing; WorkBuddy, CodeBuddy and Trae sync after the server is upgraded.", "当前同步服务仍使用 v1 账号协议。Devin、Claude Code、Codex、Antigravity 和 Grok 会继续同步；升级服务端后才会同步 WorkBuddy、CodeBuddy 和 Trae。")).FontSize(10.5).TextColor(quotaAmber)
				}
				ui.Text(c, a.t("Saved account changes sync automatically, about once a minute while the app runs.", "同步只管理保存的账号，应用运行期间每分钟左右自动同步一次。")).FontSize(10.5).TextColor(faint(c.Theme()))
				ui.Text(c, a.t("Your current agent sign-ins stay unchanged.", "Agent 当前的登录不会被切换。")).FontSize(10.5).TextColor(faint(c.Theme()))
				a.accountDeviceList(c)
				if st.failed && strings.Contains(st.message, "64") {
					if accountButton(c, a.t("Remove other devices' snapshots", "移除其他设备的快照"), false).Disabled(a.busy["account-prune"]).Clicked() {
						a.accountSync.pendingDropForeign = true
					}
				}
			})
		}
	})
	a.accountPairingDialogs(c)
}

// accountDeviceList renders the enrolled devices inside the sync details:
// approved devices can be removed (rotating the master key), pending ones
// ask for approval after the user compares pairing codes.
func (a *App) accountDeviceList(c *ui.Context) {
	if len(a.accountSync.devices) == 0 && a.accountSync.key == "" {
		return
	}
	ui.Text(c, a.t("Paired devices", "已配对的设备")).FontSize(10.5).FontWeight(600).TextColor(c.Theme().TextMuted)
	if a.accountSync.key != "" {
		// Every approved device shows the same code: a new device compares
		// it against its own screen before trusting the wrapped master key.
		ui.Text(c, a.t("Sync key code: ", "同步密钥码：")+syncclient.AccountMasterFingerprint(a.accountSync.key)).FontSize(10.5).TextColor(c.Theme().TextMuted)
	}
	ownID := ""
	if len(a.accountSync.ownPub) > 0 {
		own := syncclient.AccountDevice{Version: 1, PublicKey: a.accountSync.ownPub, Created: 1}
		ownID = own.ID()
	}
	devices := append([]syncclient.AccountDevice(nil), a.accountSync.devices...)
	if len(devices) == 0 {
		ui.Text(c, a.t("Devices appear after the next sync.", "下次同步后显示设备列表。")).FontSize(10.5).TextColor(faint(c.Theme()))
		return
	}
	for _, d := range devices {
		device := d
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			name := device.Name
			if name == "" {
				name = a.t("Unnamed device", "未命名设备")
			}
			if device.ID() == ownID {
				name += a.t(" (this device)", "（本设备）")
			}
			state := ""
			stateColor := faint(c.Theme())
			if device.Wrapped == nil {
				state = a.t("waiting for approval", "等待确认")
				stateColor = quotaAmber
			}
			ui.Column(c).Grow(1).Gap(1).Children(func() {
				ui.Text(c, name).FontSize(10.5).TextColor(c.Theme().Text).SingleLine().Ellipsis("…")
				ui.Text(c, device.Fingerprint()+" "+state).FontSize(9.5).TextColor(stateColor).SingleLine().Ellipsis("…")
			})
			if device.ID() != ownID {
				if device.Wrapped == nil {
					if accountButton(c, a.t("Approve", "确认"), false).Disabled(a.busy["account-approve"] || a.accountSync.key == "").Clicked() {
						a.accountSync.approveID, a.accountSync.approvePub, a.accountSync.approveName = device.ID(), append([]byte(nil), device.PublicKey...), name
					}
				} else if accountButton(c, a.t("Remove", "移除"), false).Disabled(a.busy["account-revoke"] || a.accountSync.key == "").Clicked() {
					a.accountSync.pendingRevoke = device.ID()
				}
			}
		})
	}
}

// accountPairingDialogs hosts the approve/revoke confirmations. They are
// dangerConfirm-style because approval hands the master key to whatever the
// enrollment object carries if the user does not actually compare codes.
func (a *App) accountPairingDialogs(c *ui.Context) {
	if a.accountSync.approveID != "" {
		device := syncclient.AccountDevice{Version: 1, PublicKey: a.accountSync.approvePub, Created: 1}
		open := true
		text := fmt.Sprintf(a.t("Approve %s? Compare its pairing code with the one shown on that device — they must match exactly: %s. Approving hands it the key that decrypts every synced account.", "确认设备 %s？核对该设备屏幕上显示的配对码，必须完全一致：%s。确认后它将获得解开全部同步账号的密钥。"), a.accountSync.approveName, device.Fingerprint())
		choice := dangerConfirm(c, &open, a.t("Approve device", "确认设备"), text, a.t("Cancel", "取消"), a.t("Approve", "确认"))
		if choice == 1 {
			a.approvePendingDevice()
		}
		if !open || choice >= 0 {
			a.accountSync.approveID, a.accountSync.approvePub, a.accountSync.approveName = "", nil, ""
		}
	}
	if a.accountSync.pendingRevoke != "" {
		open := true
		text := a.t("Remove this device? It loses access to synced accounts immediately, and the encryption key rotates so its old copies become useless. Devices still paired re-upload on their next sync.", "移除该设备？它将立即失去同步账号的访问权，加密密钥会轮换，其旧副本将失效。其余已配对设备会在下次同步时重新上传。")
		choice := dangerConfirm(c, &open, a.t("Remove device", "移除设备"), text, a.t("Cancel", "取消"), a.t("Remove", "移除"))
		id := a.accountSync.pendingRevoke
		if choice == 1 {
			a.revokeAccountDevice(id)
		}
		if !open || choice >= 0 {
			a.accountSync.pendingRevoke = ""
		}
	}
}

func (a *App) accountBackupDialog(c *ui.Context) {
	if !a.backupUI.open {
		return
	}
	busy := a.busy["account-backup"]
	syncMode := a.backupUI.mode == "sync"
	migrateMode := a.backupUI.mode == "migrate"
	needSwitching := syncMode && !a.accountStore.Enabled() && !a.backupUI.enableSwitching
	ui.DialogBase(c.Key("account-backup"), &a.backupUI.open, func(back, panel ui.Element) {
		back.Background(ui.RGBA(0, 0, 0, .55))
		panel.Width(480).MaxHeight(620).Padding(18).Gap(10).Radius(8).Background(c.Theme().Surface).Border(1, c.Theme().Border)
		title := a.t("Import encrypted accounts", "导入加密账号")
		if a.backupUI.mode == "export" {
			title = a.t("Export encrypted accounts", "导出加密账号")
		} else if migrateMode {
			title = a.t("Import old sync snapshots", "导入旧同步快照")
		} else if syncMode {
			title = a.t("Set up account sync", "设置账号同步")
		}
		ui.Text(c, title).FontSize(14).Bold()
		switch {
		case syncMode:
			ui.Text(c, syncclient.ReadConfig().APIURL+" · "+syncclient.SessionLabel()).FontSize(11).TextColor(c.Theme().TextMuted)
			ui.Text(c, a.t("No password is needed: devices pair with each other. If you already sync on another device, approve this one there; otherwise this device becomes the first. The server only ever stores encrypted data.", "无需密码：设备之间互相信任配对。若你已在其他设备同步，在那边确认本设备即可；否则本设备将成为第一台。服务器只存储加密后的数据。")).FontSize(11).TextColor(c.Theme().TextMuted)
		case migrateMode:
			ui.Text(c, a.t("Snapshots uploaded before the pairing upgrade are still sealed with your old sync password. Enter it once to merge them; the password is used for this import only and never saved. If you have forgotten it, drop the old snapshots instead — devices re-upload what they still have.", "配对升级前上传的快照仍用旧同步密码加密。输入一次即可并入；密码仅用于本次导入，不会被保存。如果已经忘记，可直接移除旧快照——各设备会重新上传自己仍有的数据。")).FontSize(11).TextColor(c.Theme().TextMuted)
		default:
			ui.Text(c, a.t("Use this password to open the backup on another device.", "在其他设备导入备份时，需要输入这个密码。")).FontSize(11).TextColor(c.Theme().TextMuted)
		}
		if !syncMode && !migrateMode {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				label := a.t("Choose backup file", "选择备份文件")
				if a.backupUI.file != "" {
					label = filepath.Base(a.backupUI.file)
				}
				ui.Text(c, label).FontSize(11).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if settingsButton(c, a.t("Browse…", "浏览…"), false).Disabled(busy || a.accountBackupFile == nil).Clicked() {
					a.chooseAccountBackupFile()
				}
			})
		}
		confirmPassword := a.backupUI.mode == "export"
		if a.backupUI.preview == nil && !syncMode {
			passwordLabel := a.t("Account backup password", "备份密码")
			placeholder := a.t("Password · at least 10 characters", "密码 · 至少 10 个字符")
			if migrateMode {
				passwordLabel = a.t("Old sync password", "旧的同步密码")
				placeholder = a.t("The password you used before pairing", "升级前使用的同步密码")
			}
			input := ui.TextInputBase(c, &a.backupUI.password).Label(passwordLabel).Placeholder(placeholder).FillWidth().Padding(8, 10).FontSize(12).Background(c.Theme().Background).Border(1, c.Theme().Border).Radius(4).Disabled(busy)
			if !a.backupUI.showPassword {
				input.Password()
			}
			ui.Checkbox(c, &a.backupUI.showPassword, a.t("Show password", "显示密码")).FontSize(11)
			if confirmPassword {
				ui.TextInputBase(c, &a.backupUI.confirm).Password().Label(a.t("Confirm backup password", "再次输入口令")).Placeholder(a.t("Confirm password", "再次输入口令")).FillWidth().Padding(8, 10).FontSize(12).Background(c.Theme().Background).Border(1, c.Theme().Border).Radius(4).Disabled(busy)
			}
		}
		if syncMode && !a.accountStore.Enabled() {
			// Sync manages saved copies of sign-ins, so enabling it turns
			// account switching on; make that side effect explicit.
			ui.Checkbox(c, &a.backupUI.enableSwitching, a.t("Enable account switching (required for sync)", "同时开启账号切换（账号同步需要）")).FontSize(11)
			ui.Text(c, a.t("Sync keeps saved copies of the agents' sign-ins on this device, which account switching manages.", "账号同步会在本机保存 Agent 登录的副本，由账号切换管理。")).FontSize(10.5).TextColor(faint(c.Theme()))
		}
		if a.backupUI.preview != nil {
			ui.Text(c, fmt.Sprintf(a.t("%d accounts in this backup", "备份包含 %d 个账号"), len(a.backupUI.preview.Entries))).FontSize(12).Bold()
			ui.Scroll(c).MaxHeight(200).Children(func() {
				ui.Column(c).Gap(5).Children(func() {
					for _, entry := range a.backupUI.preview.Entries {
						ui.Text(c, providerName(entry.Provider)+" · "+entry.Label()).FontSize(11).TextColor(c.Theme().TextMuted)
					}
				})
			})
			ui.Text(c, a.t("Import adds missing backup accounts only. Existing credentials and current agent sign-ins stay as they are.", "导入只增加缺失的备用账号，保留本机已有凭证及 Agent 当前登录。")).FontSize(11).TextColor(c.Theme().TextMuted)
		}
		if a.backupUI.message != "" {
			ui.Text(c, a.backupUI.message).FontSize(11).TextColor(quotaRose)
		}
		if syncMode && a.accountSync.authRequired {
			if settingsButton(c, a.t("Go to GitHub sign-in", "前往 GitHub 登录"), true).Clicked() {
				a.closeAccountBackup()
				a.openSettings("sync")
				return
			}
		}
		ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
			if settingsButton(c, a.t("Cancel", "取消"), false).Disabled(busy).Clicked() {
				a.closeAccountBackup()
				return
			}
			label := a.t("Decrypt preview", "解密并预览")
			if a.backupUI.preview != nil {
				label = a.t("Import backup accounts", "导入备用账号")
			} else if a.backupUI.mode == "export" {
				label = a.t("Export encrypted backup", "导出加密备份")
			} else if migrateMode {
				label = a.t("Import old snapshots", "导入旧快照")
			} else if syncMode {
				label = a.t("Start syncing", "开始同步")
			}
			disabled := busy || needSwitching || syncMode && a.accountSync.authRequired || a.backupUI.mode == "import" && a.backupUI.file == "" || a.backupUI.mode == "export" && a.backupUI.file == ""
			if a.backupUI.preview == nil && !syncMode {
				disabled = disabled || accounts.CheckBackupPassword(a.backupUI.password) != nil || confirmPassword && a.backupUI.password != a.backupUI.confirm
			}
			if settingsButton(c, label, true).Disabled(disabled).Clicked() {
				if migrateMode {
					a.runAccountMigration()
				} else {
					a.runAccountBackup()
				}
			}
		})
	})
	if !a.backupUI.open {
		a.closeAccountBackup()
	}
}

// runAccountMigration validates the typed legacy password once and hands it
// to the migration sync. The dialog closes only after the password actually
// opens something; a wrong password stays in place for correction.
func (a *App) runAccountMigration() {
	if a.busy["account-backup"] || a.busy["account-sync"] {
		return
	}
	password, generation := a.backupUI.password, a.backupUI.generation
	if accounts.CheckBackupPassword(password) != nil {
		a.backupUI.message = a.accountBackupError(accounts.ErrShortPassword)
		return
	}
	a.work("account-backup", func() func() {
		// No network needed for the sanity check: wrong passwords are caught
		// by the migration sync itself, which is the authoritative open.
		return func() {
			if generation != a.backupUI.generation {
				return
			}
			a.closeAccountBackup()
			a.migrateLegacyPassword(password)
		}
	})
}
