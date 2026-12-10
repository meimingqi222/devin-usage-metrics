package quota

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// WorkBuddy 5.6+ encrypts selected auth-file fields with an AES-256-GCM
// envelope produced by the official Electron binding. The key itself is read
// through the installed client in ELECTRON_RUN_AS_NODE mode, mirroring
// cockpit-tools; no key material is logged or persisted.
const workBuddyKeyScript = `
let storage;
try {
  if (typeof process._linkedBinding !== 'function') process.exit(3);
  storage = process._linkedBinding('electron_browser_workbuddy_storage');
} catch (_) { process.exit(3); }
try {
  const c = require('crypto');
  const p = JSON.parse(storage.loggerGet());
  if (p.version !== 1 || typeof p.atRestSecretKey !== 'string') process.exit(2);
  const b = Buffer.from(p.atRestSecretKey, 'base64');
  if (b.length !== 32 || b.toString('base64') !== p.atRestSecretKey || b.every(x => x === 0)) process.exit(2);
  const key = c.createHash('sha256').update(p.atRestSecretKey, 'utf8').digest();
  process.stdout.write(key.toString('base64'));
  key.fill(0); b.fill(0);
} catch (_) { process.exit(2); }
`

type wbOfficialKey struct {
	bytes [32]byte
	id    string
}

func newWBOfficialKey(key []byte) (wbOfficialKey, error) {
	if len(key) != 32 {
		return wbOfficialKey{}, errors.New("invalid WorkBuddy encryption key")
	}
	out := wbOfficialKey{}
	copy(out.bytes[:], key)
	sum := sha256.Sum256(out.bytes[:])
	out.id = fmt.Sprintf("%x", sum)[:16]
	return out, nil
}

func (k wbOfficialKey) aad() []byte {
	out := append([]byte(nil), []byte("WB-AAD\x00\x01")...)
	for _, value := range []string{"WBEV1", "sym-v1"} {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(value)))
		out = append(out, lenBuf[:]...)
		out = append(out, value...)
	}
	var one [4]byte
	binary.BigEndian.PutUint32(one[:], 1)
	out = append(out, one[:]...)
	var idLen [4]byte
	binary.BigEndian.PutUint32(idLen[:], uint32(len(k.id)))
	out = append(out, idLen[:]...)
	out = append(out, k.id...)
	out = append(out, 2, 0, 0)
	return out
}

type wbEnvelope struct {
	Suite      uint32 `json:"suite"`
	KeyID      string `json:"keyId"`
	Nonce      string `json:"nonce"`
	AuthTag    string `json:"authTag"`
	Ciphertext string `json:"ciphertext"`
}

func wbStrictBase64(encoded string) ([]byte, error) {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("invalid WorkBuddy encrypted field")
	}
	if base64.StdEncoding.EncodeToString(decoded) != encoded {
		return nil, errors.New("invalid WorkBuddy encrypted field")
	}
	return decoded, nil
}

func (k wbOfficialKey) open(wrapper any) (string, error) {
	obj := obj(wrapper)
	if len(obj) != 2 || num(obj["$wbEncrypted"]) != 1 || str(obj["envelope"]) == "" {
		return "", errors.New("unsupported WorkBuddy encrypted field")
	}
	envelopeBytes, err := wbStrictBase64(str(obj["envelope"]))
	if err != nil {
		return "", err
	}
	var envelope wbEnvelope
	if json.Unmarshal(envelopeBytes, &envelope) != nil || envelope.Suite != 1 {
		return "", errors.New("unsupported WorkBuddy encrypted field")
	}
	if envelope.KeyID != k.id {
		return "", errors.New("WorkBuddy encryption key changed; reopen the client and try again")
	}
	nonce, err := wbStrictBase64(envelope.Nonce)
	if err != nil {
		return "", err
	}
	tag, err := wbStrictBase64(envelope.AuthTag)
	if err != nil {
		return "", err
	}
	ciphertext, err := wbStrictBase64(envelope.Ciphertext)
	if err != nil {
		return "", err
	}
	if len(nonce) != 12 || len(tag) != 16 {
		return "", errors.New("invalid WorkBuddy encrypted field")
	}
	block, err := aes.NewCipher(k.bytes[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	sealed := append(ciphertext, tag...)
	plain, err := gcm.Open(nil, nonce, sealed, k.aad())
	if err != nil {
		return "", errors.New("invalid WorkBuddy encrypted field")
	}
	return string(plain), nil
}

func (k wbOfficialKey) seal(plain string) (object, error) {
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(k.bytes[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, nonce, []byte(plain), k.aad())
	split := len(sealed) - 16
	envelope := wbEnvelope{
		Suite: 1, KeyID: k.id,
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		AuthTag:    base64.StdEncoding.EncodeToString(sealed[split:]),
		Ciphertext: base64.StdEncoding.EncodeToString(sealed[:split]),
	}
	envelopeBytes, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	return object{"$wbEncrypted": 1, "envelope": base64.StdEncoding.EncodeToString(envelopeBytes)}, nil
}

func wbContainsEncrypted(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		if _, ok := x["$wbEncrypted"]; ok {
			return true
		}
		for _, value := range x {
			if wbContainsEncrypted(value) {
				return true
			}
		}
	case []any:
		for _, value := range x {
			if wbContainsEncrypted(value) {
				return true
			}
		}
	}
	return false
}

var wbKeyCaches = struct {
	sync.Mutex
	keys map[bool]wbOfficialKey
	at   map[bool]time.Time
}{keys: map[bool]wbOfficialKey{}, at: map[bool]time.Time{}}

func wbExecutable(international bool) (string, error) {
	if runtime.GOOS == "windows" {
		var candidates []string
		if international {
			names := []string{"WorkBuddy AI", "workbuddy-ai"}
			exe := "WorkBuddyAI.exe"
			if base := os.Getenv("LOCALAPPDATA"); base != "" {
				for _, name := range names {
					candidates = append(candidates, filepath.Join(base, "Programs", name, exe))
				}
			}
			for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
				if base := os.Getenv(env); base != "" {
					for _, name := range names {
						candidates = append(candidates, filepath.Join(base, name, exe))
					}
				}
			}
		} else {
			exe := "WorkBuddy.exe"
			if base := os.Getenv("LOCALAPPDATA"); base != "" {
				candidates = append(candidates, filepath.Join(base, "Programs", "WorkBuddy", exe))
			}
			for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
				if base := os.Getenv(env); base != "" {
					candidates = append(candidates, filepath.Join(base, "WorkBuddy", exe))
				}
			}
		}
		for _, candidate := range candidates {
			if exists(candidate) {
				if international {
					return candidate, nil
				}
				return workBuddyNodeExecutable(candidate), nil
			}
		}
	}
	if runtime.GOOS == "darwin" {
		name := "WorkBuddy.app"
		if international {
			name = "WorkBuddy AI.app"
		}
		for _, bundle := range []string{filepath.Join("/Applications", name), homePath("Applications/" + name)} {
			exe := filepath.Join(bundle, "Contents", "MacOS", "Electron")
			if exists(exe) {
				return exe, nil
			}
		}
	}
	return "", errors.New("WorkBuddy executable unavailable")
}

func workBuddyNodeExecutable(launcher string) string {
	parent := filepath.Dir(launcher)
	versions := filepath.Join(parent, "versions")
	entries, err := os.ReadDir(versions)
	if err != nil {
		return launcher
	}
	type candidate struct {
		parts []int
		path  string
	}
	var candidates []candidate
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pieces := strings.Split(entry.Name(), ".")
		parts := make([]int, 0, len(pieces))
		valid := len(pieces) > 0
		for _, piece := range pieces {
			var n int
			if _, err := fmt.Sscanf(piece, "%d", &n); err != nil {
				valid = false
				break
			}
			parts = append(parts, n)
		}
		exe := filepath.Join(versions, entry.Name(), "WorkBuddy-app.exe")
		if valid && exists(exe) {
			candidates = append(candidates, candidate{parts, exe})
		}
	}
	if len(candidates) == 0 {
		return launcher
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i].parts, candidates[j].parts
		for k := 0; k < len(a) && k < len(b); k++ {
			if a[k] != b[k] {
				return a[k] > b[k]
			}
		}
		return len(a) > len(b)
	})
	return candidates[0].path
}

func wbLoadOfficialKey(international bool) (wbOfficialKey, error) {
	wbKeyCaches.Lock()
	if key, ok := wbKeyCaches.keys[international]; ok && time.Since(wbKeyCaches.at[international]) < time.Minute {
		wbKeyCaches.Unlock()
		return key, nil
	}
	wbKeyCaches.Unlock()
	exe, err := wbExecutable(international)
	if err != nil {
		return wbOfficialKey{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-e", workBuddyKeyScript)
	cmd.Env = append(os.Environ(), "ELECTRON_RUN_AS_NODE=1")
	out, err := cmd.Output()
	if err != nil {
		return wbOfficialKey{}, errors.New("WorkBuddy encryption key unavailable; open the official client once and try again")
	}
	decoded, err := wbStrictBase64(strings.TrimSpace(string(out)))
	if err != nil {
		return wbOfficialKey{}, errors.New("invalid WorkBuddy encryption key")
	}
	key, err := newWBOfficialKey(decoded)
	if err == nil {
		wbKeyCaches.Lock()
		wbKeyCaches.keys[international] = key
		wbKeyCaches.at[international] = time.Now()
		wbKeyCaches.Unlock()
	}
	return key, err
}

func wbDecodeField(value object, name string, key wbOfficialKey) error {
	field, ok := value[name]
	if !ok {
		return nil
	}
	if obj(field) != nil && obj(field)["$wbEncrypted"] != nil {
		plain, err := key.open(field)
		if err != nil {
			return err
		}
		value[name] = plain
	}
	return nil
}

var wbRootTokenFields = []string{"accessToken", "access_token", "token", "refreshToken", "refresh_token"}

func wbDecodeWithKey(value object, key wbOfficialKey, international bool) error {
	if !international {
		for _, name := range wbRootTokenFields {
			if err := wbDecodeField(value, name, key); err != nil {
				return err
			}
		}
	}
	if auth := obj(value["auth"]); auth != nil {
		for _, name := range []string{"accessToken", "refreshToken"} {
			if err := wbDecodeField(auth, name, key); err != nil {
				return err
			}
		}
	}
	decodeAccount := func(account object) error {
		for _, name := range []string{"phoneNumber", "departmentFullName", "nickname"} {
			if err := wbDecodeField(account, name, key); err != nil {
				return err
			}
		}
		return nil
	}
	if account := obj(value["account"]); account != nil {
		if err := decodeAccount(account); err != nil {
			return err
		}
	}
	for _, name := range []string{"accounts", "allAccounts"} {
		for _, item := range arr(value[name]) {
			if account := obj(item); account != nil {
				if err := decodeAccount(account); err != nil {
					return err
				}
			}
		}
	}
	if wbContainsEncrypted(value) {
		return errors.New("unsupported WorkBuddy encrypted field layout")
	}
	return nil
}

func wbDecodeSession(value object, international bool) (object, error) {
	decoded := cloneObject(value)
	if !wbContainsEncrypted(decoded) {
		return decoded, nil
	}
	key, err := wbLoadOfficialKey(international)
	if err != nil {
		return nil, err
	}
	if err := wbDecodeWithKey(decoded, key, international); err != nil {
		return nil, err
	}
	return decoded, nil
}

func wbEncodeField(value object, name string, key wbOfficialKey) error {
	field, ok := value[name]
	if !ok || field == nil {
		return nil
	}
	plain, ok := field.(string)
	if !ok {
		return errors.New("invalid WorkBuddy field type")
	}
	sealed, err := key.seal(plain)
	if err != nil {
		return err
	}
	value[name] = sealed
	return nil
}

func wbEncodeWithKey(value object, key wbOfficialKey) (object, error) {
	if wbContainsEncrypted(value) {
		return nil, errors.New("WorkBuddy session must be decrypted before encoding")
	}
	encoded := cloneObject(value)
	if auth := obj(encoded["auth"]); auth != nil {
		for _, name := range []string{"accessToken", "refreshToken"} {
			if err := wbEncodeField(auth, name, key); err != nil {
				return nil, err
			}
		}
	}
	encodeAccount := func(account object) error {
		for _, name := range []string{"phoneNumber", "departmentFullName", "nickname"} {
			if err := wbEncodeField(account, name, key); err != nil {
				return err
			}
		}
		return nil
	}
	if account := obj(encoded["account"]); account != nil {
		if err := encodeAccount(account); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"accounts", "allAccounts"} {
		for _, item := range arr(encoded[name]) {
			if account := obj(item); account != nil {
				if err := encodeAccount(account); err != nil {
					return nil, err
				}
			}
		}
	}
	return encoded, nil
}

func wbEncodeSession(value object, template object, international bool) (object, error) {
	key, err := wbLoadOfficialKey(international)
	if err != nil {
		return nil, err
	}
	encoded, err := wbEncodeWithKey(value, key)
	if err != nil {
		return nil, err
	}
	if !international && template != nil {
		for _, name := range wbRootTokenFields {
			if field, ok := template[name]; ok && wbContainsEncrypted(field) {
				if err := wbEncodeField(encoded, name, key); err != nil {
					return nil, err
				}
			}
		}
	}
	return encoded, nil
}
