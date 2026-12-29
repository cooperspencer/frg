package main

import (
	"os"
	"strings"
	"testing"
)

func TestLegacyEnv(t *testing.T) {
	// Clear any inherited FORGE_* / FRG_* variables (for example when running
	// inside an FRG CI job) while restoring them after the test.
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "FORGE_") || strings.HasPrefix(k, "FRG_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("FORGE_NAME", "old")
	t.Setenv("FORGE_DATA_DIR", "/old")
	t.Setenv("FRG_DATA_DIR", "/new")
	t.Setenv("FRG_NAME", "")
	legacyVars = nil
	legacyEnv()
	if got := os.Getenv("FRG_NAME"); got != "old" {
		t.Errorf("FRG_NAME = %q, want the FORGE_NAME value", got)
	}
	if got := os.Getenv("FRG_DATA_DIR"); got != "/new" {
		t.Errorf("FRG_DATA_DIR = %q, want FRG_* to win", got)
	}
	if len(legacyVars) != 2 {
		t.Errorf("legacyVars = %v", legacyVars)
	}
}
