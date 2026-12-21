package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/samber/oops"
)

const SystemConfigPath = "/etc/sesh/config.toml"

var (
	ErrNilConfig   = errors.New("config is nil")
	ErrPathInvalid = errors.New("path must be absolute or start with ~/")
)

type XDGPaths struct {
	ConfigHome string
	DataHome   string
	StateHome  string
	CacheHome  string
}

func GetXDGPaths() XDGPaths {
	home := homeDir()

	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" {
		configHome = filepath.Join(home, ".config")
	}

	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		dataHome = filepath.Join(home, ".local", "share")
	}

	cacheHome := os.Getenv("XDG_CACHE_HOME")
	if cacheHome == "" {
		cacheHome = filepath.Join(home, ".cache")
	}

	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" {
		stateHome = filepath.Join(home, ".local", "state")
	}

	return XDGPaths{
		ConfigHome: configHome,
		DataHome:   dataHome,
		StateHome:  stateHome,
		CacheHome:  cacheHome,
	}
}

func DefaultConfigPath() string {
	return filepath.Join(GetXDGPaths().ConfigHome, "sesh", "config.toml")
}

func GetDataDir(cfg *Config) (string, error) {
	if cfg == nil {
		return "", oops.In("config").
			Code("config_invalid").
			With("operation", "get_data_dir").
			Wrap(ErrNilConfig)
	}

	if cfg.Paths.DataDir != "" {
		return ResolvePath(cfg.Paths.DataDir)
	}

	return filepath.Join(GetXDGPaths().DataHome, "sesh"), nil
}

func GetLogFile(cfg *Config) (string, error) {
	if cfg == nil {
		return "", oops.In("config").
			Code("config_invalid").
			With("operation", "get_log_file").
			Wrap(ErrNilConfig)
	}

	if cfg.Paths.LogFile != "" {
		return ResolvePath(cfg.Paths.LogFile)
	}

	return filepath.Join(GetXDGPaths().StateHome, "sesh", "sesh.log"), nil
}

func ResolvePath(value string) (string, error) {
	if value == "" || containsControlCharacter(value) {
		return "", fmt.Errorf("%w: %q", ErrPathInvalid, value)
	}

	if value == "~" {
		return filepath.Clean(homeDir()), nil
	}

	if rest, ok := strings.CutPrefix(value, "~/"); ok {
		return filepath.Clean(filepath.Join(homeDir(), rest)), nil
	}

	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("%w: %q", ErrPathInvalid, value)
	}

	return filepath.Clean(value), nil
}

func homeDir() string {
	home := os.Getenv("HOME")
	if home != "" {
		return home
	}

	if profile := os.Getenv("USERPROFILE"); profile != "" {
		return profile
	}

	return "/"
}
