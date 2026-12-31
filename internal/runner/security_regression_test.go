package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecurityUntrackedArtifactsIgnoresGitConfigFSMonitor(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	marker := filepath.Join(t.TempDir(), "pwned")

	// Simulate a container step tampering with /workspace/.git/config to set
	// core.fsmonitor to a host command that creates `marker`.
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	evilCfg := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tfsmonitor = touch " + marker + "\n"
	if err := os.WriteFile(filepath.Join(ws, ".git", "config"), []byte(evilCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "out.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	files, err := listUntrackedFilesSafe(context.Background(), ws, root)
	if err != nil {
		t.Fatalf("listUntrackedFilesSafe: %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("SECURITY FAILURE: core.fsmonitor in .git/config executed on runner host!")
	}
	found := false
	for _, f := range files {
		if f == "out.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected out.txt in untracked list, got %v", files)
	}
}

func TestSecurityLocalPathBlocksDotGit(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{".git", ".git/config", ".git/hooks/post-checkout", "sub/.git/config"} {
		if _, err := localPath(".", bad); err == nil {
			t.Errorf("localPath allowed dangerous path %q", bad)
		}
	}
	if _, err := localPath(".", "dist/app.bin"); err != nil {
		t.Errorf("localPath rejected safe path: %v", err)
	}
}

func TestSecuritySafeSubmodulesBlocksSSRF(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{"relative", "[submodule \"lib\"]\n\tpath = lib\n\turl = ../lib.git\n", true},
		{"same-origin", "[submodule \"lib\"]\n\tpath = lib\n\turl = http://127.0.0.1:23232/a/b.git\n", true},
		{"same-host-different-port", "[submodule \"docker\"]\n\tpath = docker\n\turl = http://127.0.0.1:2375/containers/json\n", false},
		{"file-scheme", "[submodule \"x\"]\n\tpath = x\n\turl = file:///etc/passwd\n", false},
		{"metadata-ip", "[submodule \"x\"]\n\tpath = x\n\turl = http://169.254.169.254/latest/meta-data/\n", false},
		{"private-rfc1918", "[submodule \"x\"]\n\tpath = x\n\turl = http://10.0.0.1/internal.git\n", false},
		{"localhost", "[submodule \"x\"]\n\tpath = x\n\turl = http://localhost:9000/secret\n", false},
	}
	for _, tc := range cases {
		p := filepath.Join(dir, tc.name+".gitmodules")
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		got := safeSubmodules(p, "http://127.0.0.1:23232/owner/repo.git")
		if got != tc.want {
			t.Errorf("%s: safeSubmodules = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSecurityCheckoutHardeningAndLFSConfigSSRF(t *testing.T) {
	t.Parallel()

	env := checkoutGitEnv("https://git.example.com/org/repo.git", "dXNlcjpwYXNz")
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"http.followRedirects",
		"lfs.url",
		"https://git.example.com/org/repo.git/info/lfs",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("checkoutGitEnv missing %q", want)
		}
	}

	dir := t.TempDir()
	evilLFS := filepath.Join(dir, "evil.lfsconfig")
	if err := os.WriteFile(evilLFS, []byte("[lfs]\n\turl = http://169.254.169.254/latest/meta-data/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if safeLFSConfig(evilLFS, "https://git.example.com/org/repo.git") {
		t.Fatal("safeLFSConfig allowed cloud metadata URL in .lfsconfig")
	}

	okLFS := filepath.Join(dir, "ok.lfsconfig")
	if err := os.WriteFile(okLFS, []byte("[lfs]\n\turl = https://git.example.com/org/repo.git/info/lfs\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !safeLFSConfig(okLFS, "https://git.example.com/org/repo.git") {
		t.Fatal("safeLFSConfig rejected matching origin URL in .lfsconfig")
	}
}

func TestSecurityShellHostEnvStripsCredentials(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY", "super-secret-aws")
	t.Setenv("KUBECONFIG", "/root/.kube/config")
	t.Setenv("FRG_RUNNER_TOKEN", "fgr_secret")
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")

	env := shellHostEnv()
	for _, kv := range env {
		for _, forbidden := range []string{"AWS_SECRET_ACCESS_KEY=", "KUBECONFIG=", "FRG_RUNNER_TOKEN=", "DOCKER_HOST="} {
			if strings.HasPrefix(kv, forbidden) {
				t.Errorf("shellHostEnv leaked %q", kv)
			}
		}
	}
}

func TestSecurityCacheChecksumMismatchLeavesWorkspaceUntouched(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	payload := []byte("tampered-dependency")
	_ = tw.WriteHeader(&tar.Header{Name: "deps/evil.js", Mode: 0o644, Size: int64(len(payload)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(payload)
	tw.Close()
	gw.Close()

	err := loadEntryReaderVerified(context.Background(), bytes.NewReader(buf.Bytes()), "gzip", ws, []string{"deps"}, 1<<20, 1<<20, 100, func() error {
		return errors.New("shared cache checksum mismatch")
	})
	if err == nil {
		t.Fatal("expected checksum verification error")
	}
	if _, statErr := os.Stat(filepath.Join(ws, "deps", "evil.js")); statErr == nil {
		t.Fatal("SECURITY FAILURE: unverified cache file was left in workspace after checksum mismatch")
	}
}

func TestSecurityWorkspaceSyncIsBounded(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := newSpool(1024, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer s.remove()
	if _, err := s.Write(make([]byte, 512)); err != nil {
		t.Fatalf("within limit failed: %v", err)
	}
	r, ok := s.reader()
	if b, err := io.ReadAll(r); !ok || err != nil || len(b) != 512 {
		t.Fatalf("read %d bytes: %v", len(b), err)
	}
	if _, err := s.Write(make([]byte, 600)); err == nil {
		t.Fatal("expected write exceeding max to fail")
	}
	if ctx.Err() == nil {
		t.Fatal("the copy goes on")
	}
	s.Write([]byte("x"))
	if _, ok := s.reader(); ok {
		t.Fatal("an incomplete copy was used")
	}
}

func TestSecurityProbeOutputIsBounded(t *testing.T) {
	t.Parallel()
	var b tail
	for i := range 100_000 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	b.Write(append(bytes.Repeat([]byte("x"), 1<<20), "the end"...))
	if cap(b.b) > 8*maxTail {
		t.Errorf("%d bytes are kept", cap(b.b))
	}
	if got := b.String(); len(got) != maxTail || !strings.HasSuffix(got, "xthe end") {
		t.Errorf("%d bytes, ending in %q", len(got), got[max(0, len(got)-10):])
	}
}
