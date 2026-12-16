package credentials

import (
	"encoding/base64"
	"errors"
	"testing"

	"github.com/mtariq99/retrievion/internal/errs"
)

func testEncryptor(t *testing.T) *AESGCMEncryptor {
	t.Helper()

	key := make([]byte, 32)

	for i := range key {
		key[i] = byte(i + 1)
	}

	keysJSON := `{"v1":"` +
		base64.StdEncoding.EncodeToString(key) +
		`"}`

	encryptor, err := NewAESGCMEncryptor("v1", keysJSON)
	if err != nil {
		t.Fatalf("create encryptor: %v", err)
	}

	return encryptor
}

func TestEncryptDecrypt(t *testing.T) {
	encryptor := testEncryptor(t)

	plaintext := []byte(`{"username":"readonly","password":"secret"}`)

	ciphertext, version, err := encryptor.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	if version != "v1" {
		t.Fatalf("expected v1, got %q", version)
	}

	decrypted, err := encryptor.Decrypt(ciphertext, version)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}

	if string(decrypted) != string(plaintext) {
		t.Fatalf("plaintext mismatch")
	}
}

func TestEncryptUsesDifferentNonces(t *testing.T) {
	encryptor := testEncryptor(t)

	plaintext := []byte("same credentials")

	first, _, err := encryptor.Encrypt(plaintext)
	if err != nil {
		t.Fatal(err)
	}

	second, _, err := encryptor.Encrypt(plaintext)
	if err != nil {
		t.Fatal(err)
	}

	if string(first) == string(second) {
		t.Fatal("expected different ciphertexts")
	}
}

func TestDecryptRejectsTamperedCiphertext(t *testing.T) {
	encryptor := testEncryptor(t)

	ciphertext, version, err := encryptor.Encrypt([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}

	ciphertext[len(ciphertext)-1] ^= 0xff

	_, err = encryptor.Decrypt(ciphertext, version)

	if !errors.Is(err, errs.ErrAuthenticationFailed) {
		t.Fatalf("expected authentication failure, got %v", err)
	}
}

func TestDecryptRejectsUnknownKeyVersion(t *testing.T) {
	encryptor := testEncryptor(t)

	_, err := encryptor.Decrypt([]byte("some ciphertext"), "v99")

	if !errors.Is(err, errs.ErrUnknownKeyVersion) {
		t.Fatalf("expected unknown key version, got %v", err)
	}
}

func TestDecryptRejectsShortCiphertext(t *testing.T) {
	encryptor := testEncryptor(t)

	_, err := encryptor.Decrypt([]byte("short"), "v1")

	if !errors.Is(err, errs.ErrInvalidCiphertext) {
		t.Fatalf("expected invalid ciphertext, got %v", err)
	}
}
