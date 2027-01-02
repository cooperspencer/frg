package forge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

// maxJobArtifacts bounds the number of a job's artifacts: many empty files fill
// a disk too.
const maxJobArtifacts = 5000

// ArtifactUsage is the space that a repository's artifacts use, of Limit bytes
// (0 = no limit).
type ArtifactUsage struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
	Limit int64 `json:"limit"`
}

func (f *Forge) effectiveRepoArtifactLimit(r *store.Repo) int64 {
	server := int64(f.Cfg.CI.MaxRepoArtifactsMB) << 20
	if r != nil && r.MaxArtifactBytes > 0 {
		if server == 0 || r.MaxArtifactBytes < server {
			return r.MaxArtifactBytes
		}
	}
	return server
}

func (f *Forge) ArtifactUsage(ctx context.Context, r *store.Repo) (ArtifactUsage, error) {
	u, err := f.Store.ArtifactUse(ctx, r.ID, 0)
	return ArtifactUsage{Count: u.Count, Bytes: u.Bytes, Limit: f.effectiveRepoArtifactLimit(r)}, err
}

// ArtifactKey returns the ObjectStore key for artifact a.
func (f *Forge) ArtifactKey(a *store.Artifact) string {
	if a.StorageKey != "" {
		return a.StorageKey
	}
	return fmt.Sprintf("artifacts/%d/%s", a.JobID, filepath.Base(a.Path))
}

// OpenArtifact streams an artifact's bytes from object storage.
func (f *Forge) OpenArtifact(ctx context.Context, a *store.Artifact) (io.ReadCloser, int64, error) {
	rc, size, err := f.Objects.Open(ctx, f.ArtifactKey(a))
	if storage.IsNotFound(err) {
		return nil, 0, fmt.Errorf("%w: artifact %q has expired", store.ErrNotFound, a.Name)
	}
	if size < 0 {
		size = a.Size
	}
	return rc, size, err
}

// SaveArtifactOptions configures saving a CI job artifact.
type SaveArtifactOptions struct {
	Name           string
	Archive        bool
	Compression    string // "" | "gzip" | "zstd"
	ExpireIn       string // optional duration or "never"
	ExpectedSHA256 string // optional lowercase 64-hex digest to verify
	MetaJSON       string // optional bounded JSON metadata
	Size           int64  // -1 if unknown
}

// artifactRoom is how large the next artifact of a job may be, and the error
// for one that is larger.
func (f *Forge) artifactRoom(ctx context.Context, r *store.Repo, jobID int64, name string) (int64, error, error) {
	u, err := f.Store.ArtifactUse(ctx, r.ID, jobID)
	if err != nil {
		return 0, nil, err
	}
	if u.JobCount >= maxJobArtifacts {
		return 0, nil, fmt.Errorf("artifact %q refused: a job can have at most %d", name, maxJobArtifacts)
	}
	ciCfg := f.Cfg.CI
	room, why := int64(ciCfg.MaxArtifactMB)<<20, fmt.Errorf("artifact %q exceeds %d MB (ci.max_artifact_mb)", name, ciCfg.MaxArtifactMB)
	if left := int64(ciCfg.MaxJobArtifactsMB)<<20 - u.JobBytes; ciCfg.MaxJobArtifactsMB > 0 && left < room {
		room, why = left, fmt.Errorf("no room for artifact %q: those of one job can have %d MB together (ci.max_job_artifacts_mb)", name, ciCfg.MaxJobArtifactsMB)
	}
	repoLimit := f.effectiveRepoArtifactLimit(r)
	if left := repoLimit - u.Bytes; repoLimit > 0 && left < room {
		room, why = left, fmt.Errorf("no room for artifact %q: this repository's artifacts can have %d MB together (ci.max_repo_artifacts_mb) and use %d MB. To make room, keep them for fewer days in the repository's settings",
			name, repoLimit>>20, u.Bytes>>20)
	}
	if ciCfg.MaxTotalArtifactsMB > 0 {
		total, err := f.Store.TotalArtifactBytes(ctx)
		if err != nil {
			return 0, nil, err
		}
		if left := int64(ciCfg.MaxTotalArtifactsMB)<<20 - total; left < room {
			room, why = left, fmt.Errorf("no room for artifact %q: instance artifact storage quota (%d MB, ci.max_total_artifacts_mb) reached", name, ciCfg.MaxTotalArtifactsMB)
		}
	}
	return max(room, 0), why, nil
}

// SaveArtifact stores an artifact of job, which the caller has checked to be
// running. size is -1 if it isn't known yet. archive marks a directory that
// the runner packed as .tar.gz.
func (f *Forge) SaveArtifact(ctx context.Context, job *store.Job, name string, archive bool, body io.Reader, size int64) (*store.Artifact, error) {
	comp := ""
	if archive {
		comp = "gzip"
	}
	return f.SaveArtifactWithOptions(ctx, job, SaveArtifactOptions{
		Name:        name,
		Archive:     archive,
		Compression: comp,
		Size:        size,
	}, body)
}

// SaveArtifactWithOptions stores an immutable artifact of a running job,
// verifying size quotas, optional SHA-256 integrity, and computing retention.
func (f *Forge) SaveArtifactWithOptions(ctx context.Context, job *store.Job, opts SaveArtifactOptions, body io.Reader) (*store.Artifact, error) {
	name := filepath.Base(opts.Name)
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") || len(name) > 255 {
		return nil, errors.New("artifact name required")
	}
	comp := strings.ToLower(strings.TrimSpace(opts.Compression))
	switch comp {
	case "", "gzip", "zstd":
	default:
		return nil, fmt.Errorf("unsupported artifact compression %q", opts.Compression)
	}
	if opts.Archive && comp == "" {
		if strings.HasSuffix(name, ".tar.zst") {
			comp = "zstd"
		} else {
			comp = "gzip"
		}
	}
	expectedSHA := strings.ToLower(strings.TrimSpace(opts.ExpectedSHA256))
	if expectedSHA != "" && (len(expectedSHA) != 64 || !isLowerHex(expectedSHA)) {
		return nil, errors.New("invalid X-FRG-SHA256 digest")
	}
	metaJSON := strings.TrimSpace(opts.MetaJSON)
	if metaJSON == "" {
		metaJSON = "{}"
	} else if len(metaJSON) > 16<<10 || !json.Valid([]byte(metaJSON)) {
		return nil, errors.New("invalid artifact metadata JSON")
	}

	run, err := f.Store.RunByID(ctx, job.RunID)
	if err != nil {
		return nil, err
	}
	repo, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return nil, err
	}

	var expiresAt time.Time
	kept := false
	if opts.ExpireIn != "" {
		d, never, perr := ci.ParseExpireIn(opts.ExpireIn)
		if perr != nil {
			return nil, perr
		}
		capDays := keepDays(f.Cfg.CI.KeepArtifactDays, repo.KeepArtifactDays)
		if never {
			// Do not let fork or untrusted pull requests bypass artifact retention
			// policies via `expire_in: never`.
			if run.IsFork || run.PRNumber != 0 {
				if capDays > 0 {
					expiresAt = time.Now().Add(time.Duration(capDays) * 24 * time.Hour)
				}
			} else {
				kept = true
			}
		} else if d > 0 {
			if capDays > 0 {
				capDur := time.Duration(capDays) * 24 * time.Hour
				if d > capDur {
					d = capDur
				}
			}
			expiresAt = time.Now().Add(d)
		}
	}

	room, tooLarge, err := f.artifactRoom(ctx, repo, job.ID, name)
	if err != nil {
		return nil, err
	}
	if opts.Size > room {
		return nil, tooLarge
	}

	// Stream into a temporary upload file outside the job directory while
	// computing SHA-256 and enforcing the size limit. Retries or interrupted
	// uploads never leave visible artifacts behind.
	uploadDir := f.Cfg.Path("artifacts")
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		return nil, err
	}
	t, err := os.CreateTemp(uploadDir, ".upload-*")
	if err != nil {
		return nil, err
	}
	tmpPath := t.Name()
	defer os.Remove(tmpPath)

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(t, h), io.LimitReader(body, room+1))
	if cerr := t.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if n > room {
		return nil, tooLarge
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if expectedSHA != "" && gotSHA != expectedSHA {
		return nil, fmt.Errorf("artifact %q checksum mismatch: expected %s, got %s", name, expectedSHA, gotSHA)
	}

	dir := f.ArtifactDir(job.ID)
	storageKey := fmt.Sprintf("artifacts/%d/%s", job.ID, name)
	a := &store.Artifact{
		JobID:       job.ID,
		RepoID:      run.RepoID,
		Name:        name,
		Size:        n,
		Path:        filepath.Join(dir, name),
		Archive:     opts.Archive,
		SHA256:      gotSHA,
		ExpiresAt:   expiresAt,
		Kept:        kept,
		Compression: comp,
		StorageKey:  storageKey,
		Protected:   run.Protected,
		MetaJSON:    metaJSON,
	}

	f.expireMu.Lock()
	defer f.expireMu.Unlock()
	return a, f.CI.PublishJobFile(ctx, job, func() error {
		// Re-check quotas under lock: other parallel uploads may have finished.
		if room, tooLarge, err := f.artifactRoom(ctx, repo, job.ID, name); err != nil {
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
		if f.Objects.Backend() == "local" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			if err := os.Rename(tmpPath, a.Path); err != nil {
				return err
			}
		} else {
			fh, err := os.Open(tmpPath)
			if err != nil {
				return err
			}
			_, perr := f.Objects.Put(ctx, storageKey, fh, n)
			fh.Close()
			if perr != nil {
				return perr
			}
		}
		if err := f.Store.AddArtifact(ctx, a); err != nil {
			_ = f.Objects.Delete(ctx, storageKey)
			return err
		}
		return nil
	})
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// artifactOfRepo loads artifact id and verifies it belongs to repo r.
func (f *Forge) artifactOfRepo(ctx context.Context, r *store.Repo, id int64) (*store.Artifact, *store.Job, *store.Run, error) {
	a, err := f.Store.ArtifactByID(ctx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	j, err := f.Store.JobByID(ctx, a.JobID)
	if err != nil {
		return nil, nil, nil, err
	}
	run, err := f.Store.RunByID(ctx, j.RunID)
	if err != nil {
		return nil, nil, nil, err
	}
	if run.RepoID != r.ID {
		return nil, nil, nil, store.ErrNotFound
	}
	return a, j, run, nil
}

// SetArtifactKept preserves (kept=true) or unpreserves an artifact from
// automatic expiration. Requires write access to the repository.
func (f *Forge) SetArtifactKept(ctx context.Context, actor *store.User, r *store.Repo, id int64, kept bool) (*store.Artifact, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, f.refused(ctx, actor, r)
	}
	a, _, _, err := f.artifactOfRepo(ctx, r, id)
	if err != nil {
		return nil, err
	}
	if err := f.Store.SetArtifactKept(ctx, a.ID, kept); err != nil {
		return nil, err
	}
	a.Kept = kept
	return a, nil
}

// DeleteArtifact removes an artifact from metadata and object storage.
// Requires write access to the repository.
func (f *Forge) DeleteArtifact(ctx context.Context, actor *store.User, r *store.Repo, id int64) error {
	if f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return f.refused(ctx, actor, r)
	}
	f.expireMu.Lock()
	defer f.expireMu.Unlock()
	a, _, _, err := f.artifactOfRepo(ctx, r, id)
	if err != nil {
		return err
	}
	if _, err := f.Store.DeleteArtifact(ctx, a.ID); err != nil {
		return err
	}
	return f.Objects.Delete(ctx, f.ArtifactKey(a))
}

// LatestArtifact finds the latest successful run's artifact matching ref
// (defaults to repo's default branch), optional pipeline, jobKey, and name.
func (f *Forge) LatestArtifact(ctx context.Context, actor *store.User, r *store.Repo, ref, pipeline, jobKey, name string) (*store.Artifact, *store.Run, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, nil, ErrForbidden
	}
	fullRef := normalizeArtifactRef(r, ref)
	run, err := f.Store.LatestSuccessfulRun(ctx, r.ID, fullRef, pipeline)
	if err != nil {
		return nil, nil, err
	}
	jobs, err := f.Store.Jobs(ctx, run.ID)
	if err != nil {
		return nil, nil, err
	}
	arts, err := f.Store.RunArtifacts(ctx, run.ID)
	if err != nil {
		return nil, nil, err
	}
	byJob := map[int64][]store.Artifact{}
	for _, a := range arts {
		byJob[a.JobID] = append(byJob[a.JobID], a)
	}
	for _, j := range jobs {
		if j.Key != jobKey && j.Name != jobKey {
			continue
		}
		for _, a := range byJob[j.ID] {
			if a.Name == name {
				cp := a
				return &cp, run, nil
			}
		}
	}
	return nil, nil, store.ErrNotFound
}

func normalizeArtifactRef(r *store.Repo, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		if r != nil && r.DefaultBranch != "" {
			return "refs/heads/" + r.DefaultBranch
		}
		return ""
	}
	if strings.HasPrefix(ref, "refs/") {
		return ref
	}
	return "refs/heads/" + ref
}

// maxJobDownloads bounds the artifacts that one job downloads.
const maxJobDownloads = 1000

// ErrArtifactUnavailable is the reason that a job can't get the artifacts it
// downloads: the job fails before its steps.
var ErrArtifactUnavailable = errors.New("artifact unavailable")

// JobDownloads finds the artifacts that the downloads of a job's spec select
// (both same-run dependencies and authorized cross-pipeline/cross-project
// references). An artifact that should be there and isn't is an
// ErrArtifactUnavailable (unless d.Optional is true).
func (f *Forge) JobDownloads(ctx context.Context, job *store.Job, spec *ci.JobSpec) ([]ci.ArtifactDownload, error) {
	if len(spec.Downloads) == 0 {
		return nil, nil
	}
	run, err := f.Store.RunByID(ctx, job.RunID)
	if err != nil {
		return nil, err
	}
	repo, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return nil, err
	}
	unavailable := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrArtifactUnavailable, fmt.Sprintf(format, a...))
	}

	var out []ci.ArtifactDownload
	var sameRunJobs []*store.Job
	var sameRunByJob map[int64][]store.Artifact

	for _, d := range spec.Downloads {
		if d.IsCrossPipeline() {
			matched, err := f.resolveCrossPipelineDownload(ctx, repo, run, spec, &d)
			if err != nil {
				if d.Optional && errors.Is(err, ErrArtifactUnavailable) {
					continue
				}
				return nil, err
			}
			for _, m := range matched {
				if len(out) == maxJobDownloads {
					return nil, unavailable("a job can download at most %d artifacts", maxJobDownloads)
				}
				out = append(out, m)
			}
			continue
		}

		if sameRunJobs == nil {
			sameRunJobs, err = f.Store.Jobs(ctx, job.RunID)
			if err != nil {
				return nil, err
			}
			arts, err := f.Store.RunArtifacts(ctx, job.RunID)
			if err != nil {
				return nil, err
			}
			sameRunByJob = map[int64][]store.Artifact{}
			for _, a := range arts {
				sameRunByJob[a.JobID] = append(sameRunByJob[a.JobID], a)
			}
		}

		found := false
		for _, src := range sameRunJobs {
			if !downloadFrom(spec, &d, src) {
				continue
			}
			found = true
			names := map[string]bool{}
			for _, a := range sameRunByJob[src.ID] {
				if !d.Wants(a.Name) {
					continue
				}
				names[a.Name] = true
				if len(out) == maxJobDownloads {
					return nil, unavailable("a job can download at most %d artifacts", maxJobDownloads)
				}
				out = append(out, ci.ArtifactDownload{
					ID: a.ID, Name: a.Name, Job: src.Name, Size: a.Size,
					Archive: a.Archive, Compression: a.Compression, SHA256: a.SHA256, Path: d.Path,
				})
			}
			if !d.Optional {
				if len(d.Artifacts) == 0 && len(names) == 0 {
					return nil, unavailable("job %q (%s) has no artifacts: it uploaded none, or they have expired", src.Name, src.Status)
				}
				for _, n := range d.Artifacts {
					if !names[n] {
						return nil, unavailable("job %q (%s) has no artifact %q: it wasn't uploaded, or it has expired", src.Name, src.Status, n)
					}
				}
			}
		}
		if !found && !d.Optional {
			return nil, unavailable("no job %q of this run matches the download", d.Job)
		}
	}
	return out, nil
}

// resolveCrossPipelineDownload authorizes and resolves a cross-pipeline or
// cross-project artifact download.
func (f *Forge) resolveCrossPipelineDownload(ctx context.Context, curRepo *store.Repo, curRun *store.Run, spec *ci.JobSpec, d *ci.Download) ([]ci.ArtifactDownload, error) {
	unavailable := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrArtifactUnavailable, fmt.Sprintf(format, a...))
	}
	targetRepo := curRepo
	crossProject := false
	if d.Project != "" {
		owner, name, ok := strings.Cut(d.Project, "/")
		if !ok {
			return nil, unavailable("invalid project %q", d.Project)
		}
		tr, err := f.Store.RepoByName(ctx, owner, name)
		if err != nil {
			return nil, unavailable("project %q not found or not accessible", d.Project)
		}
		targetRepo = tr
		crossProject = targetRepo.ID != curRepo.ID
	}

	if err := f.authorizeCrossArtifactRepo(ctx, curRepo, curRun, spec, targetRepo, crossProject); err != nil {
		return nil, unavailable("%v", err)
	}

	var targetRun *store.Run
	var err error
	if d.Run > 0 {
		targetRun, err = f.Store.RunByNumber(ctx, targetRepo.ID, d.Run)
		if err != nil {
			return nil, unavailable("run #%d in %s not found", d.Run, targetRepo.FullName())
		}
	} else {
		fullRef := normalizeArtifactRef(targetRepo, d.Ref)
		targetRun, err = f.Store.LatestSuccessfulRun(ctx, targetRepo.ID, fullRef, d.Pipeline)
		if err != nil {
			return nil, unavailable("no successful run in %s matching ref %q", targetRepo.FullName(), d.Ref)
		}
	}

	jobs, err := f.Store.Jobs(ctx, targetRun.ID)
	if err != nil {
		return nil, err
	}
	arts, err := f.Store.RunArtifacts(ctx, targetRun.ID)
	if err != nil {
		return nil, err
	}
	byJob := map[int64][]store.Artifact{}
	for _, a := range arts {
		byJob[a.JobID] = append(byJob[a.JobID], a)
	}

	var out []ci.ArtifactDownload
	found := false
	for _, src := range jobs {
		var s ci.JobSpec
		if json.Unmarshal([]byte(src.Spec), &s) != nil {
			continue
		}
		if !d.Selects(src.Key, s.Matrix) {
			continue
		}
		found = true
		names := map[string]bool{}
		for _, a := range byJob[src.ID] {
			if !d.Wants(a.Name) {
				continue
			}
			if (a.Protected || targetRun.Protected) && !f.canAccessProtectedArtifact(curRepo, curRun, spec, targetRepo, crossProject) {
				return nil, unavailable("artifact %q from protected run in %s is not accessible from this context", a.Name, targetRepo.FullName())
			}
			names[a.Name] = true
			out = append(out, ci.ArtifactDownload{
				ID: a.ID, Name: a.Name, Job: targetRepo.FullName() + "#" + fmt.Sprintf("%d", targetRun.Number) + "/" + src.Name,
				Size: a.Size, Archive: a.Archive, Compression: a.Compression, SHA256: a.SHA256, Path: d.Path,
			})
		}
		if !d.Optional {
			if len(d.Artifacts) == 0 && len(names) == 0 {
				return nil, unavailable("job %q in %s #%d has no artifacts", src.Name, targetRepo.FullName(), targetRun.Number)
			}
			for _, n := range d.Artifacts {
				if !names[n] {
					return nil, unavailable("job %q in %s #%d has no artifact %q", src.Name, targetRepo.FullName(), targetRun.Number, n)
				}
			}
		}
	}
	if !found && !d.Optional {
		return nil, unavailable("no job %q in %s #%d matches the download", d.Job, targetRepo.FullName(), targetRun.Number)
	}
	return out, nil
}

// authorizeCrossArtifactRepo enforces repository-level access control for
// cross-project artifact retrieval.
func (f *Forge) authorizeCrossArtifactRepo(ctx context.Context, curRepo *store.Repo, curRun *store.Run, spec *ci.JobSpec, targetRepo *store.Repo, crossProject bool) error {
	if !crossProject {
		return nil
	}
	if !targetRepo.Private {
		return nil
	}
	// Pull requests (fork or same-repo) must never read artifacts from other
	// private repositories.
	if curRun.IsFork || spec.Fork || curRun.PRNumber != 0 {
		return fmt.Errorf("pull requests cannot download artifacts from private project %s", targetRepo.FullName())
	}
	// Always verify that the run's triggering actor has explicit read access to
	// targetRepo; never grant blanket access across an organization's private repos.
	if curRun.ActorID > 0 && curRun.ActorCovers(targetRepo) {
		if u, err := f.Store.UserByID(ctx, curRun.ActorID); err == nil && !u.Suspended {
			if f.AccessLevel(ctx, u, targetRepo) >= store.AccessRead {
				return nil
			}
		}
	}
	return fmt.Errorf("not authorized to download artifacts from private project %s", targetRepo.FullName())
}

// canAccessProtectedArtifact prevents exposing protected pipeline outputs to
// untrusted fork PRs or unauthorized cross-project runs.
func (f *Forge) canAccessProtectedArtifact(curRepo *store.Repo, curRun *store.Run, spec *ci.JobSpec, targetRepo *store.Repo, crossProject bool) bool {
	if curRun.IsFork || spec.Fork {
		return false
	}
	if !crossProject {
		return true
	}
	if !targetRepo.Private {
		return true
	}
	if curRun.PRNumber != 0 || !curRun.Protected || curRun.ActorID == 0 || !curRun.ActorCovers(targetRepo) {
		return false
	}
	u, err := f.Store.UserByID(context.Background(), curRun.ActorID)
	if err != nil || u.Suspended {
		return false
	}
	return f.AccessLevel(context.Background(), u, targetRepo) >= store.AccessRead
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
// has checked to be running, may download it (either same-run or authorized
// cross-pipeline/cross-project).
func (f *Forge) DownloadArtifact(ctx context.Context, job *store.Job, id int64) (*store.Artifact, io.ReadCloser, error) {
	a, err := f.Store.ArtifactByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	var spec ci.JobSpec
	if err := json.Unmarshal([]byte(job.Spec), &spec); err != nil {
		return nil, nil, err
	}
	downloads, err := f.JobDownloads(ctx, job, &spec)
	if err != nil && !errors.Is(err, ErrArtifactUnavailable) {
		return nil, nil, err
	}
	allowed := slices.ContainsFunc(downloads, func(d ci.ArtifactDownload) bool { return d.ID == id })
	if !allowed {
		return nil, nil, fmt.Errorf("%w: job %d doesn't download artifact %d", store.ErrNotFound, job.ID, id)
	}
	rc, _, err := f.OpenArtifact(ctx, a)
	return a, rc, err
}
