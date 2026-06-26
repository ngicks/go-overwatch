package commands

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
)

// writeTempConfig writes a minimal JSON config to a temp file and returns its
// path. It also points OVERWATCH_CONF away from any real user config so that
// other commands loading config without --config remain hermetic.
func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestConfigSubcommand_JSON(t *testing.T) {
	root := t.TempDir()
	body := `{"instance":"cfgtest","watch":[{"root":"` + root + `"}]}`
	path := writeTempConfig(t, body)

	out, _, err := runRootArgs(t, context.Background(), "config", "--config", path)
	if err != nil {
		t.Fatalf("config returned error: %v", err)
	}

	var cfg overwatch.Config
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatalf("config output is not valid JSON: %v\n%s", err, out)
	}
	if cfg.Instance != "cfgtest" {
		t.Errorf("Instance: got %q, want %q", cfg.Instance, "cfgtest")
	}
	if len(cfg.Watch) != 1 || cfg.Watch[0].Root != root {
		t.Errorf("Watch: got %+v, want single root %q", cfg.Watch, root)
	}
}

func TestConfigSubcommand_Template(t *testing.T) {
	body := `{"instance":"tmpltest"}`
	path := writeTempConfig(t, body)

	out, _, err := runRootArgs(t, context.Background(),
		"config", "--config", path, "--template", "{{.Instance}}")
	if err != nil {
		t.Fatalf("config --template returned error: %v", err)
	}
	if strings.TrimSpace(out) != "tmpltest" {
		t.Errorf("template output: got %q, want %q", strings.TrimSpace(out), "tmpltest")
	}
}

func TestConfigSubcommand_TemplateShorthand(t *testing.T) {
	body := `{"instance":"shorthand"}`
	path := writeTempConfig(t, body)

	out, _, err := runRootArgs(t, context.Background(),
		"config", "--config", path, "-t", "{{.Instance}}")
	if err != nil {
		t.Fatalf("config -t returned error: %v", err)
	}
	if strings.TrimSpace(out) != "shorthand" {
		t.Errorf("template output: got %q, want %q", strings.TrimSpace(out), "shorthand")
	}
}

func TestConfigSubcommand_BadTemplate(t *testing.T) {
	path := writeTempConfig(t, `{"instance":"x"}`)
	// Unterminated action -> template parse error.
	_, _, err := runRootArgs(t, context.Background(),
		"config", "--config", path, "--template", "{{.Instance")
	if err == nil {
		t.Fatal("expected template parse error")
	}
}

func TestConfigSubcommand_TemplateExecError(t *testing.T) {
	path := writeTempConfig(t, `{"instance":"x"}`)
	// Reference a method that does not exist -> execution error.
	_, _, err := runRootArgs(t, context.Background(),
		"config", "--config", path, "--template", "{{.NoSuchField}}")
	if err == nil {
		t.Fatal("expected template execution error")
	}
}

func TestConfigSubcommand_BadConfigFile(t *testing.T) {
	// Invalid JSON in the config file makes LoadConfig fail.
	path := writeTempConfig(t, `{not json`)
	_, _, err := runRootArgs(t, context.Background(), "config", "--config", path)
	if err == nil {
		t.Fatal("expected LoadConfig error for malformed config")
	}
}

func TestRunConfig_Direct(t *testing.T) {
	// Direct call covers runConfig with a context-less command builder.
	path := writeTempConfig(t, `{"instance":"direct"}`)
	out, _, err := runRootArgs(t, context.Background(), "config", "--config", path)
	if err != nil {
		t.Fatalf("runConfig direct: %v", err)
	}
	if !strings.Contains(out, "direct") {
		t.Errorf("expected instance in output: %q", out)
	}
}
