//go:build !windows && !darwin && !linux

package devinide

// Non-Windows safeStorage schemes differ per platform: macOS derives a
// CBC key from the login keychain's "Devin Safe Storage" entry (PBKDF2,
// 1003 iterations), Linux uses either a fixed v10 key or the Secret
// Service v11 key. They are not implemented yet; callers get a clear
// error instead of a silent wrong write.

func platformEncryptSecret(plaintext []byte, userDataRoot, _ string) ([]byte, error) {
	return nil, errUnsupportedPlatform
}

func platformDecryptSecret(data []byte, userDataRoot string) ([]byte, error) {
	return nil, errUnsupportedPlatform
}
