package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type Credentials struct {
	LarkAppID     string    `json:"larkAppId"`
	LarkAppSecret string    `json:"-"`
	TenantBrand   string    `json:"tenantBrand"`
	CreatedAt     time.Time `json:"createdAt"`
}

// Only the credentials file includes the secret in JSON.
type storedCredentials struct {
	Credentials
	LarkAppSecret string `json:"larkAppSecret"`
}

func CredentialsPath() (string, error) {
	return bridgePath("JTAO_BRIDGE_CREDENTIALS", "credentials.json")
}

func LoadCredentials() (Credentials, error) {
	path, err := CredentialsPath()
	if err != nil {
		return Credentials{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Credentials{}, fmt.Errorf("read credentials %q: %w", path, err)
	}
	var stored storedCredentials
	if err := json.Unmarshal(data, &stored); err != nil {
		// Timestamp parse errors can include values from the credentials file.
		return Credentials{}, fmt.Errorf("decode credentials %q: invalid JSON fields or createdAt timestamp", path)
	}
	stored.Credentials.LarkAppSecret = stored.LarkAppSecret
	if err := stored.Credentials.validate(); err != nil {
		return Credentials{}, fmt.Errorf("validate credentials %q: %w", path, err)
	}
	return stored.Credentials, nil
}

func SaveCredentials(credentials Credentials) error {
	if err := credentials.validate(); err != nil {
		return err
	}
	path, err := CredentialsPath()
	if err != nil {
		return err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve credentials path: %w", err)
	}
	if configPath, err := ConfigPath(); err == nil {
		if err := checkCredentialsPath(path, configPath, "config"); err != nil {
			return err
		}
	}
	if databasePath, err := DBPath(); err == nil {
		if err := checkCredentialsPath(path, databasePath, "database"); err != nil {
			return err
		}
	}
	if credentials.CreatedAt.IsZero() {
		credentials.CreatedAt = time.Now().UTC()
	}
	return saveJSON(path, "credentials", storedCredentials{Credentials: credentials, LarkAppSecret: credentials.LarkAppSecret}, true)
}

func checkCredentialsPath(path, protectedPath, kind string) error {
	protectedPath, err := filepath.Abs(protectedPath)
	if err != nil {
		return fmt.Errorf("resolve %s path: %w", kind, err)
	}
	if path == protectedPath {
		return fmt.Errorf("credentials path must differ from %s path", kind)
	}
	credentialsInfo, credentialsErr := os.Stat(path)
	protectedInfo, protectedErr := os.Stat(protectedPath)
	if credentialsErr == nil && protectedErr == nil && os.SameFile(credentialsInfo, protectedInfo) {
		return fmt.Errorf("credentials path must differ from %s path", kind)
	}
	return nil
}

// SaveBotRegistration restores the previous config if the credentials cannot be replaced.
func SaveBotRegistration(ownerOpenID string, credentials Credentials) (Config, error) {
	path, err := ConfigPath()
	if err != nil {
		return Config{}, err
	}
	previous, readErr := os.ReadFile(path)
	cfg := Default()
	switch {
	case readErr == nil:
		cfg, err = decodeConfig(path, previous)
		if err != nil {
			return Config{}, err
		}
	case !errors.Is(readErr, os.ErrNotExist):
		return Config{}, fmt.Errorf("read existing config %q: %w", path, readErr)
	}
	cfg.ChannelMode = ChannelModeSDKWS
	cfg.OwnerOpenID = ownerOpenID
	cfg.BotEnabled = true
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	if err := saveJSON(path, "config", cfg, true); err != nil {
		return Config{}, err
	}
	if err := SaveCredentials(credentials); err != nil {
		var restoreErr error
		if errors.Is(readErr, os.ErrNotExist) {
			restoreErr = os.Remove(path)
		} else {
			restoreErr = saveFile(path, "config", previous, true)
		}
		if restoreErr != nil {
			return Config{}, errors.Join(err, fmt.Errorf("restore previous config: %w", restoreErr))
		}
		return Config{}, err
	}
	return cfg, nil
}

// ResolveLarkCredentials uses a complete environment pair in preference to the stored pair.
func ResolveLarkCredentials() (Credentials, error) {
	appID, appSecret := os.Getenv("LARK_APP_ID"), os.Getenv("LARK_APP_SECRET")
	if appID != "" && appSecret != "" {
		return Credentials{LarkAppID: appID, LarkAppSecret: appSecret}, nil
	}
	credentials, err := LoadCredentials()
	if errors.Is(err, os.ErrNotExist) {
		return Credentials{}, fmt.Errorf("set LARK_APP_ID and LARK_APP_SECRET or save Feishu credentials: %w", err)
	}
	return credentials, err
}

func (credentials Credentials) validate() error {
	if credentials.LarkAppID == "" || credentials.LarkAppSecret == "" {
		return errors.New("Feishu app ID and secret are required")
	}
	return nil
}
