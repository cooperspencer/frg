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
	"sync"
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
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			tok = ""
		}
		rn, err := s.F.Store.RunnerByToken(r.Context(), tok)
		if err != nil {
			ip := s.F.RequestIP(r)
			if !s.F.AllowAuthRequest("token-fail", ip) {
				s.F.AuditEvent(r.Context(), nil, "auth.runner", "", "denied", ip, "rate limited")
				writeErr(w, forge.ErrRateLimited)
				return
			}
			writeErr(w, fmt.Errorf("%w: invalid runner token", errUnauthorized))
			return
		}
		if err := fn(w, r, rn); err != nil {
			writeErr(w, err)
		}
	}
}

// runnerProtocolState tracks idempotent log sequence numbers and defense-in-depth
// server-side secret masks (with cross-chunk overlap buffering) for active job attempts.
type runnerProtocolState struct {
	mu       sync.Mutex
	logSeq   map[string]trackedSeq
	jobMasks map[string]trackedMasks
}

type trackedSeq struct {
	seq  int64
	seen time.Time
}

type trackedMasks struct {
	masks []string
	tail  string // trailing overlap from previous /log chunk to catch split secrets
	seen  time.Time
}

const maxTrackedRunnerJobs = 4096

func runnerJobKey(jobID int64, attempt int) string {
	return strconv.FormatInt(jobID, 10) + ":" + strconv.Itoa(attempt)
}

func (rs *runnerProtocolState) evictOldestMasksLocked() {
	if len(rs.jobMasks) < maxTrackedRunnerJobs {
		return
	}
	// Evict stale entries (>2h) first, then oldest quarter by timestamp — never
	// wipe masks for all currently running jobs.
	cutoff := time.Now().Add(-2 * time.Hour)
	for k, v := range rs.jobMasks {
		if v.seen.Before(cutoff) {
			delete(rs.jobMasks, k)
		}
	}
	if len(rs.jobMasks) < maxTrackedRunnerJobs {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	all := make([]kv, 0, len(rs.jobMasks))
	for k, v := range rs.jobMasks {
		all = append(all, kv{k, v.seen})
	}
	slices.SortFunc(all, func(a, b kv) int { return a.t.Compare(b.t) })
	for i := 0; i < len(all)/4 && i < len(all); i++ {
		delete(rs.jobMasks, all[i].k)
	}
}

func (rs *runnerProtocolState) evictOldestSeqLocked() {
	if len(rs.logSeq) < maxTrackedRunnerJobs {
		return
	}
	cutoff := time.Now().Add(-2 * time.Hour)
	for k, v := range rs.logSeq {
		if v.seen.Before(cutoff) {
			delete(rs.logSeq, k)
		}
	}
	if len(rs.logSeq) < maxTrackedRunnerJobs {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	all := make([]kv, 0, len(rs.logSeq))
	for k, v := range rs.logSeq {
		all = append(all, kv{k, v.seen})
	}
	slices.SortFunc(all, func(a, b kv) int { return a.t.Compare(b.t) })
	for i := 0; i < len(all)/4 && i < len(all); i++ {
		delete(rs.logSeq, all[i].k)
	}
}

func (rs *runnerProtocolState) setMasks(jobID int64, attempt int, secrets map[string]string) {
	masks := ci.BuildSecretMasks(secrets)
	if len(masks) == 0 {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.jobMasks == nil {
		rs.jobMasks = map[string]trackedMasks{}
	}
	rs.evictOldestMasksLocked()
	rs.jobMasks[runnerJobKey(jobID, attempt)] = trackedMasks{
		masks: masks,
		seen:  time.Now(),
	}
}

func (rs *runnerProtocolState) redact(jobID int64, attempt int, b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	key := runnerJobKey(jobID, attempt)
	rs.mu.Lock()
	tm, ok := rs.jobMasks[key]
	if !ok || len(tm.masks) == 0 {
		rs.mu.Unlock()
		return b
	}
	tm.seen = time.Now()
	emit, tail := ci.RedactChunk(tm.tail+string(b), tm.masks, false)
	tm.tail = tail
	rs.jobMasks[key] = tm
	rs.mu.Unlock()
	return []byte(emit)
}

// flushTail drains any buffered trailing bytes for (jobID, attempt) after
// running final redaction (called on job finish).
func (rs *runnerProtocolState) flushTail(jobID int64, attempt int) []byte {
	key := runnerJobKey(jobID, attempt)
	rs.mu.Lock()
	tm, ok := rs.jobMasks[key]
	if !ok || tm.tail == "" {
		rs.mu.Unlock()
		return nil
	}
	tail := ci.RedactString(tm.tail, tm.masks)
	tm.tail = ""
	rs.jobMasks[key] = tm
	rs.mu.Unlock()
	return []byte(tail)
}

func (rs *runnerProtocolState) redactString(jobID int64, attempt int, s string) string {
	if s == "" {
		return s
	}
	rs.mu.Lock()
	tm := rs.jobMasks[runnerJobKey(jobID, attempt)]
	rs.mu.Unlock()
	return ci.RedactString(s, tm.masks)
}

func (rs *runnerProtocolState) redactReport(jobID int64, attempt int, rep *ci.TestReport) {
	if rep == nil {
		return
	}
	rs.mu.Lock()
	masks := rs.jobMasks[runnerJobKey(jobID, attempt)].masks
	rs.mu.Unlock()
	if len(masks) == 0 {
		return
	}
	for i := range rep.Failures {
		rep.Failures[i].Message = ci.RedactString(rep.Failures[i].Message, masks)
		rep.Failures[i].Name = ci.RedactString(rep.Failures[i].Name, masks)
		rep.Failures[i].Suite = ci.RedactString(rep.Failures[i].Suite, masks)
		rep.Failures[i].File = ci.RedactString(rep.Failures[i].File, masks)
	}
	if rep.Security != nil {
		for i := range rep.Security.Findings {
			f := &rep.Security.Findings[i]
			f.Message = ci.RedactString(f.Message, masks)
			f.File = ci.RedactString(f.File, masks)
			f.RuleID = ci.RedactString(f.RuleID, masks)
			f.Tool = ci.RedactString(f.Tool, masks)
			f.Package = ci.RedactString(f.Package, masks)
			f.InstalledVersion = ci.RedactString(f.InstalledVersion, masks)
			f.FixedVersion = ci.RedactString(f.FixedVersion, masks)
			f.Fingerprint = ci.RedactString(f.Fingerprint, masks)
		}
	}
	if rep.Secrets != nil {
		for i := range rep.Secrets.Findings {
			f := &rep.Secrets.Findings[i]
			f.Message = ci.RedactString(f.Message, masks)
			f.File = ci.RedactString(f.File, masks)
			f.RuleID = ci.RedactString(f.RuleID, masks)
			f.Tool = ci.RedactString(f.Tool, masks)
			f.Fingerprint = ci.RedactString(f.Fingerprint, masks)
		}
	}
	if rep.SBOM != nil {
		for i := range rep.SBOM.Formats {
			rep.SBOM.Formats[i] = ci.RedactString(rep.SBOM.Formats[i], masks)
		}
		for i := range rep.SBOM.SpecVersions {
			rep.SBOM.SpecVersions[i] = ci.RedactString(rep.SBOM.SpecVersions[i], masks)
		}
		for i := range rep.SBOM.Licenses {
			rep.SBOM.Licenses[i].Name = ci.RedactString(rep.SBOM.Licenses[i].Name, masks)
		}
		for i := range rep.SBOM.Packages {
			p := &rep.SBOM.Packages[i]
			p.Name = ci.RedactString(p.Name, masks)
			p.Version = ci.RedactString(p.Version, masks)
			p.PURL = ci.RedactString(p.PURL, masks)
			p.License = ci.RedactString(p.License, masks)
		}
	}
	for i := range rep.Problems {
		rep.Problems[i] = ci.RedactString(rep.Problems[i], masks)
	}
}

// acceptLogSeq returns true if seq should be applied, or false if seq was
// already applied for this (jobID, attempt) (duplicate retry).
func (rs *runnerProtocolState) acceptLogSeq(jobID int64, attempt int, seq int64) bool {
	if seq <= 0 {
		return true
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.logSeq == nil {
		rs.logSeq = map[string]trackedSeq{}
	}
	key := runnerJobKey(jobID, attempt)
	if prev, ok := rs.logSeq[key]; ok && seq <= prev.seq {
		return false
	}
	rs.evictOldestSeqLocked()
	rs.logSeq[key] = trackedSeq{seq: seq, seen: time.Now()}
	return true
}

func (rs *runnerProtocolState) forget(jobID int64, attempt int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	key := runnerJobKey(jobID, attempt)
	delete(rs.logSeq, key)
	delete(rs.jobMasks, key)
}

func (s *Server) runnerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/runner/register", s.registerRunner)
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
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/release", s.runnerAuth(s.publishRelease))
}

func (s *Server) registerRunner(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ip := s.F.RequestIP(r)
	if !s.F.AllowAuthRequest("runner-register", ip) {
		s.F.AuditEvent(r.Context(), nil, "runner.register", "", "denied", ip, "rate limited")
		writeErr(w, forge.ErrRateLimited)
		return
	}
	var req struct {
		RegistrationToken string   `json:"registration_token"`
		Name              string   `json:"name"`
		Labels            []string `json:"labels"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	regTok := strings.TrimSpace(req.RegistrationToken)
	if regTok == "" {
		if value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			regTok = strings.TrimSpace(value)
		}
	}
	if regTok == "" {
		writeErr(w, fmt.Errorf("%w: registration token required", errUnauthorized))
		return
	}
	rn, tok, err := s.F.RegisterRunner(r.Context(), regTok, req.Name, req.Labels)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, fmt.Errorf("%w: invalid registration token", errUnauthorized))
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"name":      rn.Name,
		"token":     tok,
		"scope":     rn.Scope,
		"protected": rn.Protected,
		"labels":    rn.Labels,
	})
}

func (s *Server) claim(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	var req struct {
		Protocol    int      `json:"protocol"`
		Labels      []string `json:"labels"`
		Version     string   `json:"version"`
		Wait        bool     `json:"wait"`
		Features    []string `json:"features"` // see ci.RunnerFeatures
		OS          string   `json:"os"`
		Arch        string   `json:"arch"`
		Executor    string   `json:"executor"`
		Concurrency int      `json:"concurrency"`
		MaxMemory   string   `json:"max_memory"`
		MaxCPUs     string   `json:"max_cpus"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	w.Header().Set("X-FRG-Protocol-Version", strconv.Itoa(ci.RunnerProtocol))
	if req.Protocol < ci.MinRunnerProtocol || req.Protocol > ci.RunnerProtocol {
		return fmt.Errorf("incompatible runner protocol %d (server supports %d..%d); upgrade server and runner together", req.Protocol, ci.MinRunnerProtocol, ci.RunnerProtocol)
	}
	// An idle runner polls every 25s: write last_seen at most every
	// store.RunnerSeenEvery unless its reported metadata/labels changed.
	if req.OS != "" || req.Arch != "" || req.Executor != "" || len(req.Features) > 0 || req.Concurrency > 0 {
		if err := s.F.Store.RunnerSeenMeta(r.Context(), rn.ID, store.RunnerMeta{
			Version:     req.Version,
			Labels:      req.Labels,
			Features:    req.Features,
			OS:          req.OS,
			Arch:        req.Arch,
			Executor:    req.Executor,
			Concurrency: req.Concurrency,
			MaxMemory:   req.MaxMemory,
			MaxCPUs:     req.MaxCPUs,
		}); err != nil {
			return err
		}
	} else if time.Since(rn.LastSeen) >= store.RunnerSeenEvery || rn.Version != req.Version || (req.Labels != nil && !slices.Equal(rn.Reported, req.Labels)) {
		s.F.Store.RunnerSeen(r.Context(), rn.ID, req.Version, req.Labels)
	}
	// A disabled runner waits like an idle one: the store gives it no jobs, and
	// answering at once would make it ask again without a pause.
	// Authentication predates the long poll. Rotation wakes the old poller
	// too, so validate again on wake and before releasing any credentials.
	current := func() (*store.Runner, error) {
		fresh, err := s.F.Store.RunnerByToken(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if err != nil || fresh.ID != rn.ID {
			return nil, errUnauthorized
		}
		return fresh, nil
	}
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
			fresh, authErr := current()
			if authErr != nil || !s.F.CanDeliverJob(r.Context(), fresh, j, p.Spec.Fork) {
				_ = s.F.CI.JobFinishedWithReason(r.Context(), j, store.StatusError, -1, "runner_revoked")
				return errUnauthorized
			}
			// Register server-side secret redaction masks (defense-in-depth).
			masks := map[string]string{"FRG_TOKEN": p.CloneToken}
			for k, v := range p.Secrets {
				masks[k] = v
			}
			s.runnerState.setMasks(j.ID, j.Attempt, masks)
			w.Header().Set("Cache-Control", "no-store")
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
			if _, err := current(); err != nil {
				return err
			}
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
	if run.IsFork || spec.Fork {
		spec.Secrets, spec.Fork = nil, true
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
	if err := s.F.AddVariables(ctx, run, &spec); err != nil {
		return nil, err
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
	if j.Environment != "" || spec.Environment != "" {
		envName := j.Environment
		if envName == "" {
			envName = spec.Environment
		}
		env["FRG_ENVIRONMENT"] = envName
		if dep, err := s.F.Store.DeploymentByJob(ctx, j.ID); err == nil && dep.URL != "" {
			env["FRG_ENVIRONMENT_URL"] = dep.URL
		} else if j.EnvironmentURL != "" {
			env["FRG_ENVIRONMENT_URL"] = j.EnvironmentURL
		} else if spec.EnvironmentURL != "" {
			env["FRG_ENVIRONMENT_URL"] = spec.EnvironmentURL
		}
		if envVars, err := s.F.AssignmentEnvironmentVars(ctx, repo, run, j, spec); err == nil && len(envVars) > 0 {
			if spec.Env == nil {
				spec.Env = map[string]string{}
			}
			for k, v := range envVars {
				if _, reserved := env[k]; !reserved {
					env[k] = v
					spec.Env[k] = v
				}
			}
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
	var seq int64
	if raw := r.URL.Query().Get("seq"); raw != "" {
		if parsed, perr := strconv.ParseInt(raw, 10, 64); perr == nil && parsed > 0 {
			seq = parsed
		}
	}
	if seq > 0 && !s.runnerState.acceptLogSeq(j.ID, j.Attempt, seq) {
		// Duplicate chunk from a network retry after the first write succeeded.
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	b = s.runnerState.redact(j.ID, j.Attempt, b)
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
		writeJSON(w, 200, map[string]any{"cancel": true, "draining": rn.Draining})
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
		Draining      bool                     `json:"draining,omitempty"`
		DebugSessions []ci.DebugSessionRequest `json:"debug_sessions,omitempty"`
	}{Cancel: cancel, Draining: rn.Draining}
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
	j, ownErr := s.ownJob(r, rn)
	if ownErr != nil && !(errors.Is(ownErr, errJobNotRunning) && j != nil) {
		return ownErr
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
	if errors.Is(ownErr, errJobNotRunning) {
		// Idempotent finish: if the same attempt already reached the exact same
		// terminal status (e.g. first 204 response was lost in transit), return 204.
		if r.URL.Query().Get("attempt") == strconv.Itoa(j.Attempt) && store.IsTerminal(j.Status) && req.Status == j.Status && req.ExitCode == j.ExitCode {
			s.runnerState.forget(j.ID, j.Attempt)
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		return ownErr
	}
	if tail := s.runnerState.flushTail(j.ID, j.Attempt); len(tail) > 0 {
		_ = s.F.Logs.Append(j.ID, tail)
	}
	req.FailureReason = s.runnerState.redactString(j.ID, j.Attempt, req.FailureReason)
	if err := s.F.CI.JobFinishedWithReason(r.Context(), j, req.Status, req.ExitCode, req.FailureReason); err != nil {
		return err
	}
	s.runnerState.forget(j.ID, j.Attempt)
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

// publishRelease publishes the release of the tag that a job runs for.
func (s *Server) publishRelease(w http.ResponseWriter, r *http.Request, rn *store.Runner) error {
	j, err := s.ownJob(r, rn)
	if err != nil {
		return err
	}
	var req struct {
		Packages []ci.ReleasePackage `json:"packages"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	return noContent(w, s.F.PublishJobRelease(r.Context(), j, req.Packages))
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
	s.runnerState.redactReport(j.ID, j.Attempt, &rep)
	if s.reportSem != nil {
		select {
		case s.reportSem <- struct{}{}:
			defer func() { <-s.reportSem }()
		case <-r.Context().Done():
			return r.Context().Err()
		}
	}
	if err := s.F.SaveTestReport(r.Context(), j, &rep); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
