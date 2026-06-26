package reconciler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Config is the materialized configuration the reconciler binary consumes after
// every layer (defaults < file < env < flags) is applied. The ./cmd run
// function overlays explicitly-set flags; everything else is assembled by
// LoadConfig. JSON tags match fileConfig so the `config` subcommand can marshal
// it.
type Config struct {
	// Instance derives the daemon socket path when Socket is empty.
	Instance string `json:"instance"`
	// Socket is an explicit unix socket path; wins over Instance when set.
	Socket string `json:"socket"`
	// PostgresDSN is the libpq connection string for the state store.
	PostgresDSN string `json:"postgres_dsn"`
	// Roots optionally pins the watch roots to reconcile; empty discovers them
	// from the daemon's Status response.
	Roots []string `json:"roots"`
}

// DefaultConfig is the lowest-precedence layer.
func DefaultConfig() Config {
	return Config{
		Instance:    "default",
		PostgresDSN: "postgres://localhost:5432/overwatch?sslmode=disable",
	}
}

// SocketPath returns the explicit Socket, or the path derived from Instance.
func (c Config) SocketPath() string {
	if c.Socket != "" {
		return c.Socket
	}
	return fmt.Sprintf("/run/overwatch/%s/%s.sock", c.Instance, c.Instance)
}

// fileConfig is the sparse JSON shape of the config file. Pointer fields keep an
// omitted key from clobbering a lower layer.
type fileConfig struct {
	Instance    *string  `json:"instance"`
	Socket      *string  `json:"socket"`
	PostgresDSN *string  `json:"postgres_dsn"`
	Roots       []string `json:"roots"`
}

// LoadConfig assembles defaults < config file < environment. The ./cmd layer
// applies explicitly-set flags on top. flagPath is the --config value ("" when
// unset).
func LoadConfig(flagPath string) (Config, error) {
	cfg := DefaultConfig()

	path, err := configPath(flagPath)
	if err != nil {
		return cfg, err
	}
	fc, err := unmarshalConfigFile(path)
	if err != nil {
		return cfg, err
	}
	if fc.Instance != nil {
		cfg.Instance = *fc.Instance
	}
	if fc.Socket != nil {
		cfg.Socket = *fc.Socket
	}
	if fc.PostgresDSN != nil {
		cfg.PostgresDSN = *fc.PostgresDSN
	}
	if fc.Roots != nil {
		cfg.Roots = fc.Roots
	}

	var env EnvLoader
	if v, ok := env.Instance(); ok {
		cfg.Instance = v
	}
	if v, ok := env.Socket(); ok {
		cfg.Socket = v
	}
	if v, ok := env.PostgresDSN(); ok {
		cfg.PostgresDSN = v
	}

	return cfg, nil
}

// unmarshalConfigFile reads and decodes into a fresh zero value; it never
// merges. A missing file is not an error.
func unmarshalConfigFile(path string) (fileConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileConfig{}, nil
		}
		return fileConfig{}, fmt.Errorf("read config %q: %w", path, err)
	}
	var fc fileConfig
	if err := json.Unmarshal(b, &fc); err != nil {
		return fileConfig{}, fmt.Errorf("parse config %q: %w", path, err)
	}
	return fc, nil
}

// configPath resolves the file path: --config, else $OVERWATCH_RECONCILER_CONF,
// else os.UserConfigDir()/overwatch-reconciler/config.json.
func configPath(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if p, ok := os.LookupEnv(EnvConf); ok {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "overwatch-reconciler", "config.json"), nil
}

// Environment variable names for the reconciler binary.
const (
	EnvInstance    = "OVERWATCH_RECONCILER_INSTANCE"
	EnvSocket      = "OVERWATCH_RECONCILER_SOCKET"
	EnvPostgresDSN = "OVERWATCH_RECONCILER_POSTGRES_DSN"
	EnvConf        = "OVERWATCH_RECONCILER_CONF"
)

// EnvLoader reads the reconciler's environment variables. Each method returns
// (value, present); these variables are plain strings, so none can be malformed.
type EnvLoader struct{}

func (EnvLoader) Instance() (string, bool)    { return os.LookupEnv(EnvInstance) }
func (EnvLoader) Socket() (string, bool)      { return os.LookupEnv(EnvSocket) }
func (EnvLoader) PostgresDSN() (string, bool) { return os.LookupEnv(EnvPostgresDSN) }
