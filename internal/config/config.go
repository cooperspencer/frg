// Package config loads server configuration from a YAML file with
// environment-variable overrides (FRG_*).
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/logging"
	"gopkg.in/yaml.v3"
)

type Config struct {
	// Name is shown in the TUI header.
	Name string `yaml:"name"`
	// Theme is the TUI colour theme for users who haven't picked one
	// (ssh host theme lists them; default follows the terminal's background).
	Theme string `yaml:"theme"`
	// DataDir holds the database, repositories, logs, artifacts and host keys.
	DataDir string `yaml:"data_dir"`

	SSH struct {
		Listen string `yaml:"listen"`
		// PublicAddr is the host[:port] users clone from, e.g. git.example.com:23231
		PublicAddr string `yaml:"public_addr"`
		// IdleTimeout in seconds for interactive sessions (0 = none).
		IdleTimeout int `yaml:"idle_timeout"`
	} `yaml:"ssh"`

	HTTP struct {
		Listen string `yaml:"listen"`
		// PublicURL is the externally reachable base URL (clone URLs, runner API).
		PublicURL string `yaml:"public_url"`
		// TrustedProxies lists reverse-proxy IP addresses or CIDRs whose
		// X-Forwarded-For / X-Forwarded-Proto headers are trusted (empty = trust
		// none, always use TCP RemoteAddr).
		TrustedProxies []string `yaml:"trusted_proxies"`
	} `yaml:"http"`

	Git struct {
		// MaxPackMB caps incoming git-receive-pack size via receive.maxInputSize
		// (default 512 MB; 0 = unlimited).
		MaxPackMB int `yaml:"max_pack_mb"`
		// TimeoutSeconds bounds git-upload-pack / git-receive-pack / archive
		// subprocess execution (default 900s = 15m; 0 = unlimited).
		TimeoutSeconds int `yaml:"timeout_seconds"`
	} `yaml:"git"`

	Audit struct {
		// KeepDays retains persistent audit_logs rows for this many days
		// (default 90; 0 = unlimited).
		KeepDays int `yaml:"keep_days"`
		// MaxRows caps total rows retained in audit_logs (default 100000; 0 = unlimited).
		MaxRows int `yaml:"max_rows"`
	} `yaml:"audit"`

	TUI struct {
		// Enabled serves the terminal UI to interactive SSH sessions (default
		// true). Without it SSH still serves git and the command line.
		Enabled bool `yaml:"enabled"`
	} `yaml:"tui"`

	Web struct {
		// Enabled serves the web UI on the HTTP port (default false). Users
		// sign in with a link from `ssh host web-login`; others see what
		// anonymous clients may read.
		Enabled bool `yaml:"enabled"`
	} `yaml:"web"`

	// AllowRegistration lets unknown SSH keys create an account from the TUI.
	AllowRegistration bool `yaml:"allow_registration"`
	// AllowFirstAdmin explicitly enables initial administrator signup over SSH.
	AllowFirstAdmin bool `yaml:"allow_first_admin"`
	// AnonymousRead allows unauthenticated access to public repositories and
	// packages. When false (and registration is off), unknown SSH keys are
	// refused at login and repository access requires authentication.
	AnonymousRead bool `yaml:"anonymous_read"`
	// InitialAdminKeys are authorized_keys lines granted an admin account
	// (InitialAdminName) on first start.
	InitialAdminKeys []string `yaml:"initial_admin_keys"`
	// InitialAdminName is the name of that account (default "admin"). It can
	// be renamed later: ssh host user rename NEW, or Account tab → R.
	InitialAdminName string `yaml:"initial_admin_name"`

	// SecretKeyFile holds the key that encrypts CI secrets in the database.
	// Keep it outside data_dir (and out of backups of it) so a copied database
	// or backup does not reveal secrets. Defaults to <data_dir>/secret.key.
	// FRG_SECRET_KEY (the key itself) takes precedence over the file.
	SecretKeyFile string `yaml:"secret_key_file"`
	SecretKey     string `yaml:"-"`

	Log struct {
		// Format: pretty (human-readable, colored on a terminal) or json.
		Format string `yaml:"format"`
		// Level: debug, info, warn or error.
		Level string `yaml:"level"`
	} `yaml:"log"`

	Packages struct {
		// Enabled serves the package registry: container images at /v2/ and
		// generic files at /api/packages/.
		Enabled bool `yaml:"enabled"`
		// MaxBlobMB caps a single package blob or generic file upload (0 = no limit).
		MaxBlobMB int `yaml:"max_blob_mb"`
		// MaxOwnerBytes caps total package storage per user or organization (0 = no limit).
		MaxOwnerBytes int64 `yaml:"max_owner_bytes"`
		// MaxTotalBytes caps total package storage across the whole server (0 = no limit).
		MaxTotalBytes int64 `yaml:"max_total_bytes"`
		// KeepDays deletes package versions older than this many days (0 = keep forever).
		KeepDays int `yaml:"keep_days"`
		// KeepVersions preserves at least this many newest versions per package
		// when KeepDays expires older ones (0 = no minimum).
		KeepVersions int `yaml:"keep_versions"`
	} `yaml:"packages"`

	CI struct {
		// RunnerRepos restricts named runners to exact owner/repo entries;
		// "*" stands for every repository.
		RunnerRepos map[string][]string `yaml:"runner_repos"`
		// StaleSeconds: running jobs without heartbeat for this long are failed.
		StaleSeconds int `yaml:"stale_seconds"`
		// MaxArtifactMB caps a single artifact upload.
		MaxArtifactMB int `yaml:"max_artifact_mb"`
		// MaxLogMB caps a single job's total log size (0 = no limit).
		MaxLogMB int `yaml:"max_log_mb"`
		// MaxJobArtifactsMB and MaxRepoArtifactsMB cap the total size of all
		// artifacts of a job and of a repository (0 = no limit).
		MaxJobArtifactsMB  int `yaml:"max_job_artifacts_mb"`
		MaxRepoArtifactsMB int `yaml:"max_repo_artifacts_mb"`
		// MaxTotalArtifactsMB caps total artifact storage across the whole
		// server (0 = no limit).
		MaxTotalArtifactsMB int `yaml:"max_total_artifacts_mb"`
		// KeepLogDays and KeepArtifactDays: logs and artifacts are deleted this
		// many days after their run finished (0 = kept as long as the repository).
		KeepLogDays      int `yaml:"keep_log_days"`
		KeepArtifactDays int `yaml:"keep_artifact_days"`
		// Shared server-backed dependency cache settings.
		CacheEnabled    *bool `yaml:"cache_enabled"`
		MaxCacheEntryMB int   `yaml:"max_cache_entry_mb"`
		MaxRepoCacheMB  int   `yaml:"max_repo_cache_mb"`
		MaxTotalCacheMB int   `yaml:"max_total_cache_mb"`
		CacheTTLDays    int   `yaml:"cache_ttl_days"`
		// AllowDebug enables interactive shell debugging into running CI jobs.
		// Off by default so running jobs cannot be attached to unless opted in.
		AllowDebug bool `yaml:"allow_debug"`
		// DebugMaxMinutes caps how long a single interactive debug session can
		// last (default 30, hard cap 60).
		DebugMaxMinutes int `yaml:"debug_max_minutes"`
		// DebugMaxSessions caps concurrent interactive debug sessions
		// server-wide (default 4, hard cap 64).
		DebugMaxSessions int `yaml:"debug_max_sessions"`
	} `yaml:"ci"`

	Mirror struct {
		// AllowLoopback lets mirrors use remotes on this machine (localhost).
		// Off by default so a mirror can't reach services bound to loopback.
		AllowLoopback bool `yaml:"allow_loopback"`
		// AllowPrivate lets mirrors use remotes on private / internal networks
		// (RFC 1918, ULA, CGNAT). Off by default to prevent SSRF to internal services.
		AllowPrivate bool `yaml:"allow_private"`
	} `yaml:"mirror"`

	LFS struct {
		// MaxObjectMB caps a single Git LFS object (0 = no limit).
		MaxObjectMB int `yaml:"max_object_mb"`
	} `yaml:"lfs"`

	Attachments struct {
		// Enabled lets people upload pictures and other files to issues, pull
		// requests and comments (default true). Files that are there already
		// stay readable without it.
		Enabled bool `yaml:"enabled"`
		// MaxFileMB caps a single file (0 = no limit).
		MaxFileMB int `yaml:"max_file_mb"`
		// MaxRepoMB caps all attachments of a repository (0 = no limit).
		MaxRepoMB int `yaml:"max_repo_mb"`
	} `yaml:"attachments"`

	Storage struct {
		// Backend selects object storage for CI artifacts, shared dependency
		// caches, Git LFS objects, attachments, and package/container registry blobs:
		// "local" (default, under data_dir) or "s3" (MinIO, AWS S3, OCI, etc.).
		Backend string `yaml:"backend"`
		S3      struct {
			Endpoint           string `yaml:"endpoint"`
			Region             string `yaml:"region"`
			Bucket             string `yaml:"bucket"`
			Prefix             string `yaml:"prefix"`
			AccessKey          string `yaml:"access_key"`
			SecretKey          string `yaml:"secret_key"`
			SecretKeyFile      string `yaml:"secret_key_file"`
			PathStyle          *bool  `yaml:"path_style"`
			InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
			PartSizeMB         int    `yaml:"part_size_mb"`
		} `yaml:"s3"`
	} `yaml:"storage"`

	Metrics struct {
		// Enabled serves Prometheus metrics at GET /metrics (default false).
		// Readers need the metrics token or a site admin's access token.
		Enabled bool `yaml:"enabled"`
		// TokenFile holds the bearer token a scraper sends. FRG_METRICS_TOKEN
		// (the token itself) takes precedence over the file.
		TokenFile string `yaml:"token_file"`
		Token     string `yaml:"-"`
	} `yaml:"metrics"`

	Healthchecks struct {
		// PingURL is the ping URL of a check at Healthchecks.io or a server with
		// the same ping API. The server reports there that it is up, or not
		// ready. Empty (the default): nothing is sent.
		PingURL string `yaml:"ping_url"`
		// PingURLFile holds the URL instead: whoever knows it can send pings.
		// FRG_HEALTHCHECKS_PING_URL takes precedence over the file.
		PingURLFile string `yaml:"ping_url_file"`
		// IntervalSeconds is the time between pings (default 300, at least
		// MinHealthchecksInterval).
		IntervalSeconds int `yaml:"interval_seconds"`
	} `yaml:"healthchecks"`

	Pprof struct {
		// Enabled serves Go pprof endpoints at /debug/pprof/* (default false).
		// Readers strictly need a site admin's access token with the site-admin
		// scope (metrics.token is refused). Never mounted when false.
		Enabled bool `yaml:"enabled"`
		// BlockRate sets runtime.SetBlockProfileRate when pprof.enabled is true
		// (0 = disabled, default 0; e.g. 1000000 for 1 ms nanosecond sampling).
		BlockRate int `yaml:"block_rate"`
		// MutexFraction sets runtime.SetMutexProfileFraction when pprof.enabled
		// is true (0 = disabled, default 0; e.g. 5 samples 1/5 contention events).
		MutexFraction int `yaml:"mutex_fraction"`
	} `yaml:"pprof"`

	SMTP struct {
		// Enabled sends email notifications to users who opt in (default false).
		// When disabled, no background workers or connections are started.
		Enabled bool `yaml:"enabled"`
		// Host is the SMTP server hostname or IP address.
		Host string `yaml:"host"`
		// Port is the SMTP server port (default 587).
		Port int `yaml:"port"`
		// Username, Password, and PasswordFile are optional SMTP PLAIN
		// authentication credentials. PasswordFile (mode 0600) is preferred.
		Username     string `yaml:"username"`
		Password     string `yaml:"password"`
		PasswordFile string `yaml:"password_file"`
		// From is the sender email address (e.g. "frg@example.com" or "frg <frg@example.com>").
		From string `yaml:"from"`
		// TLS mode: "starttls" (default), "tls" (implicit TLS), or "none".
		TLS string `yaml:"tls"`
	} `yaml:"smtp"`

	Auth struct {
		// OIDC lists optional OpenID Connect identity providers for Web UI sign-in.
		// Off by default (empty list).
		OIDC []OIDCProvider `yaml:"oidc"`
		// LDAP configures optional LDAPv3 authentication for Web UI sign-in and
		// HTTP Basic Auth fallback. Off by default.
		LDAP LDAPConfig `yaml:"ldap"`
	} `yaml:"auth"`
}

// OIDCProvider configures an OpenID Connect identity provider.
type OIDCProvider struct {
	Name             string   `yaml:"name"`
	DisplayName      string   `yaml:"display_name"`
	Issuer           string   `yaml:"issuer"`
	ClientID         string   `yaml:"client_id"`
	ClientSecret     string   `yaml:"client_secret"`
	ClientSecretFile string   `yaml:"client_secret_file"`
	Scopes           []string `yaml:"scopes"`
	AutoRegister     *bool    `yaml:"auto_register"`
	AdminGroup       string   `yaml:"admin_group"`
	GroupsClaim      string   `yaml:"groups_claim"`
}

// Label returns the human-readable provider label.
func (p OIDCProvider) Label() string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	return p.Name
}

// EffectiveScopes returns the OAuth2/OIDC scopes to request, defaulting to
// ["openid", "profile", "email"] and ensuring "openid" is always included.
func (p OIDCProvider) EffectiveScopes() []string {
	if len(p.Scopes) == 0 {
		return []string{"openid", "profile", "email"}
	}
	if slices.Contains(p.Scopes, "openid") {
		return append([]string(nil), p.Scopes...)
	}
	return append([]string{"openid"}, p.Scopes...)
}

// EffectiveGroupsClaim returns the ID token claim holding group memberships.
func (p OIDCProvider) EffectiveGroupsClaim() string {
	if p.GroupsClaim != "" {
		return p.GroupsClaim
	}
	return "groups"
}

// AutoRegisterEnabled reports whether unknown OIDC users are provisioned automatically (opt-in).
func (p OIDCProvider) AutoRegisterEnabled() bool {
	return p.AutoRegister != nil && *p.AutoRegister
}

// LDAPConfig configures optional LDAPv3 authentication.
type LDAPConfig struct {
	Enabled            bool   `yaml:"enabled"`
	URL                string `yaml:"url"`
	StartTLS           bool   `yaml:"starttls"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
	BindDN             string `yaml:"bind_dn"`
	BindPassword       string `yaml:"bind_password"`
	BindPasswordFile   string `yaml:"bind_password_file"`
	UserBaseDN         string `yaml:"user_base_dn"`
	UserFilter         string `yaml:"user_filter"`
	UsernameAttr       string `yaml:"username_attr"`
	EmailAttr          string `yaml:"email_attr"`
	NameAttr           string `yaml:"name_attr"`
	AdminGroupDN       string `yaml:"admin_group_dn"`
	AutoRegister       *bool  `yaml:"auto_register"`
}

// EffectiveUserFilter returns the LDAP search filter template (default "(uid=%s)").
func (l LDAPConfig) EffectiveUserFilter() string {
	if l.UserFilter != "" {
		return l.UserFilter
	}
	return "(uid=%s)"
}

// EffectiveUsernameAttr returns the LDAP username attribute (default "uid").
func (l LDAPConfig) EffectiveUsernameAttr() string {
	if l.UsernameAttr != "" {
		return l.UsernameAttr
	}
	return "uid"
}

// EffectiveEmailAttr returns the LDAP email attribute (default "mail").
func (l LDAPConfig) EffectiveEmailAttr() string {
	if l.EmailAttr != "" {
		return l.EmailAttr
	}
	return "mail"
}

// EffectiveNameAttr returns the LDAP display name attribute (default "cn").
func (l LDAPConfig) EffectiveNameAttr() string {
	if l.NameAttr != "" {
		return l.NameAttr
	}
	return "cn"
}

// AutoRegisterEnabled reports whether unknown LDAP users are provisioned automatically (opt-in).
func (l LDAPConfig) AutoRegisterEnabled() bool {
	return l.AutoRegister != nil && *l.AutoRegister
}

// Hard upper bounds for interactive job debugging configuration.
const (
	MaxDebugMinutes  = 60
	MaxDebugSessions = 64
)

// MinHealthchecksInterval is the shortest healthchecks.interval_seconds:
// Healthchecks.io ignores pings above five per minute.
const MinHealthchecksInterval = 30

// ByInstallation is the value of settings that aren't given and whose default
// depends on when the server was installed. forge.New replaces it.
const ByInstallation = math.MinInt

// ByInstallation returns those settings by name.
func (c *Config) ByInstallation() map[string]*int {
	return map[string]*int{
		"ci.keep_log_days":         &c.CI.KeepLogDays,
		"ci.keep_artifact_days":    &c.CI.KeepArtifactDays,
		"ci.max_job_artifacts_mb":  &c.CI.MaxJobArtifactsMB,
		"ci.max_repo_artifacts_mb": &c.CI.MaxRepoArtifactsMB,
	}
}

func Default() *Config {
	c := &Config{Name: "frg", DataDir: "./data", InitialAdminName: "admin"}
	c.SSH.Listen = ":23231"
	c.SSH.PublicAddr = "localhost:23231"
	c.SSH.IdleTimeout = 1800
	c.HTTP.Listen = "127.0.0.1:23232"
	c.HTTP.PublicURL = "http://localhost:23232"
	c.Git.MaxPackMB = 512
	c.Git.TimeoutSeconds = 900
	c.Audit.KeepDays = 90
	c.Audit.MaxRows = 100000
	c.TUI.Enabled = true
	c.CI.StaleSeconds = 90
	c.Packages.Enabled = true
	c.Packages.MaxBlobMB = 2048
	c.Log.Format, c.Log.Level = "pretty", "info"
	c.CI.MaxArtifactMB = 256
	c.CI.MaxLogMB = 16
	c.CI.MaxCacheEntryMB = 256
	c.CI.MaxRepoCacheMB = 2048
	c.CI.CacheTTLDays = 14
	c.CI.DebugMaxMinutes = 30
	c.CI.DebugMaxSessions = 4
	c.LFS.MaxObjectMB = 5120
	c.Attachments.Enabled = true
	c.Attachments.MaxFileMB = 25
	c.Attachments.MaxRepoMB = 2048
	c.Storage.Backend = "local"
	c.Storage.S3.Region = "us-east-1"
	c.Storage.S3.PartSizeMB = 16
	c.Healthchecks.IntervalSeconds = 300
	c.SMTP.Port = 587
	c.SMTP.TLS = "starttls"
	for _, v := range c.ByInstallation() {
		*v = ByInstallation
	}
	return c
}

// Load reads path (if not empty) on top of defaults, then applies env
// overrides. A missing file and unknown keys are errors: falling back to the
// defaults could open up an instance that was meant to be private.
func Load(path string) (*Config, error) {
	c := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("config file: %w", err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(b))
		dec.KnownFields(true)
		if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) { // EOF: an empty file
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	env := func(k string, dst *string) {
		if v := os.Getenv(k); v != "" {
			*dst = v
		}
	}
	env("FRG_NAME", &c.Name)
	env("FRG_THEME", &c.Theme)
	env("FRG_DATA_DIR", &c.DataDir)
	env("FRG_SSH_LISTEN", &c.SSH.Listen)
	env("FRG_SSH_PUBLIC_ADDR", &c.SSH.PublicAddr)
	env("FRG_HTTP_LISTEN", &c.HTTP.Listen)
	env("FRG_HTTP_PUBLIC_URL", &c.HTTP.PublicURL)
	env("FRG_LOG_FORMAT", &c.Log.Format)
	env("FRG_LOG_LEVEL", &c.Log.Level)
	env("FRG_SECRET_KEY_FILE", &c.SecretKeyFile)
	env("FRG_SECRET_KEY", &c.SecretKey)
	env("FRG_INITIAL_ADMIN_NAME", &c.InitialAdminName)
	env("FRG_METRICS_TOKEN_FILE", &c.Metrics.TokenFile)
	env("FRG_METRICS_TOKEN", &c.Metrics.Token)
	env("FRG_HEALTHCHECKS_PING_URL", &c.Healthchecks.PingURL)
	env("FRG_HEALTHCHECKS_PING_URL_FILE", &c.Healthchecks.PingURLFile)
	env("FRG_SMTP_HOST", &c.SMTP.Host)
	env("FRG_SMTP_USERNAME", &c.SMTP.Username)
	env("FRG_SMTP_PASSWORD", &c.SMTP.Password)
	env("FRG_SMTP_PASSWORD_FILE", &c.SMTP.PasswordFile)
	env("FRG_SMTP_FROM", &c.SMTP.From)
	env("FRG_SMTP_TLS", &c.SMTP.TLS)
	if v := os.Getenv("FRG_HTTP_TRUSTED_PROXIES"); v != "" {
		c.HTTP.TrustedProxies = nil
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.HTTP.TrustedProxies = append(c.HTTP.TrustedProxies, p)
			}
		}
	}
	env("FRG_AUTH_LDAP_URL", &c.Auth.LDAP.URL)
	env("FRG_AUTH_LDAP_BIND_DN", &c.Auth.LDAP.BindDN)
	env("FRG_AUTH_LDAP_BIND_PASSWORD_FILE", &c.Auth.LDAP.BindPasswordFile)
	env("FRG_AUTH_LDAP_BIND_PASSWORD", &c.Auth.LDAP.BindPassword)
	env("FRG_AUTH_LDAP_USER_BASE_DN", &c.Auth.LDAP.UserBaseDN)
	env("FRG_AUTH_LDAP_USER_FILTER", &c.Auth.LDAP.UserFilter)
	env("FRG_AUTH_LDAP_USERNAME_ATTR", &c.Auth.LDAP.UsernameAttr)
	env("FRG_AUTH_LDAP_EMAIL_ATTR", &c.Auth.LDAP.EmailAttr)
	env("FRG_AUTH_LDAP_NAME_ATTR", &c.Auth.LDAP.NameAttr)
	env("FRG_AUTH_LDAP_ADMIN_GROUP_DN", &c.Auth.LDAP.AdminGroupDN)
	env("FRG_STORAGE_BACKEND", &c.Storage.Backend)
	env("FRG_STORAGE_S3_ENDPOINT", &c.Storage.S3.Endpoint)
	env("FRG_STORAGE_S3_REGION", &c.Storage.S3.Region)
	env("FRG_STORAGE_S3_BUCKET", &c.Storage.S3.Bucket)
	env("FRG_STORAGE_S3_PREFIX", &c.Storage.S3.Prefix)
	env("FRG_STORAGE_S3_ACCESS_KEY", &c.Storage.S3.AccessKey)
	env("FRG_STORAGE_S3_SECRET_KEY", &c.Storage.S3.SecretKey)
	env("FRG_STORAGE_S3_SECRET_KEY_FILE", &c.Storage.S3.SecretKeyFile)
	var bad []string
	envBool := func(k string, dst *bool) {
		if v := os.Getenv(k); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				bad = append(bad, fmt.Sprintf("%s=%q: want true or false", k, v))
				return
			}
			*dst = b
		}
	}
	envInt := func(k string, dst *int) {
		if v := os.Getenv(k); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				bad = append(bad, fmt.Sprintf("%s=%q: want a non-negative number", k, v))
				return
			}
			*dst = n
		}
	}
	envInt64 := func(k string, dst *int64) {
		if v := os.Getenv(k); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				bad = append(bad, fmt.Sprintf("%s=%q: want a non-negative number", k, v))
				return
			}
			*dst = n
		}
	}
	envBool("FRG_ALLOW_REGISTRATION", &c.AllowRegistration)
	envBool("FRG_ALLOW_FIRST_ADMIN", &c.AllowFirstAdmin)
	envBool("FRG_ANONYMOUS_READ", &c.AnonymousRead)
	envBool("FRG_TUI_ENABLED", &c.TUI.Enabled)
	envBool("FRG_WEB_ENABLED", &c.Web.Enabled)
	envBool("FRG_PACKAGES_ENABLED", &c.Packages.Enabled)
	envInt("FRG_PACKAGES_MAX_BLOB_MB", &c.Packages.MaxBlobMB)
	envInt64("FRG_PACKAGES_MAX_OWNER_BYTES", &c.Packages.MaxOwnerBytes)
	envInt64("FRG_PACKAGES_MAX_TOTAL_BYTES", &c.Packages.MaxTotalBytes)
	envInt("FRG_PACKAGES_KEEP_DAYS", &c.Packages.KeepDays)
	envInt("FRG_PACKAGES_KEEP_VERSIONS", &c.Packages.KeepVersions)
	envInt("FRG_SSH_IDLE_TIMEOUT", &c.SSH.IdleTimeout)
	if v := os.Getenv("FRG_CI_RUNNER_REPOS"); v != "" {
		var repos map[string][]string
		if err := json.Unmarshal([]byte(v), &repos); err != nil || repos == nil {
			return nil, errors.New("FRG_CI_RUNNER_REPOS must be a JSON object mapping runner names to repository lists")
		}
		c.CI.RunnerRepos = repos
	}
	for runner, repos := range c.CI.RunnerRepos {
		if runner == "" || len(repos) == 0 {
			return nil, errors.New("ci.runner_repos requires a runner name and at least one repository")
		}
		for _, repo := range repos {
			if repo == "*" {
				continue
			}
			owner, name, ok := strings.Cut(repo, "/")
			if !ok || owner == "" || name == "" || strings.ContainsAny(repo, "*? \t\n") || strings.Contains(name, "/") {
				return nil, fmt.Errorf("ci.runner_repos: expected owner/name or *, got %q", repo)
			}
		}
	}
	envInt("FRG_CI_STALE_SECONDS", &c.CI.StaleSeconds)
	envInt("FRG_CI_MAX_ARTIFACT_MB", &c.CI.MaxArtifactMB)
	envInt("FRG_CI_MAX_LOG_MB", &c.CI.MaxLogMB)
	envInt("FRG_CI_MAX_JOB_ARTIFACTS_MB", &c.CI.MaxJobArtifactsMB)
	envInt("FRG_CI_MAX_REPO_ARTIFACTS_MB", &c.CI.MaxRepoArtifactsMB)
	envInt("FRG_CI_MAX_TOTAL_ARTIFACTS_MB", &c.CI.MaxTotalArtifactsMB)
	envInt("FRG_CI_KEEP_LOG_DAYS", &c.CI.KeepLogDays)
	envInt("FRG_CI_KEEP_ARTIFACT_DAYS", &c.CI.KeepArtifactDays)
	if v := os.Getenv("FRG_CI_CACHE_ENABLED"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			bad = append(bad, fmt.Sprintf("FRG_CI_CACHE_ENABLED=%q: want true or false", v))
		} else {
			c.CI.CacheEnabled = &b
		}
	}
	envInt("FRG_CI_MAX_CACHE_ENTRY_MB", &c.CI.MaxCacheEntryMB)
	envInt("FRG_CI_MAX_REPO_CACHE_MB", &c.CI.MaxRepoCacheMB)
	envInt("FRG_CI_MAX_TOTAL_CACHE_MB", &c.CI.MaxTotalCacheMB)
	envInt("FRG_CI_CACHE_TTL_DAYS", &c.CI.CacheTTLDays)
	envBool("FRG_CI_ALLOW_DEBUG", &c.CI.AllowDebug)
	envInt("FRG_CI_DEBUG_MAX_MINUTES", &c.CI.DebugMaxMinutes)
	envInt("FRG_CI_DEBUG_MAX_SESSIONS", &c.CI.DebugMaxSessions)
	envInt("FRG_LFS_MAX_OBJECT_MB", &c.LFS.MaxObjectMB)
	envBool("FRG_ATTACHMENTS_ENABLED", &c.Attachments.Enabled)
	envInt("FRG_ATTACHMENTS_MAX_FILE_MB", &c.Attachments.MaxFileMB)
	envInt("FRG_ATTACHMENTS_MAX_REPO_MB", &c.Attachments.MaxRepoMB)
	if v := os.Getenv("FRG_STORAGE_S3_PATH_STYLE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			bad = append(bad, fmt.Sprintf("FRG_STORAGE_S3_PATH_STYLE=%q: want true or false", v))
		} else {
			c.Storage.S3.PathStyle = &b
		}
	}
	envBool("FRG_STORAGE_S3_INSECURE_SKIP_VERIFY", &c.Storage.S3.InsecureSkipVerify)
	envInt("FRG_STORAGE_S3_PART_SIZE_MB", &c.Storage.S3.PartSizeMB)
	envBool("FRG_MIRROR_ALLOW_LOOPBACK", &c.Mirror.AllowLoopback)
	envBool("FRG_MIRROR_ALLOW_PRIVATE", &c.Mirror.AllowPrivate)
	envBool("FRG_METRICS_ENABLED", &c.Metrics.Enabled)
	envInt("FRG_HEALTHCHECKS_INTERVAL_SECONDS", &c.Healthchecks.IntervalSeconds)
	envBool("FRG_PPROF_ENABLED", &c.Pprof.Enabled)
	envInt("FRG_PPROF_BLOCK_RATE", &c.Pprof.BlockRate)
	envInt("FRG_PPROF_MUTEX_FRACTION", &c.Pprof.MutexFraction)
	envBool("FRG_SMTP_ENABLED", &c.SMTP.Enabled)
	envInt("FRG_SMTP_PORT", &c.SMTP.Port)
	envBool("FRG_AUTH_LDAP_ENABLED", &c.Auth.LDAP.Enabled)
	envBool("FRG_AUTH_LDAP_STARTTLS", &c.Auth.LDAP.StartTLS)
	envBool("FRG_AUTH_LDAP_INSECURE_SKIP_VERIFY", &c.Auth.LDAP.InsecureSkipVerify)
	if v := os.Getenv("FRG_AUTH_LDAP_AUTO_REGISTER"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			bad = append(bad, fmt.Sprintf("FRG_AUTH_LDAP_AUTO_REGISTER=%q: want true or false", v))
		} else {
			c.Auth.LDAP.AutoRegister = &b
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("environment: %s", strings.Join(bad, "; "))
	}
	if v := os.Getenv("FRG_INITIAL_ADMIN_KEYS"); v != "" {
		for _, k := range strings.Split(v, "\n") {
			if k = strings.TrimSpace(k); k != "" {
				c.InitialAdminKeys = append(c.InitialAdminKeys, k)
			}
		}
	}
	c.HTTP.PublicURL = strings.TrimRight(c.HTTP.PublicURL, "/")
	abs, err := filepath.Abs(c.DataDir)
	if err != nil {
		return nil, err
	}
	c.DataDir = abs
	for name, v := range c.ByInstallation() {
		if *v < 0 && *v != ByInstallation {
			return nil, fmt.Errorf("config: %s can't be negative", name)
		}
	}
	if c.SSH.IdleTimeout < 0 {
		return nil, errors.New("config: ssh.idle_timeout can't be negative")
	}
	if c.CI.StaleSeconds < 0 || c.CI.MaxArtifactMB < 0 || c.CI.MaxLogMB < 0 || c.LFS.MaxObjectMB < 0 {
		return nil, errors.New("config: ci.stale_seconds, ci.max_artifact_mb, ci.max_log_mb, and lfs.max_object_mb can't be negative")
	}
	if c.Attachments.MaxFileMB < 0 || c.Attachments.MaxRepoMB < 0 {
		return nil, errors.New("config: attachments.max_file_mb and attachments.max_repo_mb can't be negative")
	}
	if c.HTTP.PublicURL != "" || c.Web.Enabled {
		pu, err := url.Parse(c.HTTP.PublicURL)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Hostname() == "" || pu.User != nil || pu.RawQuery != "" || pu.ForceQuery || pu.Fragment != "" {
			return nil, errors.New("config: http.public_url must be an HTTP(S) URL without credentials, query or fragment")
		}
		if (c.Web.Enabled || len(c.Auth.OIDC) > 0) && pu.Scheme != "https" && !strings.EqualFold(pu.Hostname(), "localhost") && !net.ParseIP(pu.Hostname()).IsLoopback() {
			return nil, errors.New("config: web sign-in requires an HTTPS http.public_url outside loopback")
		}
	}
	if c.Packages.MaxBlobMB < 0 || c.Packages.MaxOwnerBytes < 0 || c.Packages.MaxTotalBytes < 0 || c.Packages.KeepDays < 0 || c.Packages.KeepVersions < 0 {
		return nil, errors.New("config: packages limits and retention values can't be negative")
	}
	if c.Pprof.BlockRate < 0 || c.Pprof.MutexFraction < 0 {
		return nil, errors.New("config: pprof.block_rate and pprof.mutex_fraction can't be negative")
	}
	if c.CI.DebugMaxMinutes < 1 || c.CI.DebugMaxMinutes > MaxDebugMinutes {
		return nil, fmt.Errorf("config: ci.debug_max_minutes must be between 1 and %d", MaxDebugMinutes)
	}
	if c.CI.DebugMaxSessions < 1 || c.CI.DebugMaxSessions > MaxDebugSessions {
		return nil, fmt.Errorf("config: ci.debug_max_sessions must be between 1 and %d", MaxDebugSessions)
	}
	if c.CI.MaxTotalArtifactsMB < 0 || c.CI.MaxCacheEntryMB < 0 || c.CI.MaxRepoCacheMB < 0 || c.CI.MaxTotalCacheMB < 0 || c.CI.CacheTTLDays < 0 {
		return nil, errors.New("config: ci artifact/cache quotas and TTL values can't be negative")
	}
	if err := c.validateStorage(); err != nil {
		return nil, err
	}
	if err := c.loadMetricsToken(); err != nil {
		return nil, err
	}
	if err := c.loadHealthchecks(); err != nil {
		return nil, err
	}
	if err := c.validateSMTP(); err != nil {
		return nil, err
	}
	if err := c.loadAndValidateAuth(); err != nil {
		return nil, err
	}
	if err := (logging.Options{Format: c.Log.Format, Level: c.Log.Level}).Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return c, nil
}

// SecurityWarnings returns non-fatal security hygiene warnings for the loaded
// configuration (insecure transport, disabled TLS verification, or overly
// permissive secret/token files).
func (c *Config) SecurityWarnings() []string {
	var warns []string
	checkFilePerm := func(label, path string) {
		if path == "" {
			return
		}
		if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
			warns = append(warns, fmt.Sprintf("%s (%s) has mode %s (accessible to other local users); run chmod 600", label, path, fi.Mode().Perm()))
		}
	}
	checkFilePerm("secret_key_file", c.SecretKeyFile)
	checkFilePerm("metrics.token_file", c.Metrics.TokenFile)
	checkFilePerm("healthchecks.ping_url_file", c.Healthchecks.PingURLFile)
	checkFilePerm("storage.s3.secret_key_file", c.Storage.S3.SecretKeyFile)
	checkFilePerm("auth.ldap.bind_password_file", c.Auth.LDAP.BindPasswordFile)
	checkFilePerm("smtp.password_file", c.SMTP.PasswordFile)
	if c.AllowFirstAdmin {
		warns = append(warns, "allow_first_admin is true; disable it once an administrator account exists")
	}
	if c.AllowRegistration {
		warns = append(warns, "allow_registration is true; unknown SSH keys can self-register accounts")
	}
	if c.CI.AllowDebug {
		warns = append(warns, "ci.allow_debug is true; interactive shells into running CI jobs are enabled")
	}
	if c.Mirror.AllowLoopback || c.Mirror.AllowPrivate {
		warns = append(warns, "mirror.allow_loopback or mirror.allow_private is true; outbound SSRF protections are relaxed")
	}
	if strings.TrimSpace(c.HTTP.PublicURL) == "" {
		warns = append(warns, "http.public_url is empty; Secure/__Host- cookies and Passkeys require an https:// public_url")
	}
	for _, p := range c.Auth.OIDC {
		checkFilePerm("auth.oidc["+p.Name+"].client_secret_file", p.ClientSecretFile)
		if strings.HasPrefix(strings.ToLower(p.Issuer), "http://") {
			warns = append(warns, fmt.Sprintf("auth.oidc[%s].issuer uses plaintext http://; use https:// in production", p.Name))
		}
	}
	if c.Auth.LDAP.Enabled {
		if strings.HasPrefix(strings.ToLower(c.Auth.LDAP.URL), "ldap://") && !c.Auth.LDAP.StartTLS {
			warns = append(warns, "auth.ldap.url uses plaintext ldap:// without starttls; credentials travel unencrypted")
		}
		if c.Auth.LDAP.InsecureSkipVerify {
			warns = append(warns, "auth.ldap.insecure_skip_verify is true; LDAP TLS certificate verification is disabled")
		}
	}
	if strings.EqualFold(c.Storage.Backend, "s3") {
		if strings.HasPrefix(strings.ToLower(c.Storage.S3.Endpoint), "http://") {
			warns = append(warns, "storage.s3.endpoint uses plaintext http://; object uploads and credentials are not TLS-encrypted")
		}
		if c.Storage.S3.InsecureSkipVerify {
			warns = append(warns, "storage.s3.insecure_skip_verify is true; S3 TLS certificate verification is disabled")
		}
	}
	if strings.HasPrefix(strings.ToLower(c.Healthchecks.PingURL), "http://") {
		warns = append(warns, "healthchecks.ping_url uses plaintext http://; whoever sees it can send pings in this server's name")
	}
	if c.SMTP.Enabled && strings.EqualFold(c.SMTP.TLS, "none") {
		warns = append(warns, "smtp.tls is set to none; outbound mail and SMTP credentials travel unencrypted")
	}
	return warns
}

func (c *Config) loadAndValidateAuth() error {
	if len(c.Auth.OIDC) > 0 {
		pub, err := url.Parse(c.HTTP.PublicURL)
		if err != nil || (pub.Scheme != "http" && pub.Scheme != "https") || pub.Host == "" {
			return errors.New("config: auth.oidc requires a valid http.public_url")
		}
		seen := map[string]bool{}
		for i := range c.Auth.OIDC {
			p := &c.Auth.OIDC[i]
			p.Name = strings.TrimSpace(p.Name)
			if err := validOIDCProviderName(p.Name); err != nil {
				return fmt.Errorf("config: auth.oidc[%d].name: %w", i, err)
			}
			key := strings.ToLower(p.Name)
			if seen[key] {
				return fmt.Errorf("config: auth.oidc: duplicate provider name %q", p.Name)
			}
			seen[key] = true
			p.Issuer = strings.TrimSpace(p.Issuer)
			u, err := url.Parse(p.Issuer)
			if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
				(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
				return fmt.Errorf("config: auth.oidc[%q].issuer requires HTTPS without credentials, query or fragment (HTTP only on a loopback IP)", p.Name)
			}
			p.ClientID = strings.TrimSpace(p.ClientID)
			if p.ClientID == "" {
				return fmt.Errorf("config: auth.oidc[%q].client_id is required", p.Name)
			}
			envKey := "FRG_AUTH_OIDC_" + strings.ToUpper(strings.ReplaceAll(p.Name, "-", "_")) + "_CLIENT_SECRET"
			if v := os.Getenv(envKey); v != "" {
				p.ClientSecret = v
			}
			p.ClientSecret = strings.TrimSpace(p.ClientSecret)
			if p.ClientSecret == "" && p.ClientSecretFile != "" {
				b, err := os.ReadFile(p.ClientSecretFile)
				if err != nil {
					return fmt.Errorf("config: auth.oidc[%q].client_secret_file: %w", p.Name, err)
				}
				p.ClientSecret = strings.TrimSpace(string(b))
				if p.ClientSecret == "" {
					return fmt.Errorf("config: auth.oidc[%q].client_secret_file: %s is empty", p.Name, p.ClientSecretFile)
				}
			}
			if p.DisplayName == "" {
				p.DisplayName = p.Name
			}
			if len(p.Scopes) == 0 {
				p.Scopes = []string{"openid", "profile", "email"}
			}
			if p.GroupsClaim == "" {
				p.GroupsClaim = "groups"
			}
		}
	}
	if c.Auth.LDAP.Enabled {
		l := &c.Auth.LDAP
		l.URL = strings.TrimSpace(l.URL)
		u, err := url.Parse(l.URL)
		if err != nil || (u.Scheme != "ldap" && u.Scheme != "ldaps") || u.Hostname() == "" {
			return errors.New("config: auth.ldap.url must be an ldap:// or ldaps:// URL with a host")
		}
		if u.Scheme == "ldap" && !l.StartTLS && !net.ParseIP(u.Hostname()).IsLoopback() {
			return errors.New("config: auth.ldap requires LDAPS or StartTLS outside loopback")
		}
		if l.StartTLS && u.Scheme == "ldaps" {
			return errors.New("config: auth.ldap.starttls cannot be used with ldaps://")
		}
		if l.BindPassword == "" && l.BindPasswordFile != "" {
			b, err := os.ReadFile(l.BindPasswordFile)
			if err != nil {
				return fmt.Errorf("config: auth.ldap.bind_password_file: %w", err)
			}
			l.BindPassword = strings.TrimRight(string(b), "\r\n")
			if l.BindPassword == "" {
				return fmt.Errorf("config: auth.ldap.bind_password_file: %s is empty", l.BindPasswordFile)
			}
		}
		l.UserBaseDN = strings.TrimSpace(l.UserBaseDN)
		if l.UserBaseDN == "" {
			return errors.New("config: auth.ldap.user_base_dn is required when auth.ldap.enabled is true")
		}
		if l.UserFilter == "" {
			l.UserFilter = "(uid=%s)"
		}
		if !strings.HasPrefix(l.UserFilter, "(") || !strings.HasSuffix(l.UserFilter, ")") || !strings.Contains(l.UserFilter, "%s") {
			return fmt.Errorf("config: auth.ldap.user_filter must be a parenthesized LDAP filter containing %%s, got %q", l.UserFilter)
		}
		// Reject any % placeholders other than %s to avoid malformed format strings.
		if strings.Contains(strings.ReplaceAll(l.UserFilter, "%s", ""), "%") {
			return fmt.Errorf("config: auth.ldap.user_filter may only use %%s placeholders, got %q", l.UserFilter)
		}
		if l.UsernameAttr == "" {
			l.UsernameAttr = "uid"
		}
		if l.EmailAttr == "" {
			l.EmailAttr = "mail"
		}
		if l.NameAttr == "" {
			l.NameAttr = "cn"
		}
	}
	return nil
}

func validOIDCProviderName(name string) error {
	if name == "" || len(name) > 32 {
		return errors.New("must be 1-32 characters")
	}
	if strings.EqualFold(name, "ldap") {
		return errors.New(`"ldap" is reserved`)
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || (i > 0 && (r == '-' || r == '_'))
		if !ok {
			return fmt.Errorf("must start with a-z or 0-9 and contain only a-z, 0-9, '-' or '_'; got %q", name)
		}
	}
	return nil
}

// loadMetricsToken reads metrics.token_file unless FRG_METRICS_TOKEN gave the
// token. A file that can't be read, or a token that is too short to resist
// guessing, is an error rather than a setting that is silently ignored.
// CICacheEnabled reports whether server-backed shared dependency caching is
// enabled (default true).
func (c *Config) CICacheEnabled() bool {
	return c.CI.CacheEnabled == nil || *c.CI.CacheEnabled
}

// StorageS3PathStyle reports whether path-style S3 URLs are used (default true,
// required for MinIO, OCI Object Storage, and most self-hosted S3 gateways).
func (c *Config) StorageS3PathStyle() bool {
	return c.Storage.S3.PathStyle == nil || *c.Storage.S3.PathStyle
}

func (c *Config) validateStorage() error {
	c.Storage.Backend = strings.ToLower(strings.TrimSpace(c.Storage.Backend))
	if c.Storage.Backend == "" {
		c.Storage.Backend = "local"
	}
	switch c.Storage.Backend {
	case "local":
		return nil
	case "s3":
		s3 := &c.Storage.S3
		s3.Endpoint = strings.TrimSpace(s3.Endpoint)
		s3.Bucket = strings.TrimSpace(s3.Bucket)
		s3.Region = strings.TrimSpace(s3.Region)
		if s3.Region == "" {
			s3.Region = "us-east-1"
		}
		if s3.Endpoint == "" {
			return errors.New("config: storage.s3.endpoint is required when storage.backend is s3")
		}
		u, err := url.Parse(s3.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("config: storage.s3.endpoint must be an http:// or https:// URL, got %q", s3.Endpoint)
		}
		if s3.Bucket == "" || strings.ContainsAny(s3.Bucket, "/\\ \t\r\n") {
			return fmt.Errorf("config: storage.s3.bucket is required and must be a valid bucket name")
		}
		if s3.SecretKey == "" && s3.SecretKeyFile != "" {
			b, err := os.ReadFile(s3.SecretKeyFile)
			if err != nil {
				return fmt.Errorf("config: storage.s3.secret_key_file: %w", err)
			}
			s3.SecretKey = strings.TrimSpace(string(b))
			if s3.SecretKey == "" {
				return fmt.Errorf("config: storage.s3.secret_key_file: %s is empty", s3.SecretKeyFile)
			}
		}
		if s3.PartSizeMB == 0 {
			s3.PartSizeMB = 16
		}
		if s3.PartSizeMB < 5 || s3.PartSizeMB > 512 {
			return fmt.Errorf("config: storage.s3.part_size_mb must be between 5 and 512, got %d", s3.PartSizeMB)
		}
		return nil
	default:
		return fmt.Errorf("config: storage.backend must be local or s3, got %q", c.Storage.Backend)
	}
}

func (c *Config) loadMetricsToken() error {
	c.Metrics.Token = strings.TrimSpace(c.Metrics.Token)
	if c.Metrics.Token == "" && c.Metrics.TokenFile != "" {
		b, err := os.ReadFile(c.Metrics.TokenFile)
		if err != nil {
			return fmt.Errorf("metrics.token_file: %w", err)
		}
		c.Metrics.Token = strings.TrimSpace(string(b))
	}
	if c.Metrics.TokenFile != "" && c.Metrics.Token == "" {
		return fmt.Errorf("metrics.token_file: %s is empty", c.Metrics.TokenFile)
	}
	if c.Metrics.Token != "" && len(c.Metrics.Token) < 16 {
		return errors.New("config: the metrics token needs at least 16 characters")
	}
	return nil
}

// loadHealthchecks reads healthchecks.ping_url_file unless the URL is given.
// Errors don't contain the URL: whoever knows it can send pings.
func (c *Config) loadHealthchecks() error {
	h := &c.Healthchecks
	h.PingURL = strings.TrimSpace(h.PingURL)
	if h.PingURL == "" && h.PingURLFile != "" {
		b, err := os.ReadFile(h.PingURLFile)
		if err != nil {
			return fmt.Errorf("config: healthchecks.ping_url_file: %w", err)
		}
		if h.PingURL = strings.TrimSpace(string(b)); h.PingURL == "" {
			return fmt.Errorf("config: healthchecks.ping_url_file: %s is empty", h.PingURLFile)
		}
	}
	if h.IntervalSeconds < MinHealthchecksInterval {
		return fmt.Errorf("config: healthchecks.interval_seconds must be at least %d", MinHealthchecksInterval)
	}
	if h.PingURL == "" {
		return nil
	}
	u, err := url.Parse(h.PingURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || strings.Trim(u.Path, "/") == "" || u.User != nil || u.Fragment != "" {
		return errors.New("config: healthchecks.ping_url must be the HTTP(S) ping URL of a check, such as https://hc-ping.com/<uuid>")
	}
	return nil
}

func (c *Config) validateSMTP() error {
	for _, raw := range c.HTTP.TrustedProxies {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if _, err := parseTrustedProxy(raw); err != nil {
			return fmt.Errorf("config: invalid http.trusted_proxies entry %q: %w", raw, err)
		}
	}
	if c.Git.MaxPackMB < 0 {
		return fmt.Errorf("config: git.max_pack_mb must be >= 0, got %d", c.Git.MaxPackMB)
	}
	if c.Git.TimeoutSeconds < 0 {
		return fmt.Errorf("config: git.timeout_seconds must be >= 0, got %d", c.Git.TimeoutSeconds)
	}
	if c.Audit.KeepDays < 0 || c.Audit.MaxRows < 0 {
		return errors.New("config: audit.keep_days and audit.max_rows must be >= 0")
	}
	c.SMTP.Host = strings.TrimSpace(c.SMTP.Host)
	c.SMTP.From = strings.TrimSpace(c.SMTP.From)
	c.SMTP.TLS = strings.ToLower(strings.TrimSpace(c.SMTP.TLS))
	if c.SMTP.Password == "" && c.SMTP.PasswordFile != "" {
		b, err := os.ReadFile(c.SMTP.PasswordFile)
		if err != nil {
			return fmt.Errorf("config: smtp.password_file: %w", err)
		}
		c.SMTP.Password = strings.TrimRight(string(b), "\r\n")
		if c.SMTP.Password == "" {
			return fmt.Errorf("config: smtp.password_file: %s is empty", c.SMTP.PasswordFile)
		}
	}
	if c.SMTP.TLS == "" {
		c.SMTP.TLS = "starttls"
	}
	switch c.SMTP.TLS {
	case "starttls", "tls", "none":
	default:
		return fmt.Errorf("config: smtp.tls must be starttls, tls, or none, got %q", c.SMTP.TLS)
	}
	if !c.SMTP.Enabled {
		return nil
	}
	if c.SMTP.Host == "" {
		return errors.New("config: smtp.host is required when smtp.enabled is true")
	}
	if strings.ContainsAny(c.SMTP.Host, " \t\r\n") {
		return fmt.Errorf("config: invalid smtp.host %q", c.SMTP.Host)
	}
	if c.SMTP.Port < 1 || c.SMTP.Port > 65535 {
		return fmt.Errorf("config: smtp.port must be 1..65535, got %d", c.SMTP.Port)
	}
	if c.SMTP.From == "" {
		return errors.New("config: smtp.from is required when smtp.enabled is true")
	}
	if strings.ContainsAny(c.SMTP.From, "\r\n\x00") {
		return errors.New("config: invalid smtp.from")
	}
	if _, err := mail.ParseAddress(c.SMTP.From); err != nil {
		return fmt.Errorf("config: invalid smtp.from %q: %w", c.SMTP.From, err)
	}
	return nil
}

func (c *Config) Path(parts ...string) string {
	return filepath.Join(append([]string{c.DataDir}, parts...)...)
}

func splitHostPort(addr string) (host, port string) {
	if h, p, err := net.SplitHostPort(addr); err == nil {
		return h, p
	}
	return strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]"), ""
}

// SSHCloneURL returns the clone URL for owner/name over SSH.
func (c *Config) SSHCloneURL(full string) string {
	host, port := splitHostPort(c.SSH.PublicAddr)
	if port == "" || port == "22" {
		if strings.Contains(host, ":") {
			return fmt.Sprintf("ssh://[%s]/%s.git", host, full)
		}
		return fmt.Sprintf("ssh://%s/%s.git", host, full)
	}
	return fmt.Sprintf("ssh://%s/%s.git", net.JoinHostPort(host, port), full)
}

func (c *Config) HTTPCloneURL(full string) string {
	return c.HTTP.PublicURL + "/" + full + ".git"
}

// SSHCommand returns the ssh invocation for the TUI / CLI.
func (c *Config) SSHCommand() string {
	host, port := splitHostPort(c.SSH.PublicAddr)
	if port == "" || port == "22" {
		return "ssh " + host
	}
	return fmt.Sprintf("ssh -p %s %s", port, host)
}

const Example = `# frg.yaml — all keys optional
name: frg
# TUI colour theme for users who haven't picked one (T in the TUI, or
# ssh host theme): default, catppuccin-mocha, nord, onedark, monokai-pro, …
theme: default
data_dir: ./data
ssh:
  listen: ":23231"
  public_addr: "git.example.com:23231"
http:
  listen: "127.0.0.1:23232"
  public_url: "https://git.example.com"
tui:
  enabled: true          # the terminal UI over SSH; false leaves git and the SSH commands
web:
  enabled: false         # web UI on the HTTP port; sign in with ssh host web-login
# Only enable first-admin signup on an isolated network.
allow_first_admin: false
# Let unknown SSH keys create regular accounts after provisioning.
allow_registration: false
# Let clients without a registered key / token read public repositories and
# packages. With false (and registration off) the SSH server refuses unknown
# keys at login. Repository and package access require authentication.
anonymous_read: false
initial_admin_keys:
  - "ssh-ed25519 AAAA... you@laptop"
initial_admin_name: admin   # rename later with: ssh host user rename NEW
# Key that encrypts CI secrets at rest; keep it outside data_dir.
# Create with: openssl rand -base64 32 > /etc/frg/secret.key && chmod 600 /etc/frg/secret.key
# Default: <data_dir>/secret.key. FRG_SECRET_KEY overrides with the key itself.
# secret_key_file: /etc/frg/secret.key
packages:
  enabled: true          # container registry at /v2/, generic files at /api/packages/
  max_blob_mb: 2048      # largest package blob or generic file accepted (0 = no limit)
  max_owner_bytes: 0     # per-owner package storage quota in bytes (0 = no limit)
  max_total_bytes: 0     # server-wide package storage quota in bytes (0 = no limit)
  keep_days: 0           # delete package versions older than this many days (0 = keep forever)
  keep_versions: 0       # preserve at least this many newest versions per package (0 = no minimum)
log:
  format: pretty         # pretty (human-readable) or json (one object per line)
  level: info            # debug, info, warn or error
ci:
  # Which repositories a runner serves, by its exact name. Easier to change:
  # ssh host runner repos NAME owner/name. If both are set, both apply.
  # runner_repos:
  #   builder-1: [acme/api, acme/web]
  #   builder-2: ["*"]   # every repository: whoever can push to any gets this machine
  stale_seconds: 90
  max_artifact_mb: 256
  max_log_mb: 16         # maximum total log size per job (0 = no limit)
  # The defaults of the next four are for servers installed with this version
  # or later; on older ones it is 0, no limit.
  # max_job_artifacts_mb: 1024    # total size of the artifacts of one job
  # max_repo_artifacts_mb: 10240  # and of all artifacts of a repository
  # keep_log_days: 180            # delete logs this many days after the run finished
  # keep_artifact_days: 180       # the same for artifacts, except the latest builds
  allow_debug: false              # interactive shell debugging into running CI jobs (opt-in)
  debug_max_minutes: 30           # max duration of one debug session (1–60)
  debug_max_sessions: 4           # max concurrent debug sessions server-wide (1–64)
mirror:
  allow_loopback: false  # let mirrors and webhooks connect to this machine (localhost)
  allow_private: false   # let mirrors and webhooks connect to private networks (RFC 1918, ULA, CGNAT)
lfs:
  max_object_mb: 5120    # largest Git LFS object accepted (0 = no limit)
attachments:
  enabled: true          # let people upload files to issues, pull requests and comments
  max_file_mb: 25        # largest file accepted (0 = no limit)
  max_repo_mb: 2048      # all attachments of a repository together (0 = no limit)
storage:
  backend: local         # local (default, under data_dir) or s3 (MinIO, AWS S3, OCI)
  # s3:
  #   endpoint: "http://127.0.0.1:9000"
  #   region: "us-east-1"
  #   bucket: "frg-objects"
  #   prefix: ""
  #   access_key: ""
  #   secret_key_file: /etc/frg/s3.secret
  #   path_style: true
  #   part_size_mb: 16
metrics:
  # Prometheus metrics at GET /metrics. Scrapers send the token below as
  # "Authorization: Bearer <token>"; a site admin's access token with the
  # site-admin scope works too. No repository or user names are exposed.
  enabled: false
  # Create with: openssl rand -hex 32 > /etc/frg/metrics.token && chmod 600 /etc/frg/metrics.token
  # FRG_METRICS_TOKEN overrides with the token itself.
  # token_file: /etc/frg/metrics.token
healthchecks:
  # Report to Healthchecks.io (or your own instance of it) that this server is
  # up, or why it isn't ready. Nothing is sent without a URL.
  # ping_url: "https://hc-ping.com/<uuid>"
  # or a file with the URL (mode 0600): whoever knows it can send pings
  # ping_url_file: /etc/frg/healthchecks.url
  interval_seconds: 300  # time between pings (at least 30)
pprof:
  # Optional Go pprof endpoints at /debug/pprof/* (default false).
  # Authenticated strictly with a site-admin access token (metrics.token is refused).
  enabled: false
  block_rate: 0          # runtime.SetBlockProfileRate (0 = off; e.g. 1000000 for 1ms)
  mutex_fraction: 0      # runtime.SetMutexProfileFraction (0 = off; e.g. 5 for 1/5)
smtp:
  # Optional outbound email notifications for users who enable them in account settings.
  enabled: false
  # host: smtp.example.com
  port: 587
  # username: ""
  # password: ""
  # from: "frg <noreply@example.com>"
  tls: starttls          # starttls | tls | none
# Optional external authentication (both off by default).
# auth:
#   oidc:
#     - name: sso
#       display_name: "Company SSO"
#       issuer: "https://idp.example.com/application/o/frg/"
#       client_id: "frg-client-id"
#       client_secret_file: /etc/frg/oidc-sso.secret   # or client_secret / FRG_AUTH_OIDC_SSO_CLIENT_SECRET
#       scopes: ["openid", "profile", "email"]         # default
#       auto_register: false                           # opt in to create accounts on first sign-in
#       admin_group: "frg-admins"                      # optional: sync site admin flag from groups claim
#       groups_claim: "groups"                         # default
#   ldap:
#     enabled: false
#     url: "ldaps://ldap.example.com:636"              # ldap:// or ldaps://
#     starttls: false                                  # upgrade ldap:// with StartTLS
#     insecure_skip_verify: false
#     bind_dn: "cn=frg-bind,ou=services,dc=example,dc=com"
#     bind_password_file: /etc/frg/ldap-bind.secret    # or bind_password / FRG_AUTH_LDAP_BIND_PASSWORD
#     user_base_dn: "ou=people,dc=example,dc=com"
#     user_filter: "(uid=%s)"                          # username is RFC 4515 escaped
#     username_attr: "uid"
#     email_attr: "mail"
#     name_attr: "cn"
#     admin_group_dn: "cn=frg-admins,ou=groups,dc=example,dc=com"
#     auto_register: false
`

// RegistryHost is the host[:port] of the container registry (the HTTP public
// URL without scheme), as used in image references: <host>/owner/name:tag.
func (c *Config) RegistryHost() string {
	h := c.HTTP.PublicURL
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	return strings.TrimRight(h, "/")
}

func parseTrustedProxy(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		return netip.ParsePrefix(s)
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	addr = addr.Unmap()
	bits := 32
	if addr.Is6() {
		bits = 128
	}
	return netip.PrefixFrom(addr, bits), nil
}

// IsTrustedProxy reports whether remoteAddr (host:port or bare IP) matches any
// configured http.trusted_proxies IP/CIDR entry.
func (c *Config) IsTrustedProxy(remoteAddr string) bool {
	if c == nil || len(c.HTTP.TrustedProxies) == 0 {
		return false
	}
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, raw := range c.HTTP.TrustedProxies {
		if pfx, err := parseTrustedProxy(strings.TrimSpace(raw)); err == nil && pfx.Contains(addr) {
			return true
		}
	}
	return false
}
