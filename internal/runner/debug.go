package runner

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

const maxDebugPerJob = 2

// debugProcess represents a running interactive debug shell inside a job's
// execution environment (container or workspace).
type debugProcess struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	pty    bool
	resize func(cols, rows int) error
	wait   func() (int, error)
	kill   func()
}

type debugExecutor interface {
	DebugExec(ctx context.Context, req ci.DebugSessionRequest) (*debugProcess, error)
}

func startPipes(c *exec.Cmd) (*debugProcess, error) {
	killTree(c)
	c.WaitDelay = 5 * time.Second
	stdin, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	c.Stdout = pw
	c.Stderr = pw
	if err := c.Start(); err != nil {
		stdin.Close()
		pr.Close()
		pw.Close()
		return nil, err
	}
	pw.Close() // child owns the write end now so pr returns EOF on exit

	var killOnce sync.Once
	kill := func() {
		killOnce.Do(func() {
			stdin.Close()
			if c.Cancel != nil {
				_ = c.Cancel()
			} else if c.Process != nil {
				_ = c.Process.Kill()
			}
			pr.Close()
		})
	}
	return &debugProcess{
		stdin:  stdin,
		stdout: pr,
		wait: func() (int, error) {
			return exitCode(c.Wait())
		},
		kill: kill,
	}, nil
}

// jobDebugManager coordinates interactive debug sessions attached to a single
// running job, ensuring bounded concurrency and immediate cleanup on job end.
type jobDebugManager struct {
	r      *Runner
	job    *ci.JobPayload
	mu     sync.Mutex
	ex     debugExecutor
	closed bool
	active map[string]context.CancelFunc
	seen   map[string]bool
	wg     sync.WaitGroup
}

func newJobDebugManager(r *Runner, job *ci.JobPayload) *jobDebugManager {
	return &jobDebugManager{
		r:      r,
		job:    job,
		active: map[string]context.CancelFunc{},
		seen:   map[string]bool{},
	}
}

func (m *jobDebugManager) SetExecutor(ex debugExecutor) {
	m.mu.Lock()
	if !m.closed {
		m.ex = ex
	}
	m.mu.Unlock()
}

// Start launches an outbound debug session for req if the job environment is
// ready and limits allow it. Duplicate session IDs are ignored.
func (m *jobDebugManager) Start(parent context.Context, req ci.DebugSessionRequest) {
	if req.ID == "" {
		return
	}
	m.mu.Lock()
	if m.closed || m.ex == nil || m.seen[req.ID] {
		m.mu.Unlock()
		return
	}
	if len(m.active) >= maxDebugPerJob {
		m.mu.Unlock()
		return
	}
	ex := m.ex
	sessCtx, cancel := context.WithCancel(parent)
	m.seen[req.ID] = true
	m.active[req.ID] = cancel
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer func() {
			cancel()
			m.mu.Lock()
			delete(m.active, req.ID)
			m.mu.Unlock()
		}()
		m.runSession(sessCtx, ex, req)
	}()
}

// Close cancels all active debug sessions for this job and waits for them to
// terminate cleanly before the workspace or container is removed.
func (m *jobDebugManager) Close() {
	m.mu.Lock()
	m.closed = true
	m.ex = nil
	cancels := make([]context.CancelFunc, 0, len(m.active))
	for _, c := range m.active {
		cancels = append(cancels, c)
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	m.wg.Wait()
}

func (m *jobDebugManager) runSession(ctx context.Context, ex debugExecutor, req ci.DebugSessionRequest) {
	log := m.r.log.With().Int64("job", m.job.JobID).Str("debug_session", req.ID).Logger()
	conn, err := m.r.dialDebug(ctx, m.job, req.ID)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn().Err(err).Msg("debug attach failed")
		}
		return
	}
	defer conn.Close()

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopConn := context.AfterFunc(sessCtx, func() { _ = conn.Close() })
	defer stopConn()

	proc, err := ex.DebugExec(sessCtx, req)
	if err != nil {
		log.Warn().Err(err).Msg("failed to start debug shell")
		_ = ci.WriteDebugError(conn, "failed to start debug shell: "+err.Error())
		return
	}
	defer proc.kill()
	stopProc := context.AfterFunc(sessCtx, proc.kill)
	defer stopProc()

	log.Info().Bool("pty", req.PTY).Msg("debug session attached")
	var writeMu sync.Mutex
	writeFrame := func(typ byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return ci.WriteDebugFrame(conn, typ, payload)
	}
	writeData := func(data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return ci.WriteDebugData(conn, data)
	}
	writeExit := func(code int) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return ci.WriteDebugExit(conn, code)
	}

	// Stream shell output -> server.
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		buf := make([]byte, 32<<10)
		for {
			n, rerr := proc.stdout.Read(buf)
			if n > 0 {
				if werr := writeData(buf[:n]); werr != nil {
					cancel()
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	// Stream server input/resize -> shell.
	go func() {
		for {
			typ, payload, rerr := ci.ReadDebugFrame(conn)
			if rerr != nil {
				cancel()
				return
			}
			switch typ {
			case ci.DebugFrameData:
				if len(payload) > 0 {
					if _, werr := proc.stdin.Write(payload); werr != nil {
						return
					}
				}
			case ci.DebugFrameResize:
				if proc.resize != nil {
					if cols, rows, perr := ci.ParseDebugResize(payload); perr == nil {
						_ = proc.resize(cols, rows)
					}
				}
			case ci.DebugFrameEOF:
				if proc.pty {
					_, _ = proc.stdin.Write([]byte{0x04}) // Ctrl-D
				} else {
					_ = proc.stdin.Close()
				}
			}
		}
	}()

	code, waitErr := proc.wait()
	// Drain any remaining buffered output before sending the exit frame.
	select {
	case <-stdoutDone:
	case <-time.After(2 * time.Second):
		proc.kill()
		<-stdoutDone
	}
	if waitErr != nil && sessCtx.Err() == nil {
		_ = writeFrame(ci.DebugFrameError, []byte(waitErr.Error()))
	} else if sessCtx.Err() == nil {
		_ = writeExit(code)
	}
	log.Info().Int("exit", code).Msg("debug session ended")
}

// bufferedConn wraps a net.Conn with a bufio.Reader so any bytes buffered
// during HTTP/1.1 upgrade response parsing are not lost.
type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.br.Read(p) }

// dialDebug establishes an outbound HTTP/1.1 Upgrade connection to the server's
// runner debug rendezvous endpoint. No inbound port is required on the runner.
func (r *Runner) dialDebug(ctx context.Context, p *ci.JobPayload, sessionID string) (io.ReadWriteCloser, error) {
	u, err := url.Parse(r.cfg.Server)
	if err != nil {
		return nil, fmt.Errorf("parse server url: %w", err)
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	addr := net.JoinHostPort(host, port)
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	var conn net.Conn
	if u.Scheme == "https" {
		var tlsCfg *tls.Config
		if tr, ok := r.http.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			tlsCfg = tr.TLSClientConfig.Clone()
		} else {
			tlsCfg = &tls.Config{}
		}
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = host
		}
		td := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = td.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()

	if dl, has := ctx.Deadline(); has {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	}

	reqPath := strings.TrimRight(u.Path, "/") + fmt.Sprintf("/api/v1/runner/jobs/%d/debug/%s?attempt=%d", p.JobID, url.PathEscape(sessionID), p.Attempt)
	rawReq := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: %s\r\nContent-Length: 0\r\n\r\n",
		reqPath, u.Host, r.cfg.Token, ci.DebugUpgradeProtocol)
	if _, err := io.WriteString(conn, rawReq); err != nil {
		return nil, err
	}

	br := bufio.NewReader(conn)
	dummyReq, _ := http.NewRequest("POST", r.cfg.Server+reqPath, nil)
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		return nil, fmt.Errorf("read upgrade response: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(resp.Header.Get("Upgrade"), ci.DebugUpgradeProtocol) {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, fmt.Errorf("debug upgrade rejected: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	// Clear handshake deadline; session lifetime is managed by context cancellation.
	_ = conn.SetDeadline(time.Time{})
	ok = true
	return &bufferedConn{Conn: conn, br: br}, nil
}
