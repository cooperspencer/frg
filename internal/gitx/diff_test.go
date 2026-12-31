package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// commitFiles makes a bare repository whose main has one commit per map: all
// its files ("symlink:x" is a link to x).
func commitFiles(t *testing.T, commits ...map[string]string) (*Repo, []string) {
	t.Helper()
	ctx := context.Background()
	r, err := Init(ctx, filepath.Join(t.TempDir(), "r.git"), "main")
	if err != nil {
		t.Fatal(err)
	}
	var shas []string
	parent := ""
	for _, files := range commits {
		in := &bytes.Buffer{}
		fmt.Fprintf(in, "commit refs/heads/main\ncommitter T <t@e> 0 +0000\ndata 1\nc\n")
		if parent != "" {
			fmt.Fprintf(in, "from %s\n", parent)
		}
		fmt.Fprint(in, "deleteall\n")
		for name, content := range files {
			mode := "100644"
			if c, ok := strings.CutPrefix(content, "symlink:"); ok {
				mode, content = "120000", c
			}
			fmt.Fprintf(in, "M %s inline %s\ndata %d\n%s\n", mode, quoteC(name), len(content), content)
		}
		c := r.cmd(ctx, "fast-import", "--quiet")
		c.Stdin = in
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("fast-import: %v: %s", err, out)
		}
		sha, err := r.ResolveRef(ctx, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		shas, parent = append(shas, sha), sha
	}
	return r, shas
}

func quoteC(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, `\%03o`, s[i])
	}
	b.WriteByte('"')
	return b.String()
}

func diffOrTimeout(t *testing.T, r *Repo, from, to string) []FileDiff {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	files, err := r.Diff(ctx, from, to)
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	return files
}

// A line longer than the parser's buffer used to stop it, and git then waited
// forever for somebody to read the rest: anybody who could push could hang
// every view of a commit or pull request.
func TestSecurityDiffWithHugeLineNeitherHangsNorHidesFiles(t *testing.T) {
	r, shas := commitFiles(t,
		map[string]string{"z.txt": "old\n"},
		map[string]string{"a.txt": strings.Repeat("x", 5<<20) + "\nshort\n", "m.txt": "m\n", "z.txt": "evil\n"})
	files := diffOrTimeout(t, r, shas[0], shas[1])
	if len(files) != 3 {
		t.Fatalf("got %d files, want 3", len(files))
	}
	for _, f := range files {
		if big := f.NewPath == "a.txt"; f.Truncated != big {
			t.Errorf("%s: truncated=%v, want %v", f.NewPath, f.Truncated, big)
		}
		if len(f.Patch) > maxDiffLine+4096 {
			t.Errorf("%s: patch has %d bytes", f.NewPath, len(f.Patch))
		}
	}
	if !strings.Contains(files[0].Patch, "\n+short\n") || files[0].Additions != 2 {
		t.Errorf("the rest of the file with the long line is missing (+%d)", files[0].Additions)
	}
	if !strings.Contains(files[2].Patch, "+evil") {
		t.Errorf("z.txt: %q", files[2].Patch)
	}
}

func TestSecurityDiffListsFilesBeyondTheLimit(t *testing.T) {
	r, shas := commitFiles(t, map[string]string{"a": "1\n", "b": strings.Repeat("line\n", 1000), "c": "3\n"})
	out, err := r.run(context.Background(), nil, "diff", "--raw", "--patch", EmptyTree, shas[0], "--")
	if err != nil {
		t.Fatal(err)
	}
	files, complete, err := parseDiff(bytes.NewReader(out), 1500)
	if err != nil || complete {
		t.Fatalf("complete=%v err=%v", complete, err)
	}
	if len(files) != 3 || files[0].Truncated || !files[1].Truncated || !files[2].Truncated {
		t.Fatalf("files: %+v", files)
	}
	// not even the list fits: no diff at all rather than half a list
	if _, _, err := parseDiff(bytes.NewReader(out), 60); !errors.Is(err, ErrDiffTooLarge) {
		t.Fatalf("err = %v, want ErrDiffTooLarge", err)
	}
	// every other limit must neither panic nor lose a file
	for n := int64(1); n < 700; n++ {
		if files, _, err := parseDiff(bytes.NewReader(out), n); err == nil && len(files) != 3 {
			t.Fatalf("limit %d: %d files", n, len(files))
		}
	}
}

// File names come from whoever pushes, and must not be mistaken for others.
func TestSecurityDiffFileNames(t *testing.T) {
	names := []string{"x b/safe.txt", "ünï.txt", "tab\there", "new\nline", `quo"te\`, " lead", "diff --git a", "@@ -1 +1 @@"}
	files := map[string]string{}
	for _, n := range names {
		files[n] = "diff --git a/fake b/fake\n@@ -1 +1 @@\n+x\n"
	}
	r, shas := commitFiles(t, files)
	got := map[string]FileDiff{}
	for _, f := range diffOrTimeout(t, r, "", shas[0]) {
		got[f.NewPath] = f
	}
	if len(got) != len(names) {
		t.Errorf("got %d files, want %d", len(got), len(names))
	}
	for _, n := range names {
		if f, ok := got[n]; !ok || f.Status != "A" || f.OldPath != n || f.Additions != 3 {
			t.Errorf("%q: %+v (found: %v)", n, f, ok)
		}
	}
}

func TestDiffStatuses(t *testing.T) {
	body := strings.Repeat("same\n", 20)
	r, shas := commitFiles(t,
		map[string]string{"mod": "1\n", "del": "gone\n", "old": body, "kind": "file\n", "bin": "\x00a"},
		map[string]string{"mod": "2\n", "add": "new\n", "new": body, "kind": "symlink:target", "bin": "\x00b"})
	got := map[string]string{}
	for _, f := range diffOrTimeout(t, r, shas[0], shas[1]) {
		k := f.Status + " " + f.OldPath + ">" + f.NewPath
		got[k] = f.Patch
		if f.Binary != (f.NewPath == "bin") {
			t.Errorf("%s: binary=%v", k, f.Binary)
		}
		if f.Truncated {
			t.Errorf("%s is truncated", k)
		}
	}
	for k, patch := range map[string]string{
		"M mod>mod": "+2", "D del>del": "-gone", "A add>add": "+new", "R old>new": "",
		"D kind>kind": "-file", "A kind>kind": "+target", "M bin>bin": "",
	} {
		if p, ok := got[k]; !ok || !strings.Contains(p, patch) {
			t.Errorf("%s: %q (found: %v)", k, p, ok)
		}
	}
	if len(got) != 7 {
		t.Errorf("got %d files: %v", len(got), got)
	}
	if fs := diffOrTimeout(t, r, shas[1], shas[1]); len(fs) != 0 {
		t.Errorf("no change: %v", fs)
	}
	if _, err := r.Diff(context.Background(), shas[0], strings.Repeat("1", 40)); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown commit: %v", err)
	}
}

// Whatever git prints is held in memory, and compresses well enough for a
// small push to expand to gigabytes.
func TestSecurityGitOutputIsBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell")
	}
	script := filepath.Join(t.TempDir(), "endless")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nwhile :; do echo xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := outputMax(exec.CommandContext(ctx, script), 1<<20)
	if !errors.Is(err, ErrOutputTooLarge) || out != nil {
		t.Fatalf("got %d bytes, err %v", len(out), err)
	}
}

// Pipeline includes pass what is left of their size limit: 0 meant no limit.
func TestSecurityBlobWithoutBudgetReadsNothing(t *testing.T) {
	r, shas := commitFiles(t, map[string]string{"f": "content"})
	for _, limit := range []int64{0, -1} {
		b, more, err := r.Blob(context.Background(), shas[0], "f", limit)
		if err != nil || len(b) != 0 || !more {
			t.Errorf("limit %d: %q, more=%v, err=%v", limit, b, more, err)
		}
	}
}
