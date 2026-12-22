package devinide

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meimingqi222/devin-usage-metrics/internal/sqlite"
)

// useTestKey installs a fixed safeStorage key so injection never touches
// DPAPI or a real Local State.
func useTestKey(t *testing.T) {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	old := testSafeStorageKey
	testSafeStorageKey = key
	t.Cleanup(func() { testSafeStorageKey = old })
}

// stateDBFixture writes a minimal ItemTable database at the IDE's layout:
// <root>/User/globalStorage/state.vscdb.
func stateDBFixture(t *testing.T) (dbPath, root string) {
	t.Helper()
	root = t.TempDir()
	dir := filepath.Join(root, "User", "globalStorage")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(dir, "state.vscdb")
	ctx := context.Background()
	db, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Execute(ctx, "CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	return dbPath, root
}

func readRow(t *testing.T, dbPath, key string) (string, bool) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(ctx, "SELECT value FROM ItemTable WHERE key = ?", key)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows.Values) != 1 {
		return "", false
	}
	s, _ := rows.Values[0][0].(string)
	return s, true
}

func testSignIn() SignIn {
	return SignIn{
		Token:     "devin-session-token$ide",
		Name:      "Ada Lovelace",
		Email:     "ada@example.com",
		AccountID: "acc-1",
		OrgID:     "org-1",
		ProtoB64:  "cHJvdG8=",
	}
}

// A refresh that minted an ide_token must put it in apiKey, the sessions
// secret and the migration marker, leaving the session token only in
// sessionToken: the IDE rejects a session token as its apiKey.
func TestInjectUsesIDETokenForAPIKeyAndSessions(t *testing.T) {
	useTestKey(t)
	dbPath, _ := stateDBFixture(t)
	in := testSignIn()
	in.IDEToken = "devin-session-token$ide-minted"
	if err := Inject(context.Background(), dbPath, in); err != nil {
		t.Fatal(err)
	}
	raw, ok := readRow(t, dbPath, authStatusKey)
	if !ok {
		t.Fatal("windsurfAuthStatus was not written")
	}
	var status map[string]any
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		t.Fatal(err)
	}
	if status["apiKey"] != "devin-session-token$ide-minted" {
		t.Fatalf("apiKey = %v, want the ide_token", status["apiKey"])
	}
	if status["sessionToken"] != in.Token {
		t.Fatalf("sessionToken = %v, want the session token", status["sessionToken"])
	}
	for _, key := range []string{devinSessionsKey, windsurfSessionsKey} {
		raw, ok := readRow(t, dbPath, key)
		if !ok {
			t.Fatalf("%s was not written", key)
		}
		blob, err := decodeBuffer(raw)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		plain, err := decryptSecret(blob, "")
		if err != nil {
			t.Fatalf("%s does not decrypt: %v", key, err)
		}
		if !strings.Contains(string(plain), "devin-session-token$ide-minted") {
			t.Fatalf("%s does not hold the ide_token: %s", key, plain)
		}
	}
	stateRaw, _ := readRow(t, dbPath, extensionStateKey)
	var state map[string]any
	if json.Unmarshal([]byte(stateRaw), &state) != nil {
		t.Fatal("extension state unreadable")
	}
	if state["windsurf.pendingApiKeyMigration"] != "devin-session-token$ide-minted" {
		t.Fatalf("migration marker = %v, want the ide_token", state["windsurf.pendingApiKeyMigration"])
	}
	out, err := Capture(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if out.Token != in.Token || out.IDEToken != in.IDEToken {
		t.Fatalf("capture lost the token split: %+v", out)
	}
}

func TestInjectWritesTheIDELayout(t *testing.T) {
	useTestKey(t)
	dbPath, _ := stateDBFixture(t)
	if err := Inject(context.Background(), dbPath, testSignIn()); err != nil {
		t.Fatal(err)
	}

	raw, ok := readRow(t, dbPath, authStatusKey)
	if !ok {
		t.Fatal("windsurfAuthStatus was not written")
	}
	var status map[string]any
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"apiKey":       "devin-session-token$ide",
		"status":       "SignedIn",
		"authMethod":   "auth1",
		"apiServerUrl": defaultAPIServer,
		"accountId":    "acc-1",
		"primaryOrgId": "org-1",
	} {
		if status[key] != want {
			t.Fatalf("windsurfAuthStatus[%s] = %v, want %q", key, status[key], want)
		}
	}
	if status["userStatusProtoBinaryBase64"] != "cHJvdG8=" {
		t.Fatal("the user-status protobuf did not survive the injection")
	}

	// Both the legacy and the Devin 3.x secret rows decrypt back to the
	// session list carrying the ide token.
	for _, key := range []string{devinSessionsKey, windsurfSessionsKey, devinServerKey, windsurfServerKey} {
		raw, ok := readRow(t, dbPath, key)
		if !ok {
			t.Fatalf("%s was not written", key)
		}
		blob, err := decodeBuffer(raw)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		plain, err := decryptSecret(blob, "")
		if err != nil {
			t.Fatalf("%s does not decrypt: %v", key, err)
		}
		if strings.HasSuffix(key, "windsurf_auth.sessions\"}") {
			if !strings.Contains(string(plain), "devin-session-token$ide") {
				t.Fatalf("%s does not hold the ide token", key)
			}
		} else if string(plain) != defaultAPIServer {
			t.Fatalf("%s = %q", key, plain)
		}
	}

	if got, _ := readRow(t, dbPath, selectedAuthKey); got != "Ada Lovelace" {
		t.Fatalf("selected auth = %q", got)
	}
	if got, _ := readRow(t, dbPath, "windsurf_auth-Ada Lovelace"); got != "[]" {
		t.Fatalf("login row = %q", got)
	}
	if _, ok := readRow(t, dbPath, "windsurf_auth-Ada Lovelace-usages"); !ok {
		t.Fatal("usage row missing")
	}
	var state map[string]any
	raw, ok = readRow(t, dbPath, extensionStateKey)
	if !ok || json.Unmarshal([]byte(raw), &state) != nil {
		t.Fatal("extension state missing")
	}
	if state["windsurf.pendingApiKeyMigration"] != "devin-session-token$ide" {
		t.Fatal("pendingApiKeyMigration was not written")
	}
	if id, _ := state["codeium.installationId"].(string); id == "" {
		t.Fatal("installationId was not generated")
	}
}

// A non-Devin API key uses the plain status shape. Only session tokens get
// the sessionToken/authMethod fields, matching cockpit-tools.
func TestInjectAPIKeyAccountUsesLegacyStatusShape(t *testing.T) {
	useTestKey(t)
	dbPath, _ := stateDBFixture(t)
	in := SignIn{
		Token:     "sk-ws-01-plain",
		Name:      "Saved User",
		Email:     "saved@example.com",
		AccountID: "acc-saved",
		OrgID:     "org-saved",
		ProtoB64:  "cHJvdG8=",
	}
	if err := Inject(context.Background(), dbPath, in); err != nil {
		t.Fatal(err)
	}
	raw, ok := readRow(t, dbPath, authStatusKey)
	if !ok {
		t.Fatal("windsurfAuthStatus was not written")
	}
	var status map[string]any
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		t.Fatal(err)
	}
	if status["apiKey"] != in.Token || status["status"] != "SignedIn" {
		t.Fatalf("API-key login missing: %s", raw)
	}
	for _, key := range []string{"authMethod", "sessionToken", "accountId", "primaryOrgId", "userStatusProtoBinaryBase64"} {
		if _, ok := status[key]; ok {
			t.Fatalf("API-key login wrote session field %q: %s", key, raw)
		}
	}
	stateRaw, _ := readRow(t, dbPath, extensionStateKey)
	var state map[string]any
	if json.Unmarshal([]byte(stateRaw), &state) != nil {
		t.Fatal("extension state unreadable")
	}
	if state["windsurf.pendingApiKeyMigration"] != in.Token {
		t.Fatal("the supported API token was not queued for migration")
	}
}

// Tokens the client cannot migrate must not leave a stale pending marker
// that makes every launch retry a migration.
func TestInjectUnsupportedTokenClearsPendingMigration(t *testing.T) {
	useTestKey(t)
	dbPath, _ := stateDBFixture(t)
	ctx := context.Background()
	db, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Execute(ctx, "INSERT INTO ItemTable (key, value) VALUES (?, ?)", extensionStateKey, `{"codeium.installationId":"machine-1","windsurf.pendingApiKeyMigration":"old"}`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	in := testSignIn()
	in.Token = "unmigratable-token"
	if err := Inject(ctx, dbPath, in); err != nil {
		t.Fatal(err)
	}
	raw, _ := readRow(t, dbPath, extensionStateKey)
	var state map[string]any
	if json.Unmarshal([]byte(raw), &state) != nil {
		t.Fatal("extension state unreadable")
	}
	if _, ok := state["windsurf.pendingApiKeyMigration"]; ok {
		t.Fatalf("stale migration marker survived: %s", raw)
	}
}

// The installation ID is the machine's anti-fraud witness: wiping it makes
// every switch look like a new machine to the server.
func TestInjectKeepsTheInstallationID(t *testing.T) {
	useTestKey(t)
	dbPath, _ := stateDBFixture(t)
	ctx := context.Background()
	db, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Execute(ctx, "INSERT INTO ItemTable (key, value) VALUES (?, ?)", extensionStateKey, `{"codeium.installationId":"machine-1"}`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := Inject(ctx, dbPath, testSignIn()); err != nil {
		t.Fatal(err)
	}
	raw, _ := readRow(t, dbPath, extensionStateKey)
	var state map[string]any
	if json.Unmarshal([]byte(raw), &state) != nil || state["codeium.installationId"] != "machine-1" {
		t.Fatalf("installationId was replaced: %s", raw)
	}
	// And stale per-account rows of the previous login are gone.
	if _, ok := readRow(t, dbPath, "windsurf_auth-Other User"); ok {
		t.Fatal("stale account rows survived the injection")
	}
}

func TestCaptureReadsBackAnInjection(t *testing.T) {
	useTestKey(t)
	dbPath, _ := stateDBFixture(t)
	in := testSignIn()
	if err := Inject(context.Background(), dbPath, in); err != nil {
		t.Fatal(err)
	}
	out, err := Capture(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if out.Token != in.Token || out.Email != in.Email || out.AccountID != in.AccountID || out.OrgID != in.OrgID || out.ProtoB64 != in.ProtoB64 {
		t.Fatalf("capture mismatch: %+v", struct{ Token, Email, Account, Org string }{out.Token, out.Email, out.AccountID, out.OrgID})
	}
}

// The client reads a secret row with Buffer.from(value.data): the data field
// must be Node's byte-number array. A base64 string there (what json.Marshal
// makes of a []byte) is not ciphertext, so the IDE cannot read the login it
// was given, drops it and asks to sign in again.
func TestInjectStoresSecretsAsNodeBufferArrays(t *testing.T) {
	useTestKey(t)
	dbPath, _ := stateDBFixture(t)
	if err := Inject(context.Background(), dbPath, testSignIn()); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{devinSessionsKey, windsurfSessionsKey, devinServerKey, windsurfServerKey} {
		raw, ok := readRow(t, dbPath, key)
		if !ok {
			t.Fatalf("%s was not written", key)
		}
		var row struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(raw), &row); err != nil {
			t.Fatalf("%s is not JSON: %v", key, err)
		}
		if row.Type != "Buffer" {
			t.Fatalf("%s type = %q", key, row.Type)
		}
		if len(row.Data) == 0 || row.Data[0] != '[' {
			t.Fatalf("%s data is not a byte array, so the client cannot decode it: %.60s", key, row.Data)
		}
		var numbers []int
		if err := json.Unmarshal(row.Data, &numbers); err != nil {
			t.Fatalf("%s data is not a byte array: %v", key, err)
		}
		blob := make([]byte, len(numbers))
		for i, n := range numbers {
			if n < 0 || n > 255 {
				t.Fatalf("%s byte %d is out of range", key, n)
			}
			blob[i] = byte(n)
		}
		if _, err := decryptSecret(blob, ""); err != nil {
			t.Fatalf("%s does not decrypt from its stored bytes: %v", key, err)
		}
	}
}

// Both row shapes stay readable: the client's byte array and the base64
// string an earlier build wrote.
func TestDecodeBufferAcceptsClientAndLegacyRows(t *testing.T) {
	payload := []byte{118, 49, 48, 1, 2, 3}
	for name, raw := range map[string]string{
		"client": `{"type":"Buffer","data":[118,49,48,1,2,3]}`,
		"legacy": `{"type":"Buffer","data":"djEwAQID"}`,
	} {
		got, err := decodeBuffer(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("%s = %v, want %v", name, got, payload)
		}
	}
}

func TestCryptoRoundTrip(t *testing.T) {
	useTestKey(t)
	plain := []byte(`[{"accessToken":"x"}]`)
	enc, err := encryptSecret(plain, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if secretPrefix(enc) != "v10" {
		t.Fatal("ciphertext misses the v10 prefix")
	}
	dec, err := decryptSecret(enc, "")
	if err != nil {
		t.Fatal(err)
	}
	if string(dec) != string(plain) {
		t.Fatal("round trip mismatch")
	}
}
