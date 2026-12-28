package webui

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/rs/zerolog"
)

// BenchmarkRepoBrowsing measures server-rendered web UI repository browsing:
// home list, repository root (tree + README + language bar), syntax-highlighted
// blob view, and commit history.
func BenchmarkRepoBrowsing(b *testing.B) {
	cfg := config.Default()
	cfg.DataDir = b.TempDir()
	cfg.Web.Enabled = true
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	ctx := context.Background()
	u, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		b.Fatal(err)
	}
	for i := range 40 {
		r, err := f.CreateRepo(ctx, u, "admin", fmt.Sprintf("proj-%02d", i), "example repository", false)
		if err != nil {
			b.Fatal(err)
		}
		if i == 0 {
			files := map[string][]byte{
				"README.md":  []byte("# Project 00\n\n```go\npackage main\nfunc main() {}\n```\n"),
				"main.go":    []byte("package main\n\n" + strings.Repeat("func compute(x int) int { return x * 2 }\n", 80)),
				"web/app.js": []byte(strings.Repeat("export function hi(name) { return `hi ${name}`; }\n", 20)),
			}
			for k := range 5 {
				if _, err := f.Git(r).WriteFiles(ctx, "main", files, fmt.Sprintf("commit %d", k), gitx.Signature{Name: "admin", Email: "a@x"}, ""); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	ui := New(f)

	for _, tc := range []struct {
		name string
		path string
	}{
		{"home", "/"},
		{"repo_root", "/admin/proj-00"},
		{"blob_highlight", "/admin/proj-00/blob/main/main.go"},
		{"commits", "/admin/proj-00/commits"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				req := httptest.NewRequest("GET", tc.path, nil)
				rec := httptest.NewRecorder()
				ui.ServeHTTP(rec, req)
				if rec.Code != 200 {
					b.Fatalf("GET %s = %d", tc.path, rec.Code)
				}
			}
		})
	}
}
