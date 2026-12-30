package e2e

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
)

const downloadPipeline = `name: ci
jobs:
  build:
    image: alpine
    runs-on: art-a
    matrix: {os: [linux, mac]}
    steps:
      - mkdir -p dist/bin && echo "app for $MATRIX_OS" > dist/bin/app-$MATRIX_OS && chmod +x dist/bin/app-$MATRIX_OS
      - echo "notes $MATRIX_OS" > notes.txt
    artifacts: [dist, notes.txt]
  deploy:
    image: alpine
    runs-on: art-b
    needs: build
    download:
      - job: build
        artifacts: dist.tar.gz
        matrix: {os: mac}
      - job: build
        artifacts: [notes.txt]
        matrix: {os: linux}
        path: meta
    steps:
      - cat dist/bin/app-mac && test -x dist/bin/app-mac && test ! -e dist/bin/app-linux
      - cat meta/notes.txt
`

func (e *env) jobLog(repo string, id int64) string {
	e.t.Helper()
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/repos/%s/jobs/%d/log", e.srv.URL, repo, id), nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// TestArtifactDownload: a job on one runner gets the artifacts of a matrix
// cell that it needs from a job on another one, and a missing artifact fails
// it before its steps.
func TestArtifactDownload(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := setup(t)
	if c := e.api("POST", "/api/v1/repos", map[string]any{"name": "art"}, nil); c != 201 {
		t.Fatalf("create repo: %d", c)
	}
	e.startRunner(t, "art-a")
	e.startRunner(t, "art-b")

	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(downloadPipeline), 0o644)
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "initial")
	git(t, work, "remote", "add", "origin", strings.Replace(e.srv.URL, "http://", "http://admin:"+e.token+"@", 1)+"/admin/art.git")
	git(t, work, "push", "-q", "origin", "main")

	run := e.waitRun("admin/art", 1, store.StatusSuccess)
	logs := map[string]string{}
	for _, j := range run.Jobs {
		logs[j.Key] += e.jobLog("admin/art", j.ID)
	}
	for _, want := range []string{"picked up by runner test-art-b", "unpacked dist.tar.gz of build (os=mac) into .", "downloaded notes.txt of build (os=linux) into meta",
		"app for mac", "notes linux"} {
		if !strings.Contains(logs["deploy"], want) {
			t.Errorf("deploy log lacks %q:\n%s", want, logs["deploy"])
		}
	}
	if !strings.Contains(logs["build"], "picked up by runner test-art-a") {
		t.Errorf("build ran elsewhere:\n%s", logs["build"])
	}

	// an artifact that isn't there fails deploy before its steps
	os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(strings.Replace(downloadPipeline, "artifacts: [notes.txt]", "artifacts: [notes.md]", 1)), 0o644)
	git(t, work, "commit", "-q", "-am", "missing")
	git(t, work, "push", "-q", "origin", "main")
	run = e.waitRun("admin/art", 2, store.StatusFailure)
	for _, j := range run.Jobs {
		if j.Key != "deploy" {
			if j.Status != store.StatusSuccess {
				t.Errorf("%s: %s", j.Name, j.Status)
			}
			continue
		}
		log := e.jobLog("admin/art", j.ID)
		if j.Status != store.StatusFailure || !strings.Contains(log, `job "build (os=linux)" (success) has no artifact "notes.md": it wasn't uploaded, or it has expired`) ||
			strings.Contains(log, "app for mac") {
			t.Errorf("deploy %s:\n%s", j.Status, log)
		}
	}
}
