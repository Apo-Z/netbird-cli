package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

const (
	EnvURL        = "NETBIRD_CLI_URL"
	EnvToken      = "NETBIRD_CLI_TOKEN"
	EnvConfigFile = "NETBIRD_CLI_CONFIG_FILE"
	EnvEdition    = "NETBIRD_CLI_EDITION"
)

var ConfigFile string = fmt.Sprintf("%s/%s", os.Getenv("HOME"), ".config/netbird-cli/config.yaml")

// ErrNoConfig is returned by InitConfig when there is neither a config file nor an URL in the
// environment.
var ErrNoConfig = errors.New("config file not found")

type Auth struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

type Config struct {
	Auth Auth `json:"auth"`
	// Edition is "cloud", "selfhosted" or "" / "auto" (detected from the URL).
	Edition string `json:"edition" yaml:"edition"`
}

func InitConfig() (*Config, error) {
	config := &Config{}

	configFile := os.Getenv(EnvConfigFile)
	if configFile != "" {
		data, err := os.ReadFile(configFile)
		if err != nil {
			return nil, fmt.Errorf("cannot read config file %q (set via %s): %w", configFile, EnvConfigFile, err)
		}
		err = yaml.Unmarshal(data, &config)
		if err != nil {
			return nil, fmt.Errorf("invalid YAML in config file %q: %w", configFile, err)
		}
	} else {
		data, err := os.ReadFile(ConfigFile)
		if errors.Is(err, fs.ErrNotExist) {
			// The environment alone is enough.
			if os.Getenv(EnvURL) == "" {
				return nil, fmt.Errorf("%w at %s\n\nLog in with:\n  netbird-cli login --url https://your-netbird-instance.example.com\n\nOr create it with an API token:\n  mkdir -p ~/.config/netbird-cli\n  echo 'auth:\n  url: \"https://your-netbird-instance.example.com\"\n  token: \"your-api-token\"' > %s\n\nOr set environment variables:\n  export %s=<url>\n  export %s=<token>", ErrNoConfig, ConfigFile, ConfigFile, EnvURL, EnvToken)
			}
		} else if err != nil {
			return nil, fmt.Errorf("cannot read config file: %w", err)
		}
		err = yaml.Unmarshal(data, config)
		if err != nil {
			return nil, fmt.Errorf("invalid YAML in config file %q: %w", ConfigFile, err)
		}
	}

	url := os.Getenv(EnvURL)
	if url != "" {
		config.Auth.URL = url
	}

	token := os.Getenv(EnvToken)
	if token != "" {
		config.Auth.Token = token
	}

	if edition := os.Getenv(EnvEdition); edition != "" {
		config.Edition = edition
	}

	return config, nil
}

// CreateWithURL creates the default config file with only the API URL. It leaves an existing
// file alone and returns false.
func CreateWithURL(apiURL string) (bool, error) {
	data, err := yaml.Marshal(map[string]any{"auth": map[string]string{"url": apiURL}})
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(ConfigFile), 0o700); err != nil {
		return false, err
	}
	f, err := os.OpenFile(ConfigFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err == nil, err
}
