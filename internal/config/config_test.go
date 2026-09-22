package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaultsAreValid(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the built-in defaults do not validate: %v", err)
	}
}

func TestEmbeddedExampleParsesAndValidates(t *testing.T) {
	// The starter file `tm config init` prints must actually load.
	path := writeConfig(t, Example())
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("the example config does not load: %v", err)
	}
	if cfg.Server.Listen != "127.0.0.1:8080" {
		t.Fatalf("listen = %q", cfg.Server.Listen)
	}
}

func TestLoadAppliesFileValues(t *testing.T) {
	path := writeConfig(t, `
server:
  listen: "0.0.0.0:9000"
poll:
  interval: 10s
log:
  level: debug
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != "0.0.0.0:9000" {
		t.Fatalf("listen = %q", cfg.Server.Listen)
	}
	if cfg.Poll.Interval != 10*time.Second {
		t.Fatalf("interval = %s", cfg.Poll.Interval)
	}
	// Unspecified values keep their defaults.
	if cfg.Actions.MaxBatch != 500 {
		t.Fatalf("max_batch = %d, want the default", cfg.Actions.MaxBatch)
	}
}

func TestUnknownKeyIsAnError(t *testing.T) {
	// A typo'd key must be reported, not silently defaulted.
	path := writeConfig(t, "server:\n  lisen: \"0.0.0.0:9000\"\n")
	if _, err := Load(path); err == nil {
		t.Fatal("expected an unknown key to be rejected")
	}
}

func TestMissingExplicitConfigIsAnError(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("an explicitly named missing file should be an error")
	}
}

func TestEnvironmentOverridesFile(t *testing.T) {
	path := writeConfig(t, "server:\n  listen: \"127.0.0.1:1111\"\n")
	t.Setenv("TM_SERVER_LISTEN", "0.0.0.0:2222")
	t.Setenv("TM_LOG_LEVEL", "warn")
	t.Setenv("TM_POLL_INTERVAL", "30s")
	t.Setenv("TM_METRICS_ENABLED", "false")
	t.Setenv("TM_SERVER_TRUSTED_PROXIES", "10.0.0.0/8, 192.168.0.0/16")

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != "0.0.0.0:2222" {
		t.Fatalf("listen = %q", cfg.Server.Listen)
	}
	if cfg.Log.Level != "warn" {
		t.Fatalf("level = %q", cfg.Log.Level)
	}
	if cfg.Poll.Interval != 30*time.Second {
		t.Fatalf("interval = %s", cfg.Poll.Interval)
	}
	if cfg.Metrics.Enabled {
		t.Fatal("metrics.enabled was not overridden")
	}
	if len(cfg.Server.TrustedProxies) != 2 {
		t.Fatalf("trusted_proxies = %v", cfg.Server.TrustedProxies)
	}
}

func TestValidationReportsEveryProblem(t *testing.T) {
	cfg := Default()
	cfg.Server.Listen = ""
	cfg.Poll.Interval = time.Millisecond
	cfg.Log.Level = "loud"
	cfg.Database.MaintenanceHour = 99

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation to fail")
	}
	for _, want := range []string{"server.listen", "poll.interval", "log.level", "maintenance_hour"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}

func TestTLSNeedsBothHalves(t *testing.T) {
	cfg := Default()
	cfg.Server.TLS.CertFile = "/tmp/cert.pem"
	if err := cfg.Validate(); err == nil {
		t.Fatal("a cert without a key should be rejected")
	}
	cfg.Server.TLS.KeyFile = "/tmp/key.pem"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a complete TLS pair was rejected: %v", err)
	}
	if !cfg.Server.TLS.Enabled() {
		t.Fatal("TLS should report as enabled")
	}
}

func TestBasePathIsNormalised(t *testing.T) {
	cfg := Default()
	cfg.Server.BasePath = "/tm/"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.BasePath != "/tm" {
		t.Fatalf("base_path = %q, want /tm", cfg.Server.BasePath)
	}
}

func TestRedactedHidesTheKey(t *testing.T) {
	cfg := Default()
	cfg.Security.SecretKey = "super-secret-key-material"
	out, err := cfg.Redacted().YAML()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "super-secret") {
		t.Fatal("the secret key survived redaction")
	}
}
