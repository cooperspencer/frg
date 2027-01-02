// Package sshd serves the TUI, the SSH command-line interface and the git
// transport (upload-pack / receive-pack) on a single SSH port.
package sshd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	"charm.land/wish/v2"
	bm "charm.land/wish/v2/bubbletea"
	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
	gossh "golang.org/x/crypto/ssh"
)

const (
	maxSSHConns      = 512
	maxSSHConnsPerIP = 32
	// maxSSHSessions per connection, like OpenSSH's MaxSessions: without it one
	// connection could open any number of terminal UIs.
	maxSSHSessions = 10
	// sshHandshakeTimeout is for a client to authenticate, like OpenSSH's
	// LoginGraceTime: connections that never do don't keep others out.
	sshHandshakeTimeout = 2 * time.Minute
)

type sshSessMeta struct {
	userID int64
	keyID  int64
}

type Server struct {
	F   *forge.Forge
	srv *ssh.Server

	sessMu   sync.Mutex
	sessions map[ssh.Session]sshSessMeta
}

func New(f *forge.Forge) (*Server, error) {
	if _, ok := tui.ThemeByName(f.Cfg.Theme); !ok {
		f.Log.Warn().Str("theme", f.Cfg.Theme).Strs("themes", tui.ThemeNames()).Msg("unknown theme in config, using the default")
	}
	s := &Server{F: f, sessions: map[ssh.Session]sshSessMeta{}}
	opts := []ssh.Option{
		wish.WithAddress(f.Cfg.SSH.Listen),
		wish.WithHostKeyPath(f.Cfg.Path("ssh_host_ed25519")),
		wish.WithPublicKeyAuth(s.allowKey),
		// Allow key-less anonymous browsing when anonymous_read is true,
		// rate-limited per IP to prevent unauthenticated auth floods.
		wish.WithKeyboardInteractiveAuth(func(ctx ssh.Context, ch gossh.KeyboardInteractiveChallenge) bool {
			if !f.Cfg.AnonymousRead {
				return false
			}
			ip := forge.ClientIP(ctx.RemoteAddr().String())
			if !f.AllowAuthRequest("ssh-kbd", ip) {
				f.AuditEvent(ctx, nil, "auth.ssh_kbd", "", "denied", ip, "rate limited")
				return false
			}
			return true
		}),
		wish.WithMiddleware(s.handle),
	}
	if f.Cfg.SSH.IdleTimeout > 0 {
		opts = append(opts, wish.WithIdleTimeout(time.Duration(f.Cfg.SSH.IdleTimeout)*time.Second))
	}
	srv, err := wish.NewServer(opts...)
	if err != nil {
		return nil, err
	}
	srv.HandshakeTimeout = sshHandshakeTimeout
	srv.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
		return &gossh.ServerConfig{VerifiedPublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey, perms *gossh.Permissions, _ string) (*gossh.Permissions, error) {
			s.keyProven(ctx, key)
			return perms, nil
		}}
	}
	srv.ChannelHandlers = map[string]ssh.ChannelHandler{"session": limitSessions(maxSSHSessions, ssh.DefaultSessionHandler)}
	s.srv = srv
	// Wire immediate session revocation hooks into Forge so suspending/deleting
	// a user or revoking/downgrading an SSH key closes active SSH sessions.
	f.OnRevokeUser = s.CloseUserSessions
	f.OnRevokeKey = s.CloseKeySessions
	return s, nil
}

// limitSessions refuses further sessions of a connection that has max open.
func limitSessions(max int, next ssh.ChannelHandler) ssh.ChannelHandler {
	type key struct{}
	return func(srv *ssh.Server, conn *gossh.ServerConn, ch gossh.NewChannel, ctx ssh.Context) {
		ctx.Lock()
		n, _ := ctx.Value(key{}).(*atomic.Int32)
		if n == nil {
			n = new(atomic.Int32)
			ctx.SetValue(key{}, n)
		}
		ctx.Unlock()
		defer n.Add(-1)
		if int(n.Add(1)) > max {
			_ = ch.Reject(gossh.ResourceShortage, "too many sessions on this connection")
			return
		}
		next(srv, conn, ch, ctx)
	}
}

func (s *Server) trackSession(sess ssh.Session, u *store.User, key *store.SSHKey) func() {
	var meta sshSessMeta
	if u != nil {
		meta.userID = u.ID
	}
	if key != nil {
		meta.keyID = key.ID
	}
	s.sessMu.Lock()
	s.sessions[sess] = meta
	s.sessMu.Unlock()
	s.F.TrackSSHConnection(1)
	return func() {
		s.sessMu.Lock()
		delete(s.sessions, sess)
		s.sessMu.Unlock()
		s.F.TrackSSHConnection(-1)
	}
}

// CloseUserSessions forcibly closes all active SSH sessions for userID.
func (s *Server) CloseUserSessions(userID int64) {
	if userID <= 0 {
		return
	}
	s.sessMu.Lock()
	var targets []ssh.Session
	for sess, meta := range s.sessions {
		if meta.userID == userID {
			targets = append(targets, sess)
		}
	}
	s.sessMu.Unlock()
	for _, sess := range targets {
		_ = sess.Close()
	}
}

// CloseKeySessions forcibly closes all active SSH sessions authenticated with keyID.
func (s *Server) CloseKeySessions(keyID int64) {
	if keyID <= 0 {
		return
	}
	s.sessMu.Lock()
	var targets []ssh.Session
	for sess, meta := range s.sessions {
		if meta.keyID == keyID {
			targets = append(targets, sess)
		}
	}
	s.sessMu.Unlock()
	for _, sess := range targets {
		_ = sess.Close()
	}
}

// allowKey decides at authentication time. Registered keys are always
// accepted. Unknown keys get in only when they have something to do: browse
// public content (anonymous_read), sign up (allow_registration), or create
// the first account when allow_first_admin is enabled. The last two happen in the TUI, so
// they need it enabled. Otherwise the client sees a normal "Permission
// denied (publickey)" and tries its next key.
func (s *Server) allowKey(ctx ssh.Context, key ssh.PublicKey) bool {
	tries, _ := ctx.Value(keyTriesKey{}).(*keyTries)
	if tries == nil {
		tries = new(keyTries)
		ctx.SetValue(keyTriesKey{}, tries)
	}
	if !s.F.AllowAuthRequest("ssh-auth", forge.ClientIP(ctx.RemoteAddr().String())) {
		s.F.AuditEvent(ctx, nil, "auth.ssh", "", "denied", forge.ClientIP(ctx.RemoteAddr().String()), "rate limited")
		return false
	}
	tries.n++
	if _, err := s.F.UserForKey(ctx, key); err == nil {
		tries.registered = key
		return true
	} else if errors.Is(err, store.ErrAccountSuspended) {
		s.F.AuditEvent(ctx, nil, "auth.ssh", forge.Fingerprint(key), "denied", forge.ClientIP(ctx.RemoteAddr().String()), "account suspended")
		return false
	}
	if s.F.Cfg.AnonymousRead {
		return true
	}
	if s.F.Cfg.TUI.Enabled {
		if n, err := s.F.Store.CountUsers(ctx); err == nil && s.F.CanRegister(n) {
			return true
		}
	}
	s.F.Log.Debug().Str("fingerprint", forge.Fingerprint(key)).Str("remote", ctx.RemoteAddr().String()).Msg("ssh: rejected unknown key")
	return false
}

type keyTriesKey struct{}

// keyTries is what a connection has offered so far. Its keys are checked one
// after the other.
type keyTries struct {
	n          int           // that counted towards the rate limit
	registered ssh.PublicKey // the last one that belongs to an account
}

// keyProven is called once the client has shown that it holds key, and not only
// offered it. Logging in to an account doesn't count towards the rate limit.
// Keys without an account do, also if anonymous_read lets them in: anybody can
// make those.
func (s *Server) keyProven(ctx ssh.Context, key ssh.PublicKey) {
	if t, _ := ctx.Value(keyTriesKey{}).(*keyTries); t != nil && t.registered != nil && ssh.KeysEqual(t.registered, key) {
		s.F.RefundSSHAuth(forge.ClientIP(ctx.RemoteAddr().String()), t.n)
		t.n = 0
	}
}

func (s *Server) ListenAndServe() error {
	ln, err := net.Listen("tcp", s.srv.Addr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve is ListenAndServe on a listener that is open already. It closes it.
func (s *Server) Serve(ln net.Listener) error {
	err := s.srv.Serve(&boundedListener{Listener: ln, maxTotal: maxSSHConns, maxPerIP: maxSSHConnsPerIP, perIP: map[string]int{}})
	if errors.Is(err, ssh.ErrServerClosed) {
		return nil
	}
	return err
}

// boundedListener caps total and per-IP concurrent TCP connections before SSH
// KEX/auth so an unauthenticated flood cannot exhaust goroutines or FDs.
type boundedListener struct {
	net.Listener
	maxTotal int
	maxPerIP int
	mu       sync.Mutex
	total    int
	perIP    map[string]int
}

type trackedConn struct {
	net.Conn
	ln   *boundedListener
	ip   string
	once sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.ln.mu.Lock()
		c.ln.total--
		if n := c.ln.perIP[c.ip] - 1; n <= 0 {
			delete(c.ln.perIP, c.ip)
		} else {
			c.ln.perIP[c.ip] = n
		}
		c.ln.mu.Unlock()
	})
	return c.Conn.Close()
}

func (l *boundedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip := forge.ClientIP(c.RemoteAddr().String())
		l.mu.Lock()
		over := l.total >= l.maxTotal || l.perIP[ip] >= l.maxPerIP
		if !over {
			l.total++
			l.perIP[ip]++
		}
		l.mu.Unlock()
		if over {
			_ = c.Close()
			continue
		}
		return &trackedConn{Conn: c, ln: l, ip: ip}, nil
	}
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.F.MarkDraining()
	err := s.srv.Shutdown(ctx)
	if err != nil {
		_ = s.srv.Close()
	}
	return err
}

func (s *Server) auth(sess ssh.Session) (*store.User, *store.SSHKey) {
	pk := sess.PublicKey()
	if pk == nil {
		return nil, nil
	}
	u, k, err := s.F.AuthKey(sess.Context(), pk)
	if err != nil {
		return nil, nil
	}
	return u, k
}

// withRemote returns the session's context, which names the client in audit
// events.
func withRemote(sess ssh.Session) context.Context {
	return forge.WithRemote(sess.Context(), func() string { return forge.ClientIP(sess.RemoteAddr().String()) })
}

func (s *Server) handle(next ssh.Handler) ssh.Handler {
	return func(sess ssh.Session) {
		if s.F.Draining() {
			sess.Exit(1)
			return
		}
		defer next(sess)
		u, key := s.auth(sess)
		untrack := s.trackSession(sess, u, key)
		defer untrack()
		cmd := sess.Command()
		who := "anonymous"
		if u != nil {
			who = u.Name
			s.F.AuditEvent(withRemote(sess), u, "auth.ssh", key.Fingerprint, "ok", "", key.Access)
		}
		if len(cmd) > 0 && strings.HasPrefix(cmd[0], "git-") {
			s.F.Log.Info().Str("user", who).Str("cmd", logging.SafeField(cmd[0])).Str("remote", sess.RemoteAddr().String()).Msg("git")
			code := s.git(sess, u, key, cmd)
			sess.Exit(code)
			return
		}
		if len(cmd) > 0 {
			if key != nil && !key.AllowsCLI() {
				s.F.Log.Info().Str("user", who).Str("cmd", logging.SafeField(cmd[0])).Str("access", key.Access).Str("remote", sess.RemoteAddr().String()).Msg("cli denied by key access")
				fmt.Fprintf(sess.Stderr(), "frg: CLI commands are not allowed for this SSH key (access: %s)\n", key.Access)
				sess.Exit(1)
				return
			}
			s.F.Log.Info().Str("user", who).Str("cmd", logging.SafeField(cmd[0])).Str("remote", sess.RemoteAddr().String()).Msg("cli")
			cli := &CLI{F: s.F, User: u, PubKey: sess.PublicKey(), In: sess, Out: sess, Err: sess.Stderr(), Ctx: withRemote(sess)}
			if pty, winCh, ok := sess.Pty(); ok {
				cli.PTY = true
				cli.Term = pty.Term
				cli.Cols = pty.Window.Width
				cli.Rows = pty.Window.Height
				cli.WinCh = winCh
			}
			sess.Exit(cli.Run(cmd))
			return
		}
		if !s.F.Cfg.TUI.Enabled {
			s.noTUI(sess)
			return
		}
		if key != nil && !key.AllowsTUI() {
			s.F.Log.Info().Str("user", who).Str("access", key.Access).Str("remote", sess.RemoteAddr().String()).Msg("tui denied by key access")
			fmt.Fprintf(sess.Stderr(), "frg: interactive TUI is disabled for this SSH key (access: %s)\n", key.Access)
			sess.Exit(1)
			return
		}
		s.tui(sess, u)
	}
}

// ---------------------------------------------------------------- TUI

// noTUI answers an interactive session when the TUI is disabled (tui.enabled).
func (s *Server) noTUI(sess ssh.Session) {
	w := sess.Stderr()
	fmt.Fprintf(w, "The terminal UI is disabled on this server. Git and commands work as usual:\n\n    %s help\n", s.F.Cfg.SSHCommand())
	if s.F.Cfg.Web.Enabled {
		fmt.Fprintf(w, "\nWeb UI: %s\n", s.F.Cfg.HTTP.PublicURL)
	}
	sess.Exit(1)
}

func (s *Server) tui(sess ssh.Session, u *store.User) {
	_, winCh, ok := sess.Pty()
	if !ok {
		fmt.Fprintln(sess, "No terminal requested. Use `ssh -t` for the TUI or pass a command (try `help`).")
		sess.Exit(1)
		return
	}
	s.F.Log.Info().Str("user", nameOf(u)).Str("remote", sess.RemoteAddr().String()).Msg("tui session")
	prof, dark := sessionProfile(sess)
	ctx := &tui.Ctx{F: s.F, User: u, PubKey: sess.PublicKey(), St: tui.NewStyles(prof, dark), Ctx: withRemote(sess)}
	var first tui.Page
	if u == nil && sess.PublicKey() != nil {
		if n, err := s.F.Store.CountUsers(sess.Context()); err == nil && s.F.CanRegister(n) {
			first = tui.NewRegisterPage(ctx, n == 0)
		}
	}
	if first == nil {
		if u == nil && !s.F.Cfg.AnonymousRead {
			fmt.Fprintln(sess, "Access denied: your key is not registered.")
			if sess.PublicKey() != nil {
				fmt.Fprintln(sess, "Key fingerprint:", forge.Fingerprint(sess.PublicKey()))
			}
			sess.Exit(1)
			return
		}
		first = tui.NewHome(ctx)
	}
	app := tui.New(ctx, first)
	defer app.Close()
	opts := append(bm.MakeOptions(sess), tea.WithColorProfile(prof))
	p := tea.NewProgram(app, opts...)
	cctx, cancel := context.WithCancel(sess.Context())
	defer cancel()
	go func() {
		for {
			select {
			case <-cctx.Done():
				p.Quit()
				return
			case w := <-winCh:
				p.Send(tea.WindowSizeMsg{Width: w.Width, Height: w.Height})
			}
		}
	}()
	if _, err := p.Run(); err != nil {
		s.F.Log.Error().Err(err).Msg("tui")
	}
	p.Kill()
}

func nameOf(u *store.User) string {
	if u == nil {
		return "anonymous"
	}
	return u.Name
}

// ---------------------------------------------------------------- git

func (s *Server) git(sess ssh.Session, u *store.User, key *store.SSHKey, cmd []string) int {
	ctx := sess.Context()
	stderr := sess.Stderr()
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "frg: "+format+"\n", a...)
		return 1
	}
	switch cmd[0] {
	case "git-lfs-authenticate":
		return s.lfsAuthenticate(sess, u, key, cmd)
	case "git-lfs-transfer":
		// the pure-SSH LFS protocol; the client falls back to HTTP via
		// git-lfs-authenticate when this fails
		return fail("git-lfs-transfer is not supported, use git-lfs-authenticate")
	}
	if len(cmd) != 2 {
		return fail("invalid git command")
	}
	service := cmd[0]
	var need store.Access
	switch service {
	case "git-upload-pack", "git-upload-archive":
		need = store.AccessRead
	case "git-receive-pack":
		if key != nil && !key.AllowsGitWrite() {
			return fail("permission denied: this SSH key is read-only (pull/clone only)")
		}
		need = store.AccessWrite
	default:
		return fail("unsupported command %s", service)
	}
	full := strings.TrimSuffix(strings.Trim(cmd[1], "/'\" "), ".git")
	full, isWiki := cutWiki(full)
	r, _, err := s.F.ResolveRepo(ctx, u, full, need)
	if errors.Is(err, store.ErrNotFound) && service == "git-receive-pack" && u != nil && !isWiki {
		// push-to-create: pushing to a missing repo you could own creates it (private by default)
		owner, name, _ := strings.Cut(full, "/")
		r, err = s.F.CreateRepo(ctx, u, owner, name, "", true)
		if err == nil {
			fmt.Fprintf(stderr, "frg: created private repository %s\n", r.FullName())
		}
	}
	if err != nil {
		if errors.Is(err, forge.ErrForbidden) && !errors.Is(err, forge.ErrArchived) {
			return fail("permission denied for %s", full)
		}
		if errors.Is(err, store.ErrNotFound) {
			return fail("repository %s not found", full)
		}
		return fail("%v", err)
	}
	path := s.F.RepoPath(r)
	if service == "git-receive-pack" && r.Mirror && !isWiki {
		return fail("%v", s.F.ReadOnlyError(ctx, r))
	}
	if isWiki {
		path = s.F.WikiPath(r)
		if service == "git-receive-pack" {
			if err := s.F.EnsureWiki(ctx, r); err != nil {
				return fail("%v", err)
			}
		} else if _, err := os.Stat(path); err != nil {
			return fail("the wiki of %s has no pages yet", r.FullName())
		}
	}
	release, err := s.F.AcquireGitSlot(ctx, forge.GitClient(u, 0, forge.ClientIP(sess.RemoteAddr().String())))
	if err != nil {
		return fail("%v", err)
	}
	defer release()
	args := []string{}
	var hookEnv []string
	var pu *forge.Push
	gitCtx := context.Context(ctx)
	var cancelGit context.CancelFunc
	if service == "git-receive-pack" {
		if pu, err = s.F.BeginPush(ctx, u, r, isWiki); err != nil {
			return fail("%v", err)
		}
		// refs/pull/* and refs/replace/* are blocked; refuse client updates to them.
		args = append(args, "-c", "receive.hideRefs=refs/pull", "-c", "receive.hideRefs=refs/replace")
		if s.F.Cfg.Git.MaxPackMB > 0 {
			args = append(args, "-c", fmt.Sprintf("receive.maxInputSize=%dm", s.F.Cfg.Git.MaxPackMB))
		}
		for _, kv := range pu.Config {
			args = append(args, "-c", kv)
		}
		hookEnv = pu.Env
		// Some clients hang up as soon as they have the result, which is
		// before the post-receive hook runs: don't kill git on client EOF, but
		// still bound total push lifetime so stalled clients cannot pin git slots.
		gitCtx = context.WithoutCancel(ctx)
	}
	if s.F.Cfg.Git.TimeoutSeconds > 0 {
		gitCtx, cancelGit = context.WithTimeout(gitCtx, time.Duration(s.F.Cfg.Git.TimeoutSeconds)*time.Second)
		defer cancelGit()
	}
	args = append(args, strings.TrimPrefix(service, "git-"), path)
	c := exec.CommandContext(gitCtx, "git", args...)
	c.Stdin, c.Stdout, c.Stderr = sess, sess, stderr
	c.Env = append(append(gitx.CleanEnv(), "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1"), hookEnv...)
	for _, e := range sess.Environ() {
		if strings.HasPrefix(e, "GIT_PROTOCOL=") {
			c.Env = append(c.Env, e)
		}
	}
	err = c.Run()
	if pu != nil {
		if ups := pu.Finish(); len(ups) > 0 && !isWiki {
			s.printPushHints(stderr, r, ups)
		}
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return 1
	}
	return 0
}

func (s *Server) printPushHints(w io.Writer, r *store.Repo, ups []forge.RefUpdate) {
	ctx := context.Background()
	runs := 0
	for _, u := range ups {
		if rs, _ := s.F.Store.RunsForSHA(ctx, r.ID, u.New); len(rs) > 0 {
			runs += len(rs)
		}
	}
	if runs > 0 {
		fmt.Fprintf(w, "frg: %d pipeline run(s) started — watch with: %s ci runs %s\n", runs, s.F.Cfg.SSHCommand(), r.FullName())
	}
	for _, u := range ups {
		if strings.HasPrefix(u.Ref, "refs/heads/") && u.Old == "0000000000000000000000000000000000000000" {
			br := strings.TrimPrefix(u.Ref, "refs/heads/")
			if br != r.DefaultBranch {
				fmt.Fprintf(w, "frg: open a pull request: %s pr create %s %s\n", s.F.Cfg.SSHCommand(), r.FullName(), br)
			}
		}
	}
}

// sessionProfile detects the colour profile and dark/light background from the
// client's TERM and environment. We deliberately do not query the terminal
// (OSC 11): clients that never answer (tmux, mosh, scripts) would block the
// session. Clients can hint a light theme with `ssh -o SetEnv=FRG_THEME=light`
// or COLORFGBG.
func sessionProfile(sess ssh.Session) (colorprofile.Profile, bool) {
	pty, _, _ := sess.Pty()
	env := sshEnviron(append(sess.Environ(), "TERM="+pty.Term))
	dark := envDarkBackground(env)
	return envColorProfile(pty.Term, env), dark
}

func envColorProfile(term string, env sshEnviron) colorprofile.Profile {
	if term == "" || term == "dumb" {
		return colorprofile.Ascii
	}
	prof := colorprofile.Env(env)
	// colorprofile.Env ignores COLORTERM when TERM starts with "tmux" because
	// local sessions can shell out to `tmux info`; over SSH an explicit
	// COLORTERM=truecolor/24bit is the client's signal that tmux supports RGB.
	if prof == colorprofile.ANSI256 && !strings.HasPrefix(term, "screen") {
		if noColor, _ := strconv.ParseBool(env.Getenv("NO_COLOR")); !noColor {
			switch strings.ToLower(env.Getenv("COLORTERM")) {
			case "truecolor", "24bit", "yes", "true":
				return colorprofile.TrueColor
			}
		}
	}
	return prof
}

func envDarkBackground(env sshEnviron) bool {
	t := env.Getenv("FRG_THEME")
	if t == "" {
		t = env.Getenv("FORGE_THEME")
	}
	if t == "light" {
		return false
	}
	if t == "" {
		if fgbg := env.Getenv("COLORFGBG"); fgbg != "" {
			parts := strings.Split(fgbg, ";")
			if bg := parts[len(parts)-1]; bg == "7" || bg == "15" {
				return false
			}
		}
	}
	return true
}

type sshEnviron []string

func (e sshEnviron) Environ() []string { return e }
func (e sshEnviron) Getenv(k string) string {
	for i := len(e) - 1; i >= 0; i-- {
		if strings.HasPrefix(e[i], k+"=") {
			return e[i][len(k)+1:]
		}
	}
	return ""
}

// lfsAuthenticate implements `git-lfs-authenticate <repo> <download|upload>`:
// it tells git-lfs where the LFS API is and hands out a short-lived token,
// so LFS works with nothing but the SSH key.
func (s *Server) lfsAuthenticate(sess ssh.Session, u *store.User, key *store.SSHKey, cmd []string) int {
	ctx := sess.Context()
	fail := func(format string, a ...any) int {
		fmt.Fprintf(sess.Stderr(), "frg: "+format+"\n", a...)
		return 1
	}
	if len(cmd) < 3 || (cmd[2] != "download" && cmd[2] != "upload") {
		return fail("usage: git-lfs-authenticate <repo> download|upload")
	}
	write := cmd[2] == "upload"
	if write && key != nil && !key.AllowsGitWrite() {
		return fail("permission denied: this SSH key is read-only (pull/clone only)")
	}
	need := store.AccessRead
	if write {
		need = store.AccessWrite
	}
	full := strings.Trim(cmd[1], "/'\" ")
	r, _, err := s.F.ResolveRepo(ctx, u, full, need)
	if err != nil {
		if errors.Is(err, forge.ErrForbidden) && !errors.Is(err, forge.ErrArchived) {
			return fail("permission denied for %s", full)
		}
		if errors.Is(err, forge.ErrArchived) {
			return fail("%v", err)
		}
		return fail("repository %s not found", full)
	}
	if write && r.Mirror {
		return fail("%v", s.F.ReadOnlyError(ctx, r))
	}
	if write && !r.LFS {
		return fail("Git LFS is not enabled for %s; enable it in the repository settings or with: %s repo edit --lfs true %s",
			r.FullName(), s.F.Cfg.SSHCommand(), r.FullName())
	}
	const ttl = time.Hour
	resp := map[string]any{"href": s.F.Cfg.HTTP.PublicURL + "/" + r.FullName() + ".git/info/lfs", "expires_in": int(ttl.Seconds())}
	if u != nil {
		resp["header"] = map[string]string{"Authorization": "Bearer " + s.F.LFSToken(u.ID, r.ID, write, time.Now().Add(ttl))}
	}
	b, _ := json.Marshal(resp)
	sess.Write(append(b, '\n'))
	return 0
}

// cutWiki splits "owner/name.wiki" (the wiki repository) into "owner/name".
func cutWiki(full string) (string, bool) {
	if len(full) > 5 && strings.EqualFold(full[len(full)-5:], ".wiki") {
		return full[:len(full)-5], true
	}
	return full, false
}
