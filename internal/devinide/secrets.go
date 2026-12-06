package devinide

import (
	"encoding/json"
	"errors"
	"fmt"
)

// errUnsupportedPlatform reports a target whose safeStorage scheme this build
// does not implement yet (Linux Secret Service v11).
var errUnsupportedPlatform = errors.New("this platform's safeStorage encryption is not supported yet")

var errNoHome = errors.New("cannot locate the user directory")

// decodeBuffer unwraps the {"type":"Buffer","data":[...]} JSON the IDE uses
// for secret rows. Both encodings a []byte can come from are accepted: the
// byte array the client writes, and the base64 string an older build of this
// package wrote, so a row it left behind can still be read.
func decodeBuffer(raw string) ([]byte, error) {
	var v struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, err
	}
	if v.Type != "Buffer" || len(v.Data) == 0 {
		return nil, errors.New("secret value is not a Buffer")
	}
	var data []byte
	if err := json.Unmarshal(v.Data, &data); err != nil || len(data) == 0 {
		return nil, errors.New("secret value is not a Buffer")
	}
	return data, nil
}

// encodeBuffer wraps ciphertext the way the IDE stores it: Node's
// Buffer.prototype.toJSON shape, an array of byte numbers. The client reads
// the row back with Buffer.from(value.data) and hands the bytes to
// safeStorage, so a base64 string there (what json.Marshal does to a []byte)
// decrypts to nothing: the login is dropped and the IDE asks to sign in.
func encodeBuffer(data []byte) (string, error) {
	numbers := make([]int, len(data))
	for i, b := range data {
		numbers[i] = int(b)
	}
	raw, err := json.Marshal(map[string]any{"type": "Buffer", "data": numbers})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// secretPrefix reports the safeStorage version prefix, or "" when absent.
func secretPrefix(data []byte) string {
	if len(data) < 3 {
		return ""
	}
	switch string(data[:3]) {
	case "v10":
		return "v10"
	case "v11":
		return "v11"
	}
	return ""
}

// encryptSecret encrypts plaintext with the platform safeStorage key derived
// from the user-data root that owns the database.
func encryptSecret(plaintext []byte, userDataRoot string) ([]byte, error) {
	return platformEncryptSecret(plaintext, userDataRoot)
}

// decryptSecret reverses encryptSecret; used to capture the live login.
func decryptSecret(data []byte, userDataRoot string) ([]byte, error) {
	return platformDecryptSecret(data, userDataRoot)
}

func formatErr(op string, err error) error {
	return fmt.Errorf("devin ide %s: %w", op, err)
}

// testSafeStorageKey replaces the platform key lookup in tests.
var testSafeStorageKey []byte
