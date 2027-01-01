package runner

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
)

func TestPublishPackages(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	dist := filepath.Join(ws, "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"nib_0.1.0_amd64.deb":           "deb-bytes",
		"nib-0.1.0-1.x86_64.rpm":        "rpm-bytes",
		"nib-0.1.0-r0.apk":              "apk-bytes",
		"nib-0.1.0-linux-x86_64.tar.gz": "tar-bytes",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dist, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	type reqRecord struct {
		method string
		uri    string
		user   string
		pass   string
		body   string
	}
	var mu sync.Mutex
	var got []reqRecord

	r := &Runner{
		cfg: Config{Server: "http://forge.test", Token: "fgr_runner"},
		http: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(req.Body)
				u, p, _ := req.BasicAuth()
				mu.Lock()
				got = append(got, reqRecord{
					method: req.Method,
					uri:    req.URL.RequestURI(),
					user:   u,
					pass:   p,
					body:   string(b),
				})
				mu.Unlock()
				return &http.Response{
					StatusCode: 201,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	p := &ci.JobPayload{
		Repo:       "buddy/nib",
		CloneUser:  "frg-job",
		CloneToken: "job-tok-123",
		Ref:        "refs/tags/v0.1.0",
		SHA:        "1234567890abcdef",
		Spec: ci.JobSpec{
			Packages: []ci.PackagePublish{
				{Files: ci.StringList{"dist/*.deb"}},
				{Type: "rpm", Files: ci.StringList{"dist/*.rpm"}, Group: "el9", Replace: true},
				{Type: "alpine", Files: ci.StringList{"dist/*.apk"}, Branch: "v3.20"},
				{Type: "generic", Files: ci.StringList{"dist/*.tar.gz"}, Replace: true},
			},
		},
	}

	var out bytes.Buffer
	generic, err := r.publishPackages(context.Background(), p, ws, map[string]string{"FRG_TAG": "v0.1.0"}, &out)
	if err != nil {
		t.Fatalf("publishPackages: %v\nlog:\n%s", err, out.String())
	}
	if want := (ci.ReleasePackage{Name: "nib", Version: "0.1.0"}); len(generic) != 1 || generic[0] != want {
		t.Errorf("generic packages %+v, want %+v", generic, want)
	}

	want := []struct {
		uri  string
		body string
	}{
		{"/api/packages/buddy/debian/pool/stable/main/upload", "deb-bytes"},
		{"/api/packages/buddy/rpm/el9/upload?replace=1", "rpm-bytes"},
		{"/api/packages/buddy/alpine/v3.20/main", "apk-bytes"},
		{"/api/packages/buddy/generic/nib/0.1.0/nib-0.1.0-linux-x86_64.tar.gz?replace=1", "tar-bytes"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d requests, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].method != "PUT" || got[i].uri != w.uri || got[i].body != w.body {
			t.Errorf("req[%d] = %+v, want PUT %s (%q)", i, got[i], w.uri, w.body)
		}
		if got[i].user != "frg-job" || got[i].pass != "job-tok-123" {
			t.Errorf("req[%d] auth = %s:%s", i, got[i].user, got[i].pass)
		}
	}
}

func TestPublishPackagesBlocksSymlinkEscapeAndUnmatched(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires unix")
	}
	base := t.TempDir()
	secret := filepath.Join(base, "secret.deb")
	os.WriteFile(secret, []byte("secret"), 0o600)
	ws := filepath.Join(base, "ws")
	os.MkdirAll(ws, 0o755)
	os.Symlink(secret, filepath.Join(ws, "leak.deb"))

	r := &Runner{
		cfg: Config{Server: "http://forge.test", Token: "fgr_runner"},
		http: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected upload of symlink: %s", req.URL)
				return nil, nil
			}),
		},
	}
	p := &ci.JobPayload{
		Repo:       "buddy/nib",
		CloneUser:  "frg-job",
		CloneToken: "tok",
		Ref:        "refs/heads/main",
		SHA:        "abcdef123456",
		Spec: ci.JobSpec{
			Packages: []ci.PackagePublish{{Files: ci.StringList{"*.deb"}}},
		},
	}
	var out bytes.Buffer
	if _, err := r.publishPackages(context.Background(), p, ws, nil, &out); err == nil {
		t.Fatalf("expected error when only symlink matches, got nil")
	}
}
