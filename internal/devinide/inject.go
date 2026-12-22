package devinide

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/sqlite"
)

// SignIn is one IDE login: everything the injection writes and the capture
// reads back. Token is the session token the IDE uses for messaging. IDEToken
// is the machine-bound token the IDE authenticates with: when present it goes
// into apiKey and the sessions secret, as cockpit-tools writes after
// RegisterUser; the session token then only fills sessionToken.
type SignIn struct {
	Token     string
	IDEToken  string
	Name      string
	Email     string
	APIServer string
	AccountID string
	OrgID     string
	ProtoB64  string // userStatusProtoBinaryBase64, drives the IDE's account display
}

func (s SignIn) label() string {
	if s.Name != "" {
		return s.Name
	}
	if s.Email != "" {
		return s.Email
	}
	return s.AccountID
}

func openStateDB(ctx context.Context, dbPath string, readOnly bool) (*sqlite.DB, error) {
	return sqlite.Open(ctx, dbPath, sqlite.OpenOptions{ReadOnly: readOnly, BusyTimeout: 5 * time.Second})
}

func readItem(ctx context.Context, db *sqlite.DB, key string) (string, bool, error) {
	rows, err := db.Query(ctx, "SELECT value FROM ItemTable WHERE key = ?", key)
	if err != nil {
		return "", false, err
	}
	if len(rows.Values) != 1 || len(rows.Values[0]) != 1 {
		return "", false, nil
	}
	s, ok := rows.Values[0][0].(string)
	if !ok {
		return "", false, errors.New("state value is not text")
	}
	return s, true, nil
}

func upsertItem(ctx context.Context, db *sqlite.DB, key, value string) error {
	_, err := db.Execute(ctx, "INSERT INTO ItemTable (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

// Inject replaces the IDE login in dbPath with the given sign-in, mirroring
// the key layout the IDE writes itself (validated against Devin 3.x and the
// cockpit-tools implementation). The IDE must not be running: it keeps the
// state in memory and writes it back over this injection on shutdown.
func Inject(ctx context.Context, dbPath string, in SignIn) error {
	if in.Token == "" {
		return errors.New("sign-in has no token")
	}
	if _, err := os.Stat(dbPath); err != nil {
		return formatErr("inject", err)
	}
	root := userDataRootForDB(dbPath)
	db, err := openStateDB(ctx, dbPath, false)
	if err != nil {
		return formatErr("inject", err)
	}
	defer db.Close()

	apiServer := in.APIServer
	if apiServer == "" {
		apiServer = defaultAPIServer
	}
	label := in.label()

	apiKey := in.Token
	if in.IDEToken != "" {
		// cockpit-tools writes the RegisterUser ide_token here; a session
		// token in apiKey is rejected at startup and the IDE asks to log in.
		apiKey = in.IDEToken
	}
	// windsurfAuthStatus: what the IDE reads at startup. status=SignedIn is
	// how it decides the login exists at all.
	status := map[string]any{
		"apiKey":       apiKey,
		"name":         label,
		"apiServerUrl": apiServer,
		"status":       "SignedIn",
		"user":         map[string]any{"name": label, "email": in.Email},
		"timestamp":    time.Now().UnixMilli(),
	}
	if in.Email != "" {
		// The IDE reads the top-level email for its account menu; the
		// nested user object alone is not enough on every build.
		status["email"] = in.Email
	}
	// cockpit-tools keys the auth1 status shape off the token itself, not
	// off the presence of a separate auth1 credential: every Devin session
	// token (including authorization-code imports) is written this way.
	if strings.HasPrefix(apiKey, "devin-session-token$") || strings.HasPrefix(in.Token, "devin-session-token$") {
		status["sessionToken"] = in.Token
		status["authMethod"] = "auth1"
		if in.ProtoB64 != "" {
			status["userStatusProtoBinaryBase64"] = in.ProtoB64
		}
		if in.AccountID != "" {
			status["accountId"] = in.AccountID
		}
		if in.OrgID != "" {
			status["primaryOrgId"] = in.OrgID
		}
	}
	statusJSON, err := json.Marshal(status)
	if err != nil {
		return formatErr("inject", err)
	}

	// Sessions secret: [{id, accessToken, account:{label,id}, scopes}]. The
	// access token is the ide_token when the refresh minted one; cockpit-tools
	// stores exactly that, and the session token alone does not authenticate.
	subject := in.AccountID
	if subject == "" {
		subject = label
	}
	sessionsJSON, err := json.Marshal([]map[string]any{{
		"id":          newUUID(),
		"accessToken": apiKey,
		"account":     map[string]any{"label": label, "id": subject},
		"scopes":      []any{},
	}})
	if err != nil {
		return formatErr("inject", err)
	}
	// Keep the scheme the existing rows use: a v11 store rewritten as v10
	// would be unreadable to the client that wrote it.
	sessionsPrefix := existingSecretPrefix(ctx, db, devinSessionsKey, windsurfSessionsKey)
	serverPrefix := existingSecretPrefix(ctx, db, devinServerKey, windsurfServerKey)
	encSessions, err := encryptSecret(sessionsJSON, root, sessionsPrefix)
	if err != nil {
		return formatErr("encrypt sessions secret", err)
	}
	encServer, err := encryptSecret([]byte(apiServer), root, serverPrefix)
	if err != nil {
		return formatErr("encrypt api-server secret", err)
	}
	sessionsBlob, err := encodeBuffer(encSessions)
	if err != nil {
		return formatErr("inject", err)
	}
	serverBlob, err := encodeBuffer(encServer)
	if err != nil {
		return formatErr("inject", err)
	}

	if _, err := db.Execute(ctx, "BEGIN IMMEDIATE"); err != nil {
		return formatErr("inject", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = db.Execute(context.Background(), "ROLLBACK")
		}
	}()
	step := func(key, value string) error {
		return upsertItem(ctx, db, key, value)
	}
	if err := step(authStatusKey, string(statusJSON)); err != nil {
		return formatErr("inject", err)
	}
	// Devin 3.x reads the codeium.windsurf-auth secrets first and only falls
	// back to the legacy codeium.windsurf rows; write both so either client
	// generation picks the login up.
	for _, key := range []string{devinSessionsKey, windsurfSessionsKey} {
		if err := step(key, sessionsBlob); err != nil {
			return formatErr("inject", err)
		}
	}
	for _, key := range []string{devinServerKey, windsurfServerKey} {
		if err := step(key, serverBlob); err != nil {
			return formatErr("inject", err)
		}
	}
	if err := step(selectedAuthKey, label); err != nil {
		return formatErr("inject", err)
	}

	// Extension state: the installation ID must survive across switches —
	// without a stable one the server treats every switch as a new-machine
	// login and denies messaging. Preserve an existing value verbatim.
	for _, stateKey := range []string{extensionStateKey, devinAuthStateKey} {
		var state map[string]any
		if raw, ok, err := readItem(ctx, db, stateKey); err == nil && ok {
			_ = json.Unmarshal([]byte(raw), &state)
		}
		if state == nil {
			state = map[string]any{}
		}
		state["apiServerUrl"] = apiServer
		if stateKey == extensionStateKey {
			if supportsPendingMigration(apiKey) {
				state["windsurf.pendingApiKeyMigration"] = apiKey
			} else {
				delete(state, "windsurf.pendingApiKeyMigration")
			}
			if id, ok := state["codeium.installationId"].(string); !ok || id == "" {
				state["codeium.installationId"] = newUUID()
			}
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return formatErr("inject", err)
		}
		if err := step(stateKey, string(raw)); err != nil {
			return formatErr("inject", err)
		}
	}

	onboarding, _ := json.Marshal(map[string]any{
		"completed": true, "version": 1, "timestamp": time.Now().UnixMilli(),
	})
	if err := step(onboardingKey, string(onboarding)); err != nil {
		return formatErr("inject", err)
	}

	// The IDE keys per-account usage rows by the login label; stale rows of
	// other accounts would resurrect them in the account picker.
	if _, err := db.Execute(ctx, "DELETE FROM ItemTable WHERE key LIKE 'windsurf_auth-%'"); err != nil {
		return formatErr("inject", err)
	}
	if err := step("windsurf_auth-"+label, "[]"); err != nil {
		return formatErr("inject", err)
	}
	usage, _ := json.Marshal([]map[string]any{{
		"extensionId":   "codeium.windsurf",
		"extensionName": "Devin",
		"scopes":        []any{},
		"lastUsed":      time.Now().UnixMilli(),
	}})
	if err := step("windsurf_auth-"+label+"-usages", string(usage)); err != nil {
		return formatErr("inject", err)
	}

	if _, err := db.Execute(ctx, "COMMIT"); err != nil {
		return formatErr("inject", err)
	}
	committed = true
	return nil
}

// Capture reads the live IDE login out of dbPath. It needs the safeStorage
// key, so on platforms without secret decryption it reports the plaintext
// fields only when the auth status already carries a usable apiKey.
func Capture(ctx context.Context, dbPath string) (SignIn, error) {
	db, err := openStateDB(ctx, dbPath, true)
	if err != nil {
		return SignIn{}, formatErr("capture", err)
	}
	defer db.Close()
	raw, ok, err := readItem(ctx, db, authStatusKey)
	if err != nil {
		return SignIn{}, formatErr("capture", err)
	}
	if !ok {
		return SignIn{}, errors.New("the IDE has no saved sign-in")
	}
	var status map[string]any
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		return SignIn{}, formatErr("capture", err)
	}
	out := SignIn{
		APIServer: textOf(status["apiServerUrl"]),
		AccountID: textOf(status["accountId"]),
		OrgID:     textOf(status["primaryOrgId"]),
		ProtoB64:  textOf(status["userStatusProtoBinaryBase64"]),
	}
	out.Token = textOf(status["apiKey"])
	if session := textOf(status["sessionToken"]); session != "" {
		// apiKey holds the machine-bound ide_token; the session token is the
		// login identity a capture should report.
		out.Token = session
		out.IDEToken = textOf(status["apiKey"])
	}
	out.Name = textOf(status["name"])
	if user, ok := status["user"].(map[string]any); ok {
		if out.Name == "" {
			out.Name = textOf(user["name"])
		}
		out.Email = textOf(user["email"])
	}
	if out.Token == "" || out.Name == "" {
		return SignIn{}, errors.New("the IDE sign-in is incomplete; sign in again inside Devin")
	}
	return out, nil
}

func textOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// supportsPendingMigration matches the token kinds whose extension login can
// still be migrated by the client. Other tokens would make the extension
// retry a migration that cannot succeed.
func supportsPendingMigration(token string) bool {
	return strings.HasPrefix(token, "sk-ws-01-") ||
		strings.HasPrefix(token, "devin-session-token$") ||
		strings.HasPrefix(token, "cog_")
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// time-based fallback good enough for a local installation marker
		n := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(n >> (i % 8 * 8))
		}
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
