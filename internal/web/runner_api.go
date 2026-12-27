package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// Runner protocol 2. Authenticate with a runner bearer token and include
// ?attempt=N on each job request, using the attempt from the claim response.
//
//	POST /api/v1/runner/claim              {protocol: 2, labels, version} -> 200 JobPayload | 204 no work
//	POST /api/v1/runner/jobs/{id}/log      raw bytes appended to the job log
//	POST /api/v1/runner/jobs/{id}/heartbeat -> {"cancel": bool}
//	POST /api/v1/runner/jobs/{id}/finish   {status, exit_code}
//	POST /api/v1/runner/jobs/{id}/artifacts?name=x  raw bytes
//
// Claim long-polls for up to ~25s so idle runners don't hammer the server.

type runnerFunc func(w http.ResponseWriter, r *http.Request, rn *store.Runner) error

func (s *Server) runnerAuth(fn runnerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		rn, err := s.F.Store.RunnerByToken(r.Context(), tok)
		if err != nil {
			writeErr(w, fmt.Errorf("%w: invalid runner token", errUnauthorized))
			return
		}
		if err := fn(w, r, rn); err != nil {
			writeErr(w, err)
		}
	}
}

func (s *Server) runnerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/runner/claim", s.runnerAuth(s.claim))
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/log", s.runnerAuth(s.appendLog))
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/heartbeat", s.runnerAuth(s.heartbeat))
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/finish", s.runnerAuth(s.finish))
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/artifacts", s.runnerAuth(s.uploadArtifact))
}

func (s *Server) claim(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	var req struct {
		Protocol int      `json:"protocol"`
		Labels   []string `json:"labels"`
		Version  string   `json:"version"`
		Wait     bool     `json:"wait"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Protocol != ci.RunnerProtocol {
		return errors.New("incompatible runner protocol; upgrade server and runner together")
	}
	labels := req.Labels
	if labels == nil {
		labels = rn.Reported
	}
	labels = store.MergeLabels(labels, rn.Extra) // plus the ones an admin gave it
	s.F.Store.RunnerSeen(r.Context(), rn.ID, req.Version, req.Labels)
	// A disabled runner waits like an idle one: the store gives it no jobs, and
	// answering at once would make it ask again without a pause.
	var deadline <-chan time.Time
	if req.Wait {
		t := time.NewTimer(25 * time.Second)
		defer t.Stop()
		deadline = t.C
	}
	sub, unsub := s.F.Broker.Subscribe()
	defer unsub()
	poll := time.NewTicker(3 * time.Second)
	defer poll.Stop()
	for {
		j, err := s.F.CI.Claim(r.Context(), rn.ID, labels, s.F.Cfg.CI.RunnerRepos[rn.Name])
		if err == nil {
			p, err := s.payload(r.Context(), j)
			if err != nil {
				s.F.Logs.Append(j.ID, []byte("[frg] failed to prepare job: "+err.Error()+"\n"))
				s.F.CI.JobFinished(r.Context(), j, store.StatusError, -1)
				return err
			}
			s.F.Logs.Append(j.ID, []byte(fmt.Sprintf("\x1b[2m[frg] job picked up by runner %s at %s\x1b[0m\n", rn.Name, time.Now().Format(time.RFC3339))))
			s.F.CI.Advance(r.Context(), j.RunID)
			writeJSON(w, 200, p)
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if deadline == nil {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		select {
		case <-deadline:
			w.WriteHeader(http.StatusNoContent)
			return nil
		case <-r.Context().Done():
			return nil
		case <-sub: // something changed (new run, job finished) — try again
		case <-poll.C:
			s.F.Store.RunnerSeen(r.Context(), rn.ID, req.Version, nil)
		}
	}
}

func (s *Server) payload(ctx context.Context, j *store.Job) (*ci.JobPayload, error) {
	run, err := s.F.Store.RunByID(ctx, j.RunID)
	if err != nil {
		return nil, err
	}
	repo, err := s.F.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return nil, err
	}
	var spec ci.JobSpec
	if err := json.Unmarshal([]byte(j.Spec), &spec); err != nil {
		return nil, err
	}
	secrets, err := s.F.JobSecrets(ctx, repo, run, spec.Secrets)
	if err != nil {
		return nil, err
	}
	if len(secrets.Missing) > 0 {
		s.F.Logs.Append(j.ID, []byte(fmt.Sprintf("\x1b[33m[frg] warning: secrets not defined for %s or %s: %s\x1b[0m\n",
			repo.FullName(), repo.Owner, strings.Join(secrets.Missing, ", "))))
	}
	if len(secrets.Withheld) > 0 {
		s.F.Logs.Append(j.ID, []byte(fmt.Sprintf("\x1b[33m[frg] warning: this job runs without the protected secrets it lists: %s\x1b[0m\n\x1b[33m[frg] why: %s\x1b[0m\n",
			strings.Join(secrets.Withheld, ", "), secrets.Reason)))
	}
	branch := ""
	if strings.HasPrefix(run.Ref, "refs/heads/") {
		branch = strings.TrimPrefix(run.Ref, "refs/heads/")
	}
	tag := ""
	if strings.HasPrefix(run.Ref, "refs/tags/") {
		tag = strings.TrimPrefix(run.Ref, "refs/tags/")
	}
	env := map[string]string{
		"CI":             "true",
		"FRG":            "true",
		"FRG_REPO":       repo.FullName(),
		"FRG_REF":        run.Ref,
		"FRG_BRANCH":     branch,
		"FRG_TAG":        tag,
		"FRG_SHA":        run.SHA,
		"FRG_TRIGGER":    run.Trigger,
		"FRG_PIPELINE":   run.Pipeline,
		"FRG_RUN_NUMBER": strconv.FormatInt(run.Number, 10),
		"FRG_JOB":        spec.Key,
		"FRG_JOB_ID":     strconv.FormatInt(j.ID, 10),
		"FRG_ACTOR":      run.Actor,
		"FRG_SERVER_URL": s.F.Cfg.HTTP.PublicURL,
		"FRG_REGISTRY":   s.F.Cfg.RegistryHost(),
		"FRG_PR_NUMBER":  "",
	}
	if run.PRNumber > 0 {
		env["FRG_PR_NUMBER"] = strconv.FormatInt(run.PRNumber, 10)
	}
	// the variable names from before the rename to frg
	for k, v := range env {
		if rest, ok := strings.CutPrefix(k, "FRG_"); ok {
			env["FORGE_"+rest] = v
		}
	}
	env["FORGE"] = "true"
	return &ci.JobPayload{
		Attempt: j.Attempt, JobID: j.ID, RunID: run.ID, RunNumber: run.Number, Repo: repo.FullName(),
		CloneURL: s.F.Cfg.HTTPCloneURL(repo.FullName()), CloneUser: "frg-job", CloneToken: s.F.JobToken(j.ID, j.Attempt), LFS: repo.LFS,
		Ref: run.Ref, SHA: run.SHA, Spec: spec, Secrets: secrets.Values, Env: env,
	}, nil
}

// ownJob verifies that the job is running on this runner.
func (s *Server) ownJob(r *http.Request, rn *store.Runner) (*store.Job, error) {
	id, err := pathInt(r, "id")
	if err != nil {
		return nil, err
	}
	j, err := s.F.Store.JobByID(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if j.RunnerID != rn.ID {
		return nil, fmt.Errorf("job %d is not assigned to this runner", id)
	}
	if j.Status != store.StatusRunning || r.URL.Query().Get("attempt") != strconv.Itoa(j.Attempt) {
		return j, errJobNotRunning
	}
	return j, nil
}

var errJobNotRunning = errors.New("job is no longer running")

func (s *Server) appendLog(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return err
	}
	if err := s.F.CI.PublishJobFile(r.Context(), j, func() error { return s.F.Logs.Append(j.ID, b) }); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if errors.Is(err, errJobNotRunning) {
		// e.g. reaped as stale: tell the runner to stop
		writeJSON(w, 200, map[string]bool{"cancel": true})
		return nil
	}
	if err != nil {
		return err
	}
	s.F.Store.RunnerSeen(r.Context(), rn.ID, rn.Version, nil)
	cancel, err := s.F.Store.Heartbeat(r.Context(), j)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]bool{"cancel": cancel})
	return nil
}

func (s *Server) finish(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	var req struct {
		Status   string `json:"status"`
		ExitCode int    `json:"exit_code"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	switch req.Status {
	case store.StatusSuccess, store.StatusFailure, store.StatusCancelled, store.StatusError:
	default:
		return fmt.Errorf("invalid status %q", req.Status)
	}
	if err := s.F.CI.JobFinished(r.Context(), j, req.Status, req.ExitCode); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) uploadArtifact(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	name := filepath.Base(r.URL.Query().Get("name"))
	if name == "" || name == "." || name == ".." || name == "/" || strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("artifact name required")
	}
	// Stream outside the job directory. A retry can happen during a long
	// upload and must never see a previous attempt's partial file.
	f, err := os.CreateTemp(s.F.Cfg.Path("artifacts"), ".upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	max := int64(s.F.Cfg.CI.MaxArtifactMB) << 20
	n, err := io.Copy(f, io.LimitReader(r.Body, max+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > max {
		return fmt.Errorf("artifact exceeds %d MB", s.F.Cfg.CI.MaxArtifactMB)
	}
	dir := s.F.ArtifactDir(j.ID)
	path := filepath.Join(dir, name)
	a := &store.Artifact{JobID: j.ID, Name: name, Size: n, Path: path}
	err = s.F.CI.PublishJobFile(r.Context(), j, func() error {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("artifact %q already exists", name)
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(f.Name(), path); err != nil {
			return err
		}
		if err := s.F.Store.AddArtifact(r.Context(), a); err != nil {
			os.Remove(path)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	writeJSON(w, 201, map[string]int64{"id": a.ID})
	return nil
}
