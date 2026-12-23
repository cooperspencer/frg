package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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

// ExpireJobFiles deletes the logs and artifacts of runs that finished longer
// ago than ci.keep_log_days and ci.keep_artifact_days, and leftovers that old
// of jobs which don't exist any more. It returns for how many jobs.
func (f *Forge) ExpireJobFiles(ctx context.Context) (logs, artifacts int, err error) {
	expire := func(dir string, days int) (n int, err error) {
		if days <= 0 {
			return 0, nil
		}
		before := time.Now().AddDate(0, 0, -days)
		var errs []error
		err = f.jobFiles(dir, func(id int64, e os.DirEntry) {
			if ctx.Err() != nil {
				return
			}
			if ok, err := f.expireJob(ctx, dir, id, e, before); err != nil {
				errs = append(errs, fmt.Errorf("%s of job %d: %w", dir, id, err))
			} else if ok {
				n++
			}
		})
		return n, errors.Join(append(errs, err)...)
	}
	logs, lerr := expire("logs", f.Cfg.CI.KeepLogDays)
	artifacts, aerr := expire("artifacts", f.Cfg.CI.KeepArtifactDays)
	return logs, artifacts, errors.Join(lerr, aerr)
}

func (f *Forge) expireJob(ctx context.Context, dir string, id int64, e os.DirEntry, before time.Time) (bool, error) {
	f.expireMu.Lock()
	defer f.expireMu.Unlock()
	finished, err := f.Store.JobRunFinished(ctx, id)
	if errors.Is(err, store.ErrNotFound) { // left by an older version
		fi, err := e.Info()
		if err != nil {
			return false, err
		}
		finished = fi.ModTime()
	} else if err != nil {
		return false, err
	}
	if finished.IsZero() || !finished.Before(before) {
		return false, nil
	}
	if dir == "artifacts" {
		if err := f.Store.DeleteJobArtifacts(ctx, id); err != nil {
			return false, err
		}
	}
	return true, os.RemoveAll(filepath.Join(f.Cfg.Path(dir), e.Name()))
}

// ExpireLoop runs ExpireJobFiles now and then hourly until ctx is done.
func (f *Forge) ExpireLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		logs, artifacts, err := f.ExpireJobFiles(ctx)
		if err != nil && ctx.Err() == nil {
			f.Log.Warn().Err(err).Msg("deleting old logs and artifacts")
		}
		if logs+artifacts > 0 {
			f.Log.Info().Int("logs", logs).Int("artifacts", artifacts).Msg("deleted old logs and artifacts")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ExpiredNote says that a finished run's logs ("log") or artifacts were
// deleted because of their age; it is empty if they weren't due yet.
func (f *Forge) ExpiredNote(run *store.Run, what string) string {
	days := f.Cfg.CI.KeepArtifactDays
	if what == "log" {
		days = f.Cfg.CI.KeepLogDays
	}
	if days <= 0 || !store.IsTerminal(run.Status) || run.FinishedAt.Unix() <= 0 || run.FinishedAt.After(time.Now().AddDate(0, 0, -days)) {
		return ""
	}
	return fmt.Sprintf("Deleted: this server keeps %ss for %d days.", what, days)
}
