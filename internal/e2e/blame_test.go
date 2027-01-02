package e2e

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/gitx"
)

func TestBlameAndArchive(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	r, bob := reviewPR(t, e)
	g := e.f.Git(r)
	commit := func(who, msg string, files map[string]string) string {
		t.Helper()
		b := map[string][]byte{}
		for p, s := range files {
			b[p] = []byte(s)
		}
		sha, err := g.WriteFiles(ctx, "main", b, msg, gitx.Signature{Name: who, Email: who + "@x.y"}, "")
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	first := commit("ann", "first <b>", map[string]string{"src/a.go": "package a\n\nvar x = 1\n", "bin": "a\x00b", "big.txt": strings.Repeat("x\n", 600<<10), "empty": ""})
	second := commit("ben", "second", map[string]string{"src/a.go": "package a\n\nvar x = \"<2>\"\n"})
	if err := e.f.CreateTag(ctx, e.admin, r, "v1/x", first, ""); err != nil {
		t.Fatal(err)
	}
	a, anon := e.signIn(t, e.admin), e.browser(t)

	// web
	const at = "/admin/app"
	has(t, "the file", a.ok("the file", 200, "")(a.get(at+"/blob/main/src/a.go")), `href="/admin/app/blame/main/src/a.go"`)
	hasNot(t, "a binary file", a.ok("a binary file", 200, "")(a.get(at+"/blob/main/bin")), "/blame/")
	page := a.ok("blame", 200, "")(a.get(at + "/blame/main/src/a.go"))
	has(t, "blame", page, "3 lines from 2 commits", "first &lt;b&gt;", ">ann<", ">ben<", `rowspan="2"`, `/commit/`+second, "/blame/"+first+"/src/a.go#L3", "&lt;2&gt;", `id="L3"`)
	page = a.ok("before", 200, "")(a.get(at + "/blame/" + first + "/src/a.go"))
	has(t, "before", page, "3 lines from 1 commit")
	hasNot(t, "before", page, ">ben<", "&lt;2&gt;", "↰")
	has(t, "blame of a binary", a.ok("blame of a binary", 200, "")(a.get(at+"/blame/main/bin")), "it is binary")
	has(t, "blame of a big file", a.ok("blame of a big file", 200, "")(a.get(at+"/blame/main/big.txt")), "larger than 1 MiB")
	has(t, "blame of an empty file", a.ok("blame of an empty file", 200, "")(a.get(at+"/blame/main/empty")), "This file is empty")
	a.ok("no such file", 404, "")(a.get(at + "/blame/main/nosuch"))
	a.ok("a directory", 404, "")(a.get(at + "/blame/main/src"))
	for _, p := range []string{"/blame/main/src/a.go", "/archive/main.zip"} {
		if code, body, _ := anon.get(at + p); code == 200 && !strings.Contains(body, "Sign in") {
			t.Errorf("%s of a private repository: %d", p, code)
		}
	}
	has(t, "the tree", a.ok("the tree", 200, "")(a.get(at)), `href="/admin/app/archive/refs/heads/main.zip"`)
	has(t, "the tags", a.ok("the tags", 200, "")(a.get(at+"/tags")), `href="/admin/app/archive/refs/tags/v1/x.tar.gz"`)

	// archives
	unzip := func(what, text, dir string) {
		t.Helper()
		z, err := zip.NewReader(strings.NewReader(text), int64(len(text)))
		if err != nil {
			t.Errorf("%s: %v", what, err)
			return
		}
		var names []string
		for _, f := range z.File {
			names = append(names, f.Name)
		}
		if !slices.Contains(names, dir+"/src/a.go") || slices.ContainsFunc(names, func(n string) bool { return !strings.HasPrefix(n, dir+"/") }) {
			t.Errorf("%s has %q", what, names)
		}
	}
	_, body, _ := a.get(at + "/archive/refs/heads/main.zip")
	unzip("the web's", body, "app-main")
	_, body, _ = a.get(at + "/archive/v1/x.zip")
	unzip("the tag's", body, "app-v1-x")
	_, body, _ = a.get(at + "/archive/" + second + ".zip")
	unzip("the commit's", body, "app-"+second[:12])
	for _, p := range []string{"/archive/nosuch.zip", "/archive/main.rar", "/archive/.zip", "/archive/main"} {
		a.ok(p, 404, "")(a.get(at + p))
	}
	tok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	get := func(method, path string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, e.srv.URL+"/api/v1/repos/admin/app"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res, b
	}
	res, b := get("GET", "/archive?ref=v1/x&format=tar.gz")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/gzip" || res.Header.Get("Content-Disposition") != `attachment; filename="app-v1-x.tar.gz"` {
		t.Errorf("tar.gz: %d %v", res.StatusCode, res.Header)
	}
	if gz, err := gzip.NewReader(bytes.NewReader(b)); err != nil {
		t.Error(err)
	} else {
		tr, text := tar.NewReader(gz), ""
		for h, err := tr.Next(); err == nil; h, err = tr.Next() {
			if h.Name == "app-v1-x/src/a.go" {
				b, _ := io.ReadAll(tr)
				text = string(b)
			}
		}
		if text != "package a\n\nvar x = 1\n" {
			t.Errorf("tar.gz has %q", text)
		}
	}
	if res, b := get("HEAD", "/archive"); res.StatusCode != 200 || len(b) != 0 || res.Header.Get("Content-Type") != "application/zip" {
		t.Errorf("HEAD: %d %v", res.StatusCode, res.Header)
	}
	for _, q := range []string{"?format=rar", "?ref=nosuch"} {
		if res, b := get("GET", "/archive"+q); res.StatusCode < 400 || res.StatusCode > 499 || !strings.Contains(res.Header.Get("Content-Type"), "json") {
			t.Errorf("%s: %d %s", q, res.StatusCode, b)
		}
	}

	// API and SSH
	var bl struct {
		SHA     string
		Commits []struct{ SHA, Author, Subject string }
		Hunks   []struct {
			SHA    string
			Line   int
			Lines  []string
			Before *struct{ SHA, Path string }
		}
	}
	if code := e.apiAs(tok, "GET", "/api/v1/repos/admin/app/blame?path=src/a.go&lines=3", nil, &bl); code != 200 || bl.SHA != second || len(bl.Commits) != 1 || len(bl.Hunks) != 1 ||
		bl.Hunks[0].Line != 3 || bl.Hunks[0].SHA != second || bl.Hunks[0].Before == nil || bl.Hunks[0].Before.SHA != first || !slices.Equal(bl.Hunks[0].Lines, []string{`var x = "<2>"`}) {
		t.Errorf("blame: %d %+v", code, bl)
	}
	for _, q := range []string{"path=bin", "path=src/a.go&lines=9", "path=src/a.go&lines=3-1", "path=src/a.go&lines=x", "path=nosuch", "path="} {
		if code := e.apiAs(tok, "GET", "/api/v1/repos/admin/app/blame?"+q, nil, nil); code < 400 || code > 499 {
			t.Errorf("%s: %d", q, code)
		}
	}
	if code, out := e.cliAs(bob, "repo", "blame", "admin/app", "main", "src/a.go"); code != 0 || !strings.Contains(out, first[:8]+" ann ") || !strings.Contains(out, ` 3  var x = "<2>"`) {
		t.Errorf("repo blame: %d\n%s", code, out)
	}
	if code, out := e.cliAs(bob, "repo", "blame", "--lines", "1-2", "admin/app", "main", "src/a.go"); code != 0 || strings.Count(out, "\n") != 2 {
		t.Errorf("repo blame --lines: %d\n%s", code, out)
	}
	if code, out := e.cliAs(bob, "repo", "archive", "admin/app"); code != 0 {
		t.Errorf("repo archive: %d", code)
	} else {
		unzip("SSH's", out, "app-main")
	}
}
