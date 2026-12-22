//go:build linux

package devinide

import (
	"errors"
	"os/exec"
	"strings"
)

// Linux v10 uses Chromium's hardcoded key. v11 (Secret Service) derives its
// key from a password the client stored in the Secret Service, looked up
// under the app name; when no v11 secret exists, v10 is what older clients
// read. A prefix the existing rows already carry wins over both defaults,
// as in cockpit-tools.

func linuxKey() ([16]byte, error) {
	if testSafeStorageKey != nil {
		var key [16]byte
		copy(key[:], testSafeStorageKey)
		return key, nil
	}
	return linuxV10Key, nil
}

// linuxV11Key reads the Secret Service password for one of the app names
// and derives the key the way Chromium does: PBKDF2-SHA1, 1 iteration.
func linuxV11Key() ([16]byte, bool) {
	if testSafeStorageKey != nil {
		var key [16]byte
		copy(key[:], testSafeStorageKey)
		return key, true
	}
	for _, app := range []string{"devin", "Devin", "windsurf", "Windsurf"} {
		out, err := exec.Command("secret-tool", "lookup", "application", app).Output()
		if err != nil || strings.TrimSpace(string(out)) == "" {
			continue
		}
		return pbkdf2SHA1Key(strings.TrimSpace(string(out)), 1), true
	}
	return [16]byte{}, false
}

func platformEncryptSecret(plaintext []byte, userDataRoot, prefix string) ([]byte, error) {
	if prefix == "v11" {
		key, ok := linuxV11Key()
		if !ok {
			return nil, errUnsupportedPlatform
		}
		return cbcEncrypt("v11", key, plaintext)
	}
	if prefix == "" {
		if key, ok := linuxV11Key(); ok {
			// No existing row: a client already holding a v11 key reads
			// v11, so write it; otherwise fall back to the hardcoded key.
			return cbcEncrypt("v11", key, plaintext)
		}
	}
	key, err := linuxKey()
	if err != nil {
		return nil, err
	}
	return cbcEncrypt("v10", key, plaintext)
}

func platformDecryptSecret(data []byte, userDataRoot string) ([]byte, error) {
	switch secretPrefix(data) {
	case "v10":
		key, err := linuxKey()
		if err != nil {
			return nil, err
		}
		return cbcDecrypt(key, data)
	case "v11":
		key, ok := linuxV11Key()
		if !ok {
			return nil, errUnsupportedPlatform
		}
		return cbcDecrypt(key, data)
	}
	return nil, errors.New("unsupported safeStorage prefix")
}
