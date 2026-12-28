package ci

import (
	"fmt"
	"slices"

	"github.com/cooperspencer/frg/internal/store"
)

// Explicit state machines for pipeline runs and jobs.
//
// Pipeline Run State Machine:
//
//   approval ──► pending ──► running ──► {success, failure, cancelled, error}
//      │            │           │
//      └──► cancelled  └───────► {success, failure, cancelled, error}
//
//   Re-running a terminal run resets it back to pending (or running as jobs start).
//
// Job State Machine:
//
//   approval ──► {blocked, queued, cancelled}
//   blocked  ──► {queued, manual, delayed, review, running (trigger), skipped, error, cancelled}
//   manual   ──► {blocked, queued, cancelled}
//   delayed  ──► {blocked, queued, cancelled}
//   review   ──► {queued, cancelled, failure}
//   queued   ──► {running, cancelled}
//   running  ──► {success, failure, cancelled, error}
//
//   Terminal job attempts are immutable; retrying archives the old attempt row
//   and creates a new attempt row in queued or blocked (or delayed for backoff).

// RunTransitions maps each pipeline run state to its valid next states.
var RunTransitions = map[string][]string{
	store.StatusApproval:  {store.StatusPending, store.StatusCancelled, store.StatusError},
	store.StatusPending:   {store.StatusRunning, store.StatusSuccess, store.StatusFailure, store.StatusCancelled, store.StatusError},
	store.StatusRunning:   {store.StatusPending, store.StatusSuccess, store.StatusFailure, store.StatusCancelled, store.StatusError},
	store.StatusSuccess:   {store.StatusPending, store.StatusRunning}, // rerun / retry
	store.StatusFailure:   {store.StatusPending, store.StatusRunning}, // rerun / retry
	store.StatusCancelled: {store.StatusPending, store.StatusRunning}, // rerun / retry
	store.StatusError:     {store.StatusPending, store.StatusRunning}, // rerun / retry
}

// JobTransitions maps each job state to its valid next states within a single
// attempt (archived terminal attempts never transition further).
var JobTransitions = map[string][]string{
	store.StatusApproval: {store.StatusBlocked, store.StatusQueued, store.StatusCancelled},
	store.StatusBlocked: {
		store.StatusQueued, store.StatusManual, store.StatusDelayed,
		store.StatusReview, store.StatusRunning, store.StatusSkipped,
		store.StatusError, store.StatusCancelled,
	},
	store.StatusManual:    {store.StatusBlocked, store.StatusQueued, store.StatusCancelled},
	store.StatusDelayed:   {store.StatusBlocked, store.StatusQueued, store.StatusCancelled},
	store.StatusReview:    {store.StatusQueued, store.StatusCancelled, store.StatusFailure},
	store.StatusQueued:    {store.StatusRunning, store.StatusCancelled},
	store.StatusRunning:   {store.StatusSuccess, store.StatusFailure, store.StatusCancelled, store.StatusError},
	store.StatusSuccess:   nil,
	store.StatusFailure:   nil,
	store.StatusCancelled: nil,
	store.StatusSkipped:   nil,
	store.StatusError:     nil,
}

// CanTransitionRun reports whether a pipeline run may transition from -> to.
func CanTransitionRun(from, to string) bool {
	if from == to {
		return true
	}
	return slices.Contains(RunTransitions[from], to)
}

// CanTransitionJob reports whether a job attempt may transition from -> to.
func CanTransitionJob(from, to string) bool {
	if from == to {
		return true
	}
	return slices.Contains(JobTransitions[from], to)
}

// ValidateRunTransition returns an error if transitioning a pipeline run from
// `from` to `to` violates the run state machine.
func ValidateRunTransition(from, to string) error {
	if !CanTransitionRun(from, to) {
		return fmt.Errorf("invalid pipeline run transition %q -> %q", from, to)
	}
	return nil
}

// ValidateJobTransition returns an error if transitioning a job attempt from
// `from` to `to` violates the job state machine.
func ValidateJobTransition(from, to string) error {
	if !CanTransitionJob(from, to) {
		return fmt.Errorf("invalid job transition %q -> %q", from, to)
	}
	return nil
}
