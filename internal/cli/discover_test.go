package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/xilo/internal/config"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConfigFileOrder(t *testing.T) {
	isolateEnv(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	user := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "xilo", localConfigFile)
	expect := func(want configChoice) {
		t.Helper()
		if got := configFile(); got != want {
			t.Fatalf("configFile() = %+v, want %+v", got, want)
		}
	}
	if _, err := os.Stat(systemConfigFile); os.IsNotExist(err) {
		expect(configChoice{})
	}
	writeFile(t, user, "{}")
	expect(configChoice{path: user})
	writeFile(t, filepath.Join(cwd, localConfigFile), "{}")
	expect(configChoice{path: localConfigFile})
	t.Setenv(envConfig, "/env/xilo.yaml")
	expect(configChoice{"/env/xilo.yaml", true})
	configPath = "/flag/xilo.yaml"
	defer func() { configPath = "" }()
	expect(configChoice{"/flag/xilo.yaml", true})
}

// asStranger makes the files this test wrote somebody else's.
func asStranger(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root owns every file here, and root is always trusted")
	}
	currentUID = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { currentUID = os.Geteuid })
}

func TestPlantedServerFilesAreRefused(t *testing.T) {
	for name, planted := range map[string][]string{
		"config":             {localConfigFile},
		"database":           {"data/xilo.db"},
		"config of ours too": {localConfigFile, "data/xilo.db"},
	} {
		t.Run(name, func(t *testing.T) {
			isolateEnv(t)
			t.Chdir(t.TempDir())
			for _, path := range planted {
				writeFile(t, path, "")
			}
			if _, err := loadConfig(); err != nil {
				t.Fatalf("our own files: %v", err)
			}
			asStranger(t)
			for _, args := range [][]string{{"gc"}, {"cache", "list"}, {"token", "list"}} {
				if _, err := runRoot(t, args...); err == nil || !strings.Contains(err.Error(), "belongs to another user") || !strings.Contains(err.Error(), envConfig) {
					t.Errorf("%v: err = %v", args, err)
				}
			}
		})
	}
}

func TestNamedServerFilesAreTrusted(t *testing.T) {
	isolateEnv(t)
	t.Chdir(t.TempDir())
	writeFile(t, localConfigFile, "")
	writeFile(t, "data/xilo.db", "")
	asStranger(t)
	t.Run("config", func(t *testing.T) {
		t.Setenv(envConfig, localConfigFile)
		if _, err := loadConfig(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("data directory", func(t *testing.T) {
		if err := os.Remove(localConfigFile); err != nil {
			t.Fatal(err)
		}
		t.Setenv(config.EnvDataDir, "./data")
		if _, err := loadConfig(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestNothingPlantedIsNoReasonToRefuse(t *testing.T) {
	isolateEnv(t)
	t.Chdir(t.TempDir())
	asStranger(t)
	if _, err := loadConfig(); err != nil {
		t.Fatal(err)
	}
}

func TestNamedConfigMustExist(t *testing.T) {
	isolateEnv(t)
	if _, err := runRoot(t, "--config", filepath.Join(t.TempDir(), "typo.yaml"), "cache", "list"); err == nil || !strings.Contains(err.Error(), "typo.yaml") {
		t.Fatalf("err = %v", err)
	}
}

func TestDataDirIsPrivate(t *testing.T) {
	isolateEnv(t)
	cfg := writeConfig(t, "")
	if _, err := runRoot(t, "--config", cfg, "cache", "create", "acme/web"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(filepath.Dir(cfg), "data"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != dataDirMode {
		t.Fatalf("data dir mode = %v, want %v", fi.Mode().Perm(), dataDirMode)
	}
}
