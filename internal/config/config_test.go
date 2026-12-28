package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnvOverrides(t *testing.T) {
	t.Setenv("FRG_SSH_LISTEN", ":2222")
	t.Setenv("FRG_HTTP_LISTEN", ":8080")
	t.Setenv("FRG_SSH_PUBLIC_ADDR", "git.example.com:2222")
	t.Setenv("FRG_HTTP_PUBLIC_URL", "https://git.example.com/")
	t.Setenv("FRG_ANONYMOUS_READ", "false")
	t.Setenv("FRG_CI_STALE_SECONDS", "30")
	t.Setenv("FRG_SSH_IDLE_TIMEOUT", "600")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.SSH.Listen != ":2222" || c.HTTP.Listen != ":8080" || c.SSH.PublicAddr != "git.example.com:2222" ||
		c.HTTP.PublicURL != "https://git.example.com" || c.AnonymousRead || c.CI.StaleSeconds != 30 || c.SSH.IdleTimeout != 600 {
		t.Fatalf("overrides not applied: %+v", c)
	}
}

func TestEnvBadValues(t *testing.T) {
	t.Setenv("FRG_ANONYMOUS_READ", "nope")
	t.Setenv("FRG_CI_MAX_ARTIFACT_MB", "lots")
	_, err := Load("")
	if err == nil || !strings.Contains(err.Error(), "FRG_ANONYMOUS_READ") || !strings.Contains(err.Error(), "FRG_CI_MAX_ARTIFACT_MB") {
		t.Fatalf("want both bad values reported, got %v", err)
	}
}

func TestSSHAddrIPv6(t *testing.T) {
	cases := []struct {
		addr     string
		cloneURL string
		sshCmd   string
	}{
		{"git.example.com:23231", "ssh://git.example.com:23231/a/b.git", "ssh -p 23231 git.example.com"},
		{"git.example.com:22", "ssh://git.example.com/a/b.git", "ssh git.example.com"},
		{"git.example.com", "ssh://git.example.com/a/b.git", "ssh git.example.com"},
		{"[::1]:23231", "ssh://[::1]:23231/a/b.git", "ssh -p 23231 ::1"},
		{"[2001:db8::1]:22", "ssh://[2001:db8::1]/a/b.git", "ssh 2001:db8::1"},
		{"[2001:db8::1]", "ssh://[2001:db8::1]/a/b.git", "ssh 2001:db8::1"},
		{"2001:db8::1", "ssh://[2001:db8::1]/a/b.git", "ssh 2001:db8::1"},
	}
	for _, tc := range cases {
		c := Default()
		c.SSH.PublicAddr = tc.addr
		if got := c.SSHCloneURL("a/b"); got != tc.cloneURL {
			t.Errorf("SSHCloneURL(%q) = %q, want %q", tc.addr, got, tc.cloneURL)
		}
		if got := c.SSHCommand(); got != tc.sshCmd {
			t.Errorf("SSHCommand(%q) = %q, want %q", tc.addr, got, tc.sshCmd)
		}
	}
}

func TestConfigFile(t *testing.T) {
	dir := t.TempDir()
	load := func(content string) (*Config, error) {
		p := filepath.Join(dir, "frg.yaml")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml")); err == nil || !strings.Contains(err.Error(), "missing.yaml") {
		t.Errorf("missing file: %v", err)
	}
	for _, bad := range []string{"anonymous_reed: false\n", "ssh:\n  listne: ':1'\n"} {
		if _, err := load(bad); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("unknown key in %q: %v", bad, err)
		}
	}
	for _, empty := range []string{"", "# only a comment\n"} {
		if _, err := load(empty); err != nil {
			t.Errorf("empty file %q: %v", empty, err)
		}
	}
	if c, err := load("anonymous_read: false\n"); err != nil || c.AnonymousRead {
		t.Errorf("valid file: %+v, %v", c, err)
	}
	if _, err := load("ci:\n  keep_log_days: -1\n"); err == nil {
		t.Error("negative number of days accepted")
	}
	if c, err := load("ci:\n  keep_log_days: 0\n  max_repo_artifacts_mb: 5\n"); err != nil || c.CI.KeepLogDays != 0 || c.CI.MaxRepoArtifactsMB != 5 || c.CI.KeepArtifactDays != ByInstallation {
		t.Errorf("limits that are given and that aren't: %+v, %v", c, err)
	}
	if _, err := load(Example); err != nil {
		t.Errorf("the example of `frg config`: %v", err)
	}
}

func TestRunnerPolicy(t *testing.T) {
	t.Setenv("FRG_ALLOW_FIRST_ADMIN", "true")
	t.Setenv("FRG_CI_RUNNER_REPOS", `{"builder":["alice/app"]}`)
	cfg, err := Load("")
	if err != nil || !cfg.AllowFirstAdmin || strings.Join(cfg.CI.RunnerRepos["builder"], ",") != "alice/app" {
		t.Fatalf("config: %v, %v", cfg, err)
	}
	t.Setenv("FRG_CI_RUNNER_REPOS", `{"builder":["*"]}`)
	if cfg, err := Load(""); err != nil || strings.Join(cfg.CI.RunnerRepos["builder"], ",") != "*" {
		t.Fatalf("every repository: %v", err)
	}
	for _, bad := range []string{"null", "oops", `{"builder":[]}`, `{"builder":["alice/*"]}`, `{"builder":["*/app"]}`, `{"builder":["**"]}`} {
		t.Setenv("FRG_CI_RUNNER_REPOS", bad)
		if _, err := Load(""); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestMetricsToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Metrics.Enabled || cfg.Metrics.Token != "" {
		t.Fatalf("metrics should be off by default: %+v", cfg.Metrics)
	}
	tokFile := write("good.token", "  0123456789abcdef0123456789abcdef\n")
	cfgFile := write("frg.yaml", "metrics:\n  enabled: true\n  token_file: "+tokFile+"\n")
	cfg, err = Load(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Metrics.Enabled || cfg.Metrics.Token != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("token from file: %+v", cfg.Metrics)
	}
	t.Setenv("FRG_METRICS_TOKEN", "override-token-0123456789abcdef")
	cfg, err = Load(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Metrics.Token != "override-token-0123456789abcdef" {
		t.Fatalf("env override: %q", cfg.Metrics.Token)
	}
	t.Setenv("FRG_METRICS_TOKEN", "short")
	if _, err := Load(cfgFile); err == nil {
		t.Error("accepted short token")
	}
	t.Setenv("FRG_METRICS_TOKEN", "")
	emptyFile := write("empty.token", "   \n")
	t.Setenv("FRG_METRICS_TOKEN_FILE", emptyFile)
	if _, err := Load(""); err == nil {
		t.Error("accepted empty token file")
	}
	t.Setenv("FRG_METRICS_TOKEN_FILE", filepath.Join(dir, "missing.token"))
	if _, err := Load(""); err == nil {
		t.Error("accepted missing token file")
	}
}

func TestPackageQuotaAndRetentionConfig(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Packages.MaxOwnerBytes != 0 || c.Packages.MaxTotalBytes != 0 || c.Packages.KeepDays != 0 || c.Packages.KeepVersions != 0 {
		t.Fatalf("defaults should be 0 for backward compatibility: %+v", c.Packages)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "frg.yaml")
	yamlCfg := "packages:\n  max_owner_bytes: 1048576\n  max_total_bytes: 10485760\n  keep_days: 30\n  keep_versions: 5\n"
	if err := os.WriteFile(p, []byte(yamlCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Packages.MaxOwnerBytes != 1048576 || c.Packages.MaxTotalBytes != 10485760 || c.Packages.KeepDays != 30 || c.Packages.KeepVersions != 5 {
		t.Fatalf("yaml values: %+v", c.Packages)
	}

	t.Setenv("FRG_PACKAGES_MAX_OWNER_BYTES", "2097152")
	t.Setenv("FRG_PACKAGES_MAX_TOTAL_BYTES", "20971520")
	t.Setenv("FRG_PACKAGES_KEEP_DAYS", "14")
	t.Setenv("FRG_PACKAGES_KEEP_VERSIONS", "3")
	c, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Packages.MaxOwnerBytes != 2097152 || c.Packages.MaxTotalBytes != 20971520 || c.Packages.KeepDays != 14 || c.Packages.KeepVersions != 3 {
		t.Fatalf("env overrides: %+v", c.Packages)
	}

	t.Setenv("FRG_PACKAGES_MAX_OWNER_BYTES", "-1")
	if _, err := Load(""); err == nil {
		t.Error("accepted negative FRG_PACKAGES_MAX_OWNER_BYTES")
	}

	t.Setenv("FRG_PACKAGES_MAX_OWNER_BYTES", "")
	t.Setenv("FRG_PACKAGES_MAX_TOTAL_BYTES", "")
	t.Setenv("FRG_PACKAGES_KEEP_DAYS", "")
	t.Setenv("FRG_PACKAGES_KEEP_VERSIONS", "")
	badYAML := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badYAML, []byte("packages:\n  keep_days: -5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badYAML); err == nil {
		t.Error("accepted negative packages.keep_days in yaml")
	}
}

func TestSMTPConfig(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SMTP.Enabled || cfg.SMTP.Port != 587 || cfg.SMTP.TLS != "starttls" {
		t.Fatalf("unexpected defaults: %+v", cfg.SMTP)
	}

	dir := t.TempDir()
	load := func(y string) (*Config, error) {
		p := filepath.Join(dir, "frg.yaml")
		if err := os.WriteFile(p, []byte(y), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}

	// Enabled without host or from fails
	if _, err := load("smtp:\n  enabled: true\n"); err == nil || !strings.Contains(err.Error(), "smtp.host") {
		t.Errorf("missing host: %v", err)
	}
	if _, err := load("smtp:\n  enabled: true\n  host: smtp.example.com\n"); err == nil || !strings.Contains(err.Error(), "smtp.from") {
		t.Errorf("missing from: %v", err)
	}
	if _, err := load("smtp:\n  enabled: true\n  host: smtp.example.com\n  from: not-an-email\n"); err == nil || !strings.Contains(err.Error(), "smtp.from") {
		t.Errorf("invalid from: %v", err)
	}
	if _, err := load("smtp:\n  enabled: true\n  host: smtp.example.com\n  from: a@example.com\n  port: 70000\n"); err == nil || !strings.Contains(err.Error(), "smtp.port") {
		t.Errorf("invalid port: %v", err)
	}
	if _, err := load("smtp:\n  tls: bogus\n"); err == nil || !strings.Contains(err.Error(), "smtp.tls") {
		t.Errorf("invalid tls: %v", err)
	}

	// Valid YAML + env overrides
	cfg, err = load("smtp:\n  enabled: true\n  host: mail.example.com\n  port: 465\n  username: u\n  password: p\n  from: \"FRG <noreply@example.com>\"\n  tls: tls\n")
	if err != nil {
		t.Fatalf("valid smtp config: %v", err)
	}
	if !cfg.SMTP.Enabled || cfg.SMTP.Host != "mail.example.com" || cfg.SMTP.Port != 465 || cfg.SMTP.Username != "u" || cfg.SMTP.Password != "p" || cfg.SMTP.From != "FRG <noreply@example.com>" || cfg.SMTP.TLS != "tls" {
		t.Fatalf("parsed smtp: %+v", cfg.SMTP)
	}

	t.Setenv("FRG_SMTP_ENABLED", "true")
	t.Setenv("FRG_SMTP_HOST", "127.0.0.1")
	t.Setenv("FRG_SMTP_PORT", "2525")
	t.Setenv("FRG_SMTP_FROM", "bot@example.com")
	t.Setenv("FRG_SMTP_TLS", "none")
	cfg, err = Load("")
	if err != nil {
		t.Fatalf("env smtp config: %v", err)
	}
	if !cfg.SMTP.Enabled || cfg.SMTP.Host != "127.0.0.1" || cfg.SMTP.Port != 2525 || cfg.SMTP.From != "bot@example.com" || cfg.SMTP.TLS != "none" {
		t.Fatalf("env smtp: %+v", cfg.SMTP)
	}
}

func TestCIDebugConfig(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.CI.AllowDebug || c.CI.DebugMaxMinutes != 30 || c.CI.DebugMaxSessions != 4 {
		t.Fatalf("unexpected defaults: %+v", c.CI)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "frg.yaml")
	if err := os.WriteFile(p, []byte("ci:\n  allow_debug: true\n  debug_max_minutes: 15\n  debug_max_sessions: 8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !c.CI.AllowDebug || c.CI.DebugMaxMinutes != 15 || c.CI.DebugMaxSessions != 8 {
		t.Fatalf("yaml values: %+v", c.CI)
	}

	t.Setenv("FRG_CI_ALLOW_DEBUG", "false")
	t.Setenv("FRG_CI_DEBUG_MAX_MINUTES", "45")
	t.Setenv("FRG_CI_DEBUG_MAX_SESSIONS", "12")
	c, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.CI.AllowDebug || c.CI.DebugMaxMinutes != 45 || c.CI.DebugMaxSessions != 12 {
		t.Fatalf("env overrides: %+v", c.CI)
	}

	for _, tc := range []struct{ key, val string }{
		{"FRG_CI_DEBUG_MAX_MINUTES", "0"},
		{"FRG_CI_DEBUG_MAX_MINUTES", "61"},
		{"FRG_CI_DEBUG_MAX_SESSIONS", "0"},
		{"FRG_CI_DEBUG_MAX_SESSIONS", "65"},
	} {
		t.Run(tc.key+"="+tc.val, func(t *testing.T) {
			t.Setenv("FRG_CI_DEBUG_MAX_MINUTES", "30")
			t.Setenv("FRG_CI_DEBUG_MAX_SESSIONS", "4")
			t.Setenv(tc.key, tc.val)
			if _, err := Load(""); err == nil {
				t.Errorf("accepted invalid %s=%s", tc.key, tc.val)
			}
		})
	}
}
