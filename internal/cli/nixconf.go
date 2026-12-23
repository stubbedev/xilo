package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/narinfo"
	"github.com/stubbedev/xilo/internal/push"
)

const (
	blockStart = "# >>> xilo (managed) — edit via `xilo use`"
	blockEnd   = "# <<< xilo"

	settingSubstituters = "extra-substituters"
	settingTrustedKeys  = "extra-trusted-public-keys"
	keyRecord           = "# key of "

	nixConfName = "nix.conf"

	nixConfMode os.FileMode = 0o644
)

// cacheAddr is one cache on one server, as `xilo use` names it.
type cacheAddr struct{ base, host, account, cache string }

func newCacheAddr(server, ref string) (cacheAddr, error) {
	id, ok := parseServer(server)
	if !ok {
		return cacheAddr{}, fmt.Errorf("server URL %q has no host", server)
	}
	account, cache := splitRef(ref)
	return cacheAddr{base: strings.TrimRight(server, "/"), host: id.host, account: account, cache: cache}, nil
}

func (a cacheAddr) substituter() string { return api.CacheURL(a.base, a.account+"/"+a.cache) }

func (a cacheAddr) namesKey(key string) bool {
	name := narinfo.KeyName(key)
	return name == a.cache || narinfo.IsCacheKeyName(name, a.host, a.account, a.cache)
}

// managedBlock is the part of nix.conf xilo owns. nix.conf itself does not say
// which key came with which substituter, so the block records it: a key has to
// go when its cache does, or when the cache rotates to another one.
type managedBlock struct {
	caches []managedCache
	// Keys from a block older than the records, claimed by name.
	unrecorded []string
}

type managedCache struct{ substituter, key string }

func (b *managedBlock) drop(a cacheAddr) {
	b.caches = slices.DeleteFunc(b.caches, func(c managedCache) bool { return c.substituter == a.substituter() })
	b.unrecorded = slices.DeleteFunc(b.unrecorded, a.namesKey)
}

func (b *managedBlock) set(a cacheAddr, key string) {
	i := slices.IndexFunc(b.caches, func(c managedCache) bool { return c.substituter == a.substituter() })
	b.unrecorded = slices.DeleteFunc(b.unrecorded, func(k string) bool { return k == key || a.namesKey(k) })
	entry := managedCache{a.substituter(), key}
	if i < 0 {
		b.caches = append(b.caches, entry)
		return
	}
	b.caches[i] = entry
}

func (b *managedBlock) substituters() []string {
	out := make([]string, 0, len(b.caches))
	for _, c := range b.caches {
		out = append(out, c.substituter)
	}
	return out
}

func (b *managedBlock) keys() []string {
	out := slices.Clone(b.unrecorded)
	for _, c := range b.caches {
		if c.key != "" && !slices.Contains(out, c.key) {
			out = append(out, c.key)
		}
	}
	return out
}

func (b *managedBlock) String() string {
	var s strings.Builder
	s.WriteString(blockStart + "\n")
	for _, c := range b.caches {
		if c.key != "" {
			s.WriteString(keyRecord + c.substituter + " " + c.key + "\n")
		}
	}
	s.WriteString(settingSubstituters + " = " + strings.Join(b.substituters(), " ") + "\n")
	s.WriteString(settingTrustedKeys + " = " + strings.Join(b.keys(), " ") + "\n")
	s.WriteString(blockEnd)
	return s.String()
}

func parseManagedBlock(content string) managedBlock {
	var subs, keys []string
	recorded := map[string]string{}
	inBlock := false
	for line := range strings.SplitSeq(content, "\n") {
		record, isRecord := strings.CutPrefix(line, keyRecord)
		switch {
		case strings.HasPrefix(line, blockStart):
			inBlock = true
		case strings.HasPrefix(line, blockEnd):
			inBlock = false
		case !inBlock:
		case isRecord:
			if sub, key, ok := strings.Cut(strings.TrimSpace(record), " "); ok {
				recorded[sub] = key
			}
		case strings.HasPrefix(line, settingSubstituters):
			subs = append(subs, fields(line)...)
		case strings.HasPrefix(line, settingTrustedKeys):
			keys = append(keys, fields(line)...)
		}
	}
	var b managedBlock
	claimed := map[string]bool{}
	for _, sub := range subs {
		c := managedCache{substituter: sub}
		if key := recorded[sub]; slices.Contains(keys, key) {
			c.key = key
			claimed[key] = true
		}
		b.caches = append(b.caches, c)
	}
	b.unrecorded = slices.DeleteFunc(keys, func(k string) bool { return claimed[k] })
	return b
}

// fields returns the space-separated values after "key =".
func fields(line string) []string {
	_, val, ok := strings.Cut(line, "=")
	if !ok {
		return nil
	}
	return strings.Fields(val)
}

func replaceManagedBlock(content string, b managedBlock) string {
	var out []string
	inBlock, replaced := false, false
	for line := range strings.SplitSeq(content, "\n") {
		switch {
		case strings.HasPrefix(line, blockStart):
			inBlock, replaced = true, true
			out = append(out, b.String())
		case strings.HasPrefix(line, blockEnd):
			inBlock = false
		case !inBlock:
			out = append(out, line)
		}
	}
	result := strings.TrimRight(strings.Join(out, "\n"), "\n")
	if !replaced {
		if result != "" {
			result += "\n"
		}
		result += b.String()
	}
	return result + "\n"
}

func nixConfPath() string { return filepath.Join(configDir(), "nix", nixConfName) }

func addToNixConf(a cacheAddr, key string) error {
	content, err := readIfExists(nixConfPath())
	if err != nil {
		return err
	}
	b := parseManagedBlock(content)
	b.set(a, key)
	return writeNixConf(content, b)
}

func removeFromNixConf(a cacheAddr) error {
	content, err := readIfExists(nixConfPath())
	if err != nil || content == "" {
		return err
	}
	b := parseManagedBlock(content)
	b.drop(a)
	return writeNixConf(content, b)
}

func writeNixConf(content string, b managedBlock) error {
	path := nixConfPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return push.WriteFileAtomic(path, []byte(replaceManagedBlock(content, b)), nixConfMode)
}

// readIfExists reads a file that is about to be rewritten: anything but its
// absence has to stop the rewrite, or it would drop what could not be read.
func readIfExists(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return string(data), nil
}
