package overwatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cfgValidConfig returns a fully-valid Config built from DefaultConfig with a
// valid instance name set.
func cfgValidConfig() Config {
	c := DefaultConfig()
	c.Instance = "default"
	return c
}

func TestConfigValidate(t *testing.T) {
	type tc struct {
		name    string
		mutate  func(c *Config)
		wantErr bool
		// errContains, when non-empty, asserts the error message contains it.
		errContains string
	}
	cases := []tc{
		{
			name:    "valid",
			mutate:  func(c *Config) {},
			wantErr: false,
		},
		{
			name:    "bad instance name with space",
			mutate:  func(c *Config) { c.Instance = "bad name!" },
			wantErr: true,
		},
		{
			name:        "instance dot",
			mutate:      func(c *Config) { c.Instance = "." },
			wantErr:     true,
			errContains: "must not be",
		},
		{
			name:        "instance dotdot",
			mutate:      func(c *Config) { c.Instance = ".." },
			wantErr:     true,
			errContains: "must not be",
		},
		{
			name:        "relative watch root",
			mutate:      func(c *Config) { c.Watch = []WatchRoot{{Root: "relative/path"}} },
			wantErr:     true,
			errContains: "must be an absolute path",
		},
		{
			name:    "syscalls per sec non-positive",
			mutate:  func(c *Config) { c.Limits.SyscallsPerSec = 0 },
			wantErr: true,
		},
		{
			name:    "max concurrent dir scans non-positive",
			mutate:  func(c *Config) { c.Limits.MaxConcurrentDirScans = 0 },
			wantErr: true,
		},
		{
			name:    "default scan ops per sec non-positive",
			mutate:  func(c *Config) { c.Limits.DefaultScanOpsPerSec = 0 },
			wantErr: true,
		},
		{
			name:    "ring capacity non-positive",
			mutate:  func(c *Config) { c.Limits.RingCapacity = 0 },
			wantErr: true,
		},
		{
			name:    "subscriber buffer non-positive",
			mutate:  func(c *Config) { c.Limits.SubscriberBuffer = 0 },
			wantErr: true,
		},
		{
			name:    "dir cache max entries per dir non-positive",
			mutate:  func(c *Config) { c.Limits.DirCacheMaxEntriesPerDir = 0 },
			wantErr: true,
		},
		{
			name:    "dir cache memory bytes non-positive",
			mutate:  func(c *Config) { c.Limits.DirCacheMemoryBytes = 0 },
			wantErr: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := cfgValidConfig()
			c.mutate(&cfg)
			err := cfg.Validate()
			if c.wantErr {
				if err == nil {
					t.Fatalf("Validate() = nil, want error")
				}
				if c.errContains != "" && !strings.Contains(err.Error(), c.errContains) {
					t.Fatalf(
						"Validate() error = %q, want it to contain %q",
						err.Error(),
						c.errContains,
					)
				}
			} else if err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

func TestConfigUnixSocketPath(t *testing.T) {
	t.Run("explicit unix path returned as-is", func(t *testing.T) {
		c := cfgValidConfig()
		c.Listen.Unix = "/custom/path.sock"
		if got := c.UnixSocketPath(); got != "/custom/path.sock" {
			t.Fatalf("UnixSocketPath() = %q, want %q", got, "/custom/path.sock")
		}
	})
	t.Run("derived from instance when empty", func(t *testing.T) {
		c := cfgValidConfig()
		c.Instance = "myinst"
		c.Listen.Unix = ""
		want := "/run/overwatch/myinst/myinst.sock"
		if got := c.UnixSocketPath(); got != want {
			t.Fatalf("UnixSocketPath() = %q, want %q", got, want)
		}
	})
}

func TestConfigDefaultConfig(t *testing.T) {
	c := DefaultConfig()
	if c.Instance != "default" {
		t.Fatalf("Instance = %q, want %q", c.Instance, "default")
	}
	if c.Limits.SyscallsPerSec != 1000 {
		t.Fatalf("SyscallsPerSec = %d, want 1000", c.Limits.SyscallsPerSec)
	}
	if c.Limits.RingCapacity != 65536 {
		t.Fatalf("RingCapacity = %d, want 65536", c.Limits.RingCapacity)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() = %v, want nil", err)
	}
}

func TestConfigLoadConfig(t *testing.T) {
	t.Run("file overlay", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		content := `{
			"instance": "fromfile",
			"listen": {"unix": "/x.sock", "tcp": ":9"},
			"watch": [{"root": "/abs", "exclude": ["*.tmp"]}],
			"events": ["create", "modify"],
			"limits": {
				"syscalls_per_sec": 42,
				"max_concurrent_dir_scans": 2,
				"default_scan_ops_per_sec": 3,
				"ring_capacity": 4,
				"subscriber_buffer": 5,
				"dir_cache_max_entries_per_dir": 6,
				"dir_cache_memory_bytes": 7
			}
		}`
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig() = %v, want nil", err)
		}
		if cfg.Instance != "fromfile" {
			t.Fatalf("Instance = %q, want %q", cfg.Instance, "fromfile")
		}
		if cfg.Limits.SyscallsPerSec != 42 {
			t.Fatalf("SyscallsPerSec = %d, want 42", cfg.Limits.SyscallsPerSec)
		}
		if cfg.Limits.MaxConcurrentDirScans != 2 {
			t.Fatalf("MaxConcurrentDirScans = %d, want 2", cfg.Limits.MaxConcurrentDirScans)
		}
		if cfg.Limits.DefaultScanOpsPerSec != 3 {
			t.Fatalf("DefaultScanOpsPerSec = %d, want 3", cfg.Limits.DefaultScanOpsPerSec)
		}
		if cfg.Limits.RingCapacity != 4 {
			t.Fatalf("RingCapacity = %d, want 4", cfg.Limits.RingCapacity)
		}
		if cfg.Limits.SubscriberBuffer != 5 {
			t.Fatalf("SubscriberBuffer = %d, want 5", cfg.Limits.SubscriberBuffer)
		}
		if cfg.Limits.DirCacheMaxEntriesPerDir != 6 {
			t.Fatalf("DirCacheMaxEntriesPerDir = %d, want 6", cfg.Limits.DirCacheMaxEntriesPerDir)
		}
		if cfg.Limits.DirCacheMemoryBytes != 7 {
			t.Fatalf("DirCacheMemoryBytes = %d, want 7", cfg.Limits.DirCacheMemoryBytes)
		}
		if cfg.Listen.Unix != "/x.sock" {
			t.Fatalf("Listen.Unix = %q, want %q", cfg.Listen.Unix, "/x.sock")
		}
		if cfg.Listen.TCP != ":9" {
			t.Fatalf("Listen.TCP = %q, want %q", cfg.Listen.TCP, ":9")
		}
		if len(cfg.Watch) != 1 || cfg.Watch[0].Root != "/abs" ||
			len(cfg.Watch[0].Exclude) != 1 || cfg.Watch[0].Exclude[0] != "*.tmp" {
			t.Fatalf("Watch = %+v, want one root /abs with exclude *.tmp", cfg.Watch)
		}
		if len(cfg.Events) != 2 || cfg.Events[0] != "create" || cfg.Events[1] != "modify" {
			t.Fatalf("Events = %v, want [create modify]", cfg.Events)
		}
	})

	t.Run("OVERWATCH_CONF env path", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "env.json")
		if err := os.WriteFile(path, []byte(`{"instance":"fromenv"}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		t.Setenv(EnvConf, path)
		cfg, err := LoadConfig("")
		if err != nil {
			t.Fatalf("LoadConfig() = %v, want nil", err)
		}
		if cfg.Instance != "fromenv" {
			t.Fatalf("Instance = %q, want %q", cfg.Instance, "fromenv")
		}
	})

	t.Run("env overrides", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "nope.json") // nonexistent → file overlay skipped
		t.Setenv(EnvInstance, "envinst")
		t.Setenv(EnvSyscallsPerSec, "777")
		t.Setenv(EnvMaxConcurrentDirScans, "3")
		t.Setenv(EnvDefaultScanOpsPerSec, "5")
		t.Setenv(EnvRingCapacity, "11")
		t.Setenv(EnvSubscriberBuffer, "13")
		t.Setenv(EnvDirCacheMaxEntriesPerDir, "17")
		t.Setenv(EnvDirCacheMemoryBytes, "19")
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig() = %v, want nil", err)
		}
		if cfg.Instance != "envinst" {
			t.Fatalf("Instance = %q, want %q", cfg.Instance, "envinst")
		}
		if cfg.Limits.SyscallsPerSec != 777 {
			t.Fatalf("SyscallsPerSec = %d, want 777", cfg.Limits.SyscallsPerSec)
		}
		if cfg.Limits.MaxConcurrentDirScans != 3 {
			t.Fatalf("MaxConcurrentDirScans = %d, want 3", cfg.Limits.MaxConcurrentDirScans)
		}
		if cfg.Limits.DefaultScanOpsPerSec != 5 {
			t.Fatalf("DefaultScanOpsPerSec = %d, want 5", cfg.Limits.DefaultScanOpsPerSec)
		}
		if cfg.Limits.RingCapacity != 11 {
			t.Fatalf("RingCapacity = %d, want 11", cfg.Limits.RingCapacity)
		}
		if cfg.Limits.SubscriberBuffer != 13 {
			t.Fatalf("SubscriberBuffer = %d, want 13", cfg.Limits.SubscriberBuffer)
		}
		if cfg.Limits.DirCacheMaxEntriesPerDir != 17 {
			t.Fatalf("DirCacheMaxEntriesPerDir = %d, want 17", cfg.Limits.DirCacheMaxEntriesPerDir)
		}
		if cfg.Limits.DirCacheMemoryBytes != 19 {
			t.Fatalf("DirCacheMemoryBytes = %d, want 19", cfg.Limits.DirCacheMemoryBytes)
		}
	})

	t.Run("malformed json file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := LoadConfig(path); err == nil {
			t.Fatalf("LoadConfig() = nil, want error for malformed json")
		}
	})

	t.Run("nonexistent file is not an error", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "absent.json")
		if _, err := LoadConfig(path); err != nil {
			t.Fatalf("LoadConfig() = %v, want nil for nonexistent file", err)
		}
	})

	t.Run("malformed env int", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "absent.json")
		t.Setenv(EnvSyscallsPerSec, "notanint")
		if _, err := LoadConfig(path); err == nil {
			t.Fatalf("LoadConfig() = nil, want error for malformed env int")
		}
	})

	// Each env overlay step in LoadConfig has its own error-return branch. Set
	// exactly one var malformed (earlier vars left unset so they are skipped)
	// to reach each of those branches.
	envErrCases := []string{
		EnvMaxConcurrentDirScans,
		EnvDefaultScanOpsPerSec,
		EnvRingCapacity,
		EnvSubscriberBuffer,
		EnvDirCacheMaxEntriesPerDir,
		EnvDirCacheMemoryBytes,
	}
	for _, name := range envErrCases {
		t.Run("malformed env "+name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "absent.json")
			t.Setenv(name, "notanint")
			if _, err := LoadConfig(path); err == nil {
				t.Fatalf("LoadConfig() = nil, want error for malformed %s", name)
			}
		})
	}

	t.Run("configPath error propagates", func(t *testing.T) {
		// With flagPath empty and OVERWATCH_CONF/XDG/HOME all unset,
		// configPath -> os.UserConfigDir errors and LoadConfig returns it.
		restore := cfgUnsetEnv(t, EnvConf, "XDG_CONFIG_HOME", "HOME")
		defer restore()
		if _, err := LoadConfig(""); err == nil {
			t.Skip("os.UserConfigDir did not error on this platform with HOME/XDG unset")
		}
	})
}

func TestConfigUnmarshalConfigFile(t *testing.T) {
	t.Run("nonexistent returns zero and no error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "absent.json")
		fc, err := unmarshalConfigFile(path)
		if err != nil {
			t.Fatalf("unmarshalConfigFile() = %v, want nil", err)
		}
		if fc.Instance != nil || fc.Listen != nil || fc.Watch != nil ||
			fc.Events != nil || fc.Limits != nil {
			t.Fatalf("unmarshalConfigFile() = %+v, want zero fileConfig", fc)
		}
	})
	t.Run("valid file parsed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(`{"instance":"parsed"}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		fc, err := unmarshalConfigFile(path)
		if err != nil {
			t.Fatalf("unmarshalConfigFile() = %v, want nil", err)
		}
		if fc.Instance == nil || *fc.Instance != "parsed" {
			t.Fatalf("Instance = %v, want pointer to %q", fc.Instance, "parsed")
		}
	})
	t.Run("malformed file errors", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := unmarshalConfigFile(path); err == nil {
			t.Fatalf("unmarshalConfigFile() = nil, want error")
		}
	})
	t.Run("non-ENOENT read error", func(t *testing.T) {
		// A directory cannot be read as a file: os.ReadFile returns a
		// non-fs.ErrNotExist error, exercising the wrap-and-return branch.
		dir := t.TempDir()
		if _, err := unmarshalConfigFile(dir); err == nil {
			t.Fatalf("unmarshalConfigFile(dir) = nil, want read error")
		}
	})
}

func TestConfigConfigPath(t *testing.T) {
	t.Run("flagPath wins", func(t *testing.T) {
		got, err := configPath("/explicit/path.json")
		if err != nil {
			t.Fatalf("configPath() = %v, want nil", err)
		}
		if got != "/explicit/path.json" {
			t.Fatalf("configPath() = %q, want %q", got, "/explicit/path.json")
		}
	})
	t.Run("env path used when flag empty", func(t *testing.T) {
		t.Setenv(EnvConf, "/from/env.json")
		got, err := configPath("")
		if err != nil {
			t.Fatalf("configPath() = %v, want nil", err)
		}
		if got != "/from/env.json" {
			t.Fatalf("configPath() = %q, want %q", got, "/from/env.json")
		}
	})
	t.Run("UserConfigDir fallback when env absent", func(t *testing.T) {
		// t.Setenv cannot truly unset; use plain os calls with a deferred restore.
		// This sub-test must not also use t.Setenv (incompatible with manual env mgmt).
		old, had := os.LookupEnv(EnvConf)
		if err := os.Unsetenv(EnvConf); err != nil {
			t.Fatalf("Unsetenv: %v", err)
		}
		defer func() {
			if had {
				_ = os.Setenv(EnvConf, old)
			} else {
				_ = os.Unsetenv(EnvConf)
			}
		}()
		got, err := configPath("")
		if err != nil {
			// os.UserConfigDir may legitimately error if HOME/XDG are unset;
			// that exercises the error branch and is acceptable.
			return
		}
		want := filepath.Join("overwatch", "config.json")
		if !strings.HasSuffix(got, want) {
			t.Fatalf("configPath() = %q, want suffix %q", got, want)
		}
	})
	t.Run("UserConfigDir error when HOME and XDG unset", func(t *testing.T) {
		// On Linux os.UserConfigDir errors when neither XDG_CONFIG_HOME nor HOME
		// is set; unset all three vars to deterministically hit that branch.
		restore := cfgUnsetEnv(t, EnvConf, "XDG_CONFIG_HOME", "HOME")
		defer restore()
		_, err := configPath("")
		if err == nil {
			t.Skip("os.UserConfigDir did not error on this platform with HOME/XDG unset")
		}
	})
}

// cfgUnsetEnv unsets the named environment variables and returns a function that
// restores their prior values. It uses plain os calls (not t.Setenv) so it can
// truly unset, which t.Setenv cannot do.
func cfgUnsetEnv(t *testing.T, names ...string) func() {
	t.Helper()
	type prior struct {
		val string
		had bool
	}
	saved := make(map[string]prior, len(names))
	for _, n := range names {
		v, had := os.LookupEnv(n)
		saved[n] = prior{val: v, had: had}
		if err := os.Unsetenv(n); err != nil {
			t.Fatalf("Unsetenv(%q): %v", n, err)
		}
	}
	return func() {
		for n, p := range saved {
			if p.had {
				_ = os.Setenv(n, p.val)
			} else {
				_ = os.Unsetenv(n)
			}
		}
	}
}

func TestConfigEnvLoader(t *testing.T) {
	var env EnvLoader

	t.Run("Instance present", func(t *testing.T) {
		t.Setenv(EnvInstance, "z")
		v, ok, err := env.Instance()
		if err != nil || !ok || v != "z" {
			t.Fatalf("Instance() = (%q,%v,%v), want (z,true,nil)", v, ok, err)
		}
	})

	intCases := []struct {
		name string
		envN string
		call func() (int, bool, error)
	}{
		{"SyscallsPerSec", EnvSyscallsPerSec, env.SyscallsPerSec},
		{"MaxConcurrentDirScans", EnvMaxConcurrentDirScans, env.MaxConcurrentDirScans},
		{"DefaultScanOpsPerSec", EnvDefaultScanOpsPerSec, env.DefaultScanOpsPerSec},
		{"RingCapacity", EnvRingCapacity, env.RingCapacity},
		{"SubscriberBuffer", EnvSubscriberBuffer, env.SubscriberBuffer},
		{"DirCacheMaxEntriesPerDir", EnvDirCacheMaxEntriesPerDir, env.DirCacheMaxEntriesPerDir},
	}
	for _, c := range intCases {
		t.Run(c.name+" present", func(t *testing.T) {
			t.Setenv(c.envN, "123")
			v, ok, err := c.call()
			if err != nil || !ok || v != 123 {
				t.Fatalf("%s() = (%d,%v,%v), want (123,true,nil)", c.name, v, ok, err)
			}
		})
		t.Run(c.name+" malformed", func(t *testing.T) {
			t.Setenv(c.envN, "abc")
			_, ok, err := c.call()
			if !ok || err == nil {
				t.Fatalf("%s() malformed = (_,%v,%v), want (_,true,non-nil)", c.name, ok, err)
			}
		})
	}

	t.Run("DirCacheMemoryBytes present", func(t *testing.T) {
		t.Setenv(EnvDirCacheMemoryBytes, "456")
		v, ok, err := env.DirCacheMemoryBytes()
		if err != nil || !ok || v != 456 {
			t.Fatalf("DirCacheMemoryBytes() = (%d,%v,%v), want (456,true,nil)", v, ok, err)
		}
	})
	t.Run("DirCacheMemoryBytes malformed", func(t *testing.T) {
		t.Setenv(EnvDirCacheMemoryBytes, "abc")
		_, ok, err := env.DirCacheMemoryBytes()
		if !ok || err == nil {
			t.Fatalf("DirCacheMemoryBytes() malformed = (_,%v,%v), want (_,true,non-nil)", ok, err)
		}
	})
}

func TestConfigLoadEnvHelpers(t *testing.T) {
	const absent = "OVERWATCH_DEFINITELY_NOT_SET_XYZ"

	t.Run("loadEnvInt absent", func(t *testing.T) {
		v, ok, err := loadEnvInt(absent)
		if v != 0 || ok || err != nil {
			t.Fatalf("loadEnvInt(absent) = (%d,%v,%v), want (0,false,nil)", v, ok, err)
		}
	})
	t.Run("loadEnvInt present", func(t *testing.T) {
		t.Setenv(absent, "5")
		v, ok, err := loadEnvInt(absent)
		if v != 5 || !ok || err != nil {
			t.Fatalf("loadEnvInt(present) = (%d,%v,%v), want (5,true,nil)", v, ok, err)
		}
	})
	t.Run("loadEnvInt malformed", func(t *testing.T) {
		t.Setenv(absent, "nope")
		_, ok, err := loadEnvInt(absent)
		if !ok || err == nil {
			t.Fatalf("loadEnvInt(malformed) = (_,%v,%v), want (_,true,non-nil)", ok, err)
		}
	})

	t.Run("loadEnvInt64 absent", func(t *testing.T) {
		v, ok, err := loadEnvInt64(absent)
		if v != 0 || ok || err != nil {
			t.Fatalf("loadEnvInt64(absent) = (%d,%v,%v), want (0,false,nil)", v, ok, err)
		}
	})
	t.Run("loadEnvInt64 present", func(t *testing.T) {
		t.Setenv(absent, "9")
		v, ok, err := loadEnvInt64(absent)
		if v != 9 || !ok || err != nil {
			t.Fatalf("loadEnvInt64(present) = (%d,%v,%v), want (9,true,nil)", v, ok, err)
		}
	})
	t.Run("loadEnvInt64 malformed", func(t *testing.T) {
		t.Setenv(absent, "nope")
		_, ok, err := loadEnvInt64(absent)
		if !ok || err == nil {
			t.Fatalf("loadEnvInt64(malformed) = (_,%v,%v), want (_,true,non-nil)", ok, err)
		}
	})

	t.Run("loadEnvInstance absent", func(t *testing.T) {
		// Manually unset OVERWATCH_INSTANCE to hit the !ok branch deterministically.
		old, had := os.LookupEnv(EnvInstance)
		if err := os.Unsetenv(EnvInstance); err != nil {
			t.Fatalf("Unsetenv: %v", err)
		}
		defer func() {
			if had {
				_ = os.Setenv(EnvInstance, old)
			} else {
				_ = os.Unsetenv(EnvInstance)
			}
		}()
		v, ok, err := loadEnvInstance()
		if v != "" || ok || err != nil {
			t.Fatalf("loadEnvInstance(absent) = (%q,%v,%v), want (\"\",false,nil)", v, ok, err)
		}
	})
	t.Run("loadEnvInstance present", func(t *testing.T) {
		t.Setenv(EnvInstance, "abc")
		v, ok, err := loadEnvInstance()
		if v != "abc" || !ok || err != nil {
			t.Fatalf("loadEnvInstance(present) = (%q,%v,%v), want (abc,true,nil)", v, ok, err)
		}
	})
}
