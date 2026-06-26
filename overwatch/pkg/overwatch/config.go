package overwatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
)

// WatchRoot is a directory subtree the daemon monitors.
type WatchRoot struct {
	Root    string   `json:"root"`
	Exclude []string `json:"exclude,omitzero"`
}

// ListenConfig holds the socket addresses the daemon listens on.
type ListenConfig struct {
	Unix string `json:"unix"`
	TCP  string `json:"tcp"`
}

// LimitsConfig holds concurrency and capacity limits.
type LimitsConfig struct {
	SyscallsPerSec           int   `json:"syscalls_per_sec"`
	MaxConcurrentDirScans    int   `json:"max_concurrent_dir_scans"`
	DefaultScanOpsPerSec     int   `json:"default_scan_ops_per_sec"`
	RingCapacity             int   `json:"ring_capacity"`
	SubscriberBuffer         int   `json:"subscriber_buffer"`
	DirCacheMaxEntriesPerDir int   `json:"dir_cache_max_entries_per_dir"`
	DirCacheMemoryBytes      int64 `json:"dir_cache_memory_bytes"`
}

// Config is the materialized configuration the service consumes, after every
// layer (defaults < file < env < flags) is applied. Flag overrides are layered
// on by the ./cmd run function; everything else is assembled by LoadConfig.
// The json tags match fileConfig so the `config` subcommand can marshal it.
type Config struct {
	Instance string       `json:"instance"`
	Listen   ListenConfig `json:"listen"`
	Watch    []WatchRoot  `json:"watch"`
	Events   []string     `json:"events"`
	Limits   LimitsConfig `json:"limits"`
}

// UnixSocketPath returns the resolved unix socket path. If Listen.Unix is
// non-empty, it is returned as-is. Otherwise the path is derived as
// /run/overwatch/<instance>/<instance>.sock.
func (c Config) UnixSocketPath() string {
	if c.Listen.Unix != "" {
		return c.Listen.Unix
	}
	return fmt.Sprintf("/run/overwatch/%s/%s.sock", c.Instance, c.Instance)
}

// instanceNameRe is the allowed pattern for an instance name.
var instanceNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Validate checks that the config is internally consistent.
func (c Config) Validate() error {
	if !instanceNameRe.MatchString(c.Instance) {
		return fmt.Errorf("instance name %q must match [A-Za-z0-9._-]+", c.Instance)
	}
	if c.Instance == "." || c.Instance == ".." {
		return fmt.Errorf("instance name must not be %q", c.Instance)
	}
	for i, w := range c.Watch {
		if !filepath.IsAbs(w.Root) {
			return fmt.Errorf("watch[%d].root %q must be an absolute path", i, w.Root)
		}
	}
	if c.Limits.SyscallsPerSec <= 0 {
		return fmt.Errorf("limits.syscalls_per_sec must be positive")
	}
	if c.Limits.MaxConcurrentDirScans <= 0 {
		return fmt.Errorf("limits.max_concurrent_dir_scans must be positive")
	}
	if c.Limits.DefaultScanOpsPerSec <= 0 {
		return fmt.Errorf("limits.default_scan_ops_per_sec must be positive")
	}
	if c.Limits.RingCapacity <= 0 {
		return fmt.Errorf("limits.ring_capacity must be positive")
	}
	if c.Limits.SubscriberBuffer <= 0 {
		return fmt.Errorf("limits.subscriber_buffer must be positive")
	}
	if c.Limits.DirCacheMaxEntriesPerDir <= 0 {
		return fmt.Errorf("limits.dir_cache_max_entries_per_dir must be positive")
	}
	if c.Limits.DirCacheMemoryBytes <= 0 {
		return fmt.Errorf("limits.dir_cache_memory_bytes must be positive")
	}
	return nil
}

// DefaultConfig is the lowest-precedence layer.
func DefaultConfig() Config {
	maxScans := min(runtime.NumCPU(), 8)
	return Config{
		Instance: "default",
		Listen: ListenConfig{
			Unix: "",
			TCP:  "",
		},
		Watch: nil,
		Events: []string{
			"create", "modify", "delete", "move", "attrib", "close_write",
		},
		Limits: LimitsConfig{
			SyscallsPerSec:           1000,
			MaxConcurrentDirScans:    maxScans,
			DefaultScanOpsPerSec:     200,
			RingCapacity:             65536,
			SubscriberBuffer:         4096,
			DirCacheMaxEntriesPerDir: 4096,
			DirCacheMemoryBytes:      67108864,
		},
	}
}

// fileListenConfig mirrors ListenConfig with pointer fields.
type fileListenConfig struct {
	Unix *string `json:"unix"`
	TCP  *string `json:"tcp"`
}

// fileLimitsConfig mirrors LimitsConfig with pointer fields.
type fileLimitsConfig struct {
	SyscallsPerSec           *int   `json:"syscalls_per_sec"`
	MaxConcurrentDirScans    *int   `json:"max_concurrent_dir_scans"`
	DefaultScanOpsPerSec     *int   `json:"default_scan_ops_per_sec"`
	RingCapacity             *int   `json:"ring_capacity"`
	SubscriberBuffer         *int   `json:"subscriber_buffer"`
	DirCacheMaxEntriesPerDir *int   `json:"dir_cache_max_entries_per_dir"`
	DirCacheMemoryBytes      *int64 `json:"dir_cache_memory_bytes"`
}

// fileConfig is the JSON shape of the config file. Its fields are pointers so
// an omitted key stays nil and does NOT overwrite a lower layer (the default).
// Decoding into its zero value (all nil) avoids unmarshaling into an already
// populated struct.
type fileConfig struct {
	Instance *string           `json:"instance"`
	Listen   *fileListenConfig `json:"listen"`
	Watch    []WatchRoot       `json:"watch"`  // list; nil means absent
	Events   []string          `json:"events"` // list; nil means absent
	Limits   *fileLimitsConfig `json:"limits"`
}

// LoadConfig assembles defaults < config file < environment. The ./cmd layer
// applies explicitly-set flags on top (flags win). flagPath is the --config
// value ("" when the flag is unset).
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

	// Overlay non-nil file fields.
	if fc.Instance != nil {
		cfg.Instance = *fc.Instance
	}
	if fc.Listen != nil {
		if fc.Listen.Unix != nil {
			cfg.Listen.Unix = *fc.Listen.Unix
		}
		if fc.Listen.TCP != nil {
			cfg.Listen.TCP = *fc.Listen.TCP
		}
	}
	if fc.Watch != nil {
		cfg.Watch = fc.Watch
	}
	if fc.Events != nil {
		cfg.Events = fc.Events
	}
	if fc.Limits != nil {
		fl := fc.Limits
		if fl.SyscallsPerSec != nil {
			cfg.Limits.SyscallsPerSec = *fl.SyscallsPerSec
		}
		if fl.MaxConcurrentDirScans != nil {
			cfg.Limits.MaxConcurrentDirScans = *fl.MaxConcurrentDirScans
		}
		if fl.DefaultScanOpsPerSec != nil {
			cfg.Limits.DefaultScanOpsPerSec = *fl.DefaultScanOpsPerSec
		}
		if fl.RingCapacity != nil {
			cfg.Limits.RingCapacity = *fl.RingCapacity
		}
		if fl.SubscriberBuffer != nil {
			cfg.Limits.SubscriberBuffer = *fl.SubscriberBuffer
		}
		if fl.DirCacheMaxEntriesPerDir != nil {
			cfg.Limits.DirCacheMaxEntriesPerDir = *fl.DirCacheMaxEntriesPerDir
		}
		if fl.DirCacheMemoryBytes != nil {
			cfg.Limits.DirCacheMemoryBytes = *fl.DirCacheMemoryBytes
		}
	}

	// Overlay env vars.
	var env EnvLoader
	if v, ok, err := env.Instance(); err != nil {
		return cfg, err
	} else if ok {
		cfg.Instance = v
	}
	if v, ok, err := env.SyscallsPerSec(); err != nil {
		return cfg, err
	} else if ok {
		cfg.Limits.SyscallsPerSec = v
	}
	if v, ok, err := env.MaxConcurrentDirScans(); err != nil {
		return cfg, err
	} else if ok {
		cfg.Limits.MaxConcurrentDirScans = v
	}
	if v, ok, err := env.DefaultScanOpsPerSec(); err != nil {
		return cfg, err
	} else if ok {
		cfg.Limits.DefaultScanOpsPerSec = v
	}
	if v, ok, err := env.RingCapacity(); err != nil {
		return cfg, err
	} else if ok {
		cfg.Limits.RingCapacity = v
	}
	if v, ok, err := env.SubscriberBuffer(); err != nil {
		return cfg, err
	} else if ok {
		cfg.Limits.SubscriberBuffer = v
	}
	if v, ok, err := env.DirCacheMaxEntriesPerDir(); err != nil {
		return cfg, err
	} else if ok {
		cfg.Limits.DirCacheMaxEntriesPerDir = v
	}
	if v, ok, err := env.DirCacheMemoryBytes(); err != nil {
		return cfg, err
	} else if ok {
		cfg.Limits.DirCacheMemoryBytes = v
	}

	return cfg, nil
}

// unmarshalConfigFile only reads + decodes; it never merges. It decodes into a
// fresh zero fileConfig and returns the zero value when the file does not exist.
// A non-ENOENT read error or a JSON parse error aborts.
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

// configPath resolves the file path: --config (flagPath), else the path in
// OVERWATCH_CONF, else os.UserConfigDir()/overwatch/config.json.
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
	return filepath.Join(dir, "overwatch", "config.json"), nil
}

// Env var names mirror the OS environment verbatim, so they use SCREAMING_SNAKE.
// The directive silences naming lint (revive/stylecheck) where it runs.
//
//nolint:revive // names mirror the OS environment variables verbatim
const (
	EnvConf                     = "OVERWATCH_CONF"
	EnvInstance                 = "OVERWATCH_INSTANCE"
	EnvSyscallsPerSec           = "OVERWATCH_SYSCALLS_PER_SEC"
	EnvMaxConcurrentDirScans    = "OVERWATCH_MAX_CONCURRENT_DIR_SCANS"
	EnvDefaultScanOpsPerSec     = "OVERWATCH_DEFAULT_SCAN_OPS_PER_SEC"
	EnvRingCapacity             = "OVERWATCH_RING_CAPACITY"
	EnvSubscriberBuffer         = "OVERWATCH_SUBSCRIBER_BUFFER"
	EnvDirCacheMaxEntriesPerDir = "OVERWATCH_DIR_CACHE_MAX_ENTRIES_PER_DIR"
	EnvDirCacheMemoryBytes      = "OVERWATCH_DIR_CACHE_MEMORY_BYTES"
)

// EnvLoader reads overwatch's environment variables. One method per variable,
// each a thin forwarder to the unexported loadEnv* function directly below it
// that holds the lookup + conversion. Methods return (value, present, error);
// error is non-nil only when a present value has the wrong format.
type EnvLoader struct{}

func (EnvLoader) Instance() (string, bool, error) { return loadEnvInstance() }

func loadEnvInstance() (string, bool, error) {
	v, ok := os.LookupEnv(EnvInstance)
	return v, ok, nil
}

func (EnvLoader) SyscallsPerSec() (int, bool, error) { return loadEnvInt(EnvSyscallsPerSec) }

func (EnvLoader) MaxConcurrentDirScans() (int, bool, error) {
	return loadEnvInt(EnvMaxConcurrentDirScans)
}

func (EnvLoader) DefaultScanOpsPerSec() (int, bool, error) {
	return loadEnvInt(EnvDefaultScanOpsPerSec)
}

func (EnvLoader) RingCapacity() (int, bool, error) { return loadEnvInt(EnvRingCapacity) }

func (EnvLoader) SubscriberBuffer() (int, bool, error) { return loadEnvInt(EnvSubscriberBuffer) }

func (EnvLoader) DirCacheMaxEntriesPerDir() (int, bool, error) {
	return loadEnvInt(EnvDirCacheMaxEntriesPerDir)
}

func (EnvLoader) DirCacheMemoryBytes() (int64, bool, error) {
	return loadEnvInt64(EnvDirCacheMemoryBytes)
}

func loadEnvInt(name string) (int, bool, error) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return 0, false, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, true, fmt.Errorf("%s: %w", name, err)
	}
	return n, true, nil
}

func loadEnvInt64(name string) (int64, bool, error) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, true, fmt.Errorf("%s: %w", name, err)
	}
	return n, true, nil
}
