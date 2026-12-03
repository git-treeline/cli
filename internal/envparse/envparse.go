package envparse

import (
	"bufio"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const keyPattern = `[A-Za-z_][A-Za-z0-9_]*`

var (
	lineRE = regexp.MustCompile(`^(?:export\s+)?(` + keyPattern + `)=(.*)$`)
	keyRE  = regexp.MustCompile(`^` + keyPattern + `$`)
)

// ValidKey reports whether key is a name Parse reads as an entry's key.
func ValidKey(key string) bool {
	return keyRE.MatchString(key)
}

// Assignment reports whether Parse would read line as an entry. It returns
// the key and the text before it — indentation and any "export " — so an
// editor can rewrite the assignment without disturbing how it was written.
func Assignment(line string) (prefix, key string, ok bool) {
	body := strings.TrimLeftFunc(line, unicode.IsSpace)
	loc := lineRE.FindStringSubmatchIndex(strings.TrimSpace(body))
	if loc == nil {
		return "", "", false
	}
	indent := len(line) - len(body)
	return line[:indent+loc[2]], body[loc[2]:loc[3]], true
}

// Entry represents a single key=value pair from an env file.
type Entry struct {
	Key string
	Val string
}

// ParseFile reads an env file and returns all key=value entries,
// skipping blank lines and comments.
func ParseFile(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return Parse(f)
}

// Parse reads key=value entries from r, skipping blank lines and comments.
func Parse(r io.Reader) ([]Entry, error) {
	var entries []Entry
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := lineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		entries = append(entries, Entry{Key: m[1], Val: StripQuotes(m[2])})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

// StripQuotes removes surrounding single or double quotes from an env value.
func StripQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if s[0] == '"' && s[len(s)-1] == '"' {
			if u, err := strconv.Unquote(s); err == nil {
				return u
			}
		}
		if s[0] == '\'' && s[len(s)-1] == '\'' {
			return strings.ReplaceAll(s[1:len(s)-1], `\'`, `'`)
		}
	}
	return s
}
