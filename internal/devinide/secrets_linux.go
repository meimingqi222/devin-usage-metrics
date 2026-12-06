//go:build linux

package devinide

import "errors"

// Linux v10 uses Chromium's hardcoded key. v11 (Secret Service) is not
// implemented: writing v10 secrets is what older clients read, and a v11
// store gets a clear error rather than a wrong write.

func linuxKey() ([16]byte, error) {
	if testSafeStorageKey != nil {
		var key [16]byte
		copy(key[:], testSafeStorageKey)
		return key, nil
	}
	return linuxV10Key, nil
}

func platformEncryptSecret(plaintext []byte, userDataRoot string) ([]byte, error) {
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
		return nil, errUnsupportedPlatform
	}
	return nil, errors.New("unsupported safeStorage prefix")
}
