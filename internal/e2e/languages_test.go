package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/forge"
)

func TestRepoLanguagesAcrossInterfaces(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	if _, err := e.f.CreateRepo(ctx, e.admin, "admin", "polyglot", "multi-language repo", false); err != nil {
		t.Fatal(err)
	}
	dir := e.push(t, "admin/polyglot", map[string]string{
		"main.go":                 strings.Repeat("package main\nfunc f() {}\n", 20), // ~500B Go
		"web/app.js":              strings.Repeat("console.log('hi');\n", 10),        // ~190B JS
		"web/style.css":           strings.Repeat("body { color: #111; }\n", 5),      // ~110B CSS
		"Dockerfile":              "FROM alpine:3.20\nRUN echo hi\n",                 // Dockerfile
		"vendor/dep/ignored.go":   strings.Repeat("// vendored\n", 500),              // must be ignored
		"README.md":               strings.Repeat("# documentation\n", 200),          // must be ignored
		"static/bundle.min.js":    strings.Repeat("var x=1;", 500),                   // must be ignored
		"packaging/polyglot.spec": "Name: polyglot\nVersion: 1.0\n",                  // RPM Spec
	})

	// Add a second branch with Rust code to verify per-ref language breakdown.
	git(t, dir, "checkout", "-q", "-b", "rust-rewrite")
	if err := os.WriteFile(filepath.Join(dir, "main.rs"), []byte(strings.Repeat("fn main() { println!(\"hi\"); }\n", 80)), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "main.rs")
	git(t, dir, "commit", "-qm", "add rust")
	git(t, dir, "push", "-q", "origin", "rust-rewrite")

	// 1. Web UI on default branch: SVG language bar + legend, zero inline style attributes.
	code, body, _ := e.page("/admin/polyglot")
	if code != 200 {
		t.Fatalf("GET /admin/polyglot = %d", code)
	}
	has(t, "web languages bar", body,
		"<h2>Languages</h2>",
		`class="langbar"`,
		`fill="#00ADD8"`,
		"<b>Go</b>",
		"<b>JavaScript</b>",
		"<b>CSS</b>",
		"<b>Dockerfile</b>",
		"<b>RPM Spec</b>",
	)
	hasNot(t, "web languages no inline style", body, `style="`)

	// Web UI on rust-rewrite branch shows Rust as top language.
	code, branchBody, _ := e.page("/admin/polyglot/tree/rust-rewrite")
	if code != 200 {
		t.Fatalf("GET /admin/polyglot/tree/rust-rewrite = %d", code)
	}
	has(t, "branch languages", branchBody, "<b>Rust</b>", `fill="#dea584"`)

	// 2. REST API: GET /api/v1/repos/admin/polyglot/languages
	var langs []forge.LanguageStat
	if status := e.api("GET", "/api/v1/repos/admin/polyglot/languages", nil, &langs); status != 200 {
		t.Fatalf("GET languages API = %d", status)
	}
	if len(langs) != 5 {
		t.Fatalf("API langs = %+v, want 5 languages", langs)
	}
	if langs[0].Name != "Go" || langs[0].Bytes <= 0 || langs[0].Percent < 50 {
		t.Fatalf("top language = %+v, want Go > 50%%", langs[0])
	}

	var rustLangs []forge.LanguageStat
	if status := e.api("GET", "/api/v1/repos/admin/polyglot/languages?ref=rust-rewrite", nil, &rustLangs); status != 200 {
		t.Fatalf("GET languages?ref=rust-rewrite = %d", status)
	}
	if len(rustLangs) == 0 || rustLangs[0].Name != "Rust" {
		t.Fatalf("rust-rewrite top language = %+v, want Rust", rustLangs)
	}
}
