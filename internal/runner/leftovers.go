package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/filelock"
)

// A runner that is killed leaves the containers and workspaces of its jobs. The
// next one to start with the same work directory removes them.
//
// Several runners can share a work directory, so each process has its own part
// of it, <workdir>/runner-<x>/, and labels its containers with that name. While
// it runs it holds a lock on <workdir>/runner-<x>.lock, which the system takes
// away with the process: whatever isn't locked belongs to nobody. The file says
// which container CLI was used ("" for the shell executor).

// ownerLabel names the runner process that a container belongs to.
const ownerLabel = "frg.runner"

// imageSuffix is for the file next to a workspace that names the job's image,
// which can remove files that the job wrote as root.
const imageSuffix = ".image"

type workArea struct {
	dir  string // runner-<x>
	lock *os.File
}

func (w *workArea) id() string { return filepath.Base(w.dir) }

// newWorkArea creates this process's part of the work directory.
func (r *Runner) newWorkArea() (*workArea, error) {
	for range 10 { // another runner may just be looking at the new file
		t, err := os.CreateTemp(r.cfg.WorkDir, "runner-*.lock")
		if err != nil {
			return nil, err
		}
		t.Close()
		f, err := filelock.Lock(t.Name())
		if errors.Is(err, filelock.ErrLocked) || errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			os.Remove(t.Name())
			return nil, fmt.Errorf("locking %s: %w", t.Name(), err)
		}
		w := &workArea{dir: strings.TrimSuffix(t.Name(), ".lock"), lock: f}
		if _, err := f.WriteString(r.engine()); err != nil {
			w.remove()
			return nil, err
		}
		if err := os.Mkdir(w.dir, 0o700); err != nil {
			w.remove()
			return nil, err
		}
		return w, nil
	}
	return nil, filelock.ErrLocked
}

// remove gives up the area. If files are left in it, it stays for the next
// runner to try.
func (w *workArea) remove() {
	if err := os.Remove(w.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		w.lock.Close()
		return
	}
	path := w.dir + ".lock"
	err := os.Remove(path)
	w.lock.Close()
	if err != nil {
		os.Remove(path) // Windows doesn't remove open files
	}
}

func (r *Runner) engine() string {
	switch r.cfg.Executor {
	case "shell":
		return ""
	case "kubernetes":
		return "kubernetes"
	default:
		return r.cfg.Docker
	}
}

// removeLeftovers cleans up after runners that are gone.
func (r *Runner) removeLeftovers(ctx context.Context) {
	es, err := os.ReadDir(r.cfg.WorkDir)
	if err != nil {
		r.log.Error().Err(err).Msg("looking for what other runners left")
	}
	old := 0
	for _, e := range es {
		if ctx.Err() != nil {
			return
		}
		if strings.HasPrefix(e.Name(), "job-") {
			old++
		}
		if !strings.HasPrefix(e.Name(), "runner-") || !strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		path := filepath.Join(r.cfg.WorkDir, e.Name())
		f, err := filelock.Lock(path)
		if errors.Is(err, filelock.ErrLocked) || errors.Is(err, os.ErrNotExist) {
			continue // in use, or somebody else was faster
		}
		log := r.log.With().Str("path", strings.TrimSuffix(path, ".lock")).Logger()
		if err != nil {
			log.Error().Err(err).Msg("cannot tell whether a runner still uses this")
			continue
		}
		w := &workArea{dir: strings.TrimSuffix(path, ".lock"), lock: f}
		containers, workspaces, err := r.cleanArea(ctx, w)
		if containers+workspaces > 0 {
			log.Info().Int("containers", containers).Int("workspaces", workspaces).Msg("cleaned up after a runner that is gone")
		}
		if err != nil {
			log.Error().Err(err).Msg("a runner that is gone left something that can't be removed; the next start tries again")
			f.Close()
			continue
		}
		if ctx.Err() == nil { // or not everything was looked at
			w.remove()
		} else {
			f.Close()
		}
	}
	if old > 0 {
		r.log.Warn().Str("path", r.cfg.WorkDir).Int("workspaces", old).
			Msg("workspaces of an older version of frg: delete the job-* directories there if no runner of that version uses them")
	}
}

func (r *Runner) cleanArea(ctx context.Context, w *workArea) (containers, workspaces int, err error) {
	b, err := io.ReadAll(io.LimitReader(w.lock, 4096))
	if err != nil {
		return 0, 0, err
	}
	engine := string(b)
	if engine != "" && engine != r.engine() {
		return 0, 0, fmt.Errorf("its containers were made with %s, which this runner doesn't use", engine)
	}
	if engine == "kubernetes" {
		if err := CleanupOrphanK8sResources(ctx, r.cfg.Kubernetes, w.id()); err != nil {
			return 0, 0, err
		}
	} else if engine != "" {
		if containers, err = r.removeContainers(ctx, w.id()); err != nil {
			return containers, 0, err // they may be using the workspaces
		}
	}
	es, err := os.ReadDir(w.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return containers, 0, err
	}
	var errs []error
	for _, e := range es {
		if ctx.Err() != nil {
			break
		}
		ws := filepath.Join(w.dir, strings.TrimSuffix(e.Name(), imageSuffix))
		if !e.IsDir() { // an image file; with its workspace, or left alone
			if _, err := os.Lstat(ws); errors.Is(err, os.ErrNotExist) {
				errs = append(errs, removeWorkspace(ws))
			}
			continue
		}
		image, _ := os.ReadFile(ws + imageSuffix)
		if engine != "" && engine != "kubernetes" && ci.ValidImage(string(image)) {
			r.dockerExecutor(w, ws, string(image)).removeFiles()
		}
		if err := removeWorkspace(ws); err != nil {
			errs = append(errs, err)
			continue
		}
		workspaces++
	}
	return containers, workspaces, errors.Join(errs...)
}

// removeWorkspace deletes ws, and what is next to it only if that worked.
func removeWorkspace(ws string) error {
	if err := os.RemoveAll(ws); err != nil {
		return err
	}
	if err := os.Remove(ws + imageSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// removeContainers removes the containers and networks of the runner process
// named owner.
func (r *Runner) removeContainers(ctx context.Context, owner string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	docker := func(args ...string) ([]byte, error) {
		c := exec.CommandContext(ctx, r.cfg.Docker, args...)
		c.Env = hostEnv()
		out, err := c.Output()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%s %s: %w: %s", r.cfg.Docker, args[0], err, strings.TrimSpace(string(ee.Stderr)))
		}
		return out, err
	}
	out, err := docker("ps", "-aq", "--filter", "label="+ownerLabel+"="+owner)
	if err != nil {
		return 0, err
	}
	ids := strings.Fields(string(out))
	if len(ids) > 0 {
		if _, err := docker(append([]string{"rm", "-f"}, ids...)...); err != nil {
			return 0, err
		}
	}
	// the networks of jobs with services, once nothing uses them
	out, err = docker("network", "ls", "-q", "--filter", "label="+ownerLabel+"="+owner)
	if err != nil {
		return len(ids), err
	}
	if nets := strings.Fields(string(out)); len(nets) > 0 {
		if _, err := docker(append([]string{"network", "rm"}, nets...)...); err != nil {
			return len(ids), err
		}
	}
	return len(ids), nil
}
