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
	if c, err := load("attachments:\n  max_file_mb: 5\n"); err != nil || !c.Attachments.Enabled || c.Attachments.MaxFileMB != 5 || c.Attachments.MaxRepoMB != 2048 {
		t.Errorf("attachments: %+v, %v", c, err)
	}
	if _, err := load("attachments:\n  max_repo_mb: -1\n"); err == nil {
		t.Error("negative size of attachments accepted")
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

func TestAuthOIDCConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Disabled by default
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auth.OIDC) != 0 {
		t.Fatalf("expected OIDC off by default, got %+v", cfg.Auth.OIDC)
	}

	secFile := write("oidc.secret", "  my-secret-value \n")
	p := write("oidc.yaml", `
http:
  public_url: "https://git.example.com"
auth:
  oidc:
    - name: corp-sso
      issuer: "https://idp.example.com"
      client_id: "frg-client"
      client_secret_file: `+secFile+`
      admin_group: "admins"
`)
	cfg, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auth.OIDC) != 1 {
		t.Fatalf("providers = %d", len(cfg.Auth.OIDC))
	}
	pr := cfg.Auth.OIDC[0]
	if pr.Name != "corp-sso" || pr.DisplayName != "corp-sso" || pr.ClientSecret != "my-secret-value" ||
		pr.AutoRegisterEnabled() || pr.EffectiveGroupsClaim() != "groups" || strings.Join(pr.EffectiveScopes(), " ") != "openid profile email" {
		t.Fatalf("unexpected OIDC provider: %+v", pr)
	}

	// Env override for provider secret
	t.Setenv("FRG_AUTH_OIDC_CORP_SSO_CLIENT_SECRET", "env-override-secret")
	cfg, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.OIDC[0].ClientSecret != "env-override-secret" {
		t.Fatalf("env secret override = %q", cfg.Auth.OIDC[0].ClientSecret)
	}

	// auto_register: false works
	p2 := write("oidc_noreg.yaml", `
auth:
  oidc:
    - name: dex
      display_name: "Dex"
      issuer: "http://127.0.0.1:5556"
      client_id: "frg"
      auto_register: false
      scopes: ["email"]
`)
	cfg, err = Load(p2)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.OIDC[0].AutoRegisterEnabled() {
		t.Error("expected auto_register=false")
	}
	if strings.Join(cfg.Auth.OIDC[0].EffectiveScopes(), " ") != "openid email" {
		t.Errorf("scopes = %v", cfg.Auth.OIDC[0].EffectiveScopes())
	}

	// Invalid configs must fail
	for name, bad := range map[string]string{
		"missing name":      "auth:\n  oidc:\n    - issuer: https://idp.example.com\n      client_id: x\n",
		"reserved ldap":     "auth:\n  oidc:\n    - name: ldap\n      issuer: https://idp.example.com\n      client_id: x\n",
		"bad name chars":    "auth:\n  oidc:\n    - name: Bad/Name\n      issuer: https://idp.example.com\n      client_id: x\n",
		"duplicate name":    "auth:\n  oidc:\n    - name: sso\n      issuer: https://idp.example.com\n      client_id: x\n    - name: sso\n      issuer: https://idp2.example.com\n      client_id: y\n",
		"plaintext issuer":  "auth:\n  oidc:\n    - name: sso\n      issuer: http://idp.example.com\n      client_id: x\n",
		"bad issuer":        "auth:\n  oidc:\n    - name: sso\n      issuer: ftp://idp.example.com\n      client_id: x\n",
		"missing client_id": "auth:\n  oidc:\n    - name: sso\n      issuer: https://idp.example.com\n",
		"bad public_url":    "http:\n  public_url: ''\nauth:\n  oidc:\n    - name: sso\n      issuer: https://idp.example.com\n      client_id: x\n",
		"missing secret":    "auth:\n  oidc:\n    - name: sso\n      issuer: https://idp.example.com\n      client_id: x\n      client_secret_file: " + filepath.Join(dir, "nope") + "\n",
	} {
		bp := write(strings.ReplaceAll(name, " ", "_")+".yaml", bad)
		if _, err := Load(bp); err == nil {
			t.Errorf("OIDC %s: expected error, got nil", name)
		}
	}
}

func TestAuthLDAPConfig(t *testing.T) {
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
	if cfg.Auth.LDAP.Enabled {
		t.Fatal("expected LDAP off by default")
	}

	pwFile := write("ldap.pw", "bind-secret\n")
	p := write("ldap.yaml", `
auth:
  ldap:
    enabled: true
    url: "ldap://ldap.example.com:389"
    starttls: true
    bind_dn: "cn=bind,dc=example,dc=com"
    bind_password_file: `+pwFile+`
    user_base_dn: "ou=users,dc=example,dc=com"
`)
	cfg, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Auth.LDAP
	if !l.Enabled || !l.StartTLS || l.BindPassword != "bind-secret" || l.UserFilter != "(uid=%s)" ||
		l.UsernameAttr != "uid" || l.EmailAttr != "mail" || l.NameAttr != "cn" || l.AutoRegisterEnabled() {
		t.Fatalf("unexpected LDAP config: %+v", l)
	}

	t.Setenv("FRG_AUTH_LDAP_AUTO_REGISTER", "false")
	t.Setenv("FRG_AUTH_LDAP_BIND_PASSWORD", "env-pw")
	cfg, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.LDAP.AutoRegisterEnabled() || cfg.Auth.LDAP.BindPassword != "env-pw" {
		t.Fatalf("env overrides failed: %+v", cfg.Auth.LDAP)
	}

	// Reset env overrides before testing bad configs
	t.Setenv("FRG_AUTH_LDAP_AUTO_REGISTER", "")
	t.Setenv("FRG_AUTH_LDAP_BIND_PASSWORD", "")
	for name, bad := range map[string]string{
		"plaintext":        "auth:\n  ldap:\n    enabled: true\n    url: ldap://ldap.local\n    user_base_dn: ou=u,dc=x\n",
		"missing url":      "auth:\n  ldap:\n    enabled: true\n    user_base_dn: ou=u,dc=x\n",
		"bad scheme":       "auth:\n  ldap:\n    enabled: true\n    url: http://ldap.local\n    user_base_dn: ou=u,dc=x\n",
		"starttls+ldaps":   "auth:\n  ldap:\n    enabled: true\n    url: ldaps://ldap.local\n    starttls: true\n    user_base_dn: ou=u,dc=x\n",
		"missing base dn":  "auth:\n  ldap:\n    enabled: true\n    url: ldap://ldap.local\n",
		"bad filter no %s": "auth:\n  ldap:\n    enabled: true\n    url: ldap://ldap.local\n    user_base_dn: ou=u,dc=x\n    user_filter: '(uid=fixed)'\n",
		"bad filter verb":  "auth:\n  ldap:\n    enabled: true\n    url: ldap://ldap.local\n    user_base_dn: ou=u,dc=x\n    user_filter: '(uid=%s%d)'\n",
		"missing pw file":  "auth:\n  ldap:\n    enabled: true\n    url: ldap://ldap.local\n    user_base_dn: ou=u,dc=x\n    bind_password_file: " + filepath.Join(dir, "missing") + "\n",
	} {
		bp := write("ldap_"+strings.ReplaceAll(name, " ", "_")+".yaml", bad)
		if _, err := Load(bp); err == nil {
			t.Errorf("LDAP %s: expected error, got nil", name)
		}
	}
}

func TestHealthchecksConfig(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Healthchecks.PingURL != "" || cfg.Healthchecks.IntervalSeconds != 300 {
		t.Fatalf("healthchecks should be off by default: %+v", cfg.Healthchecks)
	}
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	urlFile := write("url", " https://hc-ping.com/from-file\n")
	p := write("frg.yaml", "healthchecks:\n  ping_url_file: "+urlFile+"\n  interval_seconds: 60\n")
	if cfg, err = Load(p); err != nil {
		t.Fatal(err)
	}
	if cfg.Healthchecks.PingURL != "https://hc-ping.com/from-file" || cfg.Healthchecks.IntervalSeconds != 60 {
		t.Fatalf("yaml: %+v", cfg.Healthchecks)
	}
	t.Setenv("FRG_HEALTHCHECKS_PING_URL", "http://hc.lan:8000/ping/key/slug?create=1")
	t.Setenv("FRG_HEALTHCHECKS_INTERVAL_SECONDS", "30")
	if cfg, err = Load(p); err != nil {
		t.Fatal(err)
	}
	if cfg.Healthchecks.PingURL != "http://hc.lan:8000/ping/key/slug?create=1" || cfg.Healthchecks.IntervalSeconds != 30 {
		t.Fatalf("env: %+v", cfg.Healthchecks)
	}
	if !strings.Contains(strings.Join(cfg.SecurityWarnings(), "\n"), "healthchecks.ping_url") {
		t.Error("no warning about plaintext http")
	}
	t.Setenv("FRG_HEALTHCHECKS_INTERVAL_SECONDS", "29")
	if _, err := Load(p); err == nil {
		t.Error("accepted an interval that is too short")
	}
	t.Setenv("FRG_HEALTHCHECKS_INTERVAL_SECONDS", "")
	for _, bad := range []string{"hc-ping.com/secret", "ftp://hc-ping.com/secret", "https://hc-ping.com", "https://hc-ping.com/", "https:///secret", "https://u:p@hc-ping.com/secret", "https://hc-ping.com/secret#x", "https://hc-ping.com/%zzsecret"} {
		t.Setenv("FRG_HEALTHCHECKS_PING_URL", bad)
		if _, err := Load(p); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	t.Setenv("FRG_HEALTHCHECKS_PING_URL", "")
	for _, f := range []string{write("empty", " \n"), filepath.Join(dir, "missing")} {
		t.Setenv("FRG_HEALTHCHECKS_PING_URL_FILE", f)
		if _, err := Load(p); err == nil {
			t.Errorf("accepted ping_url_file %s", f)
		}
	}
}

func TestPprofConfig(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pprof.Enabled || cfg.Pprof.BlockRate != 0 || cfg.Pprof.MutexFraction != 0 {
		t.Fatalf("pprof should be disabled by default: %+v", cfg.Pprof)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "pprof.yaml")
	if err := os.WriteFile(p, []byte("pprof:\n  enabled: true\n  block_rate: 1000000\n  mutex_fraction: 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Pprof.Enabled || cfg.Pprof.BlockRate != 1000000 || cfg.Pprof.MutexFraction != 5 {
		t.Fatalf("yaml pprof: %+v", cfg.Pprof)
	}
	t.Setenv("FRG_PPROF_ENABLED", "false")
	t.Setenv("FRG_PPROF_BLOCK_RATE", "500000")
	t.Setenv("FRG_PPROF_MUTEX_FRACTION", "10")
	cfg, err = Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pprof.Enabled || cfg.Pprof.BlockRate != 500000 || cfg.Pprof.MutexFraction != 10 {
		t.Fatalf("env pprof: %+v", cfg.Pprof)
	}
	t.Setenv("FRG_PPROF_BLOCK_RATE", "-1")
	if _, err := Load(""); err == nil {
		t.Error("accepted negative FRG_PPROF_BLOCK_RATE")
	}
}

func TestPrivateDefaults(t *testing.T) {
	cfg := Default()
	if cfg.HTTP.Listen != "127.0.0.1:23232" || cfg.AllowFirstAdmin || cfg.AllowRegistration || cfg.AnonymousRead || cfg.CI.AllowDebug || cfg.Mirror.AllowPrivate || cfg.Mirror.AllowLoopback || cfg.Pprof.Enabled || cfg.Auth.LDAP.AutoRegisterEnabled() || (OIDCProvider{}).AutoRegisterEnabled() {
		t.Error("anonymous access, external provisioning, private network access and debug endpoints require opt-in")
	}
}

func TestPublicSignInURL(t *testing.T) {
	t.Setenv("FRG_WEB_ENABLED", "true")
	for _, bad := range []string{"http://git.example.com", "https://user:pass@git.example.com", "https://git.example.com?key=value", "https://git.example.com/#fragment"} {
		t.Setenv("FRG_HTTP_PUBLIC_URL", bad)
		if _, err := Load(""); err == nil {
			t.Errorf("accepted unsafe URL %q", bad)
		}
	}
	for _, good := range []string{"http://localhost:23232", "http://[::1]:23232", "https://git.example.com"} {
		t.Setenv("FRG_HTTP_PUBLIC_URL", good)
		if _, err := Load(""); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
}
