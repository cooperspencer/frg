package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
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
// running. size is -1 if it isn't known yet. archive marks a directory that
// the runner packed as .tar.gz.
func (f *Forge) SaveArtifact(ctx context.Context, job *store.Job, name string, archive bool, body io.Reader, size int64) (*store.Artifact, error) {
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
	a := &store.Artifact{JobID: job.ID, Name: name, Size: n, Path: filepath.Join(dir, name), Archive: archive}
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

// maxJobDownloads bounds the artifacts that one job downloads.
const maxJobDownloads = 1000

// ErrArtifactUnavailable is the reason that a job can't get the artifacts it
// downloads: the job fails before its steps.
var ErrArtifactUnavailable = errors.New("artifact unavailable")

// JobDownloads finds the artifacts that the downloads of a job's spec select
// among the jobs of the same run. An artifact that should be there and isn't
// is an ErrArtifactUnavailable.
func (f *Forge) JobDownloads(ctx context.Context, job *store.Job, spec *ci.JobSpec) ([]ci.ArtifactDownload, error) {
	if len(spec.Downloads) == 0 {
		return nil, nil
	}
	jobs, err := f.Store.Jobs(ctx, job.RunID)
	if err != nil {
		return nil, err
	}
	arts, err := f.Store.RunArtifacts(ctx, job.RunID)
	if err != nil {
		return nil, err
	}
	byJob := map[int64][]store.Artifact{}
	for _, a := range arts {
		byJob[a.JobID] = append(byJob[a.JobID], a)
	}
	unavailable := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrArtifactUnavailable, fmt.Sprintf(format, a...))
	}
	var out []ci.ArtifactDownload
	for _, d := range spec.Downloads {
		found := false
		for _, src := range jobs {
			if !downloadFrom(spec, &d, src) {
				continue
			}
			found = true
			names := map[string]bool{}
			for _, a := range byJob[src.ID] {
				if !d.Wants(a.Name) {
					continue
				}
				names[a.Name] = true
				if len(out) == maxJobDownloads {
					return nil, unavailable("a job can download at most %d artifacts", maxJobDownloads)
				}
				out = append(out, ci.ArtifactDownload{ID: a.ID, Name: a.Name, Job: src.Name, Size: a.Size, Archive: a.Archive, Path: d.Path})
			}
			if len(d.Artifacts) == 0 && len(names) == 0 {
				return nil, unavailable("job %q (%s) has no artifacts: it uploaded none, or they have expired", src.Name, src.Status)
			}
			for _, n := range d.Artifacts {
				if !names[n] {
					return nil, unavailable("job %q (%s) has no artifact %q: it wasn't uploaded, or it has expired", src.Name, src.Status, n)
				}
			}
		}
		if !found {
			return nil, unavailable("no job %q of this run matches the download", d.Job)
		}
	}
	return out, nil
}

// downloadFrom reports whether download d of a job with spec takes artifacts
// from src, a job of the same run.
func downloadFrom(spec *ci.JobSpec, d *ci.Download, src *store.Job) bool {
	if !slices.Contains(spec.Needs, src.Key) {
		return false
	}
	var s ci.JobSpec
	if json.Unmarshal([]byte(src.Spec), &s) != nil {
		return false
	}
	return d.Selects(src.Key, s.Matrix)
}

// DownloadArtifact returns the artifact with this id if job, which the caller
// has checked to be running, may download it: it belongs to a job of the same
// run that one of job's downloads selects.
func (f *Forge) DownloadArtifact(ctx context.Context, job *store.Job, id int64) (*store.Artifact, *os.File, error) {
	a, err := f.Store.ArtifactByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	src, err := f.Store.JobByID(ctx, a.JobID)
	if err != nil {
		return nil, nil, err
	}
	var spec ci.JobSpec
	if err := json.Unmarshal([]byte(job.Spec), &spec); err != nil {
		return nil, nil, err
	}
	allowed := src.RunID == job.RunID && slices.ContainsFunc(spec.Downloads, func(d ci.Download) bool {
		return d.Wants(a.Name) && downloadFrom(&spec, &d, src)
	})
	if !allowed {
		return nil, nil, fmt.Errorf("%w: job %d doesn't download artifact %d", store.ErrNotFound, job.ID, id)
	}
	file, err := os.Open(a.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("%w: artifact %q has expired", store.ErrNotFound, a.Name)
	}
	return a, file, err
}
