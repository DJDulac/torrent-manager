// Package config loads the bootstrap tier of configuration: the settings
// that must be known before the process can start. Operational state
// (instances, trackers, Prowlarr) lives in the database instead.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the whole bootstrap tier. Every field has a working default,
// so a missing file is not an error.
type Config struct {
	Server   Server   `yaml:"server"`
	Database Database `yaml:"database"`
	Security Security `yaml:"security"`
	Poll     Poll     `yaml:"poll"`
	Content  Content  `yaml:"content"`
	Actions  Actions  `yaml:"actions"`
	Log      Log      `yaml:"log"`
	Metrics  Metrics  `yaml:"metrics"`

	// Path records where this config was loaded from, for `tm config path`.
	Path string `yaml:"-"`
}

type Server struct {
	Listen         string        `yaml:"listen"`
	BasePath       string        `yaml:"base_path"`
	TrustedProxies []string      `yaml:"trusted_proxies"`
	ReadTimeout    time.Duration `yaml:"read_timeout"`
	WriteTimeout   time.Duration `yaml:"write_timeout"`
	ShutdownGrace  time.Duration `yaml:"shutdown_grace"`
	TLS            TLS           `yaml:"tls"`
}

type TLS struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// Enabled reports whether the server should terminate TLS itself.
func (t TLS) Enabled() bool { return t.CertFile != "" && t.KeyFile != "" }

type Database struct {
	Path            string        `yaml:"path"`
	BusyTimeout     time.Duration `yaml:"busy_timeout"`
	RetainSamples   time.Duration `yaml:"retain_samples"`
	RetainRollups   time.Duration `yaml:"retain_rollups"`
	RetainAudit     time.Duration `yaml:"retain_audit"`
	MaintenanceHour int           `yaml:"maintenance_hour"`
}

type Security struct {
	SecretKey      string        `yaml:"secret_key"`
	SecretKeyFile  string        `yaml:"secret_key_file"`
	SessionTTL     time.Duration `yaml:"session_ttl"`
	SessionIdleTTL time.Duration `yaml:"session_idle_ttl"`
	CookieSecure   bool          `yaml:"cookie_secure"`
	CookieSameSite string        `yaml:"cookie_same_site"`
	LoginRateLimit int           `yaml:"login_rate_limit"`
}

type Poll struct {
	Interval               time.Duration `yaml:"interval"`
	TrackerRefresh         time.Duration `yaml:"tracker_refresh"`
	Timeout                time.Duration `yaml:"timeout"`
	BackoffMin             time.Duration `yaml:"backoff_min"`
	BackoffMax             time.Duration `yaml:"backoff_max"`
	MaxConcurrentInstances int           `yaml:"max_concurrent_instances"`
}

// Content bounds the content-identity scan. It needs one
// torrents/export per infohash, so the defaults are deliberately gentle:
// the scan is never urgent, and an operator on a metered seedbox should be
// able to slow it down rather than turn it off.
type Content struct {
	Enabled      bool          `yaml:"enabled"`
	Batch        int           `yaml:"batch"`
	Interval     time.Duration `yaml:"interval"`
	IdleInterval time.Duration `yaml:"idle_interval"`
	RetryBackoff time.Duration `yaml:"retry_backoff"`
	MaxAttempts  int           `yaml:"max_attempts"`
}

type Actions struct {
	RequireDeleteConfirmation bool          `yaml:"require_delete_confirmation"`
	MaxBatch                  int           `yaml:"max_batch"`
	Timeout                   time.Duration `yaml:"timeout"`
}

type Log struct {
	Level         string `yaml:"level"`
	Format        string `yaml:"format"`
	IncludeCaller bool   `yaml:"include_caller"`
}

type Metrics struct {
	Enabled     bool   `yaml:"enabled"`
	Path        string `yaml:"path"`
	Listen      string `yaml:"listen"`
	RequireAuth bool   `yaml:"require_auth"`
}

// Default returns the configuration used when nothing is specified.
func Default() Config {
	return Config{
		Server: Server{
			Listen:        "127.0.0.1:8080",
			BasePath:      "/",
			ReadTimeout:   15 * time.Second,
			WriteTimeout:  30 * time.Second,
			ShutdownGrace: 10 * time.Second,
		},
		Database: Database{
			Path:            "./tm.db",
			BusyTimeout:     5 * time.Second,
			RetainSamples:   336 * time.Hour,
			RetainRollups:   17520 * time.Hour,
			RetainAudit:     8760 * time.Hour,
			MaintenanceHour: 4,
		},
		Security: Security{
			SessionTTL:     720 * time.Hour,
			SessionIdleTTL: 168 * time.Hour,
			CookieSecure:   true,
			CookieSameSite: "lax",
			LoginRateLimit: 5,
		},
		Poll: Poll{
			Interval:               3 * time.Second,
			TrackerRefresh:         60 * time.Second,
			Timeout:                20 * time.Second,
			BackoffMin:             time.Second,
			BackoffMax:             60 * time.Second,
			MaxConcurrentInstances: 16,
		},
		Actions: Actions{
			RequireDeleteConfirmation: true,
			MaxBatch:                  500,
			Timeout:                   60 * time.Second,
		},
		Content: Content{
			Enabled:      true,
			Batch:        20,
			Interval:     5 * time.Second,
			IdleInterval: 15 * time.Minute,
			RetryBackoff: time.Hour,
			MaxAttempts:  6,
		},
		Log:     Log{Level: "info", Format: "auto"},
		Metrics: Metrics{Enabled: true, Path: "/metrics"},
	}
}

// Locate returns the first config path that exists, following the
// documented resolution order. An empty return means "no file; defaults".
func Locate(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if p := os.Getenv("TM_CONFIG"); p != "" {
		return p
	}
	candidates := []string{"./config.yaml"}
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "torrent-manager", "config.yaml"))
	} else if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".config", "torrent-manager", "config.yaml"))
	}
	candidates = append(candidates, "/etc/torrent-manager/config.yaml")
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// Load resolves the config file, applies environment overrides and
// validates the result. An explicit path that does not exist is an error;
// an absent default path is not.
func Load(explicit string) (Config, error) {
	cfg := Default()
	path := Locate(explicit)
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			if explicit == "" && os.IsNotExist(err) {
				path = ""
			} else {
				return cfg, fmt.Errorf("reading config %s: %w", path, err)
			}
		} else {
			dec := yaml.NewDecoder(strings.NewReader(string(data)))
			dec.KnownFields(true) // a typo'd key is an error, not a silent default
			if err := dec.Decode(&cfg); err != nil {
				return cfg, fmt.Errorf("parsing config %s: %w", path, err)
			}
			cfg.Path = path
		}
	} else if explicit != "" {
		return cfg, fmt.Errorf("config file not found: %s", explicit)
	}

	applyEnv(&cfg)
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// applyEnv overlays TM_-prefixed environment variables. Only the bootstrap
// tier is overridable this way: instances are operational state.
func applyEnv(cfg *Config) {
	walk(reflect.ValueOf(cfg).Elem(), "TM")
}

func walk(v reflect.Value, prefix string) {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("yaml")
		name, _, _ := strings.Cut(tag, ",")
		if name == "-" || name == "" {
			continue
		}
		key := prefix + "_" + strings.ToUpper(name)
		fv := v.Field(i)
		if fv.Kind() == reflect.Struct && fv.Type() != reflect.TypeOf(time.Duration(0)) {
			walk(fv, key)
			continue
		}
		raw, ok := os.LookupEnv(key)
		if !ok {
			continue
		}
		setField(fv, raw)
	}
}

func setField(fv reflect.Value, raw string) {
	switch fv.Interface().(type) {
	case time.Duration:
		if d, err := time.ParseDuration(raw); err == nil {
			fv.Set(reflect.ValueOf(d))
		}
		return
	case []string:
		parts := strings.Split(raw, ",")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		fv.Set(reflect.ValueOf(parts))
		return
	}
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(raw)
	case reflect.Bool:
		if b, err := strconv.ParseBool(raw); err == nil {
			fv.SetBool(b)
		}
	case reflect.Int, reflect.Int64:
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			fv.SetInt(n)
		}
	}
}

// Validate checks the resolved configuration, reporting every problem it
// can rather than only the first.
func (c *Config) Validate() error {
	var problems []string
	if c.Server.Listen == "" {
		problems = append(problems, "server.listen must not be empty")
	}
	if !strings.HasPrefix(c.Server.BasePath, "/") {
		problems = append(problems, "server.base_path must start with /")
	}
	c.Server.BasePath = "/" + strings.Trim(c.Server.BasePath, "/")
	if c.Database.Path == "" {
		problems = append(problems, "database.path must not be empty")
	}
	if c.Database.MaintenanceHour < 0 || c.Database.MaintenanceHour > 23 {
		problems = append(problems, "database.maintenance_hour must be 0-23")
	}
	if c.Poll.Interval < time.Second {
		problems = append(problems, "poll.interval must be at least 1s")
	}
	if c.Poll.BackoffMin <= 0 || c.Poll.BackoffMax < c.Poll.BackoffMin {
		problems = append(problems, "poll.backoff_min must be > 0 and <= poll.backoff_max")
	}
	if c.Actions.MaxBatch < 1 {
		problems = append(problems, "actions.max_batch must be at least 1")
	}
	if c.Content.Batch < 1 {
		problems = append(problems, "content.batch must be at least 1")
	}
	if c.Content.Interval < time.Second {
		problems = append(problems, "content.interval must be at least 1s")
	}
	if c.Content.MaxAttempts < 1 {
		problems = append(problems, "content.max_attempts must be at least 1")
	}
	switch c.Log.Level {
	case "trace", "debug", "info", "warn", "error":
	default:
		problems = append(problems, "log.level must be one of trace|debug|info|warn|error")
	}
	switch c.Log.Format {
	case "auto", "json", "console":
	default:
		problems = append(problems, "log.format must be one of auto|json|console")
	}
	switch strings.ToLower(c.Security.CookieSameSite) {
	case "lax", "strict", "none":
	default:
		problems = append(problems, "security.cookie_same_site must be one of lax|strict|none")
	}
	if c.Security.SecretKey != "" && c.Security.SecretKeyFile != "" {
		problems = append(problems, "set at most one of security.secret_key and security.secret_key_file")
	}
	if c.Server.TLS.CertFile != "" && c.Server.TLS.KeyFile == "" ||
		c.Server.TLS.KeyFile != "" && c.Server.TLS.CertFile == "" {
		problems = append(problems, "server.tls needs both cert_file and key_file, or neither")
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

// Redacted returns a copy safe to print: secrets replaced with a marker.
func (c Config) Redacted() Config {
	if c.Security.SecretKey != "" {
		c.Security.SecretKey = "<redacted>"
	}
	return c
}

// YAML renders the config as YAML, for `tm config check`.
func (c Config) YAML() (string, error) {
	b, err := yaml.Marshal(c)
	return string(b), err
}
