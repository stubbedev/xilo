package cli

import (
	"errors"
	"fmt"
	neturl "net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/stubbedev/xilo/internal/push"
)

const (
	netrcMachine = "machine"
	netrcMacdef  = "macdef"

	secretFileMode os.FileMode = 0o600
)

func netrcPath() string { return filepath.Join(os.Getenv("HOME"), ".netrc") }

// updateNetrc makes token the credential for server's host. The entry goes
// first: readers take the first match, and nothing after a "default" entry is
// ever reached.
func updateNetrc(server, token string) error {
	u, err := neturl.Parse(server)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("server URL %q has no host", server)
	}
	if strings.ContainsFunc(token, unicode.IsSpace) {
		return errors.New("a token with whitespace in it cannot be written to netrc")
	}
	path := netrcPath()
	content, err := readIfExists(path)
	if err != nil {
		return err
	}
	entry := fmt.Sprintf("%s %s login xilo password %s\n", netrcMachine, u.Hostname(), token)
	return push.WriteFileAtomic(path, []byte(entry+withoutNetrcMachines(content, u.Hostname(), u.Host)), secretFileMode)
}

func withoutNetrcMachines(content string, hosts ...string) string {
	var out strings.Builder
	kept := 0
	for _, e := range netrcEntries(content) {
		if !slices.Contains(hosts, e.host) {
			continue
		}
		out.WriteString(content[kept:e.start])
		kept = e.end
		if rest := strings.TrimLeft(content[kept:], " \t\r"); strings.HasPrefix(rest, "\n") {
			kept = len(content) - len(rest) + 1
		}
	}
	out.WriteString(content[kept:])
	return out.String()
}

func hasNetrcMachine(content, host string) bool {
	return slices.ContainsFunc(netrcEntries(content), func(e netrcEntry) bool { return e.host == host })
}

type netrcEntry struct {
	host       string
	start, end int
}

// netrcEntries locates the machine entries of a netrc file by their bytes, each
// from its keyword to its last value.
func netrcEntries(content string) []netrcEntry {
	var out []netrcEntry
	tokens := netrcTokens(content)
	for i := 0; i < len(tokens); i++ {
		if content[tokens[i].start:tokens[i].end] != netrcMachine || i+1 == len(tokens) {
			continue
		}
		e := netrcEntry{host: content[tokens[i+1].start:tokens[i+1].end], start: tokens[i].start, end: tokens[i+1].end}
		i++
		for i+2 < len(tokens) && isNetrcField(content[tokens[i+1].start:tokens[i+1].end]) {
			i += 2
			e.end = tokens[i].end
		}
		out = append(out, e)
	}
	return out
}

func isNetrcField(word string) bool {
	return word == "login" || word == "password" || word == "account"
}

type span struct{ start, end int }

// netrcTokens splits a netrc file into words, leaving out comment lines and the
// free text of macro definitions, which runs to the next blank line.
func netrcTokens(content string) []span {
	var out []span
	offset, inMacro := 0, false
	for line := range strings.Lines(content) {
		at := offset
		offset += len(line)
		text := strings.TrimSpace(line)
		if inMacro {
			inMacro = text != ""
			continue
		}
		if strings.HasPrefix(text, "#") {
			continue
		}
		for i := 0; i < len(line); {
			if strings.IndexByte(" \t\r\n", line[i]) >= 0 {
				i++
				continue
			}
			end := netrcWordEnd(line, i)
			out = append(out, span{at + i, at + end})
			if line[i:end] == netrcMacdef {
				inMacro = true
				break
			}
			i = end
		}
	}
	return out
}

// netrcWordEnd finds the end of the word at i. curl reads a value in double
// quotes, with backslash escapes, as one word.
func netrcWordEnd(line string, i int) int {
	if line[i] != '"' {
		if n := strings.IndexAny(line[i:], " \t\r\n"); n >= 0 {
			return i + n
		}
		return len(line)
	}
	for j := i + 1; j < len(line); j++ {
		switch line[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(line)
}
