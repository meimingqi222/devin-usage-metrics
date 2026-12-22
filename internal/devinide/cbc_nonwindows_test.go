//go:build !windows

package devinide

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestPBKDF2SHA1KeyMatchesChromiumVectors(t *testing.T) {
	if got := pbkdf2SHA1Key("peanuts", 1); got != linuxV10Key {
		t.Fatalf("pbkdf2SHA1Key(peanuts, 1) = %x, want %x", got, linuxV10Key)
	}

	wantMacOS, err := hex.DecodeString("4297e0283a170e06d6639497f4ff58c4")
	if err != nil {
		t.Fatal(err)
	}
	gotMacOS := pbkdf2SHA1Key("test-password-123", 1003)
	if !bytes.Equal(gotMacOS[:], wantMacOS) {
		t.Fatalf("pbkdf2SHA1Key(test-password-123, 1003) = %x, want %x", gotMacOS, wantMacOS)
	}

	plaintext := []byte("https://server.self-serve.windsurf.com")
	ciphertext, err := cbcEncrypt("v10", gotMacOS, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	decrypted, err := cbcDecrypt(gotMacOS, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("cbcDecrypt roundtrip = %q, want %q", decrypted, plaintext)
	}
}
