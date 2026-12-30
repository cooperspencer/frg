package forge

import (
	"context"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/rs/zerolog"
)

func TestClassifyFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path string
		want string
		ok   bool
	}{
		{"main.go", "Go", true},
		{"cmd/app/server.go", "Go", true},
		{"src/lib.rs", "Rust", true},
		{"web/app.tsx", "TypeScript", true},
		{"scripts/deploy.sh", "Shell", true},
		{"Dockerfile", "Dockerfile", true},
		{"Dockerfile.prod", "Dockerfile", true},
		{"Containerfile", "Dockerfile", true},
		{"Makefile", "Makefile", true},
		{"packaging/app.spec", "RPM Spec", true},
		{"CMakeLists.txt", "CMake", true},
		{"flake.nix", "Nix", true},
		// Ignored vendored, generated, and non-code files:
		{"vendor/github.com/foo/bar.go", "", false},
		{"node_modules/pkg/index.js", "", false},
		{"third_party/zlib/adler32.c", "", false},
		{"static/app.min.js", "", false},
		{"static/app.min.css", "", false},
		{"api/types.pb.go", "", false},
		{"api/types.gen.go", "", false},
		{"README.md", "", false},
		{"package-lock.json", "", false},
		{"go.sum", "", false},
		{"config.yaml", "", false},
	} {
		name, color, ok := ClassifyFile(tc.path)
		if ok != tc.ok || name != tc.want {
			t.Errorf("ClassifyFile(%q) = (%q, %q, %v), want (%q, _, %v)", tc.path, name, color, ok, tc.want, tc.ok)
		}
		if ok && (len(color) != 7 || color[0] != '#') {
			t.Errorf("ClassifyFile(%q) color = %q, want #RRGGBB", tc.path, color)
		}
	}
}

func TestComputeAndSummarizeLanguages(t *testing.T) {
	t.Parallel()

	files := []gitx.FileSize{
		{Path: "main.go", Size: 600},
		{Path: "util.go", Size: 200},
		{Path: "web/index.html", Size: 100},
		{Path: "web/app.css", Size: 50},
		{Path: "web/app.js", Size: 25},
		{Path: "scripts/build.sh", Size: 15},
		{Path: "Dockerfile", Size: 10},
		{Path: "vendor/dep/huge.go", Size: 99999}, // ignored
		{Path: "README.md", Size: 5000},           // ignored
	}
	stats := ComputeLanguages(files)
	if len(stats) != 6 {
		t.Fatalf("len(stats) = %d, want 6: %+v", len(stats), stats)
	}
	if stats[0].Name != "Go" || stats[0].Bytes != 800 || stats[0].Percent != 80.0 {
		t.Errorf("stats[0] = %+v, want Go 800B 80.0%%", stats[0])
	}
	if stats[1].Name != "HTML" || stats[1].Bytes != 100 || stats[1].Percent != 10.0 {
		t.Errorf("stats[1] = %+v, want HTML 100B 10.0%%", stats[1])
	}

	sum := SummarizeLanguages(stats, 3)
	if len(sum) != 4 {
		t.Fatalf("len(sum) = %d, want 4: %+v", len(sum), sum)
	}
	if sum[3].Name != "Other" || sum[3].Bytes != 50 || sum[3].Percent != 5.0 {
		t.Errorf("Other bucket = %+v, want Other 50B 5.0%%", sum[3])
	}
}

func TestRepoLanguagesAuthAndEmpty(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()

	alice, err := f.Store.CreateUser(ctx, "alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := f.CreateRepo(ctx, alice, "alice", "secret", "", true)
	if err != nil {
		t.Fatal(err)
	}
	// Empty repo returns nil, nil for authorized user.
	langs, err := f.RepoLanguages(ctx, alice, priv, "")
	if err != nil || len(langs) != 0 {
		t.Fatalf("empty RepoLanguages = (%v, %v), want (nil, nil)", langs, err)
	}
	// Unauthorized user is rejected.
	if _, err := f.RepoLanguages(ctx, bob, priv, ""); err != ErrForbidden {
		t.Fatalf("bob RepoLanguages err = %v, want ErrForbidden", err)
	}
}
