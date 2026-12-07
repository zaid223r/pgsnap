package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// configName is the per-project settings file, looked for in the working
// directory and its parents.
const configName = ".pgsnap.toml"

// config is a project's settings. The file is a small subset of TOML:
// key = "string" lines and # comments.
type config struct {
	Database string `json:"database,omitempty"`
	Project  string `json:"project,omitempty"`
	URL      string `json:"url,omitempty"`
	EnvFile  string `json:"env_file,omitempty"`
	// Dir is the directory holding the file; env_file is relative to it.
	Dir string `json:"dir,omitempty"`
}

// findConfig returns the nearest config file at or above dir, nil if none.
func findConfig(dir string) (*config, error) {
	for {
		c, err := readConfig(filepath.Join(dir, configName))
		if c != nil || err != nil {
			return c, err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, nil
		}
		dir = parent
	}
}

// readConfig reads one config file, nil if it doesn't exist.
func readConfig(path string) (*config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c, err := parseConfig(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Dir = filepath.Dir(path)
	return &c, nil
}

func parseConfig(data string) (config, error) {
	var c config
	for i, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return c, fmt.Errorf("line %d: want key = \"value\"", i+1)
		}
		key = strings.TrimSpace(key)
		v, rest, err := parseString(strings.TrimSpace(val))
		if err == nil && rest != "" && rest[0] != '#' {
			err = errors.New("unexpected text after the value")
		}
		if err != nil {
			return c, fmt.Errorf("line %d: %w", i+1, err)
		}
		switch key {
		case "database":
			c.Database = v
		case "project":
			c.Project = v
		case "url":
			c.URL = v
		case "env_file":
			c.EnvFile = v
		default:
			return c, fmt.Errorf("line %d: unknown setting %q (known: database, project, url, env_file)", i+1, key)
		}
	}
	return c, nil
}

// parseString reads a quoted TOML string from the start of s and returns
// it with the rest of s, trimmed.
func parseString(s string) (string, string, error) {
	if s == "" || (s[0] != '"' && s[0] != '\'') {
		return "", "", errors.New(`values must be quoted, like database = "shop"`)
	}
	q := s[0]
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == q:
			return b.String(), strings.TrimSpace(s[i+1:]), nil
		case ch == '\\' && q == '"' && i+1 < len(s):
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case '"', '\\':
				b.WriteByte(s[i])
			default:
				return "", "", fmt.Errorf("unsupported escape \\%c", s[i])
			}
		default:
			b.WriteByte(ch)
		}
	}
	return "", "", errors.New("unterminated string")
}

// quote writes s as a TOML basic string.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`).Replace(s) + `"`
}

// envFileVars reads the connection variables from the config's env_file.
func (c *config) envFileVars() (map[string]string, error) {
	if c == nil || c.EnvFile == "" {
		return nil, nil
	}
	path := c.EnvFile
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.Dir, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("env_file in %s: %w", configName, err)
	}
	defer f.Close()
	return parseEnv(f)
}

// parseEnv reads a dotenv file: KEY=value lines, optionally prefixed with
// 'export', with values bare, 'single quoted' or "double quoted".
func parseEnv(f io.Reader) (map[string]string, error) {
	vars := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if val != "" && (val[0] == '"' || val[0] == '\'') {
			if v, _, err := parseString(val); err == nil {
				val = v
			}
		} else if i := strings.Index(val, " #"); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		vars[key] = val
	}
	return vars, sc.Err()
}

// withoutPassword drops the password from a connection URL, so it can go in
// a file that may be committed. ok is false for what isn't a URL.
func withoutPassword(s string) (string, bool) {
	u, err := url.Parse(normalizeURL(s))
	if err != nil || u.Scheme != "postgres" {
		return "", false
	}
	if u.User != nil {
		u.User = url.User(u.User.Username())
	}
	q := u.Query()
	q.Del("password")
	u.RawQuery = q.Encode()
	return u.String(), true
}
