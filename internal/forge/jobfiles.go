package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// jobFiles calls fn for each job with an entry in <data>/dir, which is "logs"
// (<id>.log) or "artifacts" (<id>/).
func (f *Forge) jobFiles(dir string, fn func(jobID int64, e os.DirEntry)) error {
	es, err := os.ReadDir(f.Cfg.Path(dir))
	if err != nil {
		return err
	}
	for _, e := range es {
		if id, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), ".log"), 10, 64); err == nil {
			fn(id, e)
		}
	}
	return nil
}

// reserveJobIDs keeps new jobs from getting the id, and so the log and
// artifacts, of jobs that are gone from the database but have files left:
// older versions didn't delete those along with a repository.
func (f *Forge) reserveJobIDs(ctx context.Context) error {
	var last int64
	for _, dir := range []string{"logs", "artifacts"} {
		if err := f.jobFiles(dir, func(id int64, _ os.DirEntry) { last = max(last, id) }); err != nil {
			return err
		}
	}
	return f.Store.ReserveJobIDs(ctx, last)
}

// keepDays combines the numbers of days that the server, the repository and
// the job keep something: the smallest counts, and 0 is no limit.
func keepDays(days ...int) (least int) {
	for _, d := range days {
		if d > 0 && (least == 0 || d < least) {
			least = d
		}
	}
	return least
}

// KeepDays says how long the logs and artifacts of r are kept, in words.
func (f *Forge) KeepDays(r *store.Repo) (logs, artifacts string) {
	words := func(days int) string {
		if days == 0 {
			return "forever"
		}
		return fmt.Sprintf("%d days", days)
	}
	return words(keepDays(f.Cfg.CI.KeepLogDays, r.KeepLogDays)), words(keepDays(f.Cfg.CI.KeepArtifactDays, r.KeepArtifactDays))
}

// ParseKeepDays reads a number of days from a form; empty is 0, as long as the
// server keeps them.
func ParseKeepDays(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%q is not a number of days", s)
	}
	return n, nil
}

// checkKeepDays refuses numbers of days that would have no effect.
func (f *Forge) checkKeepDays(r, old *store.Repo) error {
	for _, c := range []struct {
		what             string
		new, old, server int
	}{
		{"logs", r.KeepLogDays, old.KeepLogDays, f.Cfg.CI.KeepLogDays},
		{"artifacts", r.KeepArtifactDays, old.KeepArtifactDays, f.Cfg.CI.KeepArtifactDays},
	} {
		if c.new == c.old {
			continue
		}
		if c.new < 0 {
			return fmt.Errorf("the number of days to keep %s can't be negative", c.what)
		}
		if c.server > 0 && c.new > c.server {
			return fmt.Errorf("this server keeps %s for %d days: a repository can only choose less", c.what, c.server)
		}
	}
	return nil
}

// ExpireJobFiles deletes the logs and artifacts of runs that finished longer
// ago than the server, the repository or the job (artifacts only) keeps them,
// and leftovers of jobs which don't exist any more once the server's time for
// them is over. The latest artifacts stay, see store.LatestArtifacts. It
// returns for how many jobs it deleted something.
func (f *Forge) ExpireJobFiles(ctx context.Context) (logs, artifacts int, err error) {
	expire := func(dir string) (n int, err error) {
		var errs []error
		err = f.jobFiles(dir, func(id int64, e os.DirEntry) {
			if ctx.Err() != nil {
				return
			}
			if ok, err := f.expireJob(ctx, dir, id, e); err != nil {
				errs = append(errs, fmt.Errorf("%s of job %d: %w", dir, id, err))
			} else if ok {
				n++
			}
		})
		return n, errors.Join(append(errs, err)...)
	}
	logs, lerr := expire("logs")
	artifacts, aerr := expire("artifacts")
	expArts, xerr := f.expireExplicitArtifacts(ctx)
	return logs, artifacts + expArts, errors.Join(lerr, aerr, xerr)
}

// expireExplicitArtifacts deletes non-kept artifacts whose explicit expires_at
// has passed. Uses the indexed artifacts_expires query (works for both local
// and S3 storage without scanning storage directories).
func (f *Forge) expireExplicitArtifacts(ctx context.Context) (int, error) {
	deleted := 0
	for {
		if ctx.Err() != nil {
			return deleted, ctx.Err()
		}
		f.expireMu.Lock()
		expiredArts, err := f.Store.ExpiredArtifacts(ctx, time.Now(), 200)
		if err != nil {
			f.expireMu.Unlock()
			return deleted, err
		}
		if len(expiredArts) == 0 {
			f.expireMu.Unlock()
			return deleted, nil
		}
		for i := range expiredArts {
			a := &expiredArts[i]
			if _, derr := f.Store.DeleteArtifact(ctx, a.ID); derr == nil {
				_ = f.Objects.Delete(ctx, f.ArtifactKey(a))
				deleted++
			}
		}
		f.expireMu.Unlock()
		if len(expiredArts) < 200 {
			return deleted, nil
		}
	}
}

func (f *Forge) expireJob(ctx context.Context, dir string, id int64, e os.DirEntry) (bool, error) {
	f.expireMu.Lock()
	defer f.expireMu.Unlock()
	days := f.Cfg.CI.KeepLogDays
	if dir == "artifacts" {
		days = f.Cfg.CI.KeepArtifactDays
	}
	var finished time.Time
	job, err := f.Store.JobFiles(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound): // left by an older version
		fi, err := e.Info()
		if err != nil {
			return false, err
		}
		finished = fi.ModTime()
	case err != nil:
		return false, err
	case dir == "artifacts":
		finished, days = job.RunFinished, keepDays(days, job.RepoArtifactDays, artifactDays(job.Spec))
	default:
		finished, days = job.RunFinished, keepDays(days, job.RepoLogDays)
	}
	if finished.IsZero() || !expired(finished, days) {
		return false, nil
	}
	if dir == "artifacts" {
		if job != nil {
			if latest, err := f.Store.LatestArtifacts(ctx, id); err != nil || latest {
				return false, err
			}
			// Preserve any individually kept artifacts on this job.
			arts, err := f.Store.JobArtifacts(ctx, id)
			if err != nil {
				return false, err
			}
			hasKept := false
			deletedAny := false
			for i := range arts {
				if arts[i].Kept {
					hasKept = true
					continue
				}
				if _, derr := f.Store.DeleteArtifact(ctx, arts[i].ID); derr == nil {
					_ = f.Objects.Delete(ctx, f.ArtifactKey(&arts[i]))
					deletedAny = true
				}
			}
			if hasKept {
				return deletedAny, nil
			}
		}
		if err := f.Store.DeleteJobArtifacts(ctx, id); err != nil {
			return false, err
		}
	}
	return true, os.RemoveAll(filepath.Join(f.Cfg.Path(dir), e.Name()))
}

func expired(finished time.Time, days int) bool {
	return days > 0 && finished.Before(time.Now().AddDate(0, 0, -days))
}

// artifactDays is keep_artifact_days of a job with this ci.JobSpec.
func artifactDays(spec string) int {
	var s struct {
		Days int `json:"keep_artifact_days"`
	}
	json.Unmarshal([]byte(spec), &s) // 0 if there is none
	return s.Days
}

// uploadAge is after how long without a write an upload is given up.
const uploadAge = time.Hour

// removeAbandonedUploads deletes what uploads of artifacts and LFS objects
// left when the server was stopped.
func (f *Forge) removeAbandonedUploads() error {
	var errs []error
	for _, u := range []struct{ dir, prefix string }{{f.Cfg.Path("artifacts"), ".upload-"}, {f.Cfg.Path("lfs", "tmp"), "upload-"}, {f.Cfg.Path("caches", ".tmp"), "upload-"}, {f.Cfg.Path("attachments", "tmp"), "upload-"}} {
		es, err := os.ReadDir(u.dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		for _, e := range es {
			if !strings.HasPrefix(e.Name(), u.prefix) {
				continue
			}
			if fi, err := e.Info(); err != nil || time.Since(fi.ModTime()) < uploadAge {
				continue // it just ended, or is in progress
			}
			if err := os.Remove(filepath.Join(u.dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// removeStrayArtifacts deletes files that aren't in the database, because the
// server was stopped right after it had put them in place.
func (f *Forge) removeStrayArtifacts(ctx context.Context) error {
	var errs []error
	err := f.jobFiles("artifacts", func(id int64, e os.DirEntry) {
		if ctx.Err() != nil || !e.IsDir() {
			return
		}
		f.expireMu.Lock()
		defer f.expireMu.Unlock()
		if _, err := f.Store.JobFiles(ctx, id); err != nil {
			return // not known at all: ExpireJobFiles
		}
		names, err := f.Store.JobArtifactNames(ctx, id)
		if err != nil {
			errs = append(errs, err)
			return
		}
		files, err := os.ReadDir(f.ArtifactDir(id))
		if err != nil {
			errs = append(errs, err)
		}
		for _, file := range files {
			if !names[file.Name()] {
				errs = append(errs, os.Remove(filepath.Join(f.ArtifactDir(id), file.Name())))
			}
		}
	})
	return errors.Join(append(errs, err)...)
}

// ExpireLoop deletes what is too old and what was left behind, now and then
// hourly until ctx is done.
func (f *Forge) ExpireLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	if err := f.removeStrayArtifacts(ctx); err != nil && ctx.Err() == nil {
		f.Log.Warn().Err(err).Msg("deleting files of interrupted uploads")
	}
	for {
		if err := f.removeAbandonedUploads(); err != nil {
			f.Log.Warn().Err(err).Msg("deleting abandoned uploads")
		}
		if err := f.removeForkClones(); err != nil {
			f.Log.Warn().Err(err).Msg("deleting interrupted forks")
		}
		logs, artifacts, err := f.ExpireJobFiles(ctx)
		if err != nil && ctx.Err() == nil {
			f.Log.Warn().Err(err).Msg("deleting old logs and artifacts")
		}
		caches, cerr := f.ExpireCaches(ctx)
		if cerr != nil && ctx.Err() == nil {
			f.Log.Warn().Err(cerr).Msg("expiring old dependency caches")
		}
		if n, aerr := f.ExpireAttachments(ctx); aerr != nil && ctx.Err() == nil {
			f.Log.Warn().Err(aerr).Msg("deleting unused attachments")
		} else if n > 0 {
			f.Log.Info().Int("attachments", n).Msg("deleted unused attachments")
		}
		reports, rerr := f.ExpireJobReports(ctx)
		if rerr != nil && ctx.Err() == nil {
			f.Log.Warn().Err(rerr).Msg("deleting old test reports")
		}
		stoppedEnvs, prunedEnvs, eerr := f.ExpireEnvironments(ctx)
		if eerr != nil && ctx.Err() == nil {
			f.Log.Warn().Err(eerr).Msg("expiring old review environments")
		}
		var expiredPkgs int64
		if f.Cfg.Packages.Enabled {
			var perr error
			expiredPkgs, perr = f.ExpirePackages(ctx)
			if perr != nil && ctx.Err() == nil {
				f.Log.Warn().Err(perr).Msg("expiring old packages")
			}
		}
		if f.Cfg.Audit.KeepDays > 0 || f.Cfg.Audit.MaxRows > 0 {
			var cutoff time.Time
			if f.Cfg.Audit.KeepDays > 0 {
				cutoff = time.Now().AddDate(0, 0, -f.Cfg.Audit.KeepDays)
			}
			if _, aerr := f.Store.PruneAuditLogs(ctx, cutoff, f.Cfg.Audit.MaxRows); aerr != nil && ctx.Err() == nil {
				f.Log.Warn().Err(aerr).Msg("pruning old audit logs")
			}
		}
		if logs+artifacts+caches+reports+stoppedEnvs > 0 || expiredPkgs+prunedEnvs > 0 {
			f.Log.Info().Int("logs", logs).Int("artifacts", artifacts).Int("caches", caches).Int("reports", reports).Int("stopped_envs", stoppedEnvs).Int64("pruned_envs", prunedEnvs).Int64("packages", expiredPkgs).Msg("deleted old logs, artifacts, caches, reports, environments and package versions")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// LogNote says that the logs of a finished run of r were deleted because of
// their age; it is empty if they weren't due yet.
func (f *Forge) LogNote(r *store.Repo, run *store.Run) string {
	return expiredNote(run, "logs", keepDays(f.Cfg.CI.KeepLogDays, r.KeepLogDays))
}

// ArtifactNote is the same for artifacts, if one of the run's jobs could have
// had some.
func (f *Forge) ArtifactNote(r *store.Repo, run *store.Run, jobs []*store.Job) string {
	for _, j := range jobs {
		var s ci.JobSpec
		if json.Unmarshal([]byte(j.Spec), &s) != nil || !s.HasArtifacts() {
			continue
		}
		if note := expiredNote(run, "artifacts", keepDays(f.Cfg.CI.KeepArtifactDays, r.KeepArtifactDays, s.KeepArtifactDays)); note != "" {
			return note
		}
	}
	return ""
}

func expiredNote(run *store.Run, what string, days int) string {
	if !store.IsTerminal(run.Status) || run.FinishedAt.Unix() <= 0 || !expired(run.FinishedAt, days) {
		return ""
	}
	return fmt.Sprintf("Deleted: %s are kept for %d days here.", what, days)
}
