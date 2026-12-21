package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/devin-usage-metrics/internal/accounts"
	"github.com/meimingqi222/devin-usage-metrics/internal/syncclient"
)

// Approval and revocation enqueue a chained sync, so use the same 15-second
// budget as a standalone sync rather than a shorter, two-worker timeout.
func settleAccountSync(t *testing.T, a *App) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for a.busy["account-sync"] || a.busy["account-prune"] || a.busy["account-drop-own"] || a.busy["account-approve"] || a.busy["account-revoke"] || a.busy["account-reset"] || a.busy["account-confirm"] || a.busy["account-reject-master"] {
		a.drain()
		if time.Now().After(deadline) {
			t.Fatal("account sync worker did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAccountSyncPairsAndSurvivesTemporaryFailure(t *testing.T) {
	a := fixture(t)
	var failed atomic.Bool
	var mu sync.Mutex
	objects := map[string][]byte{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/github/token" {
			fmt.Fprintf(w, `{"sync_token":"fixture-token","login":"fixture-user","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
			return
		}
		if failed.Load() {
			http.Error(w, "fixture failure", http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/capabilities":
			io.WriteString(w, `{"account_backups":1,"account_backups_v2":1,"account_devices":1}`)
		case r.URL.Path == "/v1/objects":
			names := []string{}
			for name := range objects {
				names = append(names, name)
			}
			_ = json.NewEncoder(w).Encode(names)
		case strings.HasPrefix(r.URL.Path, "/v1/objects/"):
			name := strings.TrimPrefix(r.URL.Path, "/v1/objects/")
			if r.Method == "PUT" {
				objects[name], _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusNoContent)
			} else if r.Method == "DELETE" {
				delete(objects, name)
				w.WriteHeader(http.StatusNoContent)
			} else if raw, ok := objects[name]; ok {
				_, _ = w.Write(raw)
			} else {
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	if err := syncclient.SaveConfig(syncclient.Config{Enabled: true, APIURL: ts.URL}); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.CompleteLogin(context.Background(), ts.URL, syncclient.Authorization{DeviceCode: "fixture", ExpiresIn: 60}); err != nil {
		t.Fatal(err)
	}
	// Setup is passwordless: the dialog asks for nothing but the switching
	// consent, and the first sync self-enrolls this device.
	a.openAccountBackup("sync")
	a.runAccountBackup()
	settleAccountSync(t, a)
	if a.accountSync.failed || a.accountSync.lastAt.IsZero() {
		t.Fatalf("setup did not start syncing: %q %q", a.accountSync.message, a.accountSync.detail)
	}
	if a.accountSync.key == "" || a.accountSync.pairing {
		t.Fatal("first device did not acquire the master key")
	}
	// No password was typed or remembered anywhere: the key comes from the
	// device enrollment object on the server.
	if a.backupUI.password != "" {
		t.Fatal("pairing setup asked for a password")
	}
	key := a.accountSync.key
	// Restart: the in-memory key is gone, and the next sync re-acquires it
	// by unwrapping the enrollment object — no user interaction.
	a.accountSync.key = ""
	a.lockAccountSync()
	a.syncAccounts()
	settleAccountSync(t, a)
	if a.accountSync.key != key || a.accountSync.failed {
		t.Fatal("restart required user interaction to keep syncing")
	}
	failed.Store(true)
	a.syncAccounts()
	settleAccountSync(t, a)
	if !a.accountSync.failed {
		t.Fatal("temporary sync error was not reported")
	}
	failed.Store(false)
	a.syncAccounts()
	settleAccountSync(t, a)
	if a.accountSync.failed {
		t.Fatal("retry did not recover")
	}
	// Turning sync off unpairs: the enrollment object leaves the server and
	// the device key file is forgotten.
	if err := a.disableAccountSync(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		a.drain()
		mu.Lock()
		devices := 0
		for name := range objects {
			if strings.HasPrefix(name, "accounts-device-") {
				devices++
			}
		}
		mu.Unlock()
		if devices == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turning sync off kept this device enrolled")
		}
		time.Sleep(time.Millisecond)
	}
	if syncclient.ReadAccountSyncConfig().Enabled {
		t.Fatal("turning off sync retained its enabled state")
	}
	// Drain background drop jobs before defer ts.Close() shuts down the server.
	waitIdle(t, a)
}

func TestAccountSyncSettingsAreReadable(t *testing.T) {
	a := fixture(t)
	a.lang = "zh"
	a.settings = true
	if err := a.accountStore.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.SaveConfig(syncclient.Config{Enabled: true, APIURL: "https://sync.example.test"}); err != nil {
		t.Fatal(err)
	}
	dir, _ := os.UserConfigDir()
	dir = filepath.Join(dir, "devin-usage-metrics")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "github-sync-session.meta.json"), []byte(`{"login":"fixture-user"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.SaveAccountSyncConfig(syncclient.AccountSyncConfig{Enabled: true, Scope: "fixture-scope", Remember: true}); err != nil {
		t.Fatal(err)
	}
	a.accountSync = accountSyncState{key: "fixture-master-key", scope: "fixture-scope", migration: true, lastAt: time.Now().Add(-2 * time.Minute), result: syncclient.AccountSyncResult{SyncResult: accounts.SyncResult{Total: 3}, Devices: 2, Unreadable: 1}}
	tt := newTester(func(c *ui.Context) { a.theme(c); a.accountsView(c); a.accountBackupDialog(c) }, 800, 780)
	if !tt.HasText("已同步 3 个账号 · 来自 2 台设备 · 2 分钟前") {
		t.Fatal("sync status does not tell the user what is synchronized")
	}
	if !tt.HasText("1 个快照仍使用已淘汰的同步密码") {
		t.Fatalf("an unreadable legacy snapshot is not reported: %q", tt.Texts())
	}
	capture(t, tt, "go-account-sync-ready")
	// With legacy snapshots around, the migration dialog asks for the old
	// password exactly once.
	a.backupUI = accountBackupUI{open: true, mode: "migrate", enableSwitching: true, generation: a.backupUI.generation + 1}
	tt.Frame()
	if !tt.HasText("导入旧同步快照") || !tt.HasText("旧的同步密码") {
		t.Fatal("legacy migration shows the wrong dialog")
	}
	capture(t, tt, "go-account-sync-migrate")
}

func TestAccountSyncSetupOffersSignInWhenCachedSessionIsInvalid(t *testing.T) {
	a := fixture(t)
	a.lang = "zh"
	if err := syncclient.SaveConfig(syncclient.Config{APIURL: "https://sync.example.test"}); err != nil {
		t.Fatal(err)
	}
	dir, _ := os.UserConfigDir()
	dir = filepath.Join(dir, "devin-usage-metrics")
	if err := os.WriteFile(filepath.Join(dir, "github-sync-session.meta.json"), []byte(`{"login":"fixture-user"}`), 0600); err != nil {
		t.Fatal(err)
	}
	a.openAccountBackup("sync")
	a.runAccountBackup()
	if !a.backupUI.open || !a.accountSync.authRequired || syncclient.ReadAccountSyncConfig().Enabled {
		t.Fatal("invalid sign-in did not leave setup recoverable")
	}
	tt := newTester(func(c *ui.Context) { a.theme(c); a.settingsView(c); a.accountBackupDialog(c) }, 800, 780)
	if !tt.HasText("前往 GitHub 登录") {
		t.Fatal("setup has no sign-in recovery action")
	}
	click(t, tt, "前往 GitHub 登录")
	if a.backupUI.open || !a.settings || a.settingsUI.tab != "sync" {
		t.Fatal("recovery did not navigate to sync settings")
	}
	if !tt.HasText("重新登录 GitHub") {
		t.Fatal("cached username hid the sign-in button")
	}
}

func TestSystemAccountPasswordRoundTrip(t *testing.T) {
	if os.Getenv("AUM_NATIVE_SECRETS") != "1" || runtime.GOOS != "windows" {
		t.Skip("explicit native Windows credential-store acceptance")
	}
	store := systemAccountPasswords{}
	scope := fmt.Sprintf("test-%d", time.Now().UnixNano())
	defer store.Delete(scope)
	if err := store.Set(scope, "fixture123"); err != nil {
		t.Fatal("system credential store write failed")
	}
	value, err := store.Get(scope)
	if err != nil || value != "fixture123" {
		t.Fatal("system credential store round trip failed")
	}
	if err := store.Delete(scope); err != nil {
		t.Fatal("system credential store cleanup failed")
	}
	if _, err := store.Get(scope); err == nil {
		t.Fatal("deleted system credential was still readable")
	}
}

func TestRelativeSyncTime(t *testing.T) {
	a := fixture(t)
	for _, tc := range []struct {
		ago time.Duration
		en  string
		zh  string
	}{
		{0, "just now", "刚刚"},
		{-30 * time.Second, "just now", "刚刚"},
		{-5 * time.Minute, "5 min ago", "5 分钟前"},
		{-3 * time.Hour, "3 hr ago", "3 小时前"},
		{-2 * 24 * time.Hour, "2 days ago", "2 天前"},
	} {
		at := time.Now().Add(tc.ago)
		a.lang = "en"
		if got := a.relativeSyncTime(at); got != tc.en {
			t.Fatalf("en relative(%v) = %q, want %q", tc.ago, got, tc.en)
		}
		a.lang = "zh"
		if got := a.relativeSyncTime(at); got != tc.zh {
			t.Fatalf("zh relative(%v) = %q, want %q", tc.ago, got, tc.zh)
		}
	}
	if a.relativeSyncTime(time.Time{}) != "" {
		t.Fatal("zero time renders as a relative string")
	}
}

func TestAccountBackupErrorMapping(t *testing.T) {
	a := fixture(t)
	a.lang = "zh"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{accounts.ErrBackupPassword, "密码无法解锁云端账号"},
		{accounts.ErrShortPassword, "至少 10 个字符"},
		{fmt.Errorf("dial failed: %w", syncclient.ErrTransport), "暂时无法连接同步服务器"},
		{context.DeadlineExceeded, "暂时无法连接同步服务器"},
		{syncclient.ErrNotSignedIn, "重新登录 GitHub"},
		{syncclient.ErrSyncAborted, "账号同步被关闭或账号发生变更"},
		{syncclient.ErrServerTooOld, "升级同步服务器"},
		{syncclient.ErrTooManyDevices, "最多 64 台"},
		{syncclient.ErrTooManyRemote, "最多 512 个"},
		{accounts.ErrTooManySavedAccounts, "最多 512 个"},
		{accounts.ErrBackupFileConflict, "重启应用后再次同步"},
		{syncclient.APIStatusError{Code: 507}, "同步服务器出现问题"},
	} {
		if got := a.accountBackupError(tc.err); !strings.Contains(got, tc.want) {
			t.Fatalf("accountBackupError(%v) = %q, want it to contain %q", tc.err, got, tc.want)
		}
	}
	if got := a.accountBackupError(errors.New("mystery failure")); got != "mystery failure" {
		t.Fatal("unknown errors should pass through as raw text")
	}
	if d := a.accountBackupErrorDetail(syncclient.ErrTooManyDevices); d != "" {
		t.Fatal("sentinel errors need no raw detail line")
	}
	if d := a.accountBackupErrorDetail(fmt.Errorf("dial failed: %w", syncclient.ErrTransport)); d == "" {
		t.Fatal("wrapped errors should expose their raw text as detail")
	}
}

func TestAccountSyncDisableRequiresConfirmation(t *testing.T) {
	a := fixture(t)
	a.lang = "zh"
	a.settings = true
	if err := syncclient.SaveAccountSyncConfig(syncclient.AccountSyncConfig{Enabled: true, Scope: "fixture-scope", Remember: true}); err != nil {
		t.Fatal(err)
	}
	a.accountSync = accountSyncState{key: "fixture-master-key", scope: "fixture-scope"}
	tt := newTester(func(c *ui.Context) { a.theme(c); a.accountsView(c); a.accountSyncConfirms(c); a.accountBackupDialog(c) }, 800, 780)
	a.accountSync.pendingOff = true
	tt.Frame()
	if !tt.HasText("关闭账号同步？") {
		t.Fatal("turning account sync off has no confirmation dialog")
	}
	// The cancel path clears the armed flag without touching sync state; the
	// alert's own Cancel is unclickable here because the tester's Find hits
	// the settings dialog's identical button underneath the modal first.
	a.accountSync.pendingOff = false
	tt.Frame()
	if tt.HasText("关闭账号同步？") || !syncclient.ReadAccountSyncConfig().Enabled {
		t.Fatal("canceling the confirmation changed sync state")
	}
	a.accountSync.pendingOff = true
	tt.Frame()
	click(t, tt, "关闭同步")
	if syncclient.ReadAccountSyncConfig().Enabled || a.accountSync.key != "" {
		t.Fatal("confirming the dialog did not turn account sync off")
	}
	// Sync is off and switching is off: the dialog is first-time setup again,
	// disclosing the account switching requirement.
	a.openAccountBackup("sync")
	tt.Frame()
	if !tt.HasText("设置账号同步") || !tt.HasText("同时开启账号切换") {
		t.Fatal("first setup does not disclose the account switching requirement")
	}
}

// TestAccountsPageOwnsAccountSync pins that account sync is managed on the
// Accounts page: its status, Sync now and the password unlock are there,
// and before GitHub sign-in it points to the settings that provide it.
func TestAccountsPageOwnsAccountSync(t *testing.T) {
	a := fixture(t)
	a.lang = "zh"
	if err := a.accountStore.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	a.openAccounts()
	tt := newTester(a.View, 1240, 900)
	if !tt.HasText("先在 设置 › 多设备同步 中登录 GitHub，即可同步账号。") {
		t.Fatalf("the accounts page hides that account sync needs a sign-in: %q", tt.Texts())
	}
	click(t, tt, "打开同步设置")
	if !a.settings || a.settingsUI.tab != "sync" {
		t.Fatal("the page did not open settings on the sync tab")
	}
	a.settings, a.settingsUI.open = false, false
	dir, _ := os.UserConfigDir()
	dir = filepath.Join(dir, "devin-usage-metrics")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "github-sync-session.meta.json"), []byte(`{"login":"fixture-user"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.SaveConfig(syncclient.Config{Enabled: true, APIURL: "https://sync.example.test"}); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.SaveAccountSyncConfig(syncclient.AccountSyncConfig{Enabled: true, Scope: "fixture-scope"}); err != nil {
		t.Fatal(err)
	}
	a.accountSync = accountSyncState{key: "fixture-master-key", scope: "fixture-scope", lastAt: time.Now().Add(-2 * time.Minute), result: syncclient.AccountSyncResult{SyncResult: accounts.SyncResult{Total: 3}, Devices: 2}}
	tt.Frame()
	if !tt.HasText("已同步 3 个账号 · 来自 2 台设备 · 2 分钟前") || !tt.HasText("立即同步") {
		t.Fatalf("the accounts page does not show the sync status: %q", tt.Texts())
	}
	capture(t, tt, "go-account-sync-manager-row")
	// A device waiting for approval shows its pairing state instead of syncing.
	a.accountSync.key = ""
	a.accountSync.pairing = true
	tt.Frame()
	if !tt.HasText("本设备正在等待确认") {
		t.Fatal("pairing state is not surfaced on the accounts page")
	}
	if !tt.HasText("检查确认状态") || tt.HasText("立即同步") {
		t.Fatal("pairing state does not offer a manual approval check instead of sync now")
	}
}

// TestTwoDevicesPairEndToEnd runs the full pairing handshake through the
// desktop sync loop: a foreign device publishes its enrollment, the local
// device lists it as pending, and after approval the foreign device unwraps
// the very same master key — no password ever involved.
func TestTwoDevicesPairEndToEnd(t *testing.T) {
	a := fixture(t)
	var mu sync.Mutex
	objects := map[string][]byte{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/github/token" {
			fmt.Fprintf(w, `{"sync_token":"fixture-token","login":"fixture-user","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/capabilities":
			io.WriteString(w, `{"account_backups":1,"account_backups_v2":1,"account_devices":1}`)
		case r.URL.Path == "/v1/objects":
			names := []string{}
			for name := range objects {
				names = append(names, name)
			}
			_ = json.NewEncoder(w).Encode(names)
		case strings.HasPrefix(r.URL.Path, "/v1/objects/"):
			name := strings.TrimPrefix(r.URL.Path, "/v1/objects/")
			if r.Method == "PUT" {
				objects[name], _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusNoContent)
			} else if r.Method == "DELETE" {
				delete(objects, name)
				w.WriteHeader(http.StatusNoContent)
			} else if raw, ok := objects[name]; ok {
				_, _ = w.Write(raw)
			} else {
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	if err := syncclient.SaveConfig(syncclient.Config{Enabled: true, APIURL: ts.URL}); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.CompleteLogin(context.Background(), ts.URL, syncclient.Authorization{DeviceCode: "fixture", ExpiresIn: 60}); err != nil {
		t.Fatal(err)
	}
	// First device: enable sync, self-enrolls.
	a.openAccountBackup("sync")
	a.runAccountBackup()
	settleAccountSync(t, a)
	if a.accountSync.key == "" {
		t.Fatal("first device did not self-enroll")
	}
	key := a.accountSync.key

	// A foreign device joins: it sees no wrapped key and stays pending.
	foreign, err := syncclient.GenerateAccountDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	pending, err := syncclient.AcquireAccountKey(context.Background(), foreign)
	if err != nil || !pending.Pairing {
		t.Fatalf("foreign device should be pairing, got pairing=%v err=%v", pending.Pairing, err)
	}

	// Local device picks the pending enrollment up and shows it.
	a.syncAccounts()
	settleAccountSync(t, a)
	var pendingDevice *syncclient.AccountDevice
	for i := range a.accountSync.devices {
		if a.accountSync.devices[i].Wrapped == nil {
			pendingDevice = &a.accountSync.devices[i]
		}
	}
	if pendingDevice == nil {
		t.Fatal("the pending foreign device is not listed")
	}
	if pendingDevice.Fingerprint() == "" {
		t.Fatal("pairing code is empty")
	}

	// Approve it through the desktop action.
	a.accountSync.approveID, a.accountSync.approvePub, a.accountSync.approveName = pendingDevice.ID(), append([]byte(nil), pendingDevice.PublicKey...), "foreign"
	a.approvePendingDevice()
	settleAccountSync(t, a)

	// The foreign device now unwraps the SAME master key — after matching
	// the sync key code the approver's screen shows.
	got, err := syncclient.AcquireAccountKey(context.Background(), foreign)
	if err != nil || got.Pairing || got.Key != "" || !got.Confirm {
		t.Fatalf("foreign device got the key without confirmation: pairing=%v confirm=%v err=%v", got.Pairing, got.Confirm, err)
	}
	if got.Fingerprint != syncclient.AccountMasterFingerprint(key) {
		t.Fatalf("foreign device fingerprint mismatch: %q want %q", got.Fingerprint, syncclient.AccountMasterFingerprint(key))
	}
	got, err = syncclient.ConfirmAccountMaster(context.Background(), foreign, got.Fingerprint)
	if err != nil || got.Key != key {
		t.Fatalf("foreign device key mismatch after confirmation: pairing=%v err=%v same=%v", got.Pairing, err, got.Key == key)
	}

	// Revoking the foreign device rotates the key: the old unwrap fails for
	// it while the local device re-acquires the new key by itself.
	a.syncAccounts()
	settleAccountSync(t, a)
	var foreignID string
	for i := range a.accountSync.devices {
		if a.accountSync.devices[i].Wrapped != nil && len(a.accountSync.ownPub) > 0 {
			own := syncclient.AccountDevice{Version: 1, PublicKey: a.accountSync.ownPub, Created: 1}
			if a.accountSync.devices[i].ID() != own.ID() {
				foreignID = a.accountSync.devices[i].ID()
			}
		}
	}
	if foreignID == "" {
		t.Fatal("approved foreign device is not listed")
	}
	a.revokeAccountDevice(foreignID)
	settleAccountSync(t, a)
	if a.accountSync.key == "" || a.accountSync.key == key {
		t.Fatal("revocation did not rotate the master key")
	}
	// The catch-up sync opens the still-old-sealed snapshots through prevKey
	// and reseals them under the rotated key: no migration deadlock.
	if a.accountSync.migration || a.accountSync.failed || a.accountSync.prevKey != "" {
		t.Fatalf("post-revoke sync did not converge: migration=%v failed=%v prevKey=%v msg=%q", a.accountSync.migration, a.accountSync.failed, a.accountSync.prevKey != "", a.accountSync.message)
	}
	a.syncAccounts()
	settleAccountSync(t, a)
	if a.accountSync.migration || a.accountSync.failed || a.accountSync.prevKey != "" {
		t.Fatalf("follow-up sync did not converge: migration=%v failed=%v prevKey=%v msg=%q", a.accountSync.migration, a.accountSync.failed, a.accountSync.prevKey != "", a.accountSync.message)
	}
	after, err := syncclient.AcquireAccountKey(context.Background(), foreign)
	if err != nil {
		// The revoked enrollment object is gone entirely: treat as access denied.
		return
	}
	if !after.Pairing && after.Key == a.accountSync.key {
		t.Fatal("revoked device can still unwrap the rotated key")
	}
}

// TestLegacyOnlyCloudOffersMigration reproduces the upgrade deadlock: when
// every cloud snapshot is sealed with the retired user password, the master
// key opens nothing and SyncAccounts fails with ErrBackupPassword. The
// desktop must surface the migration actions instead of the error, and
// dropping the snapshots must unblock syncing.
func TestLegacyOnlyCloudOffersMigration(t *testing.T) {
	a := fixture(t)
	var mu sync.Mutex
	objects := map[string][]byte{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/github/token" {
			fmt.Fprintf(w, `{"sync_token":"fixture-token","login":"fixture-user","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/capabilities":
			io.WriteString(w, `{"account_backups":1,"account_backups_v2":1,"account_devices":1}`)
		case r.URL.Path == "/v1/objects":
			names := []string{}
			for name := range objects {
				names = append(names, name)
			}
			_ = json.NewEncoder(w).Encode(names)
		case strings.HasPrefix(r.URL.Path, "/v1/objects/"):
			name := strings.TrimPrefix(r.URL.Path, "/v1/objects/")
			if r.Method == "PUT" {
				objects[name], _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusNoContent)
			} else if r.Method == "DELETE" {
				delete(objects, name)
				w.WriteHeader(http.StatusNoContent)
			} else if raw, ok := objects[name]; ok {
				_, _ = w.Write(raw)
			} else {
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	if err := syncclient.SaveConfig(syncclient.Config{Enabled: true, APIURL: ts.URL}); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.CompleteLogin(context.Background(), ts.URL, syncclient.Authorization{DeviceCode: "fixture", ExpiresIn: 60}); err != nil {
		t.Fatal(err)
	}
	// Seed the server with a snapshot sealed with the retired user password,
	// as pre-pairing versions published it. Foreign digest, foreign data.
	legacyPassword := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	backup := accounts.Backup{Version: 1, Entries: []accounts.BackupEntry{{Provider: "claude", Name: "legacy@example.test", ModifiedAt: time.Now().UnixNano(), Credential: map[string]any{"claudeAiOauth": map[string]any{"emailAddress": "legacy@example.test", "accessToken": "fixture-token-value"}}}}}
	raw, err := accounts.SealBackup(backup, legacyPassword)
	if err != nil {
		t.Fatal(err)
	}
	foreignDigest := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	objects["accounts-v2-"+foreignDigest+".json"] = raw

	// Enable sync: the master key opens nothing, but the failure must come
	// back as the migration state, not a dead-end error.
	a.openAccountBackup("sync")
	a.runAccountBackup()
	settleAccountSync(t, a)
	if a.accountSync.failed {
		t.Fatalf("legacy-only cloud surfaced as a dead-end error: %q", a.accountSync.message)
	}
	if !a.accountSync.migration {
		t.Fatal("legacy-only cloud did not offer migration")
	}

	// Drop the legacy snapshots: the next sync publishes fresh data and the
	// migration state clears.
	a.accountSync.pendingDropUnreadable = true
	a.dropUnreadableAccountSnapshots()
	settleAccountSync(t, a)
	if a.accountSync.failed || a.accountSync.migration || a.accountSync.lastAt.IsZero() {
		t.Fatalf("dropping legacy snapshots did not unblock sync: failed=%v migration=%v msg=%q", a.accountSync.failed, a.accountSync.migration, a.accountSync.message)
	}
}

// TestStuckPairingResetFoundsAgain covers the escape hatch for a tenant whose
// only approved device is gone: the local device waits for an approval that
// can never come, so resetting account sync deletes the stale enrollment and
// lets this device found a fresh sync.
func TestStuckPairingResetFoundsAgain(t *testing.T) {
	a := fixture(t)
	var mu sync.Mutex
	objects := map[string][]byte{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/github/token" {
			fmt.Fprintf(w, `{"sync_token":"fixture-token","login":"fixture-user","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/capabilities":
			io.WriteString(w, `{"account_backups":1,"account_backups_v2":1,"account_devices":1}`)
		case r.URL.Path == "/v1/objects":
			names := []string{}
			for name := range objects {
				names = append(names, name)
			}
			_ = json.NewEncoder(w).Encode(names)
		case strings.HasPrefix(r.URL.Path, "/v1/objects/"):
			name := strings.TrimPrefix(r.URL.Path, "/v1/objects/")
			if r.Method == "PUT" {
				objects[name], _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusNoContent)
			} else if r.Method == "DELETE" {
				delete(objects, name)
				w.WriteHeader(http.StatusNoContent)
			} else if raw, ok := objects[name]; ok {
				_, _ = w.Write(raw)
			} else {
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	if err := syncclient.SaveConfig(syncclient.Config{Enabled: true, APIURL: ts.URL}); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.CompleteLogin(context.Background(), ts.URL, syncclient.Authorization{DeviceCode: "fixture", ExpiresIn: 60}); err != nil {
		t.Fatal(err)
	}
	// A foreign device is the tenant's only approved device.
	foreign, err := syncclient.GenerateAccountDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	found, err := syncclient.AcquireAccountKey(context.Background(), foreign)
	if err != nil || found.Pairing || found.Key == "" {
		t.Fatalf("foreign device did not found the sync: %+v %v", found, err)
	}
	// The local device can only wait: nobody approved is left to approve it.
	a.openAccountBackup("sync")
	a.runAccountBackup()
	settleAccountSync(t, a)
	if !a.accountSync.pairing || a.accountSync.key != "" {
		t.Fatalf("local device is not stuck pairing: pairing=%v hasKey=%v", a.accountSync.pairing, a.accountSync.key != "")
	}
	// The reset action the confirmation dialog calls.
	a.resetAccountSync()
	settleAccountSync(t, a)
	if a.accountSync.key == "" || a.accountSync.pairing || a.accountSync.failed {
		t.Fatalf("reset did not found a fresh sync: hasKey=%v pairing=%v failed=%v msg=%q", a.accountSync.key != "", a.accountSync.pairing, a.accountSync.failed, a.accountSync.message)
	}
}

// accountSyncCloud is the in-memory sync server the pairing tests share. The
// returned counter reports how many account snapshot objects exist — proof
// that a device actually ran SyncAccounts.
func accountSyncCloud(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/github/token" {
			fmt.Fprintf(w, `{"sync_token":"fixture-token","login":"fixture-user","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/capabilities":
			io.WriteString(w, `{"account_backups":1,"account_backups_v2":1,"account_devices":1}`)
		case r.URL.Path == "/v1/objects":
			names := []string{}
			for name := range objects {
				names = append(names, name)
			}
			_ = json.NewEncoder(w).Encode(names)
		case strings.HasPrefix(r.URL.Path, "/v1/objects/"):
			name := strings.TrimPrefix(r.URL.Path, "/v1/objects/")
			if r.Method == "PUT" {
				objects[name], _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusNoContent)
			} else if r.Method == "DELETE" {
				delete(objects, name)
				w.WriteHeader(http.StatusNoContent)
			} else if raw, ok := objects[name]; ok {
				_, _ = w.Write(raw)
			} else {
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for name := range objects {
			if strings.HasPrefix(name, "accounts-v1-") || strings.HasPrefix(name, "accounts-v2-") {
				n++
			}
		}
		return n
	}
}

func signInAccountSync(t *testing.T, ts *httptest.Server) {
	t.Helper()
	if err := syncclient.SaveConfig(syncclient.Config{Enabled: true, APIURL: ts.URL}); err != nil {
		t.Fatal(err)
	}
	if err := syncclient.CompleteLogin(context.Background(), ts.URL, syncclient.Authorization{DeviceCode: "fixture", ExpiresIn: 60}); err != nil {
		t.Fatal(err)
	}
}

// approveLocalPendingDevice finds this device's pending enrollment in the
// sync state and approves it with the founder's master key.
func approveLocalPendingDevice(t *testing.T, a *App, master string) {
	t.Helper()
	var pendingDevice *syncclient.AccountDevice
	for i := range a.accountSync.devices {
		if a.accountSync.devices[i].Wrapped == nil {
			pendingDevice = &a.accountSync.devices[i]
		}
	}
	if pendingDevice == nil {
		t.Fatal("local pending device is not listed")
	}
	if err := syncclient.ApproveAccountDevice(context.Background(), master, pendingDevice.ID(), pendingDevice.PublicKey); err != nil {
		t.Fatal(err)
	}
}

// TestNewDeviceConfirmsSyncKeyCode walks a freshly approved device through
// the fingerprint gate: it unwraps the master key but cannot use it — and
// uploads nothing — until the user matches the sync key code.
func TestNewDeviceConfirmsSyncKeyCode(t *testing.T) {
	a := fixture(t)
	ts, snapshots := accountSyncCloud(t)
	signInAccountSync(t, ts)

	// A foreign device founds the tenant and holds the master key.
	foreign, err := syncclient.GenerateAccountDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	found, err := syncclient.AcquireAccountKey(context.Background(), foreign)
	if err != nil || found.Key == "" || found.Confirm {
		t.Fatalf("foreign device did not found the sync: %+v %v", found, err)
	}

	// The local device enables sync: it enrolls pending and waits.
	a.openAccountBackup("sync")
	a.runAccountBackup()
	settleAccountSync(t, a)
	if !a.accountSync.pairing || a.accountSync.key != "" {
		t.Fatalf("local device is not pending: pairing=%v hasKey=%v", a.accountSync.pairing, a.accountSync.key != "")
	}

	// The approved foreign device approves the local pending object.
	approveLocalPendingDevice(t, a, found.Key)

	// The next sync unwraps the master but stops at the fingerprint gate:
	// no key is held and nothing is uploaded.
	a.syncAccounts()
	settleAccountSync(t, a)
	if !a.accountSync.confirming || a.accountSync.key != "" || a.accountSync.pairing {
		t.Fatalf("local device did not stop at fingerprint confirmation: confirming=%v hasKey=%v pairing=%v", a.accountSync.confirming, a.accountSync.key != "", a.accountSync.pairing)
	}
	if a.accountSync.confirmFingerprint != syncclient.AccountMasterFingerprint(found.Key) {
		t.Fatalf("confirmation fingerprint mismatch: %q", a.accountSync.confirmFingerprint)
	}
	if got := snapshots(); got != 0 {
		t.Fatalf("snapshots uploaded before fingerprint confirmation: %d", got)
	}

	a.confirmAccountMaster()
	settleAccountSync(t, a)
	if a.accountSync.key == "" || a.accountSync.confirming || a.accountSync.failed {
		t.Fatalf("confirmation did not resume syncing: hasKey=%v confirming=%v failed=%v msg=%q", a.accountSync.key != "", a.accountSync.confirming, a.accountSync.failed, a.accountSync.message)
	}
	if got := snapshots(); got == 0 {
		t.Fatal("confirmed device did not upload its snapshot")
	}
}

// TestPairingPollNoticesApproval checks that a pending device re-checks on
// its own, without a manual or minute-ticker sync, and keeps a single timer.
func TestPairingPollNoticesApproval(t *testing.T) {
	prev := accountPairingPollInterval
	accountPairingPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { accountPairingPollInterval = prev })
	a := fixture(t)
	ts, _ := accountSyncCloud(t)
	signInAccountSync(t, ts)

	foreign, err := syncclient.GenerateAccountDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	found, err := syncclient.AcquireAccountKey(context.Background(), foreign)
	if err != nil || found.Key == "" {
		t.Fatalf("foreign device did not found the sync: %+v %v", found, err)
	}

	a.openAccountBackup("sync")
	a.runAccountBackup()
	settleAccountSync(t, a)
	if !a.accountSync.pairing {
		t.Fatal("local device is not pending")
	}
	// Extra syncs while pairing must not multiply timers.
	a.syncAccounts()
	a.syncAccounts()
	settleAccountSync(t, a)

	approveLocalPendingDevice(t, a, found.Key)

	deadline := time.Now().Add(10 * time.Second)
	for !a.accountSync.confirming {
		a.drain()
		if time.Now().After(deadline) {
			t.Fatalf("pairing poll did not notice approval: pairing=%v poll=%v", a.accountSync.pairing, a.accountSync.pairingPoll)
		}
		time.Sleep(time.Millisecond)
	}
	settleAccountSync(t, a)
	if a.accountSync.confirmFingerprint != syncclient.AccountMasterFingerprint(found.Key) {
		t.Fatalf("confirmation fingerprint mismatch: %q", a.accountSync.confirmFingerprint)
	}
}

// TestMismatchedSyncKeyCodeRejects covers the other side of the gate: when
// the codes do not match, the device withdraws to pending and uploads
// nothing sealed under the suspect master.
func TestMismatchedSyncKeyCodeRejects(t *testing.T) {
	a := fixture(t)
	ts, snapshots := accountSyncCloud(t)
	signInAccountSync(t, ts)

	foreign, err := syncclient.GenerateAccountDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	found, err := syncclient.AcquireAccountKey(context.Background(), foreign)
	if err != nil || found.Key == "" {
		t.Fatalf("foreign device did not found the sync: %+v %v", found, err)
	}
	a.openAccountBackup("sync")
	a.runAccountBackup()
	settleAccountSync(t, a)
	if !a.accountSync.pairing {
		t.Fatalf("local device is not pending: %+v", a.accountSync)
	}
	approveLocalPendingDevice(t, a, found.Key)
	a.syncAccounts()
	settleAccountSync(t, a)
	if !a.accountSync.confirming || a.accountSync.key != "" {
		t.Fatalf("local device did not stop at fingerprint confirmation: %+v", a.accountSync)
	}

	// The reject action the confirmation dialog calls.
	a.rejectAccountMaster()
	settleAccountSync(t, a)
	if !a.accountSync.pairing || a.accountSync.key != "" || a.accountSync.confirming {
		t.Fatalf("rejected device did not return to pairing: pairing=%v hasKey=%v confirming=%v msg=%q", a.accountSync.pairing, a.accountSync.key != "", a.accountSync.confirming, a.accountSync.message)
	}
	if got := snapshots(); got != 0 {
		t.Fatalf("rejected device uploaded snapshots: %d", got)
	}
	// The reason survives the follow-up sync that clears transient messages.
	a.syncAccounts()
	settleAccountSync(t, a)
	if st := a.accountSyncStatus(); !st.pairing || !st.rejected {
		t.Fatalf("rejection reason lost after sync: pairing=%v rejected=%v", st.pairing, st.rejected)
	}
}
