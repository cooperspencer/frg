package forge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func setupDebugForge(t *testing.T, allowDebug bool) (*Forge, *store.User, *store.User, *store.User, *store.Repo) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.CI.AllowDebug = allowDebug
	cfg.CI.DebugMaxSessions = 2
	f, err := New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()

	owner, err := f.Store.CreateUser(ctx, "owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := f.Store.CreateUser(ctx, "writer", false, false)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := f.Store.CreateUser(ctx, "reader", false, false)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := f.CreateRepo(ctx, owner, owner.Name, "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, owner, repo, writer.Name, "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, owner, repo, reader.Name, "read"); err != nil {
		t.Fatal(err)
	}
	return f, owner, writer, reader, repo
}

func createJobForDebugTest(t *testing.T, f *Forge, repo *store.Repo, actor *store.User, protected bool, spec ci.JobSpec, running bool) (*store.Run, *store.Job) {
	t.Helper()
	ctx := context.Background()
	if spec.Key == "" {
		spec.Key = "build"
	}
	if spec.Name == "" {
		spec.Name = "build"
	}
	if spec.Environment != "" {
		if _, err := f.SetEnvironment(ctx, actor, repo, store.Environment{Name: spec.Environment}); err != nil {
			t.Fatal(err)
		}
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID:    repo.ID,
		Pipeline:  "ci",
		File:      ".frg.yml",
		Trigger:   "push",
		Ref:       "refs/heads/main",
		SHA:       "0123456789abcdef0123456789abcdef01234567",
		Protected: protected,
	}, actor.ID, []store.NewJob{{
		Blocked:     spec.Environment != "",
		Key:         spec.Key,
		Name:        spec.Name,
		Spec:        string(specJSON),
		Environment: spec.Environment,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Environment != "" {
		if err := f.CI.Advance(ctx, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := f.Store.Jobs(ctx, run.ID)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs: %v %v", jobs, err)
	}
	j := jobs[0]
	if running {
		runnerName := "r-" + randomDebugID()[:8]
		if _, err := f.Store.CreateRunner(ctx, runnerName, nil); err != nil {
			t.Fatal(err)
		}
		runners, err := f.Store.Runners(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var rid int64
		for _, rn := range runners {
			if rn.Name == runnerName {
				rid = rn.ID
				break
			}
		}
		j, err = f.Store.AssignJob(ctx, rid, j.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	return run, j
}

func TestAuthorizeJobDebugMatrix(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 1. Disabled config rejects everyone (even repo admin).
	fOff, ownerOff, _, _, repoOff := setupDebugForge(t, false)
	runOff, jobOff := createJobForDebugTest(t, fOff, repoOff, ownerOff, false, ci.JobSpec{Key: "j"}, true)
	if _, err := fOff.AuthorizeJobDebug(ctx, ownerOff, repoOff, runOff, jobOff.ID); !errors.Is(err, ErrDebugDisabled) {
		t.Fatalf("disabled config: got %v, want ErrDebugDisabled", err)
	}
	if fOff.CanDebugJob(ctx, ownerOff, repoOff, runOff, jobOff) {
		t.Fatalf("CanDebugJob should be false when disabled")
	}

	// 2. Enabled config matrix.
	f, owner, writer, reader, repo := setupDebugForge(t, true)

	plainRun, plainJob := createJobForDebugTest(t, f, repo, owner, false, ci.JobSpec{Key: "plain"}, true)
	secretRun, secretJob := createJobForDebugTest(t, f, repo, owner, false, ci.JobSpec{Key: "sec", Secrets: []string{"API_KEY"}}, true)
	protRun, protJob := createJobForDebugTest(t, f, repo, owner, true, ci.JobSpec{Key: "prot"}, true)
	envRun, envJob := createJobForDebugTest(t, f, repo, owner, false, ci.JobSpec{Key: "deploy", Environment: "production"}, true)
	queuedRun, queuedJob := createJobForDebugTest(t, f, repo, owner, false, ci.JobSpec{Key: "queued"}, false)

	cases := []struct {
		name    string
		actor   *store.User
		run     *store.Run
		job     *store.Job
		wantErr error
		wantMsg string
	}{
		{"anonymous rejected", nil, plainRun, plainJob, ErrForbidden, ""},
		{"reader rejected on plain", reader, plainRun, plainJob, ErrForbidden, ""},
		{"writer allowed on plain", writer, plainRun, plainJob, nil, ""},
		{"admin allowed on plain", owner, plainRun, plainJob, nil, ""},
		{"writer rejected on secrets job", writer, secretRun, secretJob, ErrForbidden, "admin"},
		{"admin allowed on secrets job", owner, secretRun, secretJob, nil, ""},
		{"writer rejected on protected run", writer, protRun, protJob, ErrForbidden, "admin"},
		{"admin allowed on protected run", owner, protRun, protJob, nil, ""},
		{"writer rejected on environment job", writer, envRun, envJob, ErrForbidden, "admin"},
		{"admin allowed on environment job", owner, envRun, envJob, nil, ""},
		{"non-running job rejected for admin", owner, queuedRun, queuedJob, nil, "not running"},
		{"non-running job rejected for writer", writer, queuedRun, queuedJob, nil, "not running"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.AuthorizeJobDebug(ctx, tc.actor, repo, tc.run, tc.job.ID)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got err=%v, want %v", err, tc.wantErr)
				}
				if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
					t.Fatalf("err %q missing %q", err.Error(), tc.wantMsg)
				}
			} else if tc.wantMsg != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
					t.Fatalf("got err=%v, want message containing %q", err, tc.wantMsg)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			wantCan := tc.wantErr == nil && tc.wantMsg == ""
			if got := f.CanDebugJob(ctx, tc.actor, repo, tc.run, tc.job); got != wantCan {
				t.Errorf("CanDebugJob = %v, want %v", got, wantCan)
			}
		})
	}
}

func TestDebugHubLimitsAndCleanup(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f, owner, _, _, repo := setupDebugForge(t, true)
	f.Cfg.CI.DebugMaxSessions = 1
	f.DebugRendezvousTimeout = 5 * time.Second

	run, job := createJobForDebugTest(t, f, repo, owner, false, ci.JobSpec{Key: "j"}, true)

	expiry := time.Now().Add(time.Minute).Truncate(time.Second)
	token, err := f.CreateToken(ctx, owner, TokenSpec{Name: "debug", Grant: &store.Grant{Scopes: map[string]store.Access{store.ScopeCI: store.AccessWrite}}, Expires: expiry})
	if err != nil {
		t.Fatal(err)
	}
	client, err := f.Store.UserByToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	// Start first session in background and attach a synthetic runner pipe.
	sessCh := make(chan *DebugSession, 1)
	errCh := make(chan error, 1)
	go func() {
		s, err := f.StartJobDebug(ctx, client, repo, run, job.ID, DebugOptions{})
		if err != nil {
			errCh <- err
			return
		}
		sessCh <- s
	}()

	var req ci.DebugSessionRequest
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pending := f.PendingDebugSessions(job.ID, job.Attempt); len(pending) == 1 {
			req = pending[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if req.ID == "" {
		t.Fatal("pending debug session not advertised")
	}

	// Second concurrent session must hit the server-wide DebugMaxSessions=1 cap.
	if _, err := f.StartJobDebug(ctx, owner, repo, run, job.ID, DebugOptions{}); !errors.Is(err, ErrDebugLimit) {
		t.Fatalf("expected ErrDebugLimit, got %v", err)
	}

	// Runner claims session once; a second claim with the same ID fails.
	attach, err := f.ClaimRunnerDebug(job.ID, job.Attempt, req.ID)
	if err != nil {
		t.Fatalf("ClaimRunnerDebug: %v", err)
	}
	if _, err := f.ClaimRunnerDebug(job.ID, job.Attempt, req.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second claim should fail with ErrNotFound, got %v", err)
	}

	c1, c2 := net.Pipe()
	defer c2.Close()
	if !attach.Deliver(c1) {
		t.Fatal("Deliver returned false")
	}

	select {
	case err := <-errCh:
		t.Fatalf("StartJobDebug failed: %v", err)
	case sess := <-sessCh:
		if deadline, ok := sess.ctx.Deadline(); !ok || deadline.After(expiry) {
			t.Error("debug can outlive its credential")
		}
		// Closing the job must terminate the active session promptly.
		done := make(chan struct{})
		go func() {
			_, _ = sess.Run(ctx, nil, nil, nil)
			close(done)
		}()
		f.CloseJobDebugSessions(job.ID)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not terminate after CloseJobDebugSessions")
		}
		sess.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StartJobDebug")
	}
}
