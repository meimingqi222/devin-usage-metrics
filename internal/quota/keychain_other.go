//go:build !darwin

package quota

import (
	"errors"
	"io"
)

const MacKeychainWriteHelperCommand = "__aum-macos-keychain-write"

func RunMacKeychainWriteHelper(args []string, input io.Reader) error {
	return errors.New("macOS keychain is unavailable")
}

func writeMacKeychainSecret(service, account, text string) error {
	return errors.New("macOS keychain is unavailable")
}
