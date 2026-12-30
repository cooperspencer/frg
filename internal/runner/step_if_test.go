package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
)

type bufStepOut struct{ bytes.Buffer }

func (b *bufStepOut) Printf(format string, args ...any) {
	fmt.Fprintf(&b.Buffer, format, args...)
}

func TestRunnerStepIfAlwaysAndOnFailure(t *testing.T) {
	t.Parallel()

	work := t.TempDir()
	markerAlways := filepath.Join(work, "always.txt")
	markerFailure := filepath.Join(work, "failure.txt")
	markerSkipped := filepath.Join(work, "skipped.txt")

	ex := &shellExecutor{dir: work, env: map[string]string{"PATH": os.Getenv("PATH")}}
	var out bufStepOut
	steps := []ci.Step{
		{Name: "fail", Run: "exit 7"},
		{Name: "normal", Run: "touch " + markerSkipped},
		{Name: "on_fail", If: "failure", Run: "touch " + markerFailure},
		{Name: "cleanup", If: "always", Run: "touch " + markerAlways},
	}
	status, exit, reason := runSteps(context.Background(), ex, steps, &out)
	if status != "failure" || exit != 7 || reason != "script_failure" {
		t.Fatalf("got status=%q exit=%d reason=%q, want failure/7/script_failure (log:\n%s)", status, exit, reason, out.String())
	}
	if _, err := os.Stat(markerSkipped); !os.IsNotExist(err) {
		t.Fatal("normal step after failure should have been skipped")
	}
	if _, err := os.Stat(markerFailure); err != nil {
		t.Fatalf("failure cleanup step did not run: %v", err)
	}
	if _, err := os.Stat(markerAlways); err != nil {
		t.Fatalf("always cleanup step did not run: %v", err)
	}

	// Verify failure step is skipped when earlier steps succeed.
	work2 := t.TempDir()
	markerFail2 := filepath.Join(work2, "fail2.txt")
	markerAlways2 := filepath.Join(work2, "always2.txt")
	ex2 := &shellExecutor{dir: work2, env: map[string]string{"PATH": os.Getenv("PATH")}}
	out.Reset()
	steps2 := []ci.Step{
		{Name: "ok", Run: "echo ok"},
		{Name: "on_fail", If: "failure", Run: "touch " + markerFail2},
		{Name: "cleanup", If: "always", Run: "touch " + markerAlways2},
	}
	status, exit, reason = runSteps(context.Background(), ex2, steps2, &out)
	if status != "success" || exit != 0 || reason != "" {
		t.Fatalf("p2 status=%q exit=%d reason=%q, want success/0/''", status, exit, reason)
	}
	if _, err := os.Stat(markerFail2); !os.IsNotExist(err) {
		t.Fatal("failure step should not run when earlier steps succeeded")
	}
	if _, err := os.Stat(markerAlways2); err != nil {
		t.Fatalf("always step did not run on success: %v", err)
	}
}
