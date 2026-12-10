package quota

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/sqlite"
)

// Electron secret storage is a stringified JSON Buffer in state.vscdb. The
// payload format is Chromium's safe-storage v10/v11 scheme; this implements
// the subset CodeBuddy/WorkBuddy use, without cgo or WebView.
var linuxElectronV10Key = []byte{0xfd, 0x62, 0x1f, 0xe5, 0xa2, 0xb4, 0x02, 0x53, 0x9d, 0xfa, 0x14, 0x7c, 0xa9, 0x27, 0x27, 0x78}

type electronAppMode string

const (
	electronCodeBuddy   electronAppMode = "codebuddy"
	electronCodeBuddyCN electronAppMode = "codebuddycn"
)

func electronSecretDBKey(extensionID, key string) string {
	return fmt.Sprintf(`secret://{"extensionId":"%s","key":"%s"}`, extensionID, key)
}

func electronDataRoot(dbPath string) string {
	// state.vscdb normally lives at <root>/User/globalStorage/state.vscdb.
	return filepath.Dir(filepath.Dir(filepath.Dir(dbPath)))
}

func electronLocalStatePath(dbPath string) string {
	return filepath.Join(electronDataRoot(dbPath), "Local State")
}

func readElectronSecret(dbPath, extensionID, key string, mode electronAppMode) (string, error) {
	raw, err := readStateValue(dbPath, electronSecretDBKey(extensionID, key))
	if err != nil {
		return "", err
	}
	var wrapper object
	if json.Unmarshal([]byte(raw), &wrapper) != nil || str(wrapper["type"]) != "Buffer" {
		// Older/development installs sometimes store the plaintext session directly.
		return raw, nil
	}
	values := arr(wrapper["data"])
	data := make([]byte, 0, len(values))
	for _, value := range values {
		n := num(value)
		if n < 0 || n > 255 {
			return "", errors.New("invalid encrypted secret buffer")
		}
		data = append(data, byte(n))
	}
	plain, err := decryptElectronPayload(data, dbPath, mode)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func writeElectronSecret(dbPath, extensionID, key, plaintext string, mode electronAppMode) error {
	prefix := ""
	if existing, err := readStateValue(dbPath, electronSecretDBKey(extensionID, key)); err == nil {
		var wrapper object
		if json.Unmarshal([]byte(existing), &wrapper) == nil && str(wrapper["type"]) == "Buffer" {
			if values := arr(wrapper["data"]); len(values) >= 3 {
				prefix = string([]byte{byte(num(values[0])), byte(num(values[1])), byte(num(values[2]))})
			}
		}
	}
	encrypted, err := encryptElectronPayload([]byte(plaintext), prefix, dbPath, mode)
	if err != nil {
		return err
	}
	data := make([]any, len(encrypted))
	for i, b := range encrypted {
		data[i] = int(b)
	}
	encoded, err := json.Marshal(object{"type": "Buffer", "data": data})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{})
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = db.Execute(ctx, "PRAGMA busy_timeout=2000"); err != nil {
		return err
	}
	_, err = db.Execute(ctx, "INSERT OR REPLACE INTO ItemTable(key,value) VALUES(?,?)", electronSecretDBKey(extensionID, key), string(encoded))
	return err
}

func decryptElectronPayload(encrypted []byte, dbPath string, mode electronAppMode) ([]byte, error) {
	if len(encrypted) < 4 {
		return nil, errors.New("invalid encrypted secret payload")
	}
	switch runtime.GOOS {
	case "windows":
		key, err := windowsElectronKey(dbPath)
		if err != nil {
			return nil, err
		}
		if string(encrypted[:3]) != "v10" || len(encrypted) < 15+16 {
			return nil, errors.New("unsupported Windows secret payload")
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		return gcm.Open(nil, encrypted[3:15], encrypted[15:], nil)
	case "darwin":
		prefix := string(encrypted[:3])
		if prefix != "v10" && prefix != "v11" {
			return nil, errors.New("unsupported macOS secret payload")
		}
		password, err := macosSafeStoragePassword(mode)
		if err != nil {
			return nil, err
		}
		plain, err := decryptElectronCBC(encrypted, pbkdf2SHA1([]byte(password), 1003, 16))
		if err == nil {
			return plain, nil
		}
		if prefix == "v11" {
			return decryptElectronCBC(encrypted, pbkdf2SHA1([]byte(password), 1, 16))
		}
		return nil, err
	case "linux":
		prefix := string(encrypted[:3])
		if prefix == "v10" {
			if plain, err := decryptElectronCBC(encrypted, linuxElectronV10Key); err == nil {
				return plain, nil
			}
			return decryptElectronCBC(encrypted, pbkdf2SHA1([]byte(""), 1, 16))
		}
		if prefix != "v11" {
			return nil, errors.New("unsupported Linux secret payload")
		}
		if password := linuxSafeStoragePassword(mode); password != "" {
			if plain, err := decryptElectronCBC(encrypted, pbkdf2SHA1([]byte(password), 1, 16)); err == nil {
				return plain, nil
			}
		}
		return decryptElectronCBC(encrypted, pbkdf2SHA1([]byte(""), 1, 16))
	}
	return nil, errors.New("unsupported platform")
}

func encryptElectronPayload(plain []byte, preferredPrefix, dbPath string, mode electronAppMode) ([]byte, error) {
	switch runtime.GOOS {
	case "windows":
		key, err := windowsElectronKey(dbPath)
		if err != nil {
			return nil, err
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		nonce := make([]byte, 12)
		if _, err = rand.Read(nonce); err != nil {
			return nil, err
		}
		out := append([]byte("v10"), nonce...)
		return append(out, gcm.Seal(nil, nonce, plain, nil)...), nil
	case "darwin":
		password, err := macosSafeStoragePassword(mode)
		if err != nil {
			return nil, err
		}
		return encryptElectronCBC("v10", pbkdf2SHA1([]byte(password), 1003, 16), plain)
	case "linux":
		prefix := preferredPrefix
		if prefix == "" {
			if linuxSafeStoragePassword(mode) != "" {
				prefix = "v11"
			} else {
				prefix = "v10"
			}
		}
		if prefix == "v11" {
			password := linuxSafeStoragePassword(mode)
			if password == "" {
				return nil, errors.New("Linux secret storage key unavailable")
			}
			return encryptElectronCBC("v11", pbkdf2SHA1([]byte(password), 1, 16), plain)
		}
		return encryptElectronCBC("v10", linuxElectronV10Key, plain)
	}
	return nil, errors.New("unsupported platform")
}

func windowsElectronKey(dbPath string) ([]byte, error) {
	if runtime.GOOS != "windows" {
		return nil, errors.New("Windows safe storage unavailable")
	}
	b, err := os.ReadFile(electronLocalStatePath(dbPath))
	if err != nil {
		return nil, err
	}
	var local object
	if json.Unmarshal(b, &local) != nil {
		return nil, errors.New("invalid Electron Local State")
	}
	encoded := str(at(local, "os_crypt", "encrypted_key"))
	wrapped, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(wrapped) <= len("DPAPI") || string(wrapped[:len("DPAPI")]) != "DPAPI" {
		return nil, errors.New("invalid Windows safe storage key")
	}
	key, err := dpapiUnprotect(wrapped[len("DPAPI"):])
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid Windows safe storage key length")
	}
	return key, nil
}

func pbkdf2SHA1(password []byte, iterations, size int) []byte {
	out := make([]byte, 0, size)
	for block := uint32(1); len(out) < size; block++ {
		mac := hmac.New(sha1.New, password)
		mac.Write([]byte("saltysalt"))
		mac.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iterations; i++ {
			mac = hmac.New(sha1.New, password)
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:size]
}

func electronCBCInputs(encrypted []byte) ([]byte, error) {
	if len(encrypted) < 3+16 || (len(encrypted)-3)%aes.BlockSize != 0 {
		return nil, errors.New("invalid CBC secret payload")
	}
	return encrypted[3:], nil
}

func decryptElectronCBC(encrypted, key []byte) ([]byte, error) {
	payload, err := electronCBCInputs(encrypted)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	iv := []byte("                ")
	out := make([]byte, len(payload))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, payload)
	if len(out) == 0 {
		return nil, errors.New("empty CBC plaintext")
	}
	pad := int(out[len(out)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(out) {
		return nil, errors.New("invalid CBC padding")
	}
	for _, b := range out[len(out)-pad:] {
		if int(b) != pad {
			return nil, errors.New("invalid CBC padding")
		}
	}
	return out[:len(out)-pad], nil
}

func encryptElectronCBC(prefix string, key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	buf := append([]byte(nil), plain...)
	for i := 0; i < pad; i++ {
		buf = append(buf, byte(pad))
	}
	out := make([]byte, len(buf))
	cipher.NewCBCEncrypter(block, []byte("                ")).CryptBlocks(out, buf)
	return append([]byte(prefix), out...), nil
}

func macosSafeStoragePassword(mode electronAppMode) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", errors.New("macOS safe storage unavailable")
	}
	service := "CodeBuddy Safe Storage"
	accounts := []string{"CodeBuddy", "codebuddy", "CodeBuddy Key", "CodeBuddy Safe Storage"}
	if mode == electronCodeBuddyCN {
		service = "CodeBuddy CN Safe Storage"
		accounts = []string{"CodeBuddy CN", "codebuddy cn", "CodeBuddy CN Key", "CodeBuddy CN Safe Storage"}
	}
	for _, account := range append(accounts, "") {
		args := []string{"find-generic-password", "-w", "-s", service}
		if account != "" {
			args = append(args, "-a", account)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		b, err := exec.CommandContext(ctx, "security", args...).Output()
		cancel()
		if err == nil && strings.TrimSpace(string(b)) != "" {
			return strings.TrimSpace(string(b)), nil
		}
	}
	return "", errors.New("safe storage password unavailable")
}

func linuxSafeStoragePassword(mode electronAppMode) string {
	if runtime.GOOS != "linux" {
		return ""
	}
	apps := []string{"CodeBuddy", "codebuddy"}
	if mode == electronCodeBuddyCN {
		apps = []string{"CodeBuddy CN", "codebuddy cn", "codebuddy-cn", "codebuddycn"}
	}
	for _, app := range apps {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		b, err := exec.CommandContext(ctx, "secret-tool", "lookup", "application", app).Output()
		cancel()
		if err == nil && strings.TrimSpace(string(b)) != "" {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}
