package quota

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
)

var (
	traePrefixAES        = []byte{116, 99, 5, 16, 0, 0}
	traePrefixAESPrivate = []byte{18, 57, 32, 32, 2, 3}
	traeAESPrivateA      = [64]byte{
		191, 192, 216, 250, 122, 246, 220, 97, 31, 254, 98, 27, 8, 72, 71, 176, 135, 99, 96, 18, 127,
		101, 203, 104, 211, 102, 191, 125, 37, 72, 150, 156, 51, 229, 121, 35, 17, 153, 141, 177, 110,
		131, 150, 128, 172, 255, 254, 6, 18, 140, 55, 62, 236, 249, 135, 64, 135, 12, 117, 4, 89, 149,
		168, 209,
	}
	traeAESPrivateB = [64]byte{
		246, 204, 26, 232, 232, 70, 129, 109, 223, 146, 169, 242, 23, 241, 105, 145, 50, 196, 165, 42,
		254, 120, 3, 54, 244, 207, 209, 85, 53, 6, 138, 106, 175, 148, 31, 204, 186, 186, 165, 182, 87,
		142, 49, 10, 39, 110, 26, 154, 86, 56, 173, 125, 18, 64, 198, 225, 99, 99, 83, 82, 191, 134,
		76, 170,
	}
	traeAESA = [64]byte{
		82, 9, 106, 213, 48, 54, 165, 56, 191, 64, 163, 158, 129, 243, 215, 251, 124, 227, 57, 130,
		155, 47, 255, 135, 52, 142, 67, 68, 196, 222, 233, 203, 84, 123, 148, 50, 166, 194, 35, 61,
		238, 76, 149, 11, 66, 250, 195, 78, 8, 46, 161, 102, 40, 217, 36, 178, 118, 91, 162, 73, 109,
		139, 209, 37,
	}
	traeAESB = [64]byte{
		31, 221, 168, 51, 136, 7, 199, 49, 177, 18, 16, 89, 39, 128, 236, 95, 96, 81, 127, 169, 25,
		181, 74, 13, 45, 229, 122, 159, 147, 201, 156, 239, 160, 224, 59, 77, 174, 42, 245, 176, 200,
		235, 187, 60, 131, 83, 153, 97, 23, 43, 4, 126, 186, 119, 214, 38, 225, 105, 20, 99, 85, 33,
		12, 125,
	}
)

func traeCryptoSalt(private bool) [64]byte {
	left, right := traeAESA, traeAESB
	if private {
		left, right = traeAESPrivateA, traeAESPrivateB
	}
	var salt [64]byte
	for i := range salt {
		salt[i] = left[i] ^ right[i]
	}
	return salt
}

func traeDeriveKeyIV(keyMaterial []byte, private bool) ([]byte, []byte, error) {
	if len(keyMaterial) != 32 {
		return nil, nil, errors.New("invalid Trae key material")
	}
	keyHash := sha512.Sum512(keyMaterial)
	salt := traeCryptoSalt(private)
	merge := make([]byte, 0, 128)
	merge = append(merge, keyHash[:]...)
	merge = append(merge, salt[:]...)
	merged := sha512.Sum512(merge)
	return merged[:16], merged[16:32], nil
}

func traeEncryptValue(plain []byte) ([]byte, error) {
	randomKey := make([]byte, 32)
	if _, err := rand.Read(randomKey); err != nil {
		return nil, err
	}
	key, iv, err := traeDeriveKeyIV(randomKey, false)
	if err != nil {
		return nil, err
	}
	digest := sha512.Sum512(plain)
	payload := append([]byte(nil), digest[:]...)
	payload = append(payload, plain...)
	pad := aes.BlockSize - len(payload)%aes.BlockSize
	for i := 0; i < pad; i++ {
		payload = append(payload, byte(pad))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	encrypted := make([]byte, len(payload))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, payload)
	out := append([]byte(nil), traePrefixAES...)
	out = append(out, randomKey...)
	return append(out, encrypted...), nil
}

func traeDecryptValue(raw []byte) ([]byte, error) {
	if len(raw) <= 6+32 {
		return nil, errors.New("invalid Trae encrypted value")
	}
	private := false
	switch {
	case string(raw[:6]) == string(traePrefixAES):
	case string(raw[:6]) == string(traePrefixAESPrivate):
		private = true
	default:
		return nil, errors.New("unsupported Trae encrypted value")
	}
	keyMaterial := raw[6:38]
	ciphertext := raw[38:]
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("invalid Trae encrypted value")
	}
	key, iv, err := traeDeriveKeyIV(keyMaterial, private)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)
	if len(plain) == 0 {
		return nil, errors.New("invalid Trae encrypted value")
	}
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errors.New("invalid Trae encrypted value")
	}
	for _, b := range plain[len(plain)-pad:] {
		if int(b) != pad {
			return nil, errors.New("invalid Trae encrypted value")
		}
	}
	plain = plain[:len(plain)-pad]
	if len(plain) < 64 {
		return nil, errors.New("invalid Trae encrypted value")
	}
	digest := sha512.Sum512(plain[64:])
	if string(digest[:]) != string(plain[:64]) {
		return nil, errors.New("invalid Trae encrypted value digest")
	}
	return append([]byte(nil), plain[64:]...), nil
}

func traeDecodePossiblyEncryptedJSON(value any) any {
	s, ok := value.(string)
	if !ok || s == "" {
		return value
	}
	var direct any
	if err := json.Unmarshal([]byte(s), &direct); err == nil {
		return direct
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return value
	}
	plain, err := traeDecryptValue(raw)
	if err != nil {
		return value
	}
	var decoded any
	if err := json.Unmarshal(plain, &decoded); err != nil {
		return value
	}
	return decoded
}
