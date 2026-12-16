package credentials

import (
	"fmt"

	"github.com/mtariq99/retrievion/models"
)

func NewFromConfig(cfg *models.Config) (Encryptor, error) {
	if cfg == nil {
		return nil, fmt.Errorf("credentials encryption config is nil")
	}

	activeVersion := cfg.CredentialsEncryption.ActiveKeyVersion
	keysJSON := cfg.CredentialsEncryption.KeysJSON

	if activeVersion == "" && keysJSON == "" {
		return nil, nil
	}

	if activeVersion == "" || keysJSON == "" {
		return nil, fmt.Errorf("both DB_CREDENTIALS_ACTIVE_KEY_VERSION and DB_CREDENTIALS_ENCRYPTION_KEYS are required")
	}

	return NewAESGCMEncryptor(activeVersion, keysJSON)
}
