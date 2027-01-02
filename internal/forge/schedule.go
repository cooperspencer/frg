package forge

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// Scheduled pipelines are parsed and persisted in SQLite whenever a
// repository's default branch changes (see indexSchedules). ScheduleLoop
// loads them once and sleeps until the next scheduled firing time without
// spawning git on idle repositories.

type scheduleCache struct {
	index  sync.Mutex // serializes initial loading/backfill and re-indexing
	mu     sync.Mutex // guards loaded, repos, wake
	loaded bool
	repos  map[int64]scheduleEntry
	wake   chan struct{}
}

type scheduleEntry struct {
	sha   string // commit of the default branch they were parsed at
	items []scheduled
}

type scheduled struct {
	file  string
	sched ci.Schedule
}

func (c *scheduleCache) wakeCh() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wake == nil {
		c.wake = make(chan struct{}, 1)
	}
	return c.wake
}

func (c *scheduleCache) notify() {
	select {
	case c.wakeCh() <- struct{}{}:
	default:
	}
}

// maxScheduleSleep bounds how long ScheduleLoop sleeps when a future schedule
// exists, so system clock adjustments or machine suspend are noticed promptly.
const maxScheduleSleep = time.Hour

// ScheduleLoop fires scheduled pipelines when they are due until ctx ends.
// Missed times (server downtime or suspend) are not caught up, like cron.
func (f *Forge) ScheduleLoop(ctx context.Context) {
	if err := f.loadSchedules(ctx); err != nil {
		f.Log.Error().Err(err).Msg("reading pipeline schedules")
	}
	wake := f.sched.wakeCh()
	var last time.Time // last minute fired
	for {
		now := time.Now()
		if now.Before(last) {
			now = last
		}
		next := f.nextSchedule(now)
		if next.IsZero() {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				continue
			}
		}
		sleep := time.Until(next)
		if sleep > maxScheduleSleep {
			sleep = maxScheduleSleep
		}
		t := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-wake:
			t.Stop()
			continue
		case <-t.C:
		}
		if time.Now().Before(next) {
			continue // maxScheduleSleep elapsed or system clock stepped back
		}
		last = next
		if n, err := f.RunSchedules(ctx, next); err != nil {
			f.Log.Error().Err(err).Msg("scheduled pipelines")
		} else if n > 0 {
			f.Log.Debug().Int("runs", n).Msg("scheduled pipelines started")
		}
	}
}

// nextSchedule returns the earliest firing minute after the minute containing
// t across all indexed repositories, or the zero time if none exists.
func (f *Forge) nextSchedule(t time.Time) time.Time {
	f.sched.mu.Lock()
	defer f.sched.mu.Unlock()
	var next time.Time
	for _, e := range f.sched.repos {
		for i := range e.items {
			if n := e.items[i].sched.Next(t); !n.IsZero() && (next.IsZero() || n.Before(next)) {
				next = n
			}
		}
	}
	return next
}

// loadSchedules loads stored schedules from SQLite once and backfills any
// repositories whose schedules have never been indexed (such as on upgrade).
func (f *Forge) loadSchedules(ctx context.Context) error {
	f.sched.mu.Lock()
	loaded := f.sched.loaded
	f.sched.mu.Unlock()
	if loaded {
		return nil
	}
	f.sched.index.Lock()
	defer f.sched.index.Unlock()
	f.sched.mu.Lock()
	if f.sched.loaded {
		f.sched.mu.Unlock()
		return nil
	}
	f.sched.mu.Unlock()

	all, err := f.Store.AllRepoSchedules(ctx)
	if err != nil {
		return err
	}
	repos := make(map[int64]scheduleEntry, len(all))
	for _, rs := range all {
		repos[rs.RepoID] = f.compileSchedules(rs)
	}
	f.sched.mu.Lock()
	f.sched.repos = repos
	f.sched.loaded = true
	f.sched.mu.Unlock()

	ids, err := f.Store.ReposWithoutSchedules(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r, err := f.Store.RepoByID(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := f.indexSchedulesLocked(ctx, r); err != nil {
			f.Log.Error().Err(err).Str("repo", r.FullName()).Msg("reading pipeline schedules")
		}
	}
	return nil
}

func (f *Forge) compileSchedules(rs store.RepoSchedules) scheduleEntry {
	e := scheduleEntry{sha: rs.SHA}
	for _, s := range rs.Schedules {
		c, err := ci.NewSchedule(s.Cron, s.Timezone)
		if err != nil { // valid when stored; timezone data may have changed since
			f.Log.Warn().Err(err).Int64("repo_id", rs.RepoID).Str("file", s.File).Msg("pipeline schedule")
			continue
		}
		e.items = append(e.items, scheduled{file: s.File, sched: c})
	}
	return e
}

// indexSchedules reads and persists the schedules on the head of r's default
// branch. Call it when the default branch moves or changes. Forks never run
// schedules because they would duplicate their parent's.
func (f *Forge) indexSchedules(ctx context.Context, r *store.Repo) error {
	f.sched.index.Lock()
	defer f.sched.index.Unlock()
	return f.indexSchedulesLocked(ctx, r)
}

func (f *Forge) indexSchedulesLocked(ctx context.Context, r *store.Repo) error {
	rs := store.RepoSchedules{RepoID: r.ID}
	if r.ForkOf == 0 {
		g := f.Git(r)
		if sha, err := g.ResolveRef(ctx, "refs/heads/"+r.DefaultBranch); err == nil { // else empty
			rs.SHA = sha
		}
		f.sched.mu.Lock()
		cur, ok := f.sched.repos[r.ID]
		f.sched.mu.Unlock()
		if ok && cur.sha == rs.SHA {
			return nil // same commit has the same schedules
		}
		if rs.SHA != "" {
			pipes, _ := f.CI.LoadPipelines(ctx, g, rs.SHA) // broken pipelines have no schedules
			for file, p := range pipes {
				if p.On == nil {
					continue
				}
				for _, s := range p.On.Schedule {
					rs.Schedules = append(rs.Schedules, store.Schedule{File: file, Cron: s.Cron, Timezone: s.Timezone})
				}
			}
			slices.SortStableFunc(rs.Schedules, func(a, b store.Schedule) int { return strings.Compare(a.File, b.File) })
		}
	}
	if err := f.Store.SetRepoSchedules(ctx, rs); err != nil {
		return err
	}
	f.sched.mu.Lock()
	if f.sched.loaded {
		if len(rs.Schedules) == 0 {
			delete(f.sched.repos, r.ID)
		} else {
			f.sched.repos[r.ID] = f.compileSchedules(rs)
		}
	}
	f.sched.mu.Unlock()
	f.sched.notify()
	return nil
}

// removeSchedules evicts deleted repositories from the in-memory schedule index
// and wakes ScheduleLoop to recompute its sleep timer.
func (f *Forge) removeSchedules(repoIDs ...int64) {
	if len(repoIDs) == 0 {
		return
	}
	removed := false
	f.sched.mu.Lock()
	for _, id := range repoIDs {
		if _, ok := f.sched.repos[id]; ok {
			delete(f.sched.repos, id)
			removed = true
		}
	}
	f.sched.mu.Unlock()
	if removed {
		f.sched.notify()
	}
}

// RunSchedules starts every pipeline whose schedule matches the minute of t,
// at the default-branch commit its schedules were indexed at. Forks are skipped
// (their schedules would duplicate the parent's), and pull mirrors are skipped
// unless configured with run_ci. It returns the number of runs started.
func (f *Forge) RunSchedules(ctx context.Context, t time.Time) (int, error) {
	if err := f.loadSchedules(ctx); err != nil {
		return 0, err
	}
	type due struct {
		repo  int64
		sha   string
		files []string
	}
	var todo []due
	f.sched.mu.Lock()
	for id, e := range f.sched.repos {
		d := due{repo: id, sha: e.sha}
		for i := range e.items {
			if e.items[i].sched.Matches(t) && !slices.Contains(d.files, e.items[i].file) {
				d.files = append(d.files, e.items[i].file)
			}
		}
		if len(d.files) > 0 {
			todo = append(todo, d)
		}
	}
	f.sched.mu.Unlock()
	slices.SortFunc(todo, func(a, b due) int { return cmp.Compare(a.repo, b.repo) })

	started := 0
	for _, d := range todo {
		r, err := f.Store.RepoByID(ctx, d.repo)
		if errors.Is(err, store.ErrNotFound) {
			f.removeSchedules(d.repo)
			continue
		}
		if err != nil {
			return started, err
		}
		if r.ForkOf != 0 || r.Archived {
			continue
		}
		if r.Mirror {
			m, err := f.Store.PullMirror(ctx, r.ID)
			if err != nil || !m.RunCI {
				continue
			}
		}
		ref := "refs/heads/" + r.DefaultBranch
		for _, file := range d.files {
			runs, err := f.CI.Dispatch(ctx, r, ci.Trigger{Kind: "schedule", Ref: ref, SHA: d.sha, Only: file, Protected: f.onProtected(ctx, r, ref, d.sha)})
			if err != nil {
				f.Log.Error().Err(err).Str("repo", r.FullName()).Str("file", file).Msg("scheduled pipeline")
				continue
			}
			started += len(runs)
			for _, run := range runs {
				f.Log.Info().Str("repo", r.FullName()).Str("pipeline", run.Pipeline).Int64("run", run.Number).Msg("scheduled run started")
			}
		}
	}
	return started, nil
}
