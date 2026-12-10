package quota

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"

	"filippo.io/age"
)

const codexAuthSecret = "global/CODEX_AUTH"

// Codex's secure Windows store mirrors the official/keyring layout that
// cockpit-tools reverse engineered: the Credential Manager target is
// "<user>.<service>", and the user suffix is a SHA-256 digest of the
// canonical CODEX_HOME. Rust's canonicalize spells Windows paths with the
// verbatim \\?\ prefix, so keep that spelling in the digest input.
func codexSecureDigest(base string) string {
	canonical, err := filepath.EvalSymlinks(base)
	if err != nil || canonical == "" {
		canonical = base
	} else if runtime.GOOS == "windows" && !strings.HasPrefix(canonical, `\\?\`) {
		canonical = `\\?\` + canonical
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])[:16]
}

func codexSecureTarget(base, service, prefix string) string {
	user := prefix + "|" + codexSecureDigest(base)
	return user + "." + service
}

func codexKeyringString(blob []byte) (string, error) {
	if len(blob)%2 != 0 {
		return "", errors.New("invalid credential manager text")
	}
	words := make([]uint16, len(blob)/2)
	for i := range words {
		words[i] = binary.LittleEndian.Uint16(blob[i*2:])
	}
	return string(utf16.Decode(words)), nil
}

func codexKeyringBlob(s string) []byte {
	words := utf16.Encode([]rune(s))
	out := make([]byte, len(words)*2)
	for i, word := range words {
		binary.LittleEndian.PutUint16(out[i*2:], word)
	}
	return out
}

func codexSecureSecret(target string) (string, bool, error) {
	blob, err := winCredRead(target)
	if errors.Is(err, errWinCredNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	text, err := codexKeyringString(blob)
	if err != nil {
		return "", false, err
	}
	return text, strings.TrimSpace(text) != "", nil
}

func writeCodexSecureSecret(target, user, text string) error {
	// keyring's Windows backend replaces the target in place; deleting first
	// would open a gap in which the sign-in was missing.
	return winCredWrite(target, user, codexKeyringBlob(text))
}

func codexMacAccount(base, prefix string) string {
	return prefix + "|" + codexSecureDigest(base)
}

func codexMacSecret(account string) (string, bool, error) {
	cmd := exec.Command("security", "find-generic-password", "-s", "Codex Auth", "-a", account, "-w")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		lower := strings.ToLower(stderr.String())
		if strings.Contains(lower, "could not be found") || strings.Contains(lower, "errsecitemnotfound") {
			return "", false, nil
		}
		return "", false, errors.New("Codex keychain is unavailable")
	}
	text := strings.TrimSpace(string(out))
	return text, text != "", nil
}

// macKeychainWriteScript updates a generic-password item through the Security
// framework. security(1) can only receive a long secret as an argument
// (visible in the process table): its password prompt is limited to 128 bytes.
// The stock osascript host reads the credential from stdin instead. It does
// not create items: a new item would trust osascript rather than Codex or
// security(1), so auto mode falls back to auth.json instead of migrating a
// file login into a Keychain item its readers cannot use.
const macKeychainWriteScript = `ObjC.import("Foundation");
ObjC.import("Security");
function run(argv) {
	const account = argv[0];
	const service = argv[1];
	const secret = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
	if (secret.length === 0) throw new Error("empty keychain secret");
	const query = $.NSMutableDictionary.alloc.init;
	query.setObjectForKey($("genp"), $("class"));
	query.setObjectForKey($(account), $("acct"));
	query.setObjectForKey($(service), $("svce"));
	const update = $.NSMutableDictionary.alloc.init;
	update.setObjectForKey(secret, $("v_Data"));
	const updateStatus = $.SecItemUpdate(query, update);
	if (updateStatus !== 0) throw new Error("keychain status=" + updateStatus);
}`

func macKeychainWriteCommand(ctx context.Context, service, account, text string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", macKeychainWriteScript, account, service)
	cmd.Stdin = strings.NewReader(text)
	return cmd
}

func writeMacKeychainSecret(service, account, text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := macKeychainWriteCommand(ctx, service, account, text).CombinedOutput(); err != nil {
		return errors.New("keychain update failed")
	}
	return nil
}

func writeCodexMacSecret(account, text string) error {
	if err := writeMacKeychainSecret("Codex Auth", account, text); err != nil {
		return errors.New("Codex keychain update failed")
	}
	return nil
}

func codexBaseDir() string {
	if base := os.Getenv("CODEX_HOME"); base != "" {
		return base
	}
	return homePath(".codex")
}

func codexSecureDirect(base string) bool {
	b, err := os.ReadFile(filepath.Join(base, "config.toml"))
	if err != nil {
		return false
	}
	inFeatures := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if strings.HasPrefix(line, "[") {
			inFeatures = line == "[features]"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if inFeatures && strings.TrimSpace(key) == "secret_auth_storage" {
			return strings.Trim(strings.TrimSpace(value), `"`) == "false"
		}
	}
	return false
}

func codexSecureFile(base string) string {
	return filepath.Join(base, "secrets", "codex_auth.age")
}

func decodeCodexSecureFile(ciphertext []byte, passphrase string) (object, error) {
	identity, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return nil, err
	}
	reader, err := age.Decrypt(bytes.NewReader(ciphertext), identity)
	if err != nil {
		return nil, errors.New("Codex encrypted auth could not be decrypted")
	}
	plain, err := io.ReadAll(io.LimitReader(reader, 8*1024*1024+1))
	if err != nil || len(plain) > 8*1024*1024 {
		return nil, errors.New("Codex encrypted auth is invalid")
	}
	var doc object
	if json.Unmarshal(plain, &doc) != nil || doc["version"] != float64(1) {
		return nil, errors.New("Codex encrypted auth has an unsupported version")
	}
	if obj(doc["secrets"]) == nil {
		return nil, errors.New("Codex encrypted auth is invalid")
	}
	return doc, nil
}

func encodeCodexSecureFile(doc object, passphrase string) ([]byte, error) {
	recipient, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	writer, err := age.Encrypt(&out, recipient)
	if err != nil {
		return nil, err
	}
	if _, err := writer.Write(plain); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// readCodexSecureAuth returns the OAuth document in Codex's platform secure
// store. found is false when the store has no sign-in yet.
func readCodexSecureAuth(base string) (doc object, found bool, err error) {
	if runtime.GOOS == "darwin" {
		payload, ok, err := codexMacSecret(codexMacAccount(base, "cli"))
		if err != nil || !ok {
			return nil, false, err
		}
		var auth object
		if json.Unmarshal([]byte(payload), &auth) != nil {
			return nil, false, errors.New("Codex secure auth is invalid")
		}
		return auth, true, nil
	}
	if runtime.GOOS != "windows" {
		// cockpit-tools likewise treats secure reads as absent on platforms
		// without a keyring backend, letting auto mode use auth.json.
		return nil, false, nil
	}
	if codexSecureDirect(base) {
		target := codexSecureTarget(base, "Codex Auth", "cli")
		payload, ok, err := codexSecureSecret(target)
		if err != nil || !ok {
			return nil, false, err
		}
		var auth object
		if json.Unmarshal([]byte(payload), &auth) != nil {
			return nil, false, errors.New("Codex secure auth is invalid")
		}
		return auth, true, nil
	}
	path := codexSecureFile(base)
	if _, err := os.Stat(path); err != nil {
		return nil, false, nil
	}
	target := codexSecureTarget(base, "codex", "secrets")
	passphrase, ok, err := codexSecureSecret(target)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, errors.New("Codex encrypted auth key is missing")
	}
	ciphertext, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	secureDoc, err := decodeCodexSecureFile(ciphertext, passphrase)
	if err != nil {
		return nil, false, err
	}
	payload := str(obj(secureDoc["secrets"])[codexAuthSecret])
	if payload == "" {
		return nil, false, nil
	}
	var auth object
	if json.Unmarshal([]byte(payload), &auth) != nil {
		return nil, false, errors.New("Codex secure auth is invalid")
	}
	return auth, true, nil
}

func writeCodexSecureAuth(base string, auth object) error {
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		return errors.New("Codex secure auth is only supported on Windows and macOS")
	}
	serialized, err := json.Marshal(auth)
	if err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		return writeCodexMacSecret(codexMacAccount(base, "cli"), string(serialized))
	}
	if codexSecureDirect(base) {
		user := "cli|" + codexSecureDigest(base)
		return writeCodexSecureSecret(codexSecureTarget(base, "Codex Auth", "cli"), user, string(serialized))
	}
	path := codexSecureFile(base)
	user := "secrets|" + codexSecureDigest(base)
	target := codexSecureTarget(base, "codex", "secrets")
	passphrase, ok, err := codexSecureSecret(target)
	if err != nil {
		return err
	}
	if !ok {
		if _, statErr := os.Stat(path); statErr == nil {
			return errors.New("Codex encrypted auth key is missing")
		}
		random := make([]byte, 32)
		if _, err := rand.Read(random); err != nil {
			return err
		}
		passphrase = base64.StdEncoding.EncodeToString(random)
		if err := writeCodexSecureSecret(target, user, passphrase); err != nil {
			return err
		}
	}
	secureDoc := object{"version": float64(1), "secrets": object{}}
	if ciphertext, readErr := os.ReadFile(path); readErr == nil {
		if decoded, decodeErr := decodeCodexSecureFile(ciphertext, passphrase); decodeErr == nil {
			secureDoc = decoded
		} else {
			return decodeErr
		}
	}
	secrets := obj(secureDoc["secrets"])
	if secrets == nil {
		secrets = object{}
	}
	secrets[codexAuthSecret] = string(serialized)
	secureDoc["secrets"] = secrets
	ciphertext, err := encodeCodexSecureFile(secureDoc, passphrase)
	if err != nil {
		return err
	}
	return atomicWriteBytes(path, ciphertext, ".codex-auth-*")
}

func codexStoreConfig() (mode string, secretStorage bool) {
	b, err := os.ReadFile(filepath.Join(codexBaseDir(), "config.toml"))
	if err != nil {
		return "", false
	}
	inFeatures := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if strings.HasPrefix(line, "[") {
			inFeatures = line == "[features]"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.Trim(strings.TrimSpace(value), `"`)
		switch {
		case key == "cli_auth_credentials_store":
			mode = value
		case inFeatures && key == "secret_auth_storage":
			secretStorage = value == "true"
		}
	}
	return mode, secretStorage
}

func codexSecureStoreConfigured() bool {
	mode, _ := codexStoreConfig()
	return mode == "keyring" || mode == "auto"
}
