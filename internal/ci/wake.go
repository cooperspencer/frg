package ci

import (
	"sync"

	"github.com/cooperspencer/frg/internal/store"
)

// RunnerWaits wakes waiting runners only when a newly queued job matches their
// constraints (labels, repository access, protected scope) or when their
// settings change.
type RunnerWaits struct {
	mu sync.Mutex
	ws map[*runnerWait]struct{}
}

type runnerWait struct {
	runner int64
	match  func(*store.QueuedJob) bool
	ch     chan struct{}
}

// Wait registers a runner waiting for a job accepted by match. The returned
// channel receives a signal when a matching job is queued or the runner's
// settings change. Register before checking the queue so no job queued in
// between is missed. Call stop when done waiting.
func (w *RunnerWaits) Wait(runnerID int64, match func(*store.QueuedJob) bool) (wake <-chan struct{}, stop func()) {
	rw := &runnerWait{runner: runnerID, match: match, ch: make(chan struct{}, 1)}
	w.mu.Lock()
	if w.ws == nil {
		w.ws = map[*runnerWait]struct{}{}
	}
	w.ws[rw] = struct{}{}
	w.mu.Unlock()
	return rw.ch, sync.OnceFunc(func() {
		w.mu.Lock()
		delete(w.ws, rw)
		w.mu.Unlock()
	})
}

// Queued wakes at most one waiting matching runner per newly queued job so a
// single queued job does not cause a thundering herd of idle runners to wake.
func (w *RunnerWaits) Queued(jobs []store.QueuedJob) {
	if len(jobs) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.ws) == 0 {
		return
	}
	woken := make(map[*runnerWait]struct{}, min(len(jobs), len(w.ws)))
	for i := range jobs {
		for rw := range w.ws {
			if _, already := woken[rw]; already {
				continue
			}
			if rw.match(&jobs[i]) {
				signal(rw.ch)
				woken[rw] = struct{}{}
				break
			}
		}
		if len(woken) == len(w.ws) {
			break
		}
	}
}

// Changed wakes a runner whose settings changed so it re-evaluates eligibility.
func (w *RunnerWaits) Changed(runnerID int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for rw := range w.ws {
		if rw.runner == runnerID {
			signal(rw.ch)
		}
	}
}

// Waiting returns the number of currently waiting runners.
func (w *RunnerWaits) Waiting() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.ws)
}
