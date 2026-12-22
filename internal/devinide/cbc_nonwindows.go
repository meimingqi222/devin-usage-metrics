//go:build !windows

package devinide

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"errors"
)

// Electron safeStorage off Windows is AES-128-CBC over a PBKDF2-SHA1 key,
// IV of sixteen spaces, salt "saltysalt". macOS derives the password from
// the login keychain (1003 iterations); Linux v10 uses the hardcoded
// "peanuts" derivation (1 iteration).

var (
	cbcIV   = bytes.Repeat([]byte{' '}, 16)
	cbcSalt = []byte("saltysalt")
)

// linuxV10Key is Chromium's hardcoded v10 key for the "peanuts" password.
var linuxV10Key = [16]byte{
	0xfd, 0x62, 0x1f, 0xe5, 0xa2, 0xb4, 0x02, 0x53, 0x9d, 0xfa, 0x14, 0x7c, 0xa9, 0x27, 0x27, 0x78,
}

// pbkdf2SHA1Key is the narrow PBKDF2 the safeStorage scheme needs: SHA1,
// 16 output bytes.
func pbkdf2SHA1Key(password string, iterations int) [16]byte {
	dk, err := pbkdf2.Key(sha1.New, password, cbcSalt, iterations, 16)
	if err != nil {
		panic(err)
	}
	var key [16]byte
	copy(key[:], dk)
	return key
}

func cbcEncrypt(prefix string, key [16]byte, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	pad := 16 - len(plaintext)%16
	buf := append(append([]byte(nil), plaintext...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(buf))
	cipher.NewCBCEncrypter(block, cbcIV).CryptBlocks(out, buf)
	return append([]byte(prefix), out...), nil
}

func cbcDecrypt(key [16]byte, data []byte) ([]byte, error) {
	if len(data) < 3+16 || (len(data)-3)%16 != 0 {
		return nil, errors.New("safeStorage payload too short")
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	body := append([]byte(nil), data[3:]...)
	cipher.NewCBCDecrypter(block, cbcIV).CryptBlocks(body, body)
	pad := int(body[len(body)-1])
	if pad == 0 || pad > 16 || pad > len(body) {
		return nil, errors.New("bad safeStorage padding")
	}
	return body[:len(body)-pad], nil
}
