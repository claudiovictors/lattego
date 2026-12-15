package latte

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

// ConfigStore holds configuration values loaded from .env and .toml files.
//
// TOML keys are flattened with dots ("app.version") and also exposed in upper
// snake case ("APP_VERSION"), so both styles work with App.Env.
type ConfigStore struct {
	mu      sync.RWMutex
	values  map[string]string
	rawTOML []byte
}

func newConfigStore() *ConfigStore {
	return &ConfigStore{values: make(map[string]string)}
}

// LoadConfig loads a .env or .toml file into the App's ConfigStore.
// The format is detected from the file name: ".toml" files are parsed as TOML;
// ".env", ".env.local", ".env.production" and files without extension as dotenv.
func (a *App) LoadConfig(path string) error {
	base := filepath.Base(path)
	ext := strings.ToLower(filepath.Ext(path))
	switch {
	case ext == ".toml":
		return a.loadTOML(path)
	case ext == ".env", ext == "", strings.HasPrefix(base, ".env"):
		return a.loadDotEnv(path)
	default:
		return fmt.Errorf("latte: unsupported config extension %q (expected .env or .toml)", ext)
	}
}

// loadDotEnv parses a dotenv file. Values are also exported to the process
// environment, but existing OS variables are never overwritten.
func (a *App) loadDotEnv(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	parsed, err := parseDotEnv(data)
	if err != nil {
		return fmt.Errorf("latte: parse %q: %w", path, err)
	}

	a.envStore.mu.Lock()
	defer a.envStore.mu.Unlock()
	for k, v := range parsed {
		a.envStore.values[k] = v
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
	return nil
}

// loadTOML parses a TOML file and keeps the raw bytes for BindConfig.
func (a *App) loadTOML(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	rawMap := make(map[string]any)
	if _, err := toml.Decode(string(data), &rawMap); err != nil {
		return fmt.Errorf("latte: parse toml %q: %w", path, err)
	}

	flat := make(map[string]string)
	flattenConfigMap("", rawMap, flat)

	a.envStore.mu.Lock()
	defer a.envStore.mu.Unlock()
	a.envStore.rawTOML = data
	for k, v := range flat {
		a.envStore.values[k] = v
		upperKey := strings.ToUpper(strings.ReplaceAll(k, ".", "_"))
		if _, exists := flat[upperKey]; !exists {
			a.envStore.values[upperKey] = v
		}
	}
	return nil
}

// BindConfig decodes the last loaded TOML file into dst (a pointer to a struct).
//
//	var cfg struct{ App struct{ Name string } }
//	err := app.BindConfig(&cfg)
func (a *App) BindConfig(dst any) error {
	a.envStore.mu.RLock()
	raw := a.envStore.rawTOML
	a.envStore.mu.RUnlock()
	if len(raw) == 0 {
		return fmt.Errorf("latte: no TOML config loaded")
	}
	_, err := toml.Decode(string(raw), dst)
	return err
}

// lookupEnv reports whether key is set in the OS environment or a loaded config file.
func (a *App) lookupEnv(key string) (string, bool) {
	if v, ok := os.LookupEnv(key); ok {
		return v, true
	}
	a.envStore.mu.RLock()
	v, ok := a.envStore.values[key]
	a.envStore.mu.RUnlock()
	return v, ok
}

// Env returns a configuration value. Lookup order: OS environment, then
// loaded .env/.toml values, then the optional default.
//
// Read values you need on every request once at startup and keep them in a
// variable; Env is cheap, but a local variable is cheaper.
func (a *App) Env(key string, defaultVal ...string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	a.envStore.mu.RLock()
	v, ok := a.envStore.values[key]
	a.envStore.mu.RUnlock()
	if ok {
		return v
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return ""
}

// EnvInt returns an integer configuration value, or the optional default (or 0).
func (a *App) EnvInt(key string, defaultVal ...int) int {
	if raw := a.Env(key); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return 0
}

// EnvFloat returns a float64 configuration value, or the optional default (or 0).
func (a *App) EnvFloat(key string, defaultVal ...float64) float64 {
	if raw := a.Env(key); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return 0
}

// EnvBool returns a boolean configuration value, or the optional default (or false).
func (a *App) EnvBool(key string, defaultVal ...bool) bool {
	if raw := a.Env(key); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return false
}

// flattenConfigMap turns nested TOML tables into dotted keys; arrays become comma-separated values.
func flattenConfigMap(prefix string, src map[string]any, dst map[string]string) {
	for k, v := range src {
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		switch val := v.(type) {
		case map[string]any:
			flattenConfigMap(fullKey, val, dst)
		case []any:
			parts := make([]string, 0, len(val))
			for _, item := range val {
				parts = append(parts, fmt.Sprint(item))
			}
			dst[fullKey] = strings.Join(parts, ",")
		default:
			dst[fullKey] = fmt.Sprint(val)
		}
	}
}

// parseDotEnv supports comments, "export KEY=VALUE", single quotes (literal),
// double quotes (escapes + ${VAR}) and unquoted values with inline comments.
func parseDotEnv(data []byte) (map[string]string, error) {
	out := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20) // allow lines up to 1 MB (certificates, keys)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		out[key] = parseDotEnvValue(strings.TrimSpace(line[eq+1:]), out)
	}
	return out, scanner.Err()
}

func parseDotEnvValue(raw string, known map[string]string) string {
	if raw == "" {
		return ""
	}

	// Single-quoted: literal, no escapes or interpolation.
	if raw[0] == '\'' {
		if end := strings.IndexByte(raw[1:], '\''); end != -1 {
			return raw[1 : 1+end]
		}
		return raw[1:]
	}

	// Double-quoted: escape sequences and ${VAR} expansion.
	if raw[0] == '"' {
		var sb strings.Builder
		escaped := false
		for i := 1; i < len(raw); i++ {
			ch := raw[i]
			if escaped {
				switch ch {
				case 'n':
					sb.WriteByte('\n')
				case 'r':
					sb.WriteByte('\r')
				case 't':
					sb.WriteByte('\t')
				default:
					sb.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				break
			}
			sb.WriteByte(ch)
		}
		return expandEnvVars(sb.String(), known)
	}

	// Unquoted: strip an inline comment that starts with '#' after whitespace.
	for i := 0; i < len(raw); i++ {
		if raw[i] == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
			raw = strings.TrimSpace(raw[:i])
			break
		}
	}
	return expandEnvVars(raw, known)
}

// expandEnvVars replaces $VAR and ${VAR} using the OS environment first, then keys defined earlier in the file.
func expandEnvVars(s string, known map[string]string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	return os.Expand(s, func(name string) string {
		if v, ok := os.LookupEnv(name); ok {
			return v
		}
		return known[name]
	})
}
