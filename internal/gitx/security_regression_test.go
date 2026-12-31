package gitx

import (
	"strings"
	"testing"
)

func TestSecurityCleanEnvStripsAllServerAndCloudSecrets(t *testing.T) {
	secrets := map[string]string{
		"FRG_SECRET_KEY":                  "master-secret",
		"FRG_RUNNER_TOKEN":                "fgr_tok",
		"FRG_METRICS_TOKEN":               "metrics-secret",
		"FRG_SMTP_PASSWORD":               "smtp-pass",
		"FRG_AUTH_LDAP_BIND_PASSWORD":     "ldap-pass",
		"FRG_STORAGE_S3_ACCESS_KEY":       "s3-ak",
		"FRG_STORAGE_S3_SECRET_KEY":       "s3-sk",
		"FRG_AUTH_OIDC_SSO_CLIENT_SECRET": "oidc-secret",
		"AWS_SECRET_ACCESS_KEY":           "aws-secret",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}
	env := CleanEnv()
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, forbidden := secrets[k]; forbidden {
			t.Errorf("CleanEnv leaked secret environment variable %q", k)
		}
	}
}
