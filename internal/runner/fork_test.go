package runner

import (
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
)

func TestRunnerRefusesUnsafeForkBeforeCheckout(t *testing.T) {
	for _, cfg := range []Config{{Executor: "shell"}, {Executor: "docker", DockerSocket: "/socket"}, {Executor: "podman"}} {
		r := &Runner{cfg: cfg}
		p := &ci.JobPayload{Spec: ci.JobSpec{Fork: true}}
		if cfg.Executor == "podman" {
			p.Secrets = map[string]string{"TOKEN": "private"}
		}
		if status, _, reason := r.runJob(t.Context(), p, &logShipper{}, nil); status != "error" || reason != "unsafe_fork_job" {
			t.Errorf("%s: %s (%s)", cfg.Executor, status, reason)
		}
	}
}
