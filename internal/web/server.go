// Package web serves git over smart HTTP, the JSON REST API (/api/v1) and
// the runner protocol (/api/v1/runner), and hands browsers over to the
// optional web UI (internal/webui, web.enabled). The TUI is the main
// interface; HTTP exists for git clients, scripts and runners.
package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cgi"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/webui"
	"github.com/rs/zerolog"
)

type Server struct {
	F          *forge.Forge
	srv        *http.Server
	baseCtx    context.Context
	cancelBase context.CancelFunc
	ui         *webui.UI // nil unless web.enabled
	// metrics counts requests and connections; nil unless metrics.enabled
	metrics *metrics
	// runnerState holds bounded in-memory log sequence deduplication and
	// server-side secret redaction masks for active job attempts.
	runnerState runnerProtocolState
	// reportSem bounds concurrent server-side report sanitization/persistence.
	reportSem chan struct{}
}

// idleTimeout is how long a kept-alive HTTP connection may wait for its next
// request.
const idleTimeout = 2 * time.Minute

func New(f *forge.Forge) *Server {
	baseCtx, cancelBase := context.WithCancel(context.Background())
	s := &Server{F: f, baseCtx: baseCtx, cancelBase: cancelBase, reportSem: make(chan struct{}, 8)}
	if f.Cfg.Metrics.Enabled {
		s.metrics = newMetrics()
	}
	if f.Cfg.Web.Enabled {
		s.ui = webui.New(f)
	}
	mux := http.NewServeMux()
	s.routes(mux)
	// No ReadTimeout or WriteTimeout: pushes, clones and followed logs can
	// take long. IdleTimeout closes kept-alive connections that wait for a
	// next request; BaseContext lets Shutdown cancel long-polling claims and
	// streaming log followers immediately so handlers finish before SQLite closes.
	s.srv = &http.Server{
		Addr:              f.Cfg.HTTP.Listen,
		Handler:           s.logging(s.compress(mux)),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    256 << 10,
		BaseContext:       func(net.Listener) context.Context { return s.baseCtx },
	}
	if s.metrics != nil {
		s.srv.ConnState = s.metrics.connState
	}
	return s
}

func (s *Server) Handler() http.Handler { return s.srv.Handler }

func (s *Server) ListenAndServe() error {
	err := s.srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) Shutdown(ctx context.Context) error {
	// Cancel long-lived request contexts (runner claim long-polls, FollowLog
	// streams) first so Shutdown completes cleanly before SQLite closes.
	s.F.MarkDraining()
	s.cancelBase()
	err := s.srv.Shutdown(ctx)
	if err != nil {
		_ = s.srv.Close()
	}
	return err
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }
func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) logging(h http.Handler) http.Handler {
	cross := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		t := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		// Browsers can replay cached HTTP Basic credentials on cross-site
		// requests even though the API does not accept session cookies.
		auth := r.Header.Get("Authorization") != ""
		probe := r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/metrics"
		if auth || probe {
			w.Header().Set("Cache-Control", "no-store")
		}
		switch {
		case s.F.Draining() && !probe:
			http.Error(sw, "server is shutting down", http.StatusServiceUnavailable)
		case auth && cross.Check(r) != nil:
			http.Error(sw, "cross-origin request denied", http.StatusForbidden)
		default:
			h.ServeHTTP(sw, r.WithContext(forge.WithRemote(r.Context(), func() string { return s.F.RequestIP(r) })))
		}
		if s.metrics != nil {
			s.metrics.request(sw.code)
		}
		// runner polling is noisy; only log failures there
		if strings.HasPrefix(r.URL.Path, "/api/v1/runner/") && sw.code < 400 {
			return
		}
		s.F.Log.Debug().Str("method", r.Method).Str("path", logging.SafeField(r.URL.Path)).Int("status", sw.code).Dur("dur_ms", time.Since(t)).Msg("http")
	})
}

// ---------------------------------------------------------------- auth

type principal struct {
	user       *store.User
	jobID      int64 // non-zero for job-scoped clone tokens
	jobAttempt int
}

func isFRGTokenPrefix(tok string) bool {
	for _, p := range []string{"fgp_", "fgw_", "fgr_", "fgrreg_", "fgt_", "fg_"} {
		if strings.HasPrefix(tok, p) {
			return true
		}
	}
	return false
}

// ldapBasicGrant limits HTTP Basic LDAP fallback to standard read/write
// development scopes (never full account control, SSH key minting, or admin).
var ldapBasicGrant = &store.Grant{
	Scopes: map[string]store.Access{
		store.ScopeCode:     store.AccessWrite,
		store.ScopeIssues:   store.AccessWrite,
		store.ScopeCI:       store.AccessWrite,
		store.ScopePackages: store.AccessWrite,
	},
}

// authenticate accepts `Authorization: Bearer <token>` or HTTP Basic with the
// token as password (what git clients send). Job clone tokens use the
// username "frg-job".
func (s *Server) authenticate(r *http.Request) (principal, error) {
	var tok, user string
	isBasic := false
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok = strings.TrimPrefix(h, "Bearer ")
	} else if u, p, ok := r.BasicAuth(); ok {
		user, tok, isBasic = u, p, true
	}
	if tok == "" {
		return principal{}, nil
	}
	if user == "frg-job" || user == "forge-job" { // forge-job: the name before the rename
		if id, attempt, ok := s.F.VerifyJobToken(tok); ok {
			return principal{jobID: id, jobAttempt: attempt}, nil
		}
		ip := s.F.RequestIP(r)
		if !s.F.AllowAuthRequest("token-fail", ip) {
			return principal{}, forge.ErrRateLimited
		}
		return principal{}, errors.New("invalid job token")
	}
	u, err := s.F.Store.UserByToken(r.Context(), tok)
	if errors.Is(err, store.ErrTokenExpired) || errors.Is(err, store.ErrAccountSuspended) {
		return principal{}, err
	} else if err != nil {
		ip := s.F.RequestIP(r)
		if isBasic && user != "" && s.F.Cfg.Auth.LDAP.Enabled && !isFRGTokenPrefix(tok) {
			if !s.F.AllowAuthRequest("ldap-ip", ip) || !s.F.AllowAuthRequest("ldap-user", user) {
				s.F.AuditEvent(r.Context(), nil, "auth.ldap_basic", user, "denied", ip, "rate limited")
				return principal{}, forge.ErrRateLimited
			}
			lu, _, lerr := s.F.AuthenticateLDAP(r.Context(), user, tok)
			if lerr == nil {
				// Never allow LDAP password Basic Auth to bypass FRG MFA.
				if m, merr := s.F.MFA(r.Context(), lu.ID); merr != nil || m.On() {
					s.F.AuditEvent(r.Context(), lu, "auth.ldap_basic", lu.Name, "denied", ip, "mfa required; use access token")
					return principal{}, errors.New("two-step sign-in is enabled; use a personal access token")
				}
				// Restrict Basic Auth LDAP principals so passwords cannot mint SSH keys
				// or perform administrative actions.
				lu.Grant = ldapBasicGrant
				return principal{user: lu}, nil
			}
			s.F.AuditEvent(r.Context(), nil, "auth.ldap_basic", user, "failed", ip, "invalid credentials")
		} else if !s.F.AllowAuthRequest("token-fail", ip) {
			s.F.AuditEvent(r.Context(), nil, "auth.token", "", "denied", ip, "rate limited")
			return principal{}, forge.ErrRateLimited
		}
		return principal{}, errors.New("invalid token")
	}
	return principal{user: u}, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	msg := err.Error()
	switch {
	case errors.Is(err, forge.ErrForbidden), errors.Is(err, store.ErrScope), errors.Is(err, forge.ErrDebugDisabled), errors.Is(err, store.ErrAccountSuspended), errors.Is(err, forge.ErrAttachmentsOff):
		code = http.StatusForbidden
	case errors.Is(err, store.ErrNotFound), errors.Is(err, gitx.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, forge.ErrLFSLockConflict), errors.Is(err, forge.ErrHeadMoved):
		code = http.StatusConflict
	case errors.Is(err, errUnauthorized):
		code = http.StatusUnauthorized
	case errors.Is(err, forge.ErrDebugLimit), errors.Is(err, forge.ErrRateLimited):
		w.Header().Set("Retry-After", "10")
		code = http.StatusTooManyRequests
	case errors.Is(err, forge.ErrAttachmentTooLarge), errors.Is(err, store.ErrRepoAttachmentsFull), errors.Is(err, store.ErrAuthorAttachmentsFull):
		code = http.StatusRequestEntityTooLarge
	case errors.Is(err, forge.ErrDebugTimeout):
		code = http.StatusGatewayTimeout
	default:
		// Never expose internal filesystem paths, S3/network URLs, or SQLite
		// internals to API callers; emit 500 so 5xx alerting reflects faults.
		var pathErr *os.PathError
		var urlErr *url.Error
		var netErr *net.OpError
		lower := strings.ToLower(msg)
		switch {
		case strings.Contains(lower, "s3 "), strings.Contains(lower, "<?xml"):
			code = http.StatusBadGateway
			msg = "storage backend error"
		case errors.As(err, &pathErr), errors.As(err, &urlErr), errors.As(err, &netErr),
			strings.Contains(lower, "sqlite"), strings.Contains(lower, "database is locked"),
			strings.Contains(lower, "sql:"):
			code = http.StatusInternalServerError
			msg = "internal server error"
		}
	}
	writeJSON(w, code, map[string]string{"error": msg})
}

// hijackedConn preserves any bytes already buffered by net/http's bufio.Reader
// during HTTP/1.1 upgrade handshake.
type hijackedConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *hijackedConn) Read(p []byte) (int, error) { return c.br.Read(p) }

func isDebugUpgrade(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), ci.DebugUpgradeProtocol) {
		return false
	}
	for _, val := range r.Header.Values("Connection") {
		for _, tok := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

func upgradeDebugConn(w http.ResponseWriter) (io.ReadWriteCloser, error) {
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, fmt.Errorf("hijack connection: %w", err)
	}
	if sw, ok := w.(*statusWriter); ok {
		sw.code = http.StatusSwitchingProtocols
	}
	resp := fmt.Sprintf("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", ci.DebugUpgradeProtocol)
	if _, err := brw.WriteString(resp); err != nil {
		conn.Close()
		return nil, err
	}
	if err := brw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &hijackedConn{Conn: conn, br: brw.Reader}, nil
}

var errUnauthorized = errors.New("authentication required")

// ---------------------------------------------------------------- git smart HTTP

func (s *Server) isGitRequest(r *http.Request) (repo, rest string, ok bool) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	owner, tail, _ := strings.Cut(p, "/")
	name, rpc, _ := strings.Cut(tail, "/")
	if owner != "" && name != "" {
		switch rpc {
		case "info/refs", "git-upload-pack", "git-receive-pack":
			return owner + "/" + strings.TrimSuffix(name, ".git"), "/" + rpc, true
		}
	}
	return "", "", false
}

// net/http/cgi exports request headers to Git and its child processes.
func gitBackendRequest(r *http.Request) *http.Request {
	req := r.Clone(r.Context())
	req.Header = make(http.Header)
	for _, name := range []string{"Content-Type", "Content-Encoding", "Git-Protocol"} {
		if value := r.Header.Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	return req
}

func (s *Server) serveGit(w http.ResponseWriter, r *http.Request, full, rest string) {
	// Only smart HTTP. The operation authorized here must be the one
	// http-backend executes, including for service discovery.
	service := strings.TrimPrefix(rest, "/")
	if rest == "/info/refs" {
		query, err := url.ParseQuery(r.URL.RawQuery)
		service = query.Get("service")
		if r.Method != http.MethodGet || err != nil || len(query) != 1 || len(query["service"]) != 1 || (service != "git-upload-pack" && service != "git-receive-pack") {
			http.Error(w, "invalid git service discovery", http.StatusBadRequest)
			return
		}
	} else if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		http.Error(w, "invalid git request", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	pr, err := s.authenticate(r)
	if errors.Is(err, forge.ErrRateLimited) {
		writeErr(w, err)
		return
	}
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="frg"`)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	push := service == "git-receive-pack"
	need := store.AccessRead
	if push {
		need = store.AccessWrite
	}
	full, isWiki := cutWiki(full)
	// a token without the code scope gets what an anonymous client gets
	var scopeErr error
	if pr.user != nil {
		if scopeErr = pr.user.Grant.Require(store.ScopeCode, need); scopeErr != nil {
			pr.user = nil
		}
	}
	var repo *store.Repo
	if pr.jobID != 0 {
		// job tokens: read-only, only for the job's repository, only while that attempt runs
		repo, err = s.jobRepo(ctx, pr.jobID, pr.jobAttempt)
		if err == nil && (push || !strings.EqualFold(repo.FullName(), full)) {
			err = forge.ErrForbidden
		}
	} else {
		repo, _, err = s.F.ResolveRepo(ctx, pr.user, full, need)
	}
	if err != nil {
		if scopeErr != nil {
			http.Error(w, scopeErr.Error(), http.StatusForbidden)
			return
		}
		if pr.user == nil && pr.jobID == 0 {
			w.Header().Set("WWW-Authenticate", `Basic realm="frg"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		code := http.StatusNotFound
		if errors.Is(err, forge.ErrForbidden) {
			code = http.StatusForbidden
		}
		http.Error(w, err.Error(), code)
		return
	}
	repoPath := s.F.RepoPath(repo)
	if push && repo.Mirror && !isWiki {
		http.Error(w, s.F.ReadOnlyError(ctx, repo).Error(), http.StatusForbidden)
		return
	}
	if isWiki {
		repoPath = s.F.WikiPath(repo)
		if push {
			if err := s.F.EnsureWiki(ctx, repo); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		} else if _, err := os.Stat(repoPath); err != nil {
			http.Error(w, "the wiki of "+repo.FullName()+" has no pages yet", http.StatusNotFound)
			return
		}
	}
	root := filepath.Dir(filepath.Dir(repoPath))
	rel, _ := filepath.Rel(root, repoPath)
	gitBin, err := exec.LookPath("git")
	if err != nil {
		http.Error(w, "git not installed", 500)
		return
	}
	remote := "anonymous"
	if pr.user != nil {
		remote = pr.user.Name
	}
	h := &cgi.Handler{
		Path: gitBin,
		Args: []string{"http-backend"},
		Dir:  root,
		Env: []string{
			"GIT_PROJECT_ROOT=" + root,
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_NO_REPLACE_OBJECTS=1",
			"PATH_INFO=/" + filepath.ToSlash(rel) + rest,
			"REMOTE_USER=" + remote,
		},
		InheritEnv: []string{"PATH", "HOME"},
	}
	receivePack := "false"
	if push {
		receivePack = "true"
	}
	gitCfg := []string{
		"receive.hideRefs=refs/pull",
		"receive.hideRefs=refs/replace",
		"http.receivepack=" + receivePack,
	}
	if s.F.Cfg.Git.MaxPackMB > 0 {
		gitCfg = append(gitCfg, fmt.Sprintf("receive.maxInputSize=%dm", s.F.Cfg.Git.MaxPackMB))
	}
	if s.F.Cfg.Git.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(s.F.Cfg.Git.TimeoutSeconds)*time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(deadline)
		_ = rc.SetWriteDeadline(deadline)
	}
	var jobRepo int64
	if pr.jobID != 0 {
		jobRepo = repo.ID
	}
	release, serr := s.F.AcquireGitSlot(ctx, forge.GitClient(pr.user, jobRepo, s.F.RequestIP(r)))
	if serr != nil {
		http.Error(w, "request cancelled", http.StatusServiceUnavailable)
		return
	}
	defer release()
	r = gitBackendRequest(r.WithContext(ctx))
	if rest == "/info/refs" {
		r.URL.RawQuery = "service=" + service
	}
	var pu *forge.Push
	if rest == "/git-receive-pack" {
		if pu, err = s.F.BeginPush(ctx, pr.user, repo, isWiki); err != nil {
			s.F.Log.Error().Err(err).Str("repo", repo.FullName()).Msg("git receive-pack BeginPush failed")
			http.Error(w, "push could not be started", http.StatusInternalServerError)
			return
		}
		gitCfg = append(gitCfg, pu.Config...)
		h.Env = append(h.Env, pu.Env...)
	}
	h.Env = append(h.Env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(gitCfg)))
	for i, kv := range gitCfg {
		k, v, _ := strings.Cut(kv, "=")
		h.Env = append(h.Env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, k), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, v))
	}
	glog := s.F.Log.With().Str("repo", repo.FullName()).Logger()
	h.Logger = log.New(logWriter{glog, zerolog.ErrorLevel}, "", 0)
	h.Stderr = logWriter{glog, zerolog.WarnLevel}
	if p := r.Header.Get("Git-Protocol"); p != "" {
		h.Env = append(h.Env, "GIT_PROTOCOL="+p)
	}
	if pu != nil {
		h.ServeHTTP(w, r)
		pu.Finish()
		return
	}
	h.ServeHTTP(w, r)
}

func (s *Server) jobRepo(ctx context.Context, jobID int64, attempt int) (*store.Repo, error) {
	j, err := s.F.Store.JobByID(ctx, jobID)
	if err != nil || j.Archived || j.Status != store.StatusRunning || j.Attempt != attempt {
		return nil, forge.ErrForbidden
	}
	run, err := s.F.Store.RunByID(ctx, j.RunID)
	if err != nil {
		return nil, err
	}
	return s.F.Store.RepoByID(ctx, run.RepoID)
}

// ---------------------------------------------------------------- routing

func (s *Server) routes(mux *http.ServeMux) {
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if dotSegments(r.URL.Path) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		if s.ui != nil && webui.Owns(r) {
			s.ui.ServeHTTP(w, r)
			return
		}
		if repo, rest, ok := isLFSRequest(r.URL.Path); ok {
			s.serveLFS(w, r, repo, rest)
			return
		}
		if repo, rest, ok := s.isGitRequest(r); ok {
			s.serveGit(w, r, repo, rest)
			return
		}
		if s.ui != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			s.ui.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			// strangers don't need to know where SSH listens
			fmt.Fprintf(w, "%s\n\nAPI: %s/api/v1  (docs: /api/v1/docs)\n", s.F.Cfg.Name, s.F.Cfg.HTTP.PublicURL)
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.F.Ready(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})
	if s.metrics != nil {
		mux.HandleFunc("GET /metrics", s.serveMetrics)
	}
	if s.F.Cfg.Pprof.Enabled {
		s.pprofRoutes(mux)
	}
	mux.HandleFunc("GET /api/v1/docs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Write([]byte(APIDocs))
	})
	s.apiRoutes(mux)
	s.runnerRoutes(mux)
	if s.F.Cfg.Packages.Enabled {
		s.packageRoutes(mux)
	}
}

// handler wraps API handlers with authentication.
type apiFunc func(w http.ResponseWriter, r *http.Request, u *store.User) error

// api wraps an API handler. scopes lists what an access token needs for the
// route ("code:read issues:write", "admin"); "" is any token.
func (s *Server) api(scopes string, fn apiFunc) http.HandlerFunc {
	type need struct {
		scope string
		lvl   store.Access
	}
	var needs []need
	for _, f := range strings.Fields(scopes) {
		name, lvl, _ := strings.Cut(f, ":")
		a, err := store.ParseAccess(lvl)
		if lvl == "" {
			a, err = store.AccessAdmin, nil
		}
		if err != nil {
			panic("bad route scope " + f)
		}
		needs = append(needs, need{name, a})
	}
	return func(w http.ResponseWriter, r *http.Request) {
		pr, err := s.authenticate(r)
		if err != nil {
			if errors.Is(err, forge.ErrRateLimited) {
				writeErr(w, err)
				return
			}
			writeErr(w, fmt.Errorf("%w: %v", errUnauthorized, err))
			return
		}
		if pr.jobID != 0 {
			writeErr(w, forge.ErrForbidden)
			return
		}
		if pr.user == nil && !s.F.Cfg.AnonymousRead {
			w.Header().Set("WWW-Authenticate", `Basic realm="frg"`)
			writeErr(w, errUnauthorized)
			return
		}
		if pr.user != nil {
			for _, n := range needs {
				if err := pr.user.Grant.Require(n.scope, n.lvl); err != nil {
					writeErr(w, err)
					return
				}
			}
		}
		if err := fn(w, r, pr.user); err != nil {
			writeErr(w, err)
		}
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

// logWriter sends each line written by git http-backend (and net/http/cgi's
// own messages) to the structured log.
type logWriter struct {
	log   zerolog.Logger
	level zerolog.Level
}

func (w logWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			w.log.WithLevel(w.level).Str("component", "git-http").Msg(logging.SafeField(line))
		}
	}
	return len(p), nil
}

// dotSegments reports whether a path has "." or ".." segments. ServeMux
// cleans those away, except when they arrive between encoded slashes
// ("refs%2f..%2f..%2fother.git"): such a path would let a request authorized
// for one repository name another to git. git refuses aliased paths too, but
// forge doesn't rely on it.
func dotSegments(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// cutWiki splits "owner/name.wiki" (the wiki repository) into "owner/name".
func cutWiki(full string) (string, bool) {
	full = strings.TrimSuffix(full, ".git")
	if len(full) > 5 && strings.EqualFold(full[len(full)-5:], ".wiki") {
		return full[:len(full)-5], true
	}
	return full, false
}
