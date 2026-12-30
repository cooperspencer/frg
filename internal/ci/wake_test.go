package ci

import (
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

func drain(ch <-chan string) []string {
	var out []string
	for {
		select {
		case m, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, m)
		default:
			return out
		}
	}
}

func woken(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestBrokerDeliversByTopic(t *testing.T) {
	t.Parallel()

	b := NewBroker()
	one, stop1 := b.Subscribe("run:1")
	two, stop2 := b.Subscribe("run:2", "runs:5")
	all, stopAll := b.Subscribe()

	b.Publish("run:2")
	b.Publish("run:1")
	b.Publish("runs:5")

	if got := drain(one); len(got) != 1 || got[0] != "run:1" {
		t.Errorf("subscriber of run:1 got %v", got)
	}
	if got := drain(two); len(got) != 2 || got[0] != "run:2" || got[1] != "runs:5" {
		t.Errorf("subscriber of run:2,runs:5 got %v", got)
	}
	if got := drain(all); len(got) != 3 {
		t.Errorf("subscriber of all topics got %v", got)
	}

	stop1()
	stop1() // idempotent
	if _, ok := <-one; ok {
		t.Error("unsubscribed channel was not closed")
	}
	stop2()
	stopAll()
	if len(b.topics) != 0 || len(b.all) != 0 {
		t.Errorf("subscriptions left after stopping: %v %v", b.topics, b.all)
	}
}

// TestReapIsQuietWhenNothingChanged verifies that sweeping unchanged active
// runs publishes no broker events and performs no database writes.
func TestReapIsQuietWhenNothingChanged(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	o, repo := controlFixture(t)
	run, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main"}, 0,
		[]store.NewJob{{Key: "a", Name: "a", Spec: "{}"}, {Key: "b", Name: "b", Spec: "{}", Needs: []string{"a"}, Blocked: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Advance(ctx, run.ID); err != nil { // settle initial status
		t.Fatal(err)
	}
	msgs, stop := o.Broker.Subscribe()
	defer stop()
	writes, err := o.Store.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		o.Reap(ctx)
	}
	if got := drain(msgs); len(got) != 0 {
		t.Errorf("Reap published %v, although nothing changed", got)
	}
	if n, _ := o.Store.Changes(ctx); n != writes {
		t.Errorf("Reap changed %d rows, although nothing changed", n-writes)
	}

	// A real state transition found by Reap is published.
	if err := o.Store.CancelRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	o.Reap(ctx)
	if got := drain(msgs); len(got) == 0 {
		t.Error("Reap did not publish a run that was cancelled")
	}
	if n := o.runs.held(); n != 0 {
		t.Errorf("%d run locks left", n)
	}
}

// TestQueuedJobWakesOnlyRunnersThatMayTakeIt checks that queuing a docker job
// wakes a waiting docker runner without waking a waiting shell runner.
func TestQueuedJobWakesOnlyRunnersThatMayTakeIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	o, repo := controlFixture(t)
	labelled := func(l string) func(*store.QueuedJob) bool {
		return func(q *store.QueuedJob) bool {
			for _, x := range q.Labels {
				if x != l {
					return false
				}
			}
			return true
		}
	}
	docker, stopDocker := o.Runners.Wait(1, labelled("docker"))
	defer stopDocker()
	shell, stopShell := o.Runners.Wait(2, labelled("shell"))
	defer stopShell()

	run, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main"}, 0,
		[]store.NewJob{{Key: "build", Name: "build", Spec: "{}", Labels: []string{"docker"}}})
	if err != nil {
		t.Fatal(err)
	}
	o.wakeRunners(ctx, run)
	if !woken(docker) {
		t.Error("docker runner was not woken")
	}
	if woken(shell) {
		t.Error("shell runner was woken for a docker job")
	}

	o.Runners.Changed(2)
	if !woken(shell) || woken(docker) {
		t.Error("Changed woke the wrong runner")
	}
	stopDocker()
	stopDocker() // idempotent
	stopShell()
	if n := o.Runners.Waiting(); n != 0 {
		t.Errorf("%d waits left", n)
	}
}

// TestGroupEndWakesNextRun verifies that ending a run in a concurrency group
// wakes waiting runners for the next queued run in that group.
func TestGroupEndWakesNextRun(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	o, repo := controlFixture(t)
	create := func() *store.Run {
		r, err := o.Store.CreateRun(ctx, &store.Run{RepoID: repo.ID, Ref: "refs/heads/main", Group: "deploy"}, 0, []store.NewJob{{Key: "d", Name: "d", Spec: "{}"}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first, second := create(), create()
	var mu sync.Mutex
	var seen []int64
	wake, stop := o.Runners.Wait(1, func(q *store.QueuedJob) bool {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, q.RunID)
		return true
	})
	defer stop()
	if err := o.Cancel(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("not woken when the group's first run ended")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != second.ID {
		t.Errorf("woken for runs %v, want [%d]", seen, second.ID)
	}
}

// TestRunLocksAreIndependent checks that distinct runs proceed concurrently
// while transitions on the same run serialize and leave no leaked entries.
func TestRunLocksAreIndependent(t *testing.T) {
	t.Parallel()

	var l runLocks
	unlock := l.lock(1)

	// Same run must wait.
	sameDone := make(chan struct{})
	go func() {
		l.lock(1)()
		close(sameDone)
	}()
	for {
		l.mu.Lock()
		users := l.m[1].users
		l.mu.Unlock()
		if users == 2 {
			break
		}
		select {
		case <-sameDone:
			t.Fatal("two transitions acquired run 1 concurrently")
		default:
		}
		runtime.Gosched()
	}

	// Another run must not wait for run 1.
	otherDone := make(chan struct{})
	go func() {
		l.lock(2)()
		close(otherDone)
	}()
	select {
	case <-otherDone:
	case <-time.After(time.Second):
		t.Fatal("run 2 waited for run 1")
	}

	unlock()
	select {
	case <-sameDone:
	case <-time.After(time.Second):
		t.Fatal("waiter on run 1 did not proceed")
	}
	if l.held() != 0 {
		t.Errorf("%d locks left", l.held())
	}
}
