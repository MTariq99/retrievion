package credentials

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"

	"github.com/mtariq99/retrievion/internal/errs"
)

type Encryptor interface {
	Encrypt(plaintext []byte) (ciphertext []byte, keyVersion string, err error)
	Decrypt(ciphertext []byte, keyVersion string) ([]byte, error)
}

type AESGCMEncryptor struct {
	activeKeyVersion string
	keys             map[string][]byte
}

func NewAESGCMEncryptor(activeKeyVersion, keyJson string) (*AESGCMEncryptor, error) {
	if activeKeyVersion == "" {
		return nil, fmt.Errorf("%w: active key version is required", errs.ErrInvalidKey)
	}
	var encodedKeys map[string]string
	if err := json.Unmarshal([]byte(keyJson), &encodedKeys); err != nil {
		return nil, fmt.Errorf("parse encryption keys: %w", err)
	}
	if len(encodedKeys) == 0 {
		return nil, fmt.Errorf("%w: no encryption keys configured", errs.ErrInvalidKey)
	}
	keys := make(map[string][]byte, len(encodedKeys))

	for version, encodedKey := range encodedKeys {
		if version == "" {
			return nil, fmt.Errorf("%w: empty key version", errs.ErrInvalidKey)
		}
		key, err := base64.StdEncoding.DecodeString(encodedKey)
		if err != nil {
			return nil, fmt.Errorf("%w: decode key version %q: %v", errs.ErrInvalidKey, version, err)
		}
		if len(key) != 32 {
			return nil, fmt.Errorf("%w: key version %q must contain exactly 32 bytes", errs.ErrInvalidKey, version)
		}
		keys[version] = key
	}
	if _, exists := keys[activeKeyVersion]; !exists {
		return nil, fmt.Errorf("%w: active key version %q is not configured", errs.ErrInvalidKey, activeKeyVersion)
	}
	return &AESGCMEncryptor{
		activeKeyVersion: activeKeyVersion,
		keys:             keys,
	}, nil
}

func (e *AESGCMEncryptor) Encrypt(plainText []byte) ([]byte, string, error) {
	key := e.keys[e.activeKeyVersion]
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, "", fmt.Errorf("create AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, "", fmt.Errorf("create GCM cipher: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())

	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, "", fmt.Errorf("generate encryption nonce: %w", err)
	}
	cipherText := gcm.Seal(nonce, nonce, plainText, nil)

	return cipherText, e.activeKeyVersion, nil
}

func (e *AESGCMEncryptor) Decrypt(cipherText []byte, keyVersion string) ([]byte, error) {
	key, exists := e.keys[keyVersion]
	if !exists {
		if !exists {
			return nil, fmt.Errorf("%w: %q", errs.ErrUnknownKeyVersion, keyVersion)
		}
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create GCM cipher: %w", err)
	}
	nonceSize := gcm.NonceSize()
	if len(cipherText) < nonceSize+gcm.Overhead() {
		return nil, errs.ErrInvalidCiphertext
	}
	nonce := cipherText[:nonceSize]
	encryptedData := cipherText[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, encryptedData, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errs.ErrAuthenticationFailed, err)
	}

	return plaintext, nil
}
