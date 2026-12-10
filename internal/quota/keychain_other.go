//go:build !darwin

package quota

import "errors"

func writeMacKeychainSecret(service, account, text string) error {
	return errors.New("macOS keychain is unavailable")
}
