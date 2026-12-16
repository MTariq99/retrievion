package errs

import "errors"

var (
	ErrInvalidKey           = errors.New("invalid encryption key")
	ErrUnknownKeyVersion    = errors.New("unknown encryption key version")
	ErrInvalidCiphertext    = errors.New("invalid ciphertext")
	ErrAuthenticationFailed = errors.New("ciphertext authentication failed")
)
