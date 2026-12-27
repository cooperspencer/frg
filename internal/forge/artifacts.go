package forge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/cooperspencer/frg/internal/store"
)

// maxJobArtifacts bounds the number of a job's artifacts: many empty files fill
// a disk too.
const maxJobArtifacts = 5000

// ArtifactUsage is the space that a repository's artifacts use, of Limit bytes
// (0 = no limit).
type ArtifactUsage struct {
	Count        int
	Bytes, Limit int64
}

func (f *Forge) ArtifactUsage(ctx context.Context, r *store.Repo) (ArtifactUsage, error) {
	u, err := f.Store.ArtifactUse(ctx, r.ID, 0)
	return ArtifactUsage{Count: u.Count, Bytes: u.Bytes, Limit: int64(f.Cfg.CI.MaxRepoArtifactsMB) << 20}, err
}

// artifactRoom is how large the next artifact of a job may be, and the error
// for one that is larger.
func (f *Forge) artifactRoom(ctx context.Context, repoID, jobID int64, name string) (int64, error, error) {
	u, err := f.Store.ArtifactUse(ctx, repoID, jobID)
	if err != nil {
		return 0, nil, err
	}
	if u.JobCount >= maxJobArtifacts {
		return 0, nil, fmt.Errorf("artifact %q refused: a job can have at most %d", name, maxJobArtifacts)
	}
	ci := f.Cfg.CI
	room, why := int64(ci.MaxArtifactMB)<<20, fmt.Errorf("artifact %q exceeds %d MB (ci.max_artifact_mb)", name, ci.MaxArtifactMB)
	if left := int64(ci.MaxJobArtifactsMB)<<20 - u.JobBytes; ci.MaxJobArtifactsMB > 0 && left < room {
		room, why = left, fmt.Errorf("no room for artifact %q: those of one job can have %d MB together (ci.max_job_artifacts_mb)", name, ci.MaxJobArtifactsMB)
	}
	if left := int64(ci.MaxRepoArtifactsMB)<<20 - u.Bytes; ci.MaxRepoArtifactsMB > 0 && left < room {
		room, why = left, fmt.Errorf("no room for artifact %q: this repository's artifacts can have %d MB together (ci.max_repo_artifacts_mb) and use %d MB. To make room, keep them for fewer days in the repository's settings",
			name, ci.MaxRepoArtifactsMB, u.Bytes>>20)
	}
	return max(room, 0), why, nil
}

// SaveArtifact stores an artifact of job, which the caller has checked to be
// running. size is -1 if it isn't known yet.
func (f *Forge) SaveArtifact(ctx context.Context, job *store.Job, name string, body io.Reader, size int64) (*store.Artifact, error) {
	name = filepath.Base(name)
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return nil, errors.New("artifact name required")
	}
	run, err := f.Store.RunByID(ctx, job.RunID)
	if err != nil {
		return nil, err
	}
	room, tooLarge, err := f.artifactRoom(ctx, run.RepoID, job.ID, name)
	if err != nil {
		return nil, err
	}
	if size > room {
		return nil, tooLarge
	}
	// Stream outside the job directory. A retry can happen during a long
	// upload and must never see a previous attempt's partial file.
	t, err := os.CreateTemp(f.Cfg.Path("artifacts"), ".upload-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(t.Name())
	n, err := io.Copy(t, io.LimitReader(body, room+1))
	if cerr := t.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if n > room {
		return nil, tooLarge
	}
	dir := f.ArtifactDir(job.ID)
	a := &store.Artifact{JobID: job.ID, Name: name, Size: n, Path: filepath.Join(dir, name)}
	f.expireMu.Lock()
	defer f.expireMu.Unlock()
	return a, f.CI.PublishJobFile(ctx, job, func() error {
		// others may have been stored in the meantime
		if room, tooLarge, err := f.artifactRoom(ctx, run.RepoID, job.ID, name); err != nil {
			return err
		} else if n > room {
			return tooLarge
		}
		names, err := f.Store.JobArtifactNames(ctx, job.ID)
		if err != nil {
			return err
		}
		if names[name] {
			return fmt.Errorf("artifact %q already exists", name)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.Rename(t.Name(), a.Path); err != nil {
			return err
		}
		if err := f.Store.AddArtifact(ctx, a); err != nil {
			os.Remove(a.Path)
			return err
		}
		return nil
	})
}
