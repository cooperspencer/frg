package forge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
)

var (
	// ErrDebugDisabled is returned when ci.allow_debug is false.
	ErrDebugDisabled = errors.New("interactive job debugging is disabled on this server")
	// ErrDebugLimit is returned when the server or job concurrency cap is reached.
	ErrDebugLimit = errors.New("maximum concurrent debug sessions reached")
	// ErrDebugTimeout is returned when the runner does not attach before the rendezvous deadline.
	ErrDebugTimeout = errors.New("timed out waiting for runner to attach debug session")
)

const (
	defaultDebugRendezvousTimeout = 20 * time.Second
	maxDebugSessionsPerJob        = 2
	maxDebugSessionsPerUser       = 2
	debugReauthInterval           = 30 * time.Second
)

// WindowSize is a terminal dimension update forwarded to a debug PTY.
type WindowSize struct {
	Cols int
	Rows int
}

// DebugOptions describes the terminal capabilities of a debug client.
type DebugOptions struct {
	PTY  bool
	Term string
	Cols int
	Rows int
}

// debugEntry tracks a pending or active debug session in debugHub.
type debugEntry struct {
	req       ci.DebugSessionRequest
	jobID     int64
	attempt   int
	userID    int64
	attaching bool
	attached  chan io.ReadWriteCloser
	conn      io.ReadWriteCloser
	cancel    context.CancelFunc
}

// debugHub is a bounded, in-memory rendezvous table matching user debug
// requests with outbound runner connections. It uses zero goroutines when idle.
type debugHub struct {
	mu       sync.Mutex
	closed   bool
	sessions map[string]*debugEntry
}

func (h *debugHub) register(jobID int64, attempt int, userID int64, req ci.DebugSessionRequest, maxTotal, maxPerJob, maxPerUser int, cancel context.CancelFunc) (*debugEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errors.New("server is shutting down")
	}
	if len(h.sessions) >= maxTotal {
		return nil, ErrDebugLimit
	}
	perJob := 0
	perUser := 0
	for _, e := range h.sessions {
		if e.jobID == jobID {
			perJob++
		}
		if userID > 0 && e.userID == userID {
			perUser++
		}
	}
	if perJob >= maxPerJob {
		return nil, fmt.Errorf("%w for job #%d", ErrDebugLimit, jobID)
	}
	if maxPerUser > 0 && perUser >= maxPerUser {
		return nil, fmt.Errorf("%w for this user", ErrDebugLimit)
	}
	if h.sessions == nil {
		h.sessions = map[string]*debugEntry{}
	}
	e := &debugEntry{
		req:      req,
		jobID:    jobID,
		attempt:  attempt,
		userID:   userID,
		attached: make(chan io.ReadWriteCloser, 1),
		cancel:   cancel,
	}
	h.sessions[req.ID] = e
	return e, nil
}

func (h *debugHub) pending(jobID int64, attempt int) []ci.DebugSessionRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sessions) == 0 {
		return nil
	}
	var out []ci.DebugSessionRequest
	for _, e := range h.sessions {
		if e.jobID == jobID && e.attempt == attempt && !e.attaching {
			out = append(out, e.req)
		}
	}
	return out
}

func (h *debugHub) claim(jobID int64, attempt int, sessionID string) (*debugEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrNotFound
	}
	e := h.sessions[sessionID]
	if e == nil || e.jobID != jobID || e.attempt != attempt || e.attaching {
		return nil, ErrNotFound
	}
	e.attaching = true
	return e, nil
}

func (h *debugHub) deliver(e *debugEntry, conn io.ReadWriteCloser) bool {
	h.mu.Lock()
	if h.closed || h.sessions[e.req.ID] != e {
		h.mu.Unlock()
		conn.Close()
		return false
	}
	e.conn = conn
	h.mu.Unlock()
	select {
	case e.attached <- conn:
		return true
	default:
		conn.Close()
		return false
	}
}

func (h *debugHub) abortClaim(e *debugEntry) {
	h.mu.Lock()
	if h.sessions[e.req.ID] == e && e.conn == nil {
		e.attaching = false
	}
	h.mu.Unlock()
}

func (h *debugHub) remove(sessionID string) {
	h.mu.Lock()
	delete(h.sessions, sessionID)
	h.mu.Unlock()
}

func (h *debugHub) closeJob(jobID int64) {
	h.mu.Lock()
	var toClose []io.ReadWriteCloser
	var toCancel []context.CancelFunc
	for _, e := range h.sessions {
		if e.jobID == jobID {
			if e.cancel != nil {
				toCancel = append(toCancel, e.cancel)
			}
			if e.conn != nil {
				toClose = append(toClose, e.conn)
			}
		}
	}
	h.mu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
	for _, c := range toClose {
		c.Close()
	}
}

func (h *debugHub) closeUser(userID int64) {
	if userID <= 0 {
		return
	}
	h.mu.Lock()
	var toClose []io.ReadWriteCloser
	var toCancel []context.CancelFunc
	for _, e := range h.sessions {
		if e.userID == userID {
			if e.cancel != nil {
				toCancel = append(toCancel, e.cancel)
			}
			if e.conn != nil {
				toClose = append(toClose, e.conn)
			}
		}
	}
	h.mu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
	for _, c := range toClose {
		c.Close()
	}
}

// CloseUserDebugSessions forcibly terminates every active interactive CI debug
// session owned by userID (called on account suspension, deletion, token
// revocation, or collaborator removal).
func (f *Forge) CloseUserDebugSessions(userID int64) {
	f.debug.closeUser(userID)
}

func (h *debugHub) Close() {
	h.mu.Lock()
	h.closed = true
	var toClose []io.ReadWriteCloser
	var toCancel []context.CancelFunc
	for _, e := range h.sessions {
		if e.cancel != nil {
			toCancel = append(toCancel, e.cancel)
		}
		if e.conn != nil {
			toClose = append(toClose, e.conn)
		}
	}
	h.sessions = nil
	h.mu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
	for _, c := range toClose {
		c.Close()
	}
}

// DebugSession is an active interactive debug connection bridged to a runner.
type DebugSession struct {
	ID          string
	MaxDuration time.Duration

	f         *Forge
	repo      *store.Repo
	run       *store.Run
	job       *store.Job
	actor     *store.User
	conn      io.ReadWriteCloser
	ctx       context.Context
	cancel    context.CancelFunc
	startedAt time.Time

	writeMu   sync.Mutex
	reasonMu  sync.Mutex
	endReason string
	closeOnce sync.Once
}

func (s *DebugSession) setReason(r string) {
	s.reasonMu.Lock()
	if s.endReason == "" {
		s.endReason = r
	}
	s.reasonMu.Unlock()
}

func (s *DebugSession) reason() string {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	if s.endReason == "" {
		return "closed"
	}
	return s.endReason
}

// Close tears down the debug session, releases its slot in the hub, and
// records the end audit event. Safe to call multiple times.
func (s *DebugSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.f.debug.remove(s.ID)
		s.cancel()
		if s.conn != nil {
			err = s.conn.Close()
		}
		dur := time.Since(s.startedAt)
		s.f.recordDebugEnd(s.ctx, s.actor, s.repo, s.run, s.job, s.ID, dur, s.reason())
	})
	return err
}

func (s *DebugSession) writeFrame(typ byte, payload []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return ci.WriteDebugFrame(s.conn, typ, payload)
}

func (s *DebugSession) writeData(data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return ci.WriteDebugData(s.conn, data)
}

func (s *DebugSession) writeResize(cols, rows int) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return ci.WriteDebugResize(s.conn, cols, rows)
}

// watchAccess periodically re-verifies that the debugging user is not
// suspended and still retains sufficient repository access for this job,
// closing the session promptly if privileges were revoked.
func (s *DebugSession) watchAccess(ctx context.Context, cancel context.CancelFunc) {
	if s.actor == nil || s.f == nil || s.f.Store == nil {
		return
	}
	t := time.NewTicker(debugReauthInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			u, err := s.f.Store.UserByID(ctx, s.actor.ID)
			if err != nil || u.Suspended {
				s.setReason("revoked")
				cancel()
				return
			}
			u.Grant = s.actor.Grant
			need := store.AccessWrite
			if jobNeedsAdminForDebug(s.run, s.job) {
				need = store.AccessAdmin
			}
			if s.f.AccessLevel(ctx, u, s.repo) < need {
				s.setReason("revoked")
				cancel()
				return
			}
		}
	}
}

// Run streams raw terminal I/O between (in, out, resize) and the runner debug
// process until the process exits, the session times out, the job ends, or
// ctx is cancelled.
func (s *DebugSession) Run(ctx context.Context, in io.Reader, out io.Writer, resize <-chan WindowSize) (int, error) {
	runCtx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stopParent := context.AfterFunc(ctx, cancel)
	defer stopParent()
	stopConn := context.AfterFunc(runCtx, func() { _ = s.conn.Close() })
	defer stopConn()
	go s.watchAccess(runCtx, cancel)

	if in != nil {
		go func() {
			buf := make([]byte, 32<<10)
			for {
				n, err := in.Read(buf)
				if n > 0 {
					if werr := s.writeData(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						_ = s.writeFrame(ci.DebugFrameEOF, nil)
					}
					return
				}
				if runCtx.Err() != nil {
					return
				}
			}
		}()
	}

	if resize != nil {
		go func() {
			for {
				select {
				case <-runCtx.Done():
					return
				case w, ok := <-resize:
					if !ok {
						return
					}
					if err := s.writeResize(w.Cols, w.Rows); err != nil {
						return
					}
				}
			}
		}()
	}

	for {
		typ, payload, err := ci.ReadDebugFrame(s.conn)
		if err != nil {
			if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
				s.setReason("timeout")
				return 1, fmt.Errorf("debug session timed out after %s", s.MaxDuration)
			}
			if ctx.Err() != nil {
				s.setReason("client-disconnected")
				return 0, nil
			}
			if s.ctx.Err() != nil {
				s.setReason("job-ended")
				return 0, nil
			}
			if errors.Is(err, io.EOF) {
				s.setReason("eof")
				return 0, nil
			}
			s.setReason("disconnected")
			return 0, nil
		}
		switch typ {
		case ci.DebugFrameData:
			if len(payload) > 0 && out != nil {
				if _, werr := out.Write(payload); werr != nil {
					s.setReason("client-write-error")
					return 0, werr
				}
			}
		case ci.DebugFrameExit:
			code, perr := ci.ParseDebugExit(payload)
			if perr != nil {
				s.setReason("protocol-error")
				return 1, perr
			}
			s.setReason("exited")
			return code, nil
		case ci.DebugFrameError:
			s.setReason("runner-error")
			return 1, errors.New(string(payload))
		}
	}
}

// Bridge proxies validated framed debug messages between an HTTP-upgraded API
// client connection and the runner connection.
func (s *DebugSession) Bridge(ctx context.Context, clientConn io.ReadWriteCloser) error {
	runCtx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stopParent := context.AfterFunc(ctx, cancel)
	defer stopParent()
	stopConns := context.AfterFunc(runCtx, func() {
		_ = s.conn.Close()
		_ = clientConn.Close()
	})
	defer stopConns()
	go s.watchAccess(runCtx, cancel)

	errCh := make(chan error, 2)
	// client -> runner
	go func() {
		for {
			typ, payload, err := ci.ReadDebugFrame(clientConn)
			if err != nil {
				errCh <- err
				return
			}
			switch typ {
			case ci.DebugFrameData, ci.DebugFrameResize, ci.DebugFrameEOF:
				if err := s.writeFrame(typ, payload); err != nil {
					errCh <- err
					return
				}
			default:
				errCh <- fmt.Errorf("unexpected client frame type 0x%02x", typ)
				return
			}
		}
	}()
	// runner -> client
	go func() {
		for {
			typ, payload, err := ci.ReadDebugFrame(s.conn)
			if err != nil {
				errCh <- err
				return
			}
			if err := ci.WriteDebugFrame(clientConn, typ, payload); err != nil {
				errCh <- err
				return
			}
			if typ == ci.DebugFrameExit || typ == ci.DebugFrameError {
				s.setReason("exited")
				errCh <- nil
				return
			}
		}
	}()

	err := <-errCh
	if errors.Is(s.ctx.Err(), context.DeadlineExceeded) {
		s.setReason("timeout")
		_ = ci.WriteDebugError(clientConn, fmt.Sprintf("debug session timed out after %s", s.MaxDuration))
		return fmt.Errorf("debug session timed out after %s", s.MaxDuration)
	}
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	if runCtx.Err() != nil {
		return nil
	}
	return err
}

// jobNeedsAdminForDebug reports whether debugging j requires repository admin
// privileges: protected runs, deployment environments, or jobs that request
// secrets (since an interactive shell can read the job's environment).
func jobNeedsAdminForDebug(run *store.Run, j *store.Job) bool {
	if run.Protected || j.Environment != "" {
		return true
	}
	var spec ci.JobSpec
	if err := json.Unmarshal([]byte(j.Spec), &spec); err != nil {
		return true // fail closed if spec cannot be parsed
	}
	return spec.Environment != "" || len(spec.Secrets) > 0
}

// AuthorizeJobDebug checks whether actor may open an interactive debug shell on
// jobID of run in repository r.
func (f *Forge) AuthorizeJobDebug(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, jobID int64) (*store.Job, error) {
	if !f.Cfg.CI.AllowDebug {
		return nil, ErrDebugDisabled
	}
	if !actor.CanWriteScope(store.ScopeCI) {
		return nil, ErrForbidden
	}
	if r == nil || run == nil || run.RepoID != r.ID {
		return nil, ErrNotFound
	}
	acc := f.AccessLevel(ctx, actor, r)
	if acc == store.AccessNone {
		return nil, ErrNotFound
	}
	j, err := f.Store.JobByID(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if j.RunID != run.ID {
		return nil, ErrNotFound
	}
	if jobNeedsAdminForDebug(run, j) {
		if acc < store.AccessAdmin {
			return nil, fmt.Errorf("%w: debugging protected runs, environment jobs, or jobs with secrets requires repository admin access", ErrForbidden)
		}
	} else if acc < store.AccessWrite {
		return nil, ErrForbidden
	}
	if j.Archived || j.Status != store.StatusRunning {
		return nil, fmt.Errorf("job %s (#%d) is not running (status: %s)", j.Name, j.ID, j.Status)
	}
	return j, nil
}

// CanDebugJob reports whether actor is allowed to start an interactive debug
// session on the already-loaded job j (used by UI hints).
func (f *Forge) CanDebugJob(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, j *store.Job) bool {
	if !f.Cfg.CI.AllowDebug || !actor.CanWriteScope(store.ScopeCI) || r == nil || run == nil || j == nil {
		return false
	}
	if run.RepoID != r.ID || j.RunID != run.ID || j.Archived || j.Status != store.StatusRunning {
		return false
	}
	acc := f.AccessLevel(ctx, actor, r)
	if jobNeedsAdminForDebug(run, j) {
		return acc >= store.AccessAdmin
	}
	return acc >= store.AccessWrite
}

// DebugCommand returns the ready-to-copy SSH command to attach to a running job.
func (f *Forge) DebugCommand(r *store.Repo, runNumber, jobID int64) string {
	base := f.Cfg.SSHCommand()
	if strings.HasPrefix(base, "ssh ") {
		base = "ssh -t " + strings.TrimPrefix(base, "ssh ")
	}
	return fmt.Sprintf("%s ci debug %s %d %d", base, r.FullName(), runNumber, jobID)
}

// StartJobDebug authorizes actor, registers a pending debug request for the
// runner to pick up on its next heartbeat, and waits for the runner's outbound
// upgrade connection to attach.
func (f *Forge) StartJobDebug(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, jobID int64, opts DebugOptions) (*DebugSession, error) {
	j, err := f.AuthorizeJobDebug(ctx, actor, r, run, jobID)
	if err != nil {
		return nil, err
	}
	req := ci.DebugSessionRequest{
		ID:   randomDebugID(),
		PTY:  opts.PTY,
		Term: sanitizeTerm(opts.Term),
		Cols: clampDim(opts.Cols, 80, opts.PTY),
		Rows: clampDim(opts.Rows, 24, opts.PTY),
	}

	maxDur := f.debugMaxDuration()
	deadline := time.Now().Add(maxDur)
	if expiry := actor.TokenExpiry(); !expiry.IsZero() && expiry.Before(deadline) {
		deadline = expiry
		maxDur = time.Until(expiry)
		if maxDur <= 0 {
			return nil, store.ErrTokenExpired
		}
	}
	rendezvous := f.debugRendezvousTimeout()
	maxTotal := f.Cfg.CI.DebugMaxSessions
	if maxTotal < 1 {
		maxTotal = 4
	}
	if maxTotal > config.MaxDebugSessions {
		maxTotal = config.MaxDebugSessions
	}

	sessCtx, cancel := context.WithDeadline(ctx, deadline)
	entry, err := f.debug.register(j.ID, j.Attempt, actor.ID, req, maxTotal, maxDebugSessionsPerJob, maxDebugSessionsPerUser, cancel)
	if err != nil {
		cancel()
		return nil, err
	}

	startedAt := time.Now()
	f.recordDebugStart(ctx, actor, r, run, j, req.ID)

	timer := time.NewTimer(rendezvous)
	defer timer.Stop()

	select {
	case conn := <-entry.attached:
		return &DebugSession{
			ID:          req.ID,
			MaxDuration: maxDur,
			f:           f,
			repo:        r,
			run:         run,
			job:         j,
			actor:       actor,
			conn:        conn,
			ctx:         sessCtx,
			cancel:      cancel,
			startedAt:   startedAt,
		}, nil
	case <-timer.C:
		f.debug.remove(req.ID)
		cancel()
		f.recordDebugEnd(ctx, actor, r, run, j, req.ID, time.Since(startedAt), "rendezvous-timeout")
		return nil, ErrDebugTimeout
	case <-sessCtx.Done():
		f.debug.remove(req.ID)
		cancel()
		reason := "cancelled"
		if errors.Is(sessCtx.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}
		f.recordDebugEnd(ctx, actor, r, run, j, req.ID, time.Since(startedAt), reason)
		return nil, sessCtx.Err()
	}
}

// PendingDebugSessions returns any pending debug requests waiting for the
// runner of (jobID, attempt) to attach.
func (f *Forge) PendingDebugSessions(jobID int64, attempt int) []ci.DebugSessionRequest {
	return f.debug.pending(jobID, attempt)
}

// RunnerDebugAttach is a one-time handle returned to the runner HTTP endpoint
// before upgrading the connection.
type RunnerDebugAttach struct {
	hub   *debugHub
	entry *debugEntry
}

// Deliver hands the hijacked runner connection to the waiting user session.
func (a *RunnerDebugAttach) Deliver(conn io.ReadWriteCloser) bool {
	return a.hub.deliver(a.entry, conn)
}

// Abort releases the claim if the HTTP hijack itself failed before Deliver.
func (a *RunnerDebugAttach) Abort() {
	a.hub.abortClaim(a.entry)
}

// ClaimRunnerDebug validates and atomically claims a pending debug session for
// an authenticated runner executing (jobID, attempt).
func (f *Forge) ClaimRunnerDebug(jobID int64, attempt int, sessionID string) (*RunnerDebugAttach, error) {
	if !f.Cfg.CI.AllowDebug {
		return nil, ErrDebugDisabled
	}
	e, err := f.debug.claim(jobID, attempt, sessionID)
	if err != nil {
		return nil, err
	}
	return &RunnerDebugAttach{hub: &f.debug, entry: e}, nil
}

// CloseJobDebugSessions immediately terminates any pending or active debug
// sessions attached to jobID (called when a job finishes, cancels, or is reaped).
func (f *Forge) CloseJobDebugSessions(jobID int64) {
	f.debug.closeJob(jobID)
}

func (f *Forge) debugMaxDuration() time.Duration {
	if f.DebugMaxDuration > 0 {
		return f.DebugMaxDuration
	}
	mins := f.Cfg.CI.DebugMaxMinutes
	if mins < 1 {
		mins = 30
	}
	if mins > config.MaxDebugMinutes {
		mins = config.MaxDebugMinutes
	}
	return time.Duration(mins) * time.Minute
}

func (f *Forge) debugRendezvousTimeout() time.Duration {
	if f.DebugRendezvousTimeout > 0 {
		return f.DebugRendezvousTimeout
	}
	return defaultDebugRendezvousTimeout
}

func (f *Forge) recordDebugStart(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, j *store.Job, sessionID string) {
	msg := fmt.Sprintf("%s started debug session on job %s (#%d, attempt %d) of pipeline %s #%d",
		actor.Name, j.Name, j.ID, j.Attempt, run.Pipeline, run.Number)
	_ = f.Store.RecordEvent(context.WithoutCancel(ctx), r.ID, actor.ID, "pipeline", msg)
	f.audited(ctx, actor, "ci.debug.start", r.FullName(), "run=%d job=%d attempt=%d session=%s", run.Number, j.ID, j.Attempt, sessionID)
}

func (f *Forge) recordDebugEnd(ctx context.Context, actor *store.User, r *store.Repo, run *store.Run, j *store.Job, sessionID string, dur time.Duration, reason string) {
	msg := fmt.Sprintf("%s ended debug session on job %s (#%d, attempt %d) of pipeline %s #%d (%s)",
		actor.Name, j.Name, j.ID, j.Attempt, run.Pipeline, run.Number, dur.Round(time.Millisecond))
	_ = f.Store.RecordEvent(context.WithoutCancel(ctx), r.ID, actor.ID, "pipeline", msg)
	f.audited(ctx, actor, "ci.debug.end", r.FullName(), "run=%d job=%d attempt=%d session=%s duration=%s reason=%s", run.Number, j.ID, j.Attempt, sessionID, dur.Round(time.Millisecond), reason)
}

func randomDebugID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func sanitizeTerm(term string) string {
	term = strings.TrimSpace(term)
	if len(term) > 64 {
		term = term[:64]
	}
	for i := 0; i < len(term); i++ {
		c := term[i]
		if c < 0x20 || c == 0x7f || c == ' ' {
			return ""
		}
	}
	return term
}

func clampDim(v, fallback int, pty bool) int {
	if v <= 0 {
		if pty {
			return fallback
		}
		return 0
	}
	if v > 500 {
		return 500
	}
	return v
}
