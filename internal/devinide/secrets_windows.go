//go:build windows

package devinide

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// Windows safeStorage (Electron/Chromium "os_crypt"): Local State holds a
// base64 DPAPI blob that unwraps to a 32-byte AES key; secrets are
// "v10" || 12-byte nonce || AES-256-GCM ciphertext.

var (
	crypt32            = syscall.NewLazyDLL("crypt32.dll")
	procCryptUnprotect = crypt32.NewProc("CryptUnprotectData")
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procLocalFree      = kernel32.NewProc("LocalFree")
)

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func dpapiUnprotect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty DPAPI blob")
	}
	in := dataBlob{cbData: uint32(len(data)), pbData: &data[0]}
	var out dataBlob
	r, _, err := procCryptUnprotect.Call(
		uintptr(unsafe.Pointer(&in)), 0, 0, 0, 0, 0,
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return nil, err
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	buf := make([]byte, out.cbData)
	copy(buf, unsafe.Slice(out.pbData, out.cbData))
	return buf, nil
}

func windowsEncryptionKey(userDataRoot string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(userDataRoot, "Local State"))
	if err != nil {
		return nil, err
	}
	var state struct {
		OSCrypt struct {
			EncryptedKey string `json:"encrypted_key"`
		} `json:"os_crypt"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	if state.OSCrypt.EncryptedKey == "" {
		return nil, errors.New("Local State has no os_crypt.encrypted_key")
	}
	blob, err := base64.StdEncoding.DecodeString(state.OSCrypt.EncryptedKey)
	if err != nil {
		return nil, err
	}
	if len(blob) < 6 || string(blob[:5]) != "DPAPI" {
		return nil, errors.New("encrypted_key is not a DPAPI blob")
	}
	key, err := dpapiUnprotect(blob[5:])
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("decrypted safeStorage key is not 32 bytes")
	}
	return key, nil
}

func platformEncryptSecret(plaintext []byte, userDataRoot, _ string) ([]byte, error) {
	key := testSafeStorageKey
	if key == nil {
		var err error
		key, err = windowsEncryptionKey(userDataRoot)
		if err != nil {
			return nil, err
		}
	}
	return encryptGCMV10(key, plaintext)
}

func encryptGCMV10(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, 3+len(nonce)+len(plaintext)+gcm.Overhead())
	out = append(out, 'v', '1', '0')
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plaintext, nil)
	return out, nil
}

func platformDecryptSecret(data []byte, userDataRoot string) ([]byte, error) {
	if secretPrefix(data) != "v10" {
		return nil, errors.New("unsupported safeStorage prefix")
	}
	key := testSafeStorageKey
	if key == nil {
		var err error
		key, err = windowsEncryptionKey(userDataRoot)
		if err != nil {
			return nil, err
		}
	}
	return decryptGCMV10(key, data)
}

func decryptGCMV10(key, data []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	body := data[3:]
	if len(body) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("safeStorage payload too short")
	}
	return gcm.Open(nil, body[:gcm.NonceSize()], body[gcm.NonceSize():], nil)
}
