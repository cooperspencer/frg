package runner

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func leftoverRunner(t *testing.T, workDir string) (*Runner, *strings.Builder) {
	t.Helper()
	var log strings.Builder
	r, err := New(Config{Server: "http://127.0.0.1:1", Token: "t", Executor: "shell", WorkDir: workDir}, zerolog.New(&log))
	if err != nil {
		t.Fatal(err)
	}
	return r, &log
}

func names(t *testing.T, dir string) string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, e := range es {
		s = append(s, e.Name())
	}
	return strings.Join(s, " ")
}

func TestLeftovers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	r, log := leftoverRunner(t, dir)
	put := func(name, content string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	live, err := r.newWorkArea()
	if err != nil {
		t.Fatal(err)
	}
	put(live.id()+"/job-1-1/file", "")
	put("runner-1.lock", "")
	put("runner-1/job-2-1/file", "")
	put("runner-1/job-2-1.image", "alpine:3")
	put("runner-1/job-3-1.image", "alpine:3") // stopped between the two
	put("runner-2.lock", "")                  // stopped before it had a directory
	put("runner-3.lock", "podman")            // needs a container engine that isn't here
	put("runner-3/job-4-1/file", "")
	put("job-5-1/file", "") // from before there were areas
	put("notes.txt", "")
	r.removeLeftovers(context.Background())
	want := strings.Join([]string{"job-5-1", "notes.txt", live.id(), live.id() + ".lock", "runner-3", "runner-3.lock"}, " ")
	got := names(t, dir)
	for _, w := range strings.Fields(want) {
		if !strings.Contains(" "+got+" ", " "+w+" ") {
			t.Errorf("%s is gone", w)
		}
	}
	if len(strings.Fields(got)) != 6 {
		t.Errorf("left: %s, want %s", got, want)
	}
	if names(t, live.dir) != "job-1-1" {
		t.Errorf("a live runner's area: %s", names(t, live.dir))
	}
	for _, want := range []string{"which this runner doesn't use", "older version of frg"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log doesn't say %q:\n%s", want, log)
		}
	}

	// a runner that ends normally leaves nothing, unless something is stuck
	if err := os.RemoveAll(filepath.Join(live.dir, "job-1-1")); err != nil {
		t.Fatal(err)
	}
	live.remove()
	if got := names(t, dir); strings.Contains(got, live.id()) {
		t.Errorf("left: %s", got)
	}
	stuck, err := r.newWorkArea()
	if err != nil {
		t.Fatal(err)
	}
	put(stuck.id()+"/job-6-1/file", "")
	stuck.remove()
	if got := names(t, dir); !strings.Contains(got, stuck.id()+".lock") {
		t.Errorf("a stuck workspace was forgotten: %s", got)
	}
	// Processes that other tests are just starting can hold the lock a moment
	// longer.
	for range 100 {
		r.removeLeftovers(context.Background())
		if !strings.Contains(names(t, dir), stuck.id()) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("left: %s", names(t, dir))
}

// TestPullImage: the registry is asked for a newer image, except for digests or
// if the runner is told not to, and isn't needed if there is an image already.
func TestPullImage(t *testing.T) {
	t.Parallel()

	const newID = "echo sha256:new"
	for name, c := range map[string]struct {
		image, pull  string
		here, broken bool
		pulls        int
		log, err     string
	}{
		"missing":          {image: "a:1", pull: "always", pulls: 1, log: "pulling a:1"},
		"missing, refused": {image: "a:1", pull: "always", broken: true, pulls: 1, log: "no such image", err: "pull a:1"},
		"newer":            {image: "a:1", pull: "always", here: true, pulls: 1, log: "updated a:1"},
		"only here":        {image: "a:1", pull: "always", here: true, broken: true, pulls: 1, log: "using the one on this machine: no such image"},
		"not asked":        {image: "a:1", pull: "missing", here: true},
		"digest":           {image: "a@sha256:00", pull: "always", here: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			calls, here := filepath.Join(dir, "calls"), filepath.Join(dir, "here")
			if c.here {
				if err := os.WriteFile(here, []byte("sha256:old\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			pull := newID + " > '" + here + "'"
			if c.broken {
				pull = "echo 'trying'; echo 'no such image' >&2; exit 1"
			}
			docker := filepath.Join(dir, "docker")
			if err := os.WriteFile(docker, []byte("#!/bin/sh\ncase $1 in\nimage) cat '"+here+"' ;;\npull) echo pull >> '"+calls+"'; "+pull+" ;;\nesac\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			d := &dockerExecutor{bin: docker, image: c.image, pull: c.pull}
			var out strings.Builder
			err := d.pullImage(t.Context(), io.Writer(&out), d.image)
			if (err != nil) != (c.err != "") || err != nil && !strings.Contains(err.Error(), c.err) {
				t.Errorf("error %v, want %q", err, c.err)
			}
			b, _ := os.ReadFile(calls)
			if n := strings.Count(string(b), "pull"); n != c.pulls {
				t.Errorf("pulled %d times, want %d", n, c.pulls)
			}
			if !strings.Contains(out.String(), c.log) || c.log == "" && out.Len() > 0 {
				t.Errorf("log %q, want %q", out.String(), c.log)
			}
		})
	}
}
