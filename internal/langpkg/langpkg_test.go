package langpkg

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSemver(t *testing.T) {
	valid := []string{"0.0.0", "1.2.3", "1.2.3-alpha", "1.2.3-alpha.1", "1.2.3+build.123", "1.2.3-rc.1+sha.abc"}
	for _, v := range valid {
		if !ValidSemver(v) {
			t.Errorf("ValidSemver(%q) = false, want true", v)
		}
		if !ValidGoVersion("v" + v) {
			t.Errorf("ValidGoVersion(%q) = false, want true", "v"+v)
		}
	}
	invalid := []string{"", "1", "1.2", "01.2.3", "1.02.3", "v1.2.3", "1.2.3-", "1.2.3+", "1.2.3-01", "1.2.3/foo", "../1.2.3"}
	for _, v := range invalid {
		if ValidSemver(v) {
			t.Errorf("ValidSemver(%q) = true, want false", v)
		}
	}

	order := []string{"0.1.0", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.1.0", "2.0.0"}
	for i := 0; i < len(order)-1; i++ {
		if got := CompareSemver(order[i], order[i+1]); got >= 0 {
			t.Errorf("CompareSemver(%q, %q) = %d, want < 0", order[i], order[i+1], got)
		}
		if got := CompareSemver(order[i+1], order[i]); got <= 0 {
			t.Errorf("CompareSemver(%q, %q) = %d, want > 0", order[i+1], order[i], got)
		}
	}

	if got := SelectLatestGoVersion([]string{"v1.0.0", "v1.2.0", "v2.0.0-rc.1"}); got != "v1.2.0" {
		t.Errorf("SelectLatestGoVersion = %q, want v1.2.0", got)
	}
	if got := SelectLatestGoVersion([]string{"v0.1.0-alpha.1", "v0.1.0-beta.1"}); got != "v0.1.0-beta.1" {
		t.Errorf("SelectLatestGoVersion prerelease-only = %q, want v0.1.0-beta.1", got)
	}
}

func TestNPMValidation(t *testing.T) {
	for _, ok := range []string{"pkg", "my-pkg", "my.pkg_1", "@acme/api", "@org-1/sub.pkg"} {
		if !ValidNPMName(ok) {
			t.Errorf("ValidNPMName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "Upper", "@acme", "@acme/", "@acme/a/b", "../evil", "@acme/..", ".hidden", "_priv"} {
		if ValidNPMName(bad) {
			t.Errorf("ValidNPMName(%q) = true, want false", bad)
		}
	}
	if got := NPMTarballName("@acme/api", "1.2.3"); got != "api-1.2.3.tgz" {
		t.Errorf("NPMTarballName = %q, want api-1.2.3.tgz", got)
	}
	if !ValidNPMDistTag("latest") || !ValidNPMDistTag("next") || !ValidNPMDistTag("canary-1") {
		t.Error("valid dist-tags rejected")
	}
	if ValidNPMDistTag("1.0.0") || ValidNPMDistTag("v1.0.0") || ValidNPMDistTag("../x") {
		t.Error("invalid dist-tags accepted")
	}
}

func TestPyPIValidationAndSimpleIndex(t *testing.T) {
	if got := NormalizePyPIName("My_Pkg..Name---1"); got != "my-pkg-name-1" {
		t.Errorf("NormalizePyPIName = %q, want my-pkg-name-1", got)
	}
	for _, ok := range []string{"pkg-1.0.0-py3-none-any.whl", "pkg-1.0.0.tar.gz", "pkg-1.0.0.zip"} {
		if !ValidPyPIFilename(ok) {
			t.Errorf("ValidPyPIFilename(%q) = false", ok)
		}
	}
	for _, bad := range []string{"../pkg.whl", "a/b.whl", "pkg.exe", ".whl", "pkg..whl"} {
		if ValidPyPIFilename(bad) {
			t.Errorf("ValidPyPIFilename(%q) = true, want false", bad)
		}
	}

	html := string(BuildPyPISimpleProjectHTML("my-pkg", []PyPISimpleFile{
		{
			Filename:       "my_pkg-1.0.0-py3-none-any.whl",
			URL:            "/api/packages/acme/pypi/files/my-pkg/1.0.0/my_pkg-1.0.0-py3-none-any.whl",
			SHA256:         "deadbeef",
			RequiresPython: `>=3.9,<4.0"`,
		},
	}))
	if !strings.Contains(html, `data-requires-python="&gt;=3.9,&lt;4.0&#34;"`) {
		t.Errorf("PEP 503 HTML did not properly escape requires-python:\n%s", html)
	}
	if !strings.Contains(html, `#sha256=deadbeef`) {
		t.Errorf("PEP 503 HTML missing sha256 fragment:\n%s", html)
	}

	js := string(BuildPyPISimpleProjectJSON("my-pkg", []PyPISimpleFile{
		{Filename: "my_pkg-1.0.0.whl", URL: "/f", SHA256: "abc", RequiresPython: ">=3.10"},
	}))
	if !strings.Contains(js, `"api-version":"1.1"`) || !strings.Contains(js, `"requires-python":">=3.10"`) {
		t.Errorf("PEP 691 JSON unexpected: %s", js)
	}
}

func TestGoPathEscaping(t *testing.T) {
	esc, err := EscapeGoPath("example.com/MyMod/SubPkg")
	if err != nil || esc != "example.com/!my!mod/!sub!pkg" {
		t.Fatalf("EscapeGoPath = %q, %v", esc, err)
	}
	unesc, err := UnescapeGoPath(esc)
	if err != nil || unesc != "example.com/MyMod/SubPkg" {
		t.Fatalf("UnescapeGoPath = %q, %v", unesc, err)
	}
	for _, bad := range []string{"example.com/MyMod", "example.com/!", "example.com/!1", "example.com/!A"} {
		if _, err := UnescapeGoPath(bad); err == nil {
			t.Errorf("UnescapeGoPath(%q) succeeded, want error", bad)
		}
	}
}

func writeTestZip(t *testing.T, entries map[string]string, symlink string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if symlink != "" {
		hdr := &zip.FileHeader{Name: symlink, Method: zip.Deflate}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("/etc/passwd"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "mod.zip")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInspectGoZip(t *testing.T) {
	good := writeTestZip(t, map[string]string{
		"example.com/MyMod@v1.0.0/go.mod":  "module example.com/MyMod // comment\n\ngo 1.22\n",
		"example.com/MyMod@v1.0.0/main.go": "package mymod\n",
	}, "")
	mod, ver, goMod, err := InspectGoZip(good, "", "")
	if err != nil || mod != "example.com/MyMod" || ver != "v1.0.0" || !strings.Contains(goMod, "go 1.22") {
		t.Fatalf("InspectGoZip valid = (%q, %q, %q, %v)", mod, ver, goMod, err)
	}

	// Mismatched expected version
	if _, _, _, err := InspectGoZip(good, "example.com/MyMod", "v1.0.1"); err == nil {
		t.Error("expected error on mismatched version")
	}

	// Path traversal rejected
	trav := writeTestZip(t, map[string]string{
		"example.com/MyMod@v1.0.0/go.mod":  "module example.com/MyMod\n",
		"example.com/MyMod@v1.0.0/../evil": "nope",
	}, "")
	if _, _, _, err := InspectGoZip(trav, "", ""); err == nil {
		t.Error("path traversal zip was accepted")
	}

	// Symlink rejected
	sym := writeTestZip(t, map[string]string{
		"example.com/MyMod@v1.0.0/go.mod": "module example.com/MyMod\n",
	}, "example.com/MyMod@v1.0.0/link")
	if _, _, _, err := InspectGoZip(sym, "", ""); err == nil {
		t.Error("symlink zip was accepted")
	}

	// Mismatched module directive in go.mod rejected
	mismatch := writeTestZip(t, map[string]string{
		"example.com/MyMod@v1.0.0/go.mod": "module example.com/Other\n",
	}, "")
	if _, _, _, err := InspectGoZip(mismatch, "", ""); err == nil {
		t.Error("mismatched go.mod module directive was accepted")
	}

	// Missing go.mod rejected
	noMod := writeTestZip(t, map[string]string{
		"example.com/MyMod@v1.0.0/main.go": "package mymod\n",
	}, "")
	if _, _, _, err := InspectGoZip(noMod, "example.com/MyMod", "v1.0.0"); err == nil {
		t.Error("zip without go.mod was accepted")
	}
}
