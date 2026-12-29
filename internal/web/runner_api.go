package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

// Runner protocol 2. Authenticate with a runner bearer token and include
// ?attempt=N on each job request, using the attempt from the claim response.
//
//	POST /api/v1/runner/claim              {protocol: 2, labels, version, features} -> 200 JobPayload | 204 no work
//	POST /api/v1/runner/jobs/{id}/log      raw bytes appended to the job log
//	POST /api/v1/runner/jobs/{id}/heartbeat -> {"cancel": bool, "debug_sessions"?: [...]}
//	POST /api/v1/runner/jobs/{id}/debug/{session}  HTTP Upgrade (frg-debug) bidirectional debug stream
//	POST /api/v1/runner/jobs/{id}/finish   {status, exit_code}
//	POST /api/v1/runner/jobs/{id}/artifacts?name=x[&archive=1]  raw bytes
//	GET  /api/v1/runner/jobs/{id}/artifacts/{aid}  an artifact in the payload's downloads
//	POST /api/v1/runner/jobs/{id}/report            bounded JSON test/coverage summary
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
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/debug/{session}", s.runnerAuth(s.attachRunnerDebug))
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/finish", s.runnerAuth(s.finish))
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/artifacts", s.runnerAuth(s.uploadArtifact))
	mux.HandleFunc("GET /api/v1/runner/jobs/{id}/artifacts/{aid}", s.runnerAuth(s.downloadArtifact))
	mux.HandleFunc("GET /api/v1/runner/jobs/{id}/cache", s.runnerAuth(s.downloadCache))
	mux.HandleFunc("PUT /api/v1/runner/jobs/{id}/cache", s.runnerAuth(s.uploadCache))
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/report", s.runnerAuth(s.uploadReport))
}

func (s *Server) claim(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	var req struct {
		Protocol int      `json:"protocol"`
		Labels   []string `json:"labels"`
		Version  string   `json:"version"`
		Wait     bool     `json:"wait"`
		Features []string `json:"features"` // see ci.RunnerFeatures
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Protocol != ci.RunnerProtocol {
		return errors.New("incompatible runner protocol; upgrade server and runner together")
	}
	// An idle runner polls every 25s: write last_seen at most every
	// store.RunnerSeenEvery unless its reported version or labels changed.
	if time.Since(rn.LastSeen) >= store.RunnerSeenEvery || rn.Version != req.Version || (req.Labels != nil && !slices.Equal(rn.Reported, req.Labels)) {
		s.F.Store.RunnerSeen(r.Context(), rn.ID, req.Version, req.Labels)
	}
	// A disabled runner waits like an idle one: the store gives it no jobs, and
	// answering at once would make it ask again without a pause.
	var deadline <-chan time.Time
	if req.Wait {
		t := time.NewTimer(25 * time.Second)
		defer t.Stop()
		deadline = t.C
	}
	for {
		var wake <-chan struct{}
		stop := func() {}
		if deadline != nil {
			// Register before checking the queue so a job queued in between wakes it.
			var err error
			wake, stop, err = s.F.WaitForJobWithFeatures(r.Context(), rn.ID, req.Labels, req.Features)
			if err != nil {
				return err
			}
		}
		j, err := s.F.ClaimJobWithFeatures(r.Context(), rn.ID, req.Labels, req.Features)
		if err == nil {
			stop()
			p, err := s.payload(r.Context(), j, req.Features)
			if err == nil {
				if missing := p.Spec.Missing(req.Features); len(missing) > 0 {
					err = fmt.Errorf("runner %s is too old for this job, which uses %s; upgrade the runner", rn.Name, strings.Join(missing, ", "))
				}
			}
			if errors.Is(err, forge.ErrArtifactUnavailable) {
				// the job's fault, not the server's: fail it before its steps and look for other work
				s.F.Logs.Append(j.ID, []byte("\x1b[31m[frg] "+err.Error()+"\x1b[0m\n"))
				if err := s.F.CI.JobFinishedWithReason(r.Context(), j, store.StatusFailure, -1, "artifact_unavailable"); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				s.F.Logs.Append(j.ID, []byte("[frg] failed to prepare job: "+err.Error()+"\n"))
				s.F.CI.JobFinishedWithReason(r.Context(), j, store.StatusError, -1, "prepare_failed")
				return err
			}
			s.F.Logs.Append(j.ID, []byte(fmt.Sprintf("\x1b[2m[frg] job picked up by runner %s (attempt %d) at %s\x1b[0m\n", rn.Name, j.Attempt, time.Now().Format(time.RFC3339))))
			s.F.CI.Advance(r.Context(), j.RunID)
			if s.metrics != nil {
				s.metrics.claims.job.Add(1)
			}
			writeJSON(w, 200, p)
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			stop()
			return err
		}
		if deadline == nil {
			stop()
			s.countEmptyClaim()
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		select {
		case <-deadline:
			stop()
			s.countEmptyClaim()
			w.WriteHeader(http.StatusNoContent)
			return nil
		case <-r.Context().Done():
			stop()
			return nil
		case <-wake: // a job it may take was queued, or its settings changed
			stop()
		}
	}
}

func (s *Server) payload(ctx context.Context, j *store.Job, features []string) (*ci.JobPayload, error) {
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
	if err := s.F.CI.FilterSteps(ctx, run, &spec); err != nil {
		return nil, err
	}
	if len(spec.Downloads) > 0 && !slices.Contains(features, ci.RunnerFeatureDownload) {
		return nil, fmt.Errorf("%w: this job downloads artifacts, which this runner's version can't: upgrade the runner", forge.ErrArtifactUnavailable)
	}
	downloads, err := s.F.JobDownloads(ctx, j, &spec)
	if err != nil {
		return nil, err
	}
	secrets, err := s.F.AssignmentSecrets(ctx, repo, run, j, spec)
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
	cache, err := s.F.JobCacheScope(ctx, repo, run, &spec)
	if err != nil {
		return nil, err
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
		"CI":                 "true",
		"FRG":                "true",
		"FRG_REPO":           repo.FullName(),
		"FRG_REF":            run.Ref,
		"FRG_BRANCH":         branch,
		"FRG_TAG":            tag,
		"FRG_SHA":            run.SHA,
		"FRG_TRIGGER":        run.Trigger,
		"FRG_PIPELINE":       run.Pipeline,
		"FRG_RUN_NUMBER":     strconv.FormatInt(run.Number, 10),
		"FRG_JOB":            spec.Key,
		"FRG_JOB_ID":         strconv.FormatInt(j.ID, 10),
		"FRG_ATTEMPT":        strconv.Itoa(j.Attempt),
		"FRG_ACTOR":          run.Actor,
		"FRG_SERVER_URL":     s.F.Cfg.HTTP.PublicURL,
		"FRG_REGISTRY":       s.F.Cfg.RegistryHost(),
		"FRG_PR_NUMBER":      "",
		"FRG_DEFAULT_BRANCH": repo.DefaultBranch,
		"FRG_PIPELINE_FILE":  run.File,
		"FRG_RUNNER_NAME":    j.Runner,
	}
	if spec.Stage != "" {
		env["FRG_STAGE"] = spec.Stage
	}
	if run.PRNumber > 0 {
		env["FRG_PR_NUMBER"] = strconv.FormatInt(run.PRNumber, 10)
	}
	if run.HeadSHA != "" {
		env["FRG_PR_HEAD_SHA"] = run.HeadSHA
	}
	if run.BaseSHA != "" {
		env["FRG_PR_BASE_SHA"] = run.BaseSHA
	}
	if spec.Environment != "" {
		env["FRG_ENVIRONMENT"] = spec.Environment
		if dep, err := s.F.Store.DeploymentByJob(ctx, j.ID); err == nil && dep.URL != "" {
			env["FRG_ENVIRONMENT_URL"] = dep.URL
		} else if spec.EnvironmentURL != "" {
			env["FRG_ENVIRONMENT_URL"] = spec.EnvironmentURL
		}
	}
	if run.ParentRunID > 0 {
		if parent, err := s.F.Store.RunByID(ctx, run.ParentRunID); err == nil {
			if prepo, err := s.F.Store.RepoByID(ctx, parent.RepoID); err == nil {
				env["FRG_UPSTREAM_REPO"] = prepo.FullName()
				env["FRG_UPSTREAM_RUN"] = strconv.FormatInt(parent.Number, 10)
				env["FRG_UPSTREAM_SHA"] = parent.SHA
			}
		}
	}
	if run.InputsJSON != "" {
		var inputs map[string]string
		if json.Unmarshal([]byte(run.InputsJSON), &inputs) == nil {
			for k, v := range inputs {
				ek := "INPUT_" + strings.ToUpper(k)
				if ci.ValidEnvName(ek) == nil && strings.IndexByte(v, 0) < 0 {
					env[ek] = v
				}
			}
		}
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
		Ref: run.Ref, SHA: run.SHA, Spec: spec, Secrets: secrets.Values, Env: env, Downloads: downloads, Cache: cache,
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
	if j.Archived || j.Status != store.StatusRunning || r.URL.Query().Get("attempt") != strconv.Itoa(j.Attempt) {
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
	resp := struct {
		Cancel        bool                     `json:"cancel"`
		DebugSessions []ci.DebugSessionRequest `json:"debug_sessions,omitempty"`
	}{Cancel: cancel}
	if !cancel {
		resp.DebugSessions = s.F.PendingDebugSessions(j.ID, j.Attempt)
	}
	writeJSON(w, 200, resp)
	return nil
}

func (s *Server) attachRunnerDebug(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	if !isDebugUpgrade(r) {
		return fmt.Errorf("expected Upgrade: %s", ci.DebugUpgradeProtocol)
	}
	sessionID := r.PathValue("session")
	attach, err := s.F.ClaimRunnerDebug(j.ID, j.Attempt, sessionID)
	if err != nil {
		return err
	}
	conn, err := upgradeDebugConn(w)
	if err != nil {
		attach.Abort()
		return err
	}
	attach.Deliver(conn)
	return nil
}

func (s *Server) finish(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	var req struct {
		Status        string `json:"status"`
		ExitCode      int    `json:"exit_code"`
		FailureReason string `json:"failure_reason"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	switch req.Status {
	case store.StatusSuccess, store.StatusFailure, store.StatusCancelled, store.StatusError:
	default:
		return fmt.Errorf("invalid status %q", req.Status)
	}
	if err := s.F.CI.JobFinishedWithReason(r.Context(), j, req.Status, req.ExitCode, req.FailureReason); err != nil {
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
	q := r.URL.Query()
	a, err := s.F.SaveArtifactWithOptions(r.Context(), j, forge.SaveArtifactOptions{
		Name:           q.Get("name"),
		Archive:        q.Get("archive") == "1",
		Compression:    q.Get("compression"),
		ExpireIn:       q.Get("expire_in"),
		ExpectedSHA256: r.Header.Get("X-FRG-SHA256"),
		MetaJSON:       r.Header.Get("X-FRG-Artifact-Meta"),
		Size:           r.ContentLength,
	}, r.Body)
	if err != nil {
		return err
	}
	writeJSON(w, 201, map[string]any{"id": a.ID, "sha256": a.SHA256, "size": a.Size})
	return nil
}

func (s *Server) countEmptyClaim() {
	if s.metrics != nil {
		s.metrics.claims.empty.Add(1)
	}
}

// downloadArtifact streams an artifact to a running job authorized to fetch it.
func (s *Server) downloadArtifact(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "aid")
	if err != nil {
		return err
	}
	a, rc, err := s.F.DownloadArtifact(r.Context(), j, id)
	if err != nil {
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	if a.SHA256 != "" {
		w.Header().Set("X-FRG-SHA256", a.SHA256)
		w.Header().Set("ETag", `"`+a.SHA256+`"`)
	}
	if a.Compression != "" {
		w.Header().Set("X-FRG-Compression", a.Compression)
	}
	storage.Serve(w, r, rc, a.Name, a.CreatedAt, a.Size)
	return nil
}

// downloadCache streams the best matching shared dependency cache entry for a
// running job, or returns 204 No Content on cache miss.
func (s *Server) downloadCache(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	entry, rc, err := s.F.GetSharedCache(r.Context(), j, q.Get("os_arch"), q.Get("paths_hash"), q.Get("key"), q["restore_key"])
	if errors.Is(err, store.ErrNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if err != nil {
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-FRG-Cache-Key", entry.CacheKey)
	if entry.SHA256 != "" {
		w.Header().Set("X-FRG-SHA256", entry.SHA256)
	}
	if entry.Compression != "" {
		w.Header().Set("X-FRG-Compression", entry.Compression)
	}
	storage.Serve(w, r, rc, "cache", entry.CreatedAt, entry.Size)
	return nil
}

// uploadCache publishes a shared dependency cache archive for a running job.
func (s *Server) uploadCache(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	entry, err := s.F.PutSharedCache(r.Context(), j, forge.PutSharedCacheOptions{
		OSArch:         q.Get("os_arch"),
		PathsHash:      q.Get("paths_hash"),
		Key:            q.Get("key"),
		Compression:    q.Get("compression"),
		ExpireIn:       q.Get("expire_in"),
		ExpectedSHA256: r.Header.Get("X-FRG-SHA256"),
		Size:           r.ContentLength,
	}, r.Body)
	if err != nil {
		return err
	}
	writeJSON(w, 201, map[string]any{"id": entry.ID, "key": entry.CacheKey, "size": entry.Size, "sha256": entry.SHA256})
	return nil
}

func (s *Server) uploadReport(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, ci.MaxReportBody+1))
	if err != nil {
		return err
	}
	if len(body) > ci.MaxReportBody {
		return errors.New("report summary exceeds size limit")
	}
	var rep ci.TestReport
	if err := json.Unmarshal(body, &rep); err != nil {
		return fmt.Errorf("invalid report JSON: %w", err)
	}
	if err := s.F.SaveTestReport(r.Context(), j, &rep); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
