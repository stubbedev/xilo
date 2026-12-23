package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/stubbedev/xilo/internal/config"
)

const (
	localConfigFile  = "xilo.yaml"
	systemConfigFile = "/etc/xilo/xilo.yaml"

	envConfig = "XILO_CONFIG"

	dataDirMode os.FileMode = 0o700
)

// configChoice is the server config a command reads. A path somebody named is
// theirs to vouch for; one found by looking around is not.
type configChoice struct {
	path     string
	explicit bool
}

func configFile() configChoice {
	if configPath != "" {
		return configChoice{configPath, true}
	}
	if path := os.Getenv(envConfig); path != "" {
		return configChoice{path, true}
	}
	for _, path := range []string{
		localConfigFile,
		filepath.Join(configDir(), "xilo", localConfigFile), // the home-manager module writes it
		systemConfigFile,
	} {
		if _, err := os.Stat(path); err == nil {
			return configChoice{path: path}
		}
	}
	return configChoice{}
}

// loadConfig loads the server config for a command that acts on this machine.
// What is only there because of the working directory has to belong to the
// person running the command: a database decides which files gc deletes and
// which signing key gets printed, so one planted in /tmp must not be picked up.
func loadConfig() (*config.Config, error) {
	choice := configFile()
	if !choice.explicit && choice.path != "" && !filepath.IsAbs(choice.path) {
		if err := checkOurs(choice.path); err != nil {
			return nil, err
		}
	}
	cfg, err := config.Load(choice.path)
	if err != nil {
		return nil, err
	}
	if !choice.explicit && os.Getenv(config.EnvDataDir) == "" && cfg.Database.URL == "" && !filepath.IsAbs(cfg.DBPath()) {
		if err := checkOurs(cfg.DBPath()); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

// checkOurs refuses a path relative to the working directory that somebody
// other than the current user or root could have put there.
func checkOurs(path string) error {
	const writableByOthers = 0o022
	if dir, err := os.Stat("."); err == nil && ownedByUsOrRoot(dir) && dir.Mode().Perm()&writableByOthers == 0 {
		return nil
	}
	prefix := ""
	for part := range strings.SplitSeq(filepath.Clean(path), string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		fi, err := os.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !ownedByUsOrRoot(fi) {
			return fmt.Errorf("refusing to use ./%s: it belongs to another user. If it is the right one, name it with --config or %s, or its directory with %s",
				prefix, envConfig, config.EnvDataDir)
		}
	}
	return nil
}

func ownedByUsOrRoot(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && (st.Uid == 0 || int(st.Uid) == currentUID())
}

// currentUID is a var so a test can be somebody else without being root.
var currentUID = os.Geteuid
