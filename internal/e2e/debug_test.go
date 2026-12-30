package e2e

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/runner"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
	gossh "golang.org/x/crypto/ssh"
)

func TestInteractiveJobDebugE2E(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.SSH.Listen = freePort(t)
	cfg.SSH.PublicAddr = cfg.SSH.Listen
	cfg.Web.Enabled = true
	cfg.CI.StaleSeconds = 30
	cfg.CI.AllowDebug = true
	cfg.CI.DebugMaxMinutes = 5
	cfg.CI.DebugMaxSessions = 2
	cfg.CI.RunnerRepos = map[string][]string{
		"dbg-runner": {"admin/dbg"},
	}

	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	f.DebugRendezvousTimeout = 10 * time.Second

	httpSrv := httptest.NewServer(web.New(f).Handler())
	cfg.HTTP.PublicURL = httpSrv.URL
	t.Cleanup(func() { httpSrv.Close(); f.Close() })

	sshSrv, err := sshd.New(f)
	if err != nil {
		t.Fatal(err)
	}
	go sshSrv.ListenAndServe()
	t.Cleanup(func() { sshSrv.Shutdown(context.Background()) })

	// Wait for SSH listener.
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", cfg.SSH.Listen); err == nil {
			c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	ctx := context.Background()
	keysDir := t.TempDir()
	adminSigner, _ := newKey(t, keysDir, "id_admin")
	writerSigner, _ := newKey(t, keysDir, "id_writer")
	readerSigner, _ := newKey(t, keysDir, "id_reader")

	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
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
	for _, pair := range []struct {
		u *store.User
		s gossh.Signer
	}{{admin, adminSigner}, {writer, writerSigner}, {reader, readerSigner}} {
		if err := f.AddKey(ctx, pair.u, string(gossh.MarshalAuthorizedKey(pair.s.PublicKey()))); err != nil {
			t.Fatal(err)
		}
	}

	adminTok, err := f.Store.CreateAccessToken(ctx, admin.ID, "admin-tok")
	if err != nil {
		t.Fatal(err)
	}

	repo, err := f.CreateRepo(ctx, admin, "admin", "dbg", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, repo, writer.Name, "write"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, repo, reader.Name, "read"); err != nil {
		t.Fatal(err)
	}
	if err := f.SetRepoSecret(ctx, admin, repo, "TOP_SECRET", "super-secret-val", nil); err != nil {
		t.Fatal(err)
	}

	// Start a shell runner with fast heartbeat so debug sessions attach quickly.
	rTok, err := f.Store.CreateRunner(ctx, "dbg-runner", []string{"shell"})
	if err != nil {
		t.Fatal(err)
	}
	rn, err := runner.New(runner.Config{
		Server:            httpSrv.URL,
		Token:             rTok,
		Executor:          "shell",
		Concurrency:       4,
		WorkDir:           t.TempDir(),
		HeartbeatInterval: 150 * time.Millisecond,
	}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	rCtx, rCancel := context.WithCancel(ctx)
	rDone := make(chan struct{})
	go func() { rn.Run(rCtx); close(rDone) }()
	t.Cleanup(func() { rCancel(); <-rDone })

	// Push pipeline with two long-running jobs: one plain, one with secrets.
	pipeYAML := `name: dbg
on: {push: {}}
jobs:
  plain:
    image: alpine:3
    steps:
      - name: hold
        run: |
          echo "plain-ready"
          sleep 120
  with_secret:
    image: alpine:3
    secrets: [TOP_SECRET]
    steps:
      - name: hold
        run: |
          echo "secret-ready"
          sleep 120
`
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, ".frg.yml"), []byte(pipeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-q", "-m", "add debug pipeline")
	remote := strings.Replace(httpSrv.URL, "http://", "http://admin:"+adminTok+"@", 1) + "/admin/dbg.git"
	git(t, work, "remote", "add", "origin", remote)
	git(t, work, "push", "-q", "origin", "main")

	// Wait until both jobs are running and have logged their ready marker.
	var run *store.Run
	var plainJob, secretJob *store.Job
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		runs, _ := f.Store.Runs(ctx, repo.ID, 5)
		if len(runs) > 0 {
			run = runs[0]
			jobs, _ := f.Store.Jobs(ctx, run.ID)
			for _, j := range jobs {
				if j.Status == store.StatusRunning {
					b, _ := f.Logs.Read(j.ID)
					if j.Key == "plain" && strings.Contains(string(b), "plain-ready") {
						plainJob = j
					}
					if j.Key == "with_secret" && strings.Contains(string(b), "secret-ready") {
						secretJob = j
					}
				}
			}
			if plainJob != nil && secretJob != nil {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if plainJob == nil || secretJob == nil {
		t.Fatalf("timed out waiting for jobs to start: plain=%v secret=%v", plainJob, secretJob)
	}

	dialSSH := func(signer gossh.Signer) *gossh.Client {
		t.Helper()
		c, err := gossh.Dial("tcp", cfg.SSH.Listen, &gossh.ClientConfig{
			User:            "git",
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("ssh dial: %v", err)
		}
		return c
	}

	runDebugSSH := func(signer gossh.Signer, cmd, stdinData string) (string, string, error) {
		t.Helper()
		c := dialSSH(signer)
		defer c.Close()
		s, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var stdout, stderr bytes.Buffer
		s.Stdout = &stdout
		s.Stderr = &stderr
		stdin, err := s.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(cmd); err != nil {
			t.Fatal(err)
		}
		if stdinData != "" {
			_, _ = io.WriteString(stdin, stdinData)
		}
		_ = stdin.Close()
		err = s.Wait()
		return stdout.String(), stderr.String(), err
	}

	// 1. Reader is rejected over SSH.
	if _, stderr, err := runDebugSSH(readerSigner, fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, plainJob.ID), ""); err == nil || !strings.Contains(stderr, "permission denied") {
		t.Fatalf("reader should be denied: err=%v stderr=%q", err, stderr)
	}

	// 2. Writer succeeds on plain secret-free job via SSH (pipe mode): send pwd, echo, exit.
	stdout, stderr, err := runDebugSSH(writerSigner, fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, plainJob.ID), "pwd\necho hello-debug\nexit\n")
	if err != nil {
		t.Fatalf("writer plain debug failed: %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if !strings.Contains(stdout, fmt.Sprintf("job-%d-", plainJob.ID)) || !strings.Contains(stdout, "hello-debug") {
		t.Errorf("unexpected debug output: %q", stdout)
	}

	// 3. Writer is REJECTED on job requesting secrets; admin SUCCEEDS with PTY, resize & exit code propagation.
	if _, stderr, err := runDebugSSH(writerSigner, fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, secretJob.ID), ""); err == nil || !strings.Contains(stderr, "permission denied") {
		t.Fatalf("writer should be rejected on secret job: err=%v stderr=%q", err, stderr)
	}
	{
		c := dialSSH(adminSigner)
		defer c.Close()
		s, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var ptyOut syncBuf
		var ptyErr bytes.Buffer
		s.Stdout = &ptyOut
		s.Stderr = &ptyErr
		if err := s.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			t.Fatal(err)
		}
		stdin, err := s.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, secretJob.ID)); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(stdin, "echo pty-ok-$TERM\n")
		waitUntil := time.Now().Add(5 * time.Second)
		for time.Now().Before(waitUntil) && !strings.Contains(ptyOut.String(), "pty-ok-xterm-256color") {
			time.Sleep(50 * time.Millisecond)
		}
		if !strings.Contains(ptyOut.String(), "pty-ok-xterm-256color") {
			t.Fatalf("admin PTY debug never echoed TERM: stdout=%q stderr=%q", ptyOut.String(), ptyErr.String())
		}
		if err := s.WindowChange(32, 100); err != nil {
			t.Fatalf("WindowChange: %v", err)
		}
		_, _ = io.WriteString(stdin, "exit 7\n")
		_ = stdin.Close()
		err = s.Wait()
		var exitErr *gossh.ExitError
		if ee, ok := err.(*gossh.ExitError); !ok || ee.ExitStatus() != 7 {
			t.Fatalf("expected exit status 7, got %v (%v)", err, exitErr)
		}
	}

	// 4. Verify audit events were recorded for start AND end.
	evs, err := f.Store.RepoEvents(ctx, repo.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	sawStart, sawEnd := false, false
	for _, ev := range evs {
		if strings.Contains(ev.Summary, "started debug session on job") {
			sawStart = true
		}
		if strings.Contains(ev.Summary, "ended debug session on job") {
			sawEnd = true
		}
	}
	if !sawStart || !sawEnd {
		t.Errorf("expected both start and end debug audit events (start=%v end=%v): %+v", sawStart, sawEnd, evs)
	}

	// 5. Verify HTTP REST API without Upgrade header returns 426 Upgrade Required.
	apiPath := fmt.Sprintf("/api/v1/repos/admin/dbg/runs/%d/jobs/%d/debug", run.Number, plainJob.ID)
	req, _ := http.NewRequest("POST", httpSrv.URL+apiPath, nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired || !strings.Contains(string(bodyBytes), "ci debug admin/dbg") {
		t.Fatalf("expected 426 with ssh hint, got %d: %s", resp.StatusCode, bodyBytes)
	}

	// 6. Verify HTTP REST API Upgrade: frg-debug works end-to-end!
	u, _ := url.Parse(httpSrv.URL)
	rawConn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	_, err = fmt.Fprintf(rawConn, "POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: %s\r\nContent-Length: 0\r\n\r\n",
		apiPath, u.Host, adminTok, ci.DebugUpgradeProtocol)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(rawConn)
	dummyReq, _ := http.NewRequest("POST", httpSrv.URL+apiPath, nil)
	upResp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		t.Fatal(err)
	}
	if upResp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(upResp.Header.Get("Upgrade"), ci.DebugUpgradeProtocol) {
		t.Fatalf("expected 101 Switching Protocols, got %s", upResp.Status)
	}
	if err := ci.WriteDebugData(rawConn, []byte("echo api-debug-ok\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	if err := ci.WriteDebugFrame(rawConn, ci.DebugFrameEOF, nil); err != nil {
		t.Fatal(err)
	}
	var apiOut bytes.Buffer
	gotExit := -1
	for {
		typ, payload, err := ci.ReadDebugFrame(br)
		if err != nil {
			t.Fatalf("read debug frame: %v", err)
		}
		if typ == ci.DebugFrameData {
			apiOut.Write(payload)
		} else if typ == ci.DebugFrameExit {
			gotExit, err = ci.ParseDebugExit(payload)
			if err != nil {
				t.Fatal(err)
			}
			break
		} else if typ == ci.DebugFrameError {
			t.Fatalf("unexpected error frame: %s", payload)
		}
	}
	if gotExit != 0 || !strings.Contains(apiOut.String(), "api-debug-ok") {
		t.Fatalf("api upgrade debug: exit=%d out=%q", gotExit, apiOut.String())
	}

	// 7. Verify Web UI shows the debug command hint to authorized users and hides it for anonymous/disabled.
	webEnv := &env{t: t, f: f, srv: httpSrv}
	brClient := webEnv.signIn(t, admin)
	runPagePath := fmt.Sprintf("/admin/dbg/runs/%d?job=%d", run.Number, plainJob.ID)
	code, pageHTML, _ := brClient.get(runPagePath)
	if code != 200 {
		t.Fatalf("web UI run page: status %d", code)
	}
	wantHint := fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, plainJob.ID)
	if !strings.Contains(pageHTML, wantHint) {
		t.Errorf("web UI run page missing debug hint %q", wantHint)
	}
	anonResp, err := http.Get(httpSrv.URL + runPagePath)
	if err != nil {
		t.Fatal(err)
	}
	anonHTML, _ := io.ReadAll(anonResp.Body)
	anonResp.Body.Close()
	if strings.Contains(string(anonHTML), wantHint) {
		t.Errorf("anonymous web UI run page should not show debug hint")
	}

	// 8. Verify max concurrent sessions limit (set to 1) while a session is open.
	f.Cfg.CI.DebugMaxSessions = 1
	c1 := dialSSH(adminSigner)
	defer c1.Close()
	s1, err := c1.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	var s1Out syncBuf
	s1.Stdout = &s1Out
	s1In, _ := s1.StdinPipe()
	if err := s1.Start(fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, plainJob.ID)); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(s1In, "echo session-one-alive\n")
	waitUntil := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitUntil) && !strings.Contains(s1Out.String(), "session-one-alive") {
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(s1Out.String(), "session-one-alive") {
		t.Fatalf("first concurrent session never became alive: %q", s1Out.String())
	}
	if _, stderr, err := runDebugSSH(adminSigner, fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, plainJob.ID), ""); err == nil || !strings.Contains(stderr, "maximum concurrent debug sessions") {
		t.Fatalf("second session should hit limit: err=%v stderr=%q", err, stderr)
	}
	_, _ = io.WriteString(s1In, "exit 0\n")
	_ = s1In.Close()
	if err := s1.Wait(); err != nil {
		t.Fatalf("first session clean exit: %v", err)
	}

	// 9. Verify DebugMaxDuration timeout ends an idle debug session promptly.
	f.Cfg.CI.DebugMaxSessions = 2
	f.DebugMaxDuration = 600 * time.Millisecond
	cTimeout := dialSSH(adminSigner)
	defer cTimeout.Close()
	sTimeout, err := cTimeout.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sTimeout.Close()
	var timeoutErr bytes.Buffer
	sTimeout.Stderr = &timeoutErr
	stIn, _ := sTimeout.StdinPipe()
	if err := sTimeout.Start(fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, plainJob.ID)); err != nil {
		t.Fatal(err)
	}
	doneTimeout := make(chan error, 1)
	go func() { doneTimeout <- sTimeout.Wait() }()
	select {
	case err := <-doneTimeout:
		_ = stIn.Close()
		if err == nil || !strings.Contains(timeoutErr.String(), "timed out") {
			t.Fatalf("expected timeout error, got err=%v stderr=%q", err, timeoutErr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("debug session did not terminate on DebugMaxDuration timeout")
	}

	// 10. Verify cancelling the run terminates an active debug session cleanly.
	f.DebugMaxDuration = 5 * time.Minute
	cCancel := dialSSH(adminSigner)
	defer cCancel.Close()
	sCancel, err := cCancel.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sCancel.Close()
	var cancelOut syncBuf
	sCancel.Stdout = &cancelOut
	scIn, _ := sCancel.StdinPipe()
	if err := sCancel.Start(fmt.Sprintf("ci debug admin/dbg %d %d", run.Number, plainJob.ID)); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(scIn, "echo before-cancel\n")
	waitUntil = time.Now().Add(5 * time.Second)
	for time.Now().Before(waitUntil) && !strings.Contains(cancelOut.String(), "before-cancel") {
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(cancelOut.String(), "before-cancel") {
		t.Fatalf("session never became alive before cancel: %q", cancelOut.String())
	}
	if err := f.CancelRun(ctx, admin, repo, run); err != nil {
		t.Fatal(err)
	}
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- sCancel.Wait() }()
	select {
	case <-cancelDone:
		_ = scIn.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("debug session did not terminate when job was cancelled")
	}
}
