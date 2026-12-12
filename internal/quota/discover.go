package quota

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
)

func homePath(p string) string {
	h, _ := os.UserHomeDir()
	if h == "" {
		h = os.Getenv("HOME")
	}
	return filepath.Join(h, filepath.FromSlash(p))
}
func claudeProfileEmail() string {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		if d, err := readDoc(filepath.Join(dir, ".claude.json")); err == nil {
			return strings.TrimSpace(str(at(d, "oauthAccount", "emailAddress")))
		}
		return ""
	}
	for _, rel := range []string{".claude.json", ".claude/.claude.json"} {
		if d, err := readDoc(homePath(rel)); err == nil {
			if email := strings.TrimSpace(str(at(d, "oauthAccount", "emailAddress"))); email != "" {
				return email
			}
		}
	}
	return ""
}
func configPath(p string) string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "devin-usage-metrics", p)
}
func readDoc(p string) (object, error) {
	b, e := os.ReadFile(p)
	if e != nil {
		return nil, errors.New("credentials unavailable")
	}
	return decodeDoc(b)
}
func decodeDoc(b []byte) (object, error) {
	var d object
	if json.Unmarshal(b, &d) != nil {
		b, _ = hex.DecodeString(strings.TrimSpace(string(b)))
		if json.Unmarshal(b, &d) != nil {
			return nil, errors.New("invalid credentials JSON")
		}
	}
	return d, nil
}
func exists(p string) bool { s, e := os.Stat(p); return e == nil && !s.IsDir() }
func atomicWrite(p string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return atomicWriteBytes(p, b, ".quota-*")
}

// atomicWriteBytes replaces path with data through a private temporary file,
// so an interrupted write cannot leave a half-written store behind. It keeps
// the file's existing permissions and starts new ones private.
func atomicWriteBytes(p string, data []byte, temp string) error {
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(p), temp)
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	mode := os.FileMode(0600)
	if s, e := os.Stat(p); e == nil {
		mode = s.Mode().Perm()
	}
	if e = f.Chmod(mode); e == nil {
		_, e = f.Write(data)
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	return os.Rename(f.Name(), p)
}
func security(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "security", args...).Output()
}

// antigravityWinCredTarget is go-keyring's Credential Manager name for
// Antigravity's item ("<service>:<user>").
//
// The Credential Manager is global: the temporary HOME and APPDATA a test
// sets do not isolate it, and a test once overwrote a real Antigravity
// sign-in with fixture tokens. A test binary therefore never uses the real
// name; it gets a scratch name derived from its APPDATA, so each test's
// fixture has its own item, and ForgetTestCredential removes it.
func antigravityWinCredTarget() string {
	if !testing.Testing() {
		return "gemini:antigravity"
	}
	sum := sha256.Sum256([]byte(os.Getenv("APPDATA")))
	return "aum-test:" + hex.EncodeToString(sum[:8]) + ":gemini:antigravity"
}

// ForgetTestCredential deletes the scratch Credential Manager item of the
// current test's fixture. It does nothing outside a test binary.
func ForgetTestCredential() {
	if testing.Testing() {
		_ = winCredDelete(antigravityWinCredTarget())
	}
}

// winKeyring reports whether a keychain service lives in the Windows
// Credential Manager. Antigravity 2.x keeps its sign-in there and reads it
// on start; the state database is only a mirror, so writing that alone
// left Antigravity on the previous account while this app showed the
// switch as done.
func winKeyring(service string) bool {
	return runtime.GOOS == "windows" && service == "gemini"
}

func keyExists(s string) bool {
	if winKeyring(s) {
		_, err := winCredRead(antigravityWinCredTarget())
		return err == nil
	}
	if runtime.GOOS != "darwin" {
		return false
	}
	_, e := security("find-generic-password", "-s", s)
	return e == nil
}
func keyReadItem(service, account string) (object, error) {
	d, e := keyReadFullItem(service, account)
	if e != nil {
		return nil, e
	}
	if service == "gemini" {
		return obj(d["token"]), nil
	}
	return d, nil
}

// keyReadFullItem returns the whole item, including Antigravity's wrapper
// fields. Switching must put the same shape back.
func keyReadFullItem(service, account string) (object, error) {
	if winKeyring(service) {
		b, err := winCredRead(antigravityWinCredTarget())
		if err != nil {
			return nil, errors.New("keychain credentials unavailable")
		}
		return decodeDoc(goKeyringText(b))
	}
	args := []string{"find-generic-password", "-s", service}
	if account != "" {
		args = append(args, "-a", account)
	}
	args = append(args, "-w")
	b, e := security(args...)
	if e != nil {
		return nil, errors.New("keychain credentials unavailable")
	}
	if service == "gemini" {
		b = goKeyringText(b)
	}
	return decodeDoc(b)
}

// goKeyringText undoes go-keyring's optional "go-keyring-base64:" wrapper,
// which Antigravity's item carries on macOS and may carry anywhere.
func goKeyringText(b []byte) []byte {
	raw := strings.TrimSpace(string(b))
	if encoded, ok := strings.CutPrefix(raw, "go-keyring-base64:"); ok {
		decoded, _ := base64.StdEncoding.DecodeString(encoded)
		return decoded
	}
	return []byte(raw)
}

// keychainAccountFor is the account name each provider's item uses. A user
// name is enough to create Claude's item; Antigravity's go-keyring item uses
// "antigravity".
func keychainAccountFor(provider string) string {
	if provider == "antigravity" {
		return "antigravity"
	}
	if user := strings.TrimSpace(os.Getenv("USER")); user != "" {
		return user
	}
	if home, err := os.UserHomeDir(); err == nil {
		if base := filepath.Base(home); base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return "claude-code-user"
}

// keyWriteDoc updates or creates a provider's keychain item. Claude Code
// stores compact JSON; Antigravity's go-keyring item is base64 with a prefix.
func keyWriteDoc(provider, service string, d object) error {
	if winKeyring(service) {
		// go-keyring on Windows stores the item's text as is, no base64
		// prefix; Antigravity and Antigravity Tools write compact JSON.
		data, err := json.Marshal(d)
		if err != nil {
			return errors.New("keychain credentials encode failed")
		}
		_ = winCredDelete(antigravityWinCredTarget())
		if err := winCredWrite(antigravityWinCredTarget(), keychainAccountFor(provider), data); err != nil {
			return errors.New("keychain update failed")
		}
		return nil
	}
	value, err := keychainValue(provider, d)
	if err != nil {
		return err
	}
	account := keychainAccountFor(provider)
	if provider == "claude" {
		// Update the item Claude Code created rather than adding a second
		// one under a different account name.
		if existing := keychainAccountName(service); existing != "" {
			account = existing
		}
		_, err = security("add-generic-password", "-U", "-s", service, "-a", account, "-w", value)
	} else if provider == "antigravity" {
		// Recreate the item like the client's own writes do: an open access
		// list lets the desktop client and language service read the new
		// sign-in without a prompt, and an updated item would keep the old
		// access list.
		_, _ = security("delete-generic-password", "-s", service, "-a", account)
		_, err = security("add-generic-password", "-s", service, "-a", account, "-w", value, "-A")
	} else {
		_, err = security("add-generic-password", "-U", "-s", service, "-a", account, "-w", value)
	}
	if err != nil {
		return errors.New("keychain update failed")
	}
	return nil
}

func keychainValue(provider string, d object) (string, error) {
	data, err := json.Marshal(d)
	if err != nil {
		return "", errors.New("keychain credentials encode failed")
	}
	if provider == "antigravity" {
		return "go-keyring-base64:" + base64.StdEncoding.EncodeToString(data), nil
	}
	return string(data), nil
}

// WriteAntigravityKeychain writes Antigravity's system credential store
// directly. A switch cannot depend on which mirror discovery happened to
// surface as the live account: when the file or state database was surfaced,
// writing only that mirror left the client reading the previous keychain
// sign-in. Tests never touch the real system store; the switch path injects
// a fake writer instead.
func WriteAntigravityKeychain(d object) error {
	if testing.Testing() {
		return nil
	}
	if runtime.GOOS == "linux" {
		return writeLinuxAntigravitySecret(d)
	}
	return keyWriteDoc("antigravity", "gemini", d)
}

// writeLinuxAntigravitySecret mirrors Antigravity Tools' Linux Secret
// Service write: agy reads the login collection, while other tools read the
// default collection, so both are kept in sync and either one may fail.
func writeLinuxAntigravitySecret(d object) error {
	data, err := json.Marshal(d)
	if err != nil {
		return errors.New("keychain credentials encode failed")
	}
	loginErr := secretToolStore(data, "/org/freedesktop/secrets/collection/login")
	defaultErr := secretToolStore(data, "")
	if loginErr != nil && defaultErr != nil {
		return loginErr
	}
	return nil
}

func secretToolStore(data []byte, collection string) error {
	args := []string{"store"}
	if collection != "" {
		args = append(args, "--collection="+collection, "--label=Password for 'antigravity' on 'gemini'")
	} else {
		args = append(args, "--label=gemini")
	}
	args = append(args, "service", "gemini", "username", "antigravity")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "secret-tool", args...)
	cmd.Stdin = bytes.NewReader(data)
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return errors.New("keyring write timed out; the D-Bus session bus is unreachable")
		}
		return errors.New("secret-tool keyring write failed; install libsecret-tools or check the Secret Service")
	}
	return nil
}

func keychainAccountName(service string) string {
	b, err := security("find-generic-password", "-s", service)
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, `"acct"<blob>=`) {
			account, _ := strconv.Unquote(strings.TrimPrefix(l, `"acct"<blob>=`))
			return account
		}
	}
	return ""
}
func keyWrite(s string, d object) error {
	b, e := security("find-generic-password", "-s", s)
	if e != nil {
		return errors.New("keychain item unavailable")
	}
	account := ""
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, `"acct"<blob>=`) {
			account, _ = strconv.Unquote(strings.TrimPrefix(l, `"acct"<blob>=`))
		}
	}
	if account == "" {
		return errors.New("keychain account unavailable")
	}
	data, _ := json.Marshal(d)
	_, e = security("add-generic-password", "-U", "-s", s, "-a", account, "-w", string(data))
	if e != nil {
		return errors.New("keychain update failed")
	}
	return nil
}

func antigravityStatePaths() []string {
	state := func(base, dir string) string {
		return filepath.Join(base, dir, "User", "globalStorage", "state.vscdb")
	}
	variants := []string{"Antigravity", "Antigravity IDE", "antigravity-ide", "antigravity_ide"}
	paths := make([]string, 0, len(variants))
	base := ""
	switch runtime.GOOS {
	case "windows":
		base = os.Getenv("APPDATA")
	case "darwin":
		base = homePath("Library/Application Support")
	default:
		base = homePath(".config")
	}
	if base == "" {
		return nil
	}
	for _, variant := range variants {
		paths = append(paths, state(base, variant))
	}
	return paths
}

func claudeCredentialsPath() string {
	if dir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, ".credentials.json")
	}
	return homePath(".claude/.credentials.json")
}

func codexAuthPath(base string) string {
	return filepath.Join(base, "auth.json")
}

// Discover never performs network requests. Keychain is touched only with explicit consent.
func Discover(allowKeychain bool) []Account {
	out := []Account{}
	for _, p := range []string{"claude", "codex", "grok", "antigravity"} {
		rel := map[string]string{"claude": ".claude/.credentials.json", "codex": ".codex/auth.json", "grok": ".grok/auth.json", "antigravity": ".gemini/oauth_creds.json"}[p]
		path := homePath(rel)
		if p == "claude" {
			path = claudeCredentialsPath()
		}
		if p == "codex" {
			path = codexAuthPath(codexBaseDir())
		}
		if p == "antigravity" && runtime.GOOS == "windows" && os.Getenv("APPDATA") != "" {
			for _, state := range antigravityStatePaths() {
				if _, err := readAntigravityStateToken(state); err == nil {
					path = state
					break
				}
			}
		}
		label := map[string]string{"claude": "Claude", "codex": "Codex", "grok": "Grok", "antigravity": "Antigravity"}[p]
		d, _ := readDoc(path)
		secureCodex := false
		if p == "codex" && codexSecureStoreConfigured() {
			mode, _ := codexStoreConfig()
			if runtime.GOOS != "darwin" || allowKeychain {
				if secure, found, err := readCodexSecureAuth(codexBaseDir()); err == nil && found {
					d = secure
					secureCodex = true
				}
			}
			keychainBlocked := runtime.GOOS == "darwin" && !allowKeychain
			if !secureCodex && (mode == "keyring" || keychainBlocked) {
				// Without consent the secure entry's existence is unknown; using a
				// leftover file login can rotate tokens out from under it.
				d = object{}
			}
		}
		service := ""
		if p == "claude" {
			service = "Claude Code-credentials"
		}
		if p == "antigravity" {
			service = "gemini"
		}
		// The Credential Manager raises no prompt, unlike the macOS
		// keychain the consent exists for, and Antigravity's live sign-in
		// is there: read it without asking, as the state database is.
		keychain := service != "" && (allowKeychain || winKeyring(service)) && keyExists(service)
		if keychain {
			var kd object
			var ke error
			if p == "antigravity" {
				kd, ke = keyReadFullItem(service, "antigravity")
			} else {
				kd, ke = keyReadFullItem(service, keychainAccountFor(p))
			}
			if ke == nil {
				// The live Keychain value, not a possibly stale file or
				// state row, names the account the agent will use.
				d = kd
			}
		}
		email := str(d["email"])
		if p == "claude" {
			if e := str(at(d, "claudeAiOauth", "emailAddress")); e != "" {
				email = e
			}
			if email == "" {
				email = claudeProfileEmail()
			}
		}
		if p == "grok" {
			_, g := grokEntry(d)
			email = str(g["email"])
		}
		if p == "antigravity" {
			email = str(d["id_token_email"])
			if email == "" {
				parts := strings.Split(str(d["id_token"]), ".")
				if len(parts) > 1 {
					b, _ := base64.RawURLEncoding.DecodeString(parts[1])
					var c object
					_ = json.Unmarshal(b, &c)
					email = str(c["email"])
				}
			}
		}
		if email != "" {
			label = email
		}
		if filepath.Ext(path) == ".vscdb" && (email == "" || label == "Antigravity") {
			if email := readAntigravityStateEmail(path); email != "" {
				label = email
			}
		}
		if p == "antigravity" && (email == "" || label == "Antigravity") {
			// The desktop app's state database names the signed-in account
			// even when the credential itself has no id_token.
			for _, state := range antigravityStatePaths() {
				if found := readAntigravityStateEmail(state); found != "" {
					label = found
					break
				}
			}
		}
		if keychain {
			out = append(out, Account{p + "-keychain", p, label, "keychain:" + service})
		} else if exists(path) || secureCodex {
			out = append(out, Account{p + "-local", p, label, path})
		}
	}
	for _, spec := range []struct {
		provider, label string
		path            func(string) string
		read            func(string, string) (object, error)
	}{
		{"workbuddy", "WorkBuddy", workBuddyAuthPath, readWorkBuddyAccount},
		{"workbuddyai", "WorkBuddy AI", workBuddyAuthPath, readWorkBuddyAccount},
		{"codebuddy", "CodeBuddy", codeBuddyStatePath, readCodeBuddyAccount},
		{"codebuddycn", "CodeBuddy CN", codeBuddyStatePath, readCodeBuddyAccount},
		{"trae", "Trae", traeStoragePath, readTraeAccount},
		{"traecn", "Trae CN", traeStoragePath, readTraeAccount},
	} {
		if !allowKeychain && runtime.GOOS != "windows" && (spec.provider == "codebuddy" || spec.provider == "codebuddycn") {
			// Reading these Electron secrets first unlocks the macOS keychain or
			// Linux Secret Service. Honor the same consent gate as the other
			// OS credential stores; Windows DPAPI raises no user prompt.
			continue
		}
		path := spec.path(spec.provider)
		if path == "" || !exists(path) {
			continue
		}
		doc, err := spec.read(spec.provider, path)
		if err != nil || str(doc["access_token"]) == "" {
			continue
		}
		label := spec.label
		if email := str(doc["email"]); email != "" {
			label = email
		} else if nickname := str(doc["nickname"]); nickname != "" {
			label = nickname
		} else if uid := str(doc["uid"]); uid != "" {
			label = uid
		} else if uid := str(doc["user_id"]); uid != "" {
			label = uid
		}
		out = append(out, Account{spec.provider + "-local", spec.provider, label, path})
	}
	if token, org := devinCLI(); token != "" && org != "" {
		cred, _ := devinCLIPaths()
		out = append(out, Account{"devin-cli", "devin", "Devin CLI", devinCLISourcePrefix + cred})
	}
	for i, d := range loadStore().Devin {
		label := d.Label
		if label == "" {
			label = "Devin"
		}
		out = append(out, Account{"devin-" + strconv.Itoa(i), "devin", label, "stored:" + strconv.Itoa(i)})
	}
	return out
}

type storedDevin struct {
	Label  string `json:"label"`
	Cookie string `json:"cookie"`
	Org    string `json:"org_id"`
}
type store struct {
	Devin []storedDevin `json:"devin"`
}

var storeMu sync.Mutex

func loadStore() store {
	b, _ := os.ReadFile(configPath("quota-accounts.json"))
	var s store
	_ = json.Unmarshal(b, &s)
	return s
}
func RemoveDevinAccount(index int) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	s := loadStore()
	if index < 0 || index >= len(s.Devin) {
		return errors.New("account not found")
	}
	s.Devin = append(s.Devin[:index], s.Devin[index+1:]...)
	return atomicWrite(configPath("quota-accounts.json"), s)
}
func KeychainAllowed() bool {
	d, _ := readDoc(configPath("quota-prefs.json"))
	return d["keychain_allowed"] == true
}
func SetKeychainAllowed(b bool) error {
	return atomicWrite(configPath("quota-prefs.json"), object{"keychain_allowed": b})
}
func MacOSMayHaveKeychainAccounts() bool {
	return runtime.GOOS == "darwin" && (dirExists(homePath(".claude")) || dirExists(codexBaseDir()) || dirExists(homePath(".gemini/antigravity")) || dirExists(homePath(".gemini/config")))
}
func dirExists(p string) bool { s, e := os.Stat(p); return e == nil && s.IsDir() }
func credentialIdentity(a Account) string {
	if strings.HasPrefix(a.source, "stored:") {
		i, _ := strconv.Atoi(strings.TrimPrefix(a.source, "stored:"))
		s := loadStore()
		if i < len(s.Devin) {
			return s.Devin[i].Cookie + s.Devin[i].Org
		}
	}
	// The CLI's files name no account, so its login is the token and org.
	if strings.HasPrefix(a.source, devinCLISourcePrefix) {
		if doc, err := devinCLIDoc(); err == nil {
			return DevinAPIKey(doc) + "\x00" + DevinOrg(doc)
		}
		return ""
	}
	d, err := loadAccount(a)
	if err != nil {
		return ""
	}
	if id := credentialid.Of(a.Provider, d).Stable; id != "" {
		return id
	}
	// A provider's document without identity claims: bind the cache to the
	// tokens it was read with, so another login in the same file cannot
	// inherit the previous account's cache.
	switch a.Provider {
	case "claude":
		c := obj(d["claudeAiOauth"])
		return str(c["accessToken"]) + "\x00" + str(c["refreshToken"])
	case "codex":
		if token := str(at(d, "tokens", "refresh_token")); token != "" {
			return token
		}
		return str(d["refresh_token"])
	case "grok":
		_, entry := grokEntry(d)
		return str(entry["refresh_token"])
	case "antigravity":
		token := d
		if nested := obj(d["token"]); nested != nil {
			token = nested
		}
		return str(token["refresh_token"])
	}
	return ""
}
func loadAccount(a Account) (object, error) {
	d, _, e := loadAccountSource(a)
	return d, e
}
func sameFilePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func liveCodexAuthSource(a Account) bool {
	return sameFilePath(a.source, codexAuthPath(codexBaseDir()))
}

func loadAccountSource(a Account) (object, string, error) {
	if strings.HasPrefix(a.source, devinCLISourcePrefix) {
		doc, err := devinCLIDoc()
		return doc, a.source, err
	}
	if strings.HasPrefix(a.source, "keychain:") {
		service := strings.TrimPrefix(a.source, "keychain:")
		var d object
		var e error
		if a.Provider == "antigravity" {
			d, e = keyReadItem(service, "antigravity")
		} else {
			d, e = keyReadItem(service, keychainAccountFor(a.Provider))
			if e != nil {
				d, e = keyReadItem(service, "")
			}
		}
		if a.Provider == "claude" && (e != nil || strings.TrimSpace(str(at(d, "claudeAiOauth", "accessToken"))) == "") {
			p := claudeCredentialsPath()
			d, e = readDoc(p)
			return d, p, e
		}
		return d, a.source, e
	}
	if a.Provider == "antigravity" && filepath.Ext(a.source) == ".vscdb" {
		d, e := readAntigravityStateToken(a.source)
		return d, a.source, e
	}
	if isTencentProvider(a.Provider) || isTraeProvider(a.Provider) {
		switch a.Provider {
		case "workbuddy", "workbuddyai":
			if a.source == workBuddyAuthPath(a.Provider) {
				d, e := readWorkBuddyAccount(a.Provider, a.source)
				return d, a.source, e
			}
		case "codebuddy", "codebuddycn":
			if a.source == codeBuddyStatePath(a.Provider) {
				d, e := readCodeBuddyAccount(a.Provider, a.source)
				return d, a.source, e
			}
		case "trae", "traecn":
			if a.source == traeStoragePath(a.Provider) {
				d, e := readTraeAccount(a.Provider, a.source)
				return d, a.source, e
			}
		}
	}
	if a.Provider == "codex" && liveCodexAuthSource(a) && codexSecureStoreConfigured() {
		mode, _ := codexStoreConfig()
		var secure object
		var found bool
		var secureErr error
		if runtime.GOOS != "darwin" || KeychainAllowed() {
			secure, found, secureErr = readCodexSecureAuth(codexBaseDir())
			if found {
				return secure, a.source, nil
			}
		}
		keychainBlocked := runtime.GOOS == "darwin" && !KeychainAllowed()
		if mode == "keyring" || keychainBlocked {
			if secureErr != nil {
				return nil, a.source, secureErr
			}
			return object{}, a.source, nil
		}
		// auto falls through to auth.json when the secure entry is known to be
		// absent or unavailable, matching Codex's own store selection.
	}
	d, e := readDoc(a.source)
	return d, a.source, e
}

// CredentialDoc is the account's full credential document. It is meant for
// identity and for an in-process switch, never for logging. Unlike
// loadAccount, Antigravity's keychain value keeps its wrapper fields so a
// write puts the same shape back.
func (a Account) CredentialDoc() (object, error) {
	if strings.HasPrefix(a.source, devinCLISourcePrefix) {
		return devinCLIDoc()
	}
	if strings.HasPrefix(a.source, "keychain:") {
		service := strings.TrimPrefix(a.source, "keychain:")
		if a.Provider == "antigravity" {
			return keyReadFullItem(service, "antigravity")
		}
		d, err := keyReadFullItem(service, keychainAccountFor(a.Provider))
		if err != nil {
			return keyReadFullItem(service, "")
		}
		return d, nil
	}
	return loadAccount(a)
}

// CredentialKind names where the credential is stored.
func (a Account) CredentialKind() string {
	switch {
	case strings.HasPrefix(a.source, "keychain:"):
		return "keychain"
	case strings.HasPrefix(a.source, "stored:"):
		return "stored"
	case strings.HasPrefix(a.source, devinCLISourcePrefix):
		return "devin-cli"
	case filepath.Ext(a.source) == ".vscdb":
		return "vscdb"
	default:
		return "file"
	}
}

// Writable says this account's store can be replaced in place.
func (a Account) Writable() bool { return a.ReadOnlyReason() == "" }

// ReadOnlyReason says why this account's live store cannot be replaced, ""
// when it can. A provider may keep its sign-in somewhere this app does not
// write even though a file exists (Codex's keyring/auto store).
func (a Account) ReadOnlyReason() string {
	switch a.Provider {
	case "devin":
		if strings.HasPrefix(a.source, devinCLISourcePrefix) {
			return ""
		}
		return "this Devin account is quota-only; add a Devin CLI account to switch"
	case "workbuddy", "workbuddyai", "codebuddy", "codebuddycn", "trae", "traecn":
		return ""
	case "claude", "codex", "antigravity", "grok":
		if a.Provider == "antigravity" && a.CredentialKind() == "vscdb" {
			// Antigravity's state database is the store this app reads and
			// writes on Windows; a switch quits the client first so its
			// in-memory token cannot be written back.
			return ""
		}
		if a.CredentialKind() != "file" && a.CredentialKind() != "keychain" {
			return "this account store is read-only"
		}
		if a.Provider == "codex" {
			return codexStoreReason()
		}
		return ""
	}
	return "this agent's accounts can't be switched"
}

// ErrSignedOut reports a sign-in store that holds no login: the client is
// signed out, or was never signed in on this machine. A switch may write
// such a store's first login. Any other read failure may come from a store
// that still holds a sign-in, so it never counts as this.
var ErrSignedOut = errors.New("signed out")

// ClientStoreAccount names a WorkBuddy or Trae client's sign-in store even
// when nobody is signed in there, as DevinCLIStoreAccount does for the CLI.
// Signing out in the client deletes its login, and the saved accounts must
// still be able to log it back in. ok is false for another provider, or for
// a client that was never launched on this machine.
func ClientStoreAccount(provider string) (Account, bool) {
	var path, label string
	switch provider {
	case "workbuddy", "workbuddyai":
		label = "WorkBuddy"
		if provider == "workbuddyai" {
			label = "WorkBuddy AI"
		}
		// The client has been here if its configuration root exists, or the
		// shared directory a version before 5.13 kept the login in.
		if dirExists(workBuddyConfigDir(provider)) || dirExists(workBuddySharedAuthDir()) {
			path = workBuddyAuthPath(provider)
		}
	case "trae", "traecn":
		label = "Trae"
		if provider == "traecn" {
			label = "Trae CN"
		}
		if dirExists(TraeDataDir(provider)) {
			path = traeStoragePath(provider)
		}
	}
	if path == "" {
		return Account{}, false
	}
	return Account{Key: provider + "-store", Provider: provider, Label: label, source: path}, true
}

// LoginNote says why the live document is not a switchable account while
// its store is still writable (Codex API-key mode, a signed-out file). It
// is nil for a real account.
func (a Account) LoginNote() string {
	d, err := loadAccount(a)
	if err != nil {
		return ""
	}
	switch a.Provider {
	case "codex":
		switch codexLoginMode(d) {
		case "apikey":
			return "Codex is in API-key mode; there is no account to switch"
		case "none":
			return "Codex is not signed in"
		}
	case "claude":
		if str(at(d, "claudeAiOauth", "accessToken")) == "" && str(at(d, "claudeAiOauth", "refreshToken")) == "" {
			return "Claude Code is not signed in"
		}
	}
	return ""
}

func codexLoginMode(d object) string {
	if str(d["auth_mode"]) == "apikey" {
		return "apikey"
	}
	tokens := obj(d["tokens"])
	if tokens == nil {
		tokens = d
	}
	if str(tokens["access_token"]) != "" || str(tokens["refresh_token"]) != "" {
		return "oauth"
	}
	if str(d["OPENAI_API_KEY"]) != "" {
		return "apikey"
	}
	return "none"
}

// codexStoreReason reads where Codex keeps its sign-in. Windows and macOS
// keyring mode is writable through Codex's secure-store layout; auto can fall
// back to auth.json where no platform keyring backend exists.
func codexStoreReason() string {
	mode, _ := codexStoreConfig()
	if mode == "" || mode == "file" {
		return ""
	}
	if mode == "ephemeral" {
		return "Codex keeps this sign-in only in its own memory"
	}
	if (mode == "keyring" || mode == "auto") && runtime.GOOS == "darwin" && !KeychainAllowed() {
		return "Codex uses the macOS keychain; enable keychain access to switch it"
	}
	if mode == "auto" {
		return ""
	}
	if mode == "keyring" {
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			return ""
		}
		return "Codex keeps its sign-in in the system keychain or encrypted storage; switching auth.json isn't supported here"
	}
	return ""
}

// WriteCredential replaces the account's live credential document.
func (a Account) WriteCredential(d object) error {
	switch {
	case strings.HasPrefix(a.source, devinCLISourcePrefix):
		return writeDevinCLI(d)
	case strings.HasPrefix(a.source, "keychain:"):
		return keyWriteDoc(a.Provider, strings.TrimPrefix(a.source, "keychain:"), d)
	case strings.HasPrefix(a.source, "stored:"):
		return errors.New("this account store is read-only")
	case a.Provider == "workbuddy" || a.Provider == "workbuddyai":
		return writeWorkBuddyAccount(a.Provider, a.source, d)
	case a.Provider == "codebuddy" || a.Provider == "codebuddycn":
		return writeCodeBuddyAccount(a.Provider, a.source, d)
	case a.Provider == "trae" || a.Provider == "traecn":
		return writeTraeAccount(a.Provider, a.source, d)
	case filepath.Ext(a.source) == ".vscdb":
		return WriteAntigravityStateToken(a.source, d)
	default:
		if a.Provider == "codex" && liveCodexAuthSource(a) && codexSecureStoreConfigured() {
			base := codexBaseDir()
			mode, _ := codexStoreConfig()
			if runtime.GOOS == "darwin" && !KeychainAllowed() {
				return errors.New("Codex keychain access is not enabled")
			}
			secureErr := writeCodexSecureAuth(base, d)
			if secureErr == nil {
				// A readable auth.json fallback wins when the secure entry is absent;
				// leaving it behind can resurrect the previous login.
				_ = os.Remove(codexAuthPath(base))
				return nil
			}
			if mode != "auto" {
				return secureErr
			}
			_, found, readErr := readCodexSecureAuth(base)
			if readErr != nil {
				return readErr
			}
			if found {
				return secureErr
			}
			return atomicWrite(codexAuthPath(base), d)
		}
		return atomicWrite(a.source, d)
	}
}
