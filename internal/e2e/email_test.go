package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/web"
	"github.com/rs/zerolog"
	gossh "golang.org/x/crypto/ssh"
)

func newWebHandler(t *testing.T, f *forge.Forge) http.Handler {
	t.Helper()
	return web.New(f).Handler()
}

func storeWebSignIn(uid, keyID int64) store.WebSignIn {
	return store.WebSignIn{UserID: uid, KeyID: keyID, Method: "ssh"}
}

type e2eSMTPMessage struct {
	From string
	To   []string
	Data string
}

type e2eMockSMTP struct {
	ln   net.Listener
	mu   sync.Mutex
	msgs []e2eSMTPMessage
	wg   sync.WaitGroup
}

func startE2ESMTP(t *testing.T) (*e2eMockSMTP, string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &e2eMockSMTP{ln: ln}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func(conn net.Conn) {
				defer s.wg.Done()
				defer conn.Close()
				r := bufio.NewReader(conn)
				w := bufio.NewWriter(conn)
				say := func(l string) { w.WriteString(l + "\r\n"); w.Flush() }
				say("220 e2e.local ESMTP")
				var cur e2eSMTPMessage
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					up := strings.ToUpper(line)
					switch {
					case strings.HasPrefix(up, "EHLO"), strings.HasPrefix(up, "HELO"):
						say("250 e2e.local")
					case strings.HasPrefix(up, "MAIL FROM:"):
						cur.From = strings.Trim(strings.TrimSpace(line[len("MAIL FROM:"):]), "<>")
						say("250 OK")
					case strings.HasPrefix(up, "RCPT TO:"):
						cur.To = append(cur.To, strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>"))
						say("250 OK")
					case up == "DATA":
						say("354 go ahead")
						var buf strings.Builder
						for {
							dl, err := r.ReadString('\n')
							if err != nil {
								return
							}
							if dl == ".\r\n" || dl == ".\n" {
								break
							}
							buf.WriteString(dl)
						}
						cur.Data = buf.String()
						s.mu.Lock()
						s.msgs = append(s.msgs, cur)
						s.mu.Unlock()
						cur = e2eSMTPMessage{}
						say("250 OK")
					case up == "QUIT":
						say("221 Bye")
						return
					default:
						say("250 OK")
					}
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		s.wg.Wait()
	})
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return s, host, port
}

func (s *e2eMockSMTP) messages() []e2eSMTPMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]e2eSMTPMessage, len(s.msgs))
	copy(out, s.msgs)
	return out
}

func TestEmailNotificationsE2E(t *testing.T) {
	t.Parallel()

	smtpSrv, host, port := startE2ESMTP(t)

	cfg := config.Default()
	cfg.Name = "frg-e2e"
	cfg.DataDir = t.TempDir()
	cfg.Web.Enabled = true
	cfg.SMTP.Enabled = true
	cfg.SMTP.Host = host
	cfg.SMTP.Port = port
	cfg.SMTP.From = "frg-e2e <noreply@example.com>"
	cfg.SMTP.TLS = "none"

	f, err := forge.New(cfg, zerolog.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(web.New(f).Handler())
	t.Cleanup(httpSrv.Close)
	f.Cfg.HTTP.PublicURL = httpSrv.URL

	ctx := context.Background()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	adminTok, _ := f.Store.CreateAccessToken(ctx, admin.ID, "t")
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	bobTok, _ := f.Store.CreateAccessToken(ctx, bob.ID, "t")
	carol, err := f.Store.CreateUser(ctx, "carol", false, false)
	if err != nil {
		t.Fatal(err)
	}

	apiCall := func(method, path, tok string, body any) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, httpSrv.URL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	// 1. Bob opts into email notifications via REST API PATCH /api/v1/user
	code, respBody := apiCall("PATCH", "/api/v1/user", bobTok, map[string]any{
		"full_name":           "Bob Builder",
		"email":               "bob@example.com",
		"email_notifications": true,
	})
	if code != 200 || !strings.Contains(string(respBody), `"email_notifications": true`) {
		t.Fatalf("PATCH /api/v1/user: %d %s", code, respBody)
	}

	// 2. Carol configures email via SSH CLI but turns notifications off
	var cliOut bytes.Buffer
	cli := &sshd.CLI{F: f, User: carol, Out: &cliOut, Err: &cliOut, Ctx: ctx}
	if rc := cli.Run([]string{"user", "profile", "--email", "carol@example.com", "--email-notifications", "on"}); rc != 0 {
		t.Fatalf("cli profile on: %d %s", rc, cliOut.String())
	}
	cliOut.Reset()
	if rc := cli.Run([]string{"notifications", "email", "off"}); rc != 0 || !strings.Contains(cliOut.String(), "off") {
		t.Fatalf("cli notifications email off: %d %s", rc, cliOut.String())
	}

	// 3. Admin updates profile + checkbox via Web UI
	signer, _ := newKey(t, t.TempDir(), "admin")
	if err := f.AddKey(ctx, admin, string(gossh.MarshalAuthorizedKey(signer.PublicKey()))); err != nil {
		t.Fatal(err)
	}
	keys, _ := f.Store.SSHKeys(ctx, admin.ID)
	sessTok, err := f.Store.OpenWebSession(ctx, storeWebSignIn(admin.ID, keys[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"do":                  {"profile"},
		"full_name":           {"Site Admin"},
		"email":               {"admin@example.com"},
		"email_notifications": {"1"},
	}
	wreq, _ := http.NewRequest("POST", httpSrv.URL+"/-/account", strings.NewReader(form.Encode()))
	wreq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wreq.AddCookie(&http.Cookie{Name: "frg_session", Value: sessTok})
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	wresp, err := client.Do(wreq)
	if err != nil {
		t.Fatal(err)
	}
	wresp.Body.Close()
	if wresp.StatusCode != http.StatusSeeOther {
		t.Fatalf("web account save: status=%d", wresp.StatusCode)
	}
	reloadedAdmin, _ := f.Store.UserByID(ctx, admin.ID)
	if !reloadedAdmin.EmailNotifications || reloadedAdmin.Email != "admin@example.com" {
		t.Fatalf("admin profile not saved: %+v", reloadedAdmin)
	}

	// 4. Create repo, Bob and Carol watch it, Admin creates an issue -> Bob gets email, Carol does not.
	if code, b := apiCall("POST", "/api/v1/repos", adminTok, map[string]any{"name": "demo"}); code != 201 {
		t.Fatalf("create repo: %d %s", code, b)
	}
	rp, _ := f.Store.RepoByName(ctx, "admin", "demo")
	if err := f.WatchRepo(ctx, bob, rp, true); err != nil {
		t.Fatal(err)
	}
	if err := f.WatchRepo(ctx, carol, rp, true); err != nil {
		t.Fatal(err)
	}
	if code, b := apiCall("POST", "/api/v1/repos/admin/demo/issues", adminTok, map[string]any{"title": "Ship release", "body": "Ready"}); code != 201 {
		t.Fatalf("create issue: %d %s", code, b)
	}

	// Close forge to drain outbound email queue cleanly.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	msgs := smtpSrv.messages()
	if len(msgs) != 1 {
		t.Fatalf("got %d emails, want 1: %+v", len(msgs), msgs)
	}
	if len(msgs[0].To) != 1 || msgs[0].To[0] != "bob@example.com" {
		t.Errorf("recipient = %v, want [bob@example.com]", msgs[0].To)
	}
	if !strings.Contains(msgs[0].Data, "Subject: [frg-e2e] admin/demo: admin opened issue #1: Ship release\r\n") {
		t.Errorf("unexpected subject:\n%s", msgs[0].Data)
	}
	if !strings.Contains(msgs[0].Data, "View: "+httpSrv.URL+"/admin/demo/issues/1\r\n") {
		t.Errorf("missing direct web link:\n%s", msgs[0].Data)
	}
}
