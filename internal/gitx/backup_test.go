package gitx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCopyObjects: git puts objects into packs, and packs into other packs,
// while they are copied. The copy has all objects anyway.
func TestCopyObjects(t *testing.T) {
	ctx := context.Background()
	for _, when := range []string{"first object", ".pack", ".idx", "never"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			r, err := Init(ctx, filepath.Join(t.TempDir(), "r.git"), "main")
			if err != nil {
				t.Fatal(err)
			}
			head := ""
			commit := func(n int) {
				t.Helper()
				for range n {
					if head, err = r.WriteFiles(ctx, "main", map[string][]byte{"f": []byte("content after " + head)}, "c", Signature{Name: "a", Email: "a@x"}, head); err != nil {
						t.Fatal(err)
					}
				}
			}
			repack := func(args ...string) {
				t.Helper()
				if _, err := r.run(ctx, nil, append([]string{"repack", "-q"}, args...)...); err != nil {
					t.Fatal(err)
				}
			}
			commit(3)
			repack("-d")
			commit(3)
			repack("-d")
			commit(5)

			dst, err := Init(ctx, filepath.Join(t.TempDir(), "copy.git"), "main")
			if err != nil {
				t.Fatal(err)
			}
			n, replaced := 0, false
			err = r.CopyObjects(ctx, map[string]bool{}, func(name string) error {
				if !replaced && (strings.HasSuffix(name, when) || when == "first object") {
					replaced = true
					repack("-a", "-d")
				}
				b, err := os.ReadFile(filepath.Join(r.Path, name))
				if err != nil {
					return err
				}
				n++
				to := filepath.Join(dst.Path, name)
				os.MkdirAll(filepath.Dir(to), 0o755)
				return os.WriteFile(to, b, 0o600)
			})
			if err != nil {
				t.Fatal(err)
			}
			if replaced == (when == "never") {
				t.Fatal("not what this test is about")
			}
			if err := dst.UpdateRef(ctx, "refs/heads/main", head, ZeroSHA); err != nil {
				t.Fatal(err)
			}
			if err := dst.CheckObjects(ctx, true); err != nil {
				t.Errorf("after %d files: %v", n, err)
			}
			if when == "never" {
				os.Remove(filepath.Join(dst.Path, "objects", head[:2], head[2:]))
				if err := dst.CheckObjects(ctx, false); err == nil {
					t.Error("a missing commit wasn't noticed")
				}
			}
		})
	}
}
