package platpro

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
)

// Platform access keys are stored the way Provider Platforms stored them, so
// keys it saved keep working: AES-CFB under the SHA-256 of APP_KEY, with the
// IV in front, base64 encoded. Copied from its EncryptAccessKey and
// DecryptAccessKey.

func encryptAccessKey(appKey, apiKey string) (string, error) {
	hashedKey := sha256.Sum256([]byte(appKey))
	block, err := aes.NewCipher(hashedKey[:])
	if err != nil {
		return "", err
	}
	ciphertext := make([]byte, aes.BlockSize+len(apiKey))
	iv := ciphertext[:aes.BlockSize]
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	//nolint:staticcheck // CFB mode preserved for compatibility with existing encrypted keys
	stream := cipher.NewCFBEncrypter(block, iv)
	stream.XORKeyStream(ciphertext[aes.BlockSize:], []byte(apiKey))
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

func decryptAccessKey(appKey, axxKey string) (string, error) {
	hashedKey := sha256.Sum256([]byte(appKey))
	block, err := aes.NewCipher(hashedKey[:])
	if err != nil {
		return "", err
	}
	ciphertext, err := base64.StdEncoding.DecodeString(axxKey)
	if err != nil {
		return "", err
	}
	// Provider Platforms returned an empty key and no error here; an error
	// keeps the stored value, as any other undecryptable key does.
	if len(ciphertext) < aes.BlockSize {
		return "", errors.New("access key too short to be encrypted")
	}
	iv := ciphertext[:aes.BlockSize]
	ciphertext = ciphertext[aes.BlockSize:]
	//nolint:staticcheck // CFB mode preserved for compatibility with existing encrypted keys
	stream := cipher.NewCFBDecrypter(block, iv)
	stream.XORKeyStream(ciphertext, ciphertext)
	return string(ciphertext), nil
}
