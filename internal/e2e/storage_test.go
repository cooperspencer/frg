package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
)

// TestArtifactTooLarge: the job fails, and its log says why, both for a file
// (whose size is known at the start) and for a directory (sent as it is
// packed).
func TestArtifactTooLarge(t *testing.T) {
	t.Parallel()

	e := setup(t)
	e.f.Cfg.CI.MaxRepoArtifactsMB = 2
	defer e.startRunner(t, "shell")()
	r, work, url := pushRepo(t, e)
	pushFiles(t, work, url, "x", map[string]string{".frg.yml": `on: {push: {branches: [x]}}
jobs:
  file: {image: a, steps: ['head -c 60000000 /dev/urandom > big'], artifacts: [big]}
  dir: {image: a, steps: ['mkdir d; head -c 60000000 /dev/urandom > d/big'], artifacts: [d]}
  fits: {image: a, steps: ['echo ok > small'], artifacts: [small], keep_artifact_days: 3}
`})
	run := lastRun(t, e, r, "refs/heads/x")
	got := e.waitRun("admin/app", run.Number, store.StatusFailure)
	for _, j := range got.Jobs {
		b, _ := e.f.Logs.Read(j.ID)
		if j.Key == "fits" {
			if j.Status != store.StatusSuccess {
				t.Errorf("%s: %s\n%s", j.Key, j.Status, b)
			}
			continue
		}
		if j.Status != store.StatusFailure || !strings.Contains(string(b), "this repository's artifacts can have 2 MB together") {
			t.Errorf("%s: %s, and the log doesn't say why:\n%s", j.Key, j.Status, b)
		}
	}
	js, _ := e.f.Store.Jobs(context.Background(), run.ID)
	for _, j := range js {
		if has := strings.Contains(j.Spec, `"keep_artifact_days":3`); has != (j.Key == "fits") {
			t.Errorf("%s: %s", j.Key, j.Spec)
		}
	}
}
