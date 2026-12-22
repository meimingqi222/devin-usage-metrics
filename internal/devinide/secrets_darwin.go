//go:build darwin

package devinide

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
)

// macOS keeps the safeStorage password in the login keychain as "<brand>
// Safe Storage". Reading it may trigger the system's keychain prompt; a
// denial surfaces as a clear error rather than a wrong write.

func safeStoragePassword(userDataRoot string) (string, error) {
	brand := "Devin"
	if strings.Contains(strings.ToLower(filepath.Base(userDataRoot)), "windsurf") {
		brand = "Windsurf"
	}
	type candidate struct{ service, account string }
	var order []candidate
	if brand == "Windsurf" {
		order = []candidate{
			{"Windsurf Safe Storage", "Windsurf Key"},
			{"Windsurf Safe Storage", "Windsurf"},
			{"Windsurf Safe Storage", "windsurf"},
			{"Windsurf Safe Storage", "Windsurf Safe Storage"},
			{"Windsurf Safe Storage", ""},
			{"Devin Safe Storage", "Devin"},
			{"Devin Safe Storage", "Devin Key"},
			{"Devin Safe Storage", "devin"},
			{"Devin Safe Storage", ""},
		}
	} else {
		order = []candidate{
			{"Devin Safe Storage", "Devin"},
			{"Devin Safe Storage", "Devin Key"},
			{"Devin Safe Storage", "devin"},
			{"Devin Safe Storage", ""},
			{"Windsurf Safe Storage", "Windsurf Key"},
			{"Windsurf Safe Storage", "Windsurf"},
			{"Windsurf Safe Storage", "windsurf"},
			{"Windsurf Safe Storage", "Windsurf Safe Storage"},
			{"Windsurf Safe Storage", ""},
		}
	}
	for _, c := range order {
		args := []string{"find-generic-password", "-s", c.service, "-w"}
		if c.account != "" {
			args = []string{"find-generic-password", "-s", c.service, "-a", c.account, "-w"}
		}
		out, err := exec.Command("security", args...).Output()
		if err == nil {
			if password := strings.TrimSpace(string(out)); password != "" {
				return password, nil
			}
		}
	}
	return "", errors.New("the Devin safe-storage keychain item is unavailable; approve the keychain prompt or sign in inside the IDE first")
}

func cbcKey(userDataRoot string) ([16]byte, error) {
	if testSafeStorageKey != nil {
		var key [16]byte
		copy(key[:], testSafeStorageKey)
		return key, nil
	}
	password, err := safeStoragePassword(userDataRoot)
	if err != nil {
		return [16]byte{}, err
	}
	return pbkdf2SHA1Key(password, 1003), nil
}

func platformEncryptSecret(plaintext []byte, userDataRoot, _ string) ([]byte, error) {
	key, err := cbcKey(userDataRoot)
	if err != nil {
		return nil, err
	}
	return cbcEncrypt("v10", key, plaintext)
}

func platformDecryptSecret(data []byte, userDataRoot string) ([]byte, error) {
	if secretPrefix(data) != "v10" {
		return nil, errors.New("unsupported safeStorage prefix")
	}
	key, err := cbcKey(userDataRoot)
	if err != nil {
		return nil, err
	}
	return cbcDecrypt(key, data)
}
