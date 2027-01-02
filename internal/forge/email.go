package forge

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

const (
	emailQueueCapacity = 256
	emailWorkerCount   = 2
	emailSendTimeout   = 15 * time.Second
	maxEmailSubject    = 200
)

type emailMessage struct {
	to      string
	subject string
	body    string
}

type emailNotifier struct {
	cfg         *config.Config
	log         zerolog.Logger
	sendTimeout time.Duration
	tlsConfig   *tls.Config // optional override for tests

	mu     sync.Mutex
	closed bool
	queue  chan emailMessage
	wg     sync.WaitGroup
}

func newEmailNotifier(cfg *config.Config, log zerolog.Logger) *emailNotifier {
	n := &emailNotifier{
		cfg:         cfg,
		log:         log,
		sendTimeout: emailSendTimeout,
		queue:       make(chan emailMessage, emailQueueCapacity),
	}
	for range emailWorkerCount {
		n.wg.Add(1)
		go n.worker()
	}
	return n
}

func (n *emailNotifier) enqueue(msg emailMessage) {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	select {
	case n.queue <- msg:
	default:
		n.log.Warn().Str("to", msg.to).Msg("email notification queue full; dropping message")
	}
	n.mu.Unlock()
}

// Close stops accepting new emails and waits briefly (up to 10s) for queued
// messages to drain so an unreachable SMTP server cannot stall server shutdown.
func (n *emailNotifier) Close() {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	n.closed = true
	close(n.queue)
	n.mu.Unlock()
	done := make(chan struct{})
	go func() {
		n.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		n.log.Warn().Msg("timed out draining outbound email queue during shutdown")
	}
}

func (n *emailNotifier) worker() {
	defer n.wg.Done()
	for msg := range n.queue {
		if err := n.send(msg); err != nil {
			n.log.Warn().Err(err).Str("to", msg.to).Msg("smtp notification delivery failed")
		}
	}
}

// sanitizeHeader strips CR, LF and NUL bytes to prevent SMTP header injection.
func sanitizeHeader(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, s)
}

func (n *emailNotifier) send(msg emailMessage) error {
	fromAddr, err := mail.ParseAddress(sanitizeHeader(n.cfg.SMTP.From))
	if err != nil {
		return fmt.Errorf("invalid smtp.from: %w", err)
	}
	rawTo := sanitizeHeader(strings.TrimSpace(msg.to))
	if rawTo == "" || rawTo != strings.TrimSpace(msg.to) {
		return errors.New("invalid recipient email address")
	}
	toAddr, err := mail.ParseAddress(rawTo)
	if err != nil {
		return fmt.Errorf("invalid recipient email: %w", err)
	}

	raw, err := formatEmailMessage(fromAddr, toAddr, msg.subject, msg.body, time.Now().UTC())
	if err != nil {
		return err
	}

	timeout := n.sendTimeout
	if timeout <= 0 {
		timeout = emailSendTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	host := n.cfg.SMTP.Host
	port := n.cfg.SMTP.Port
	if port == 0 {
		port = 587
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	tlsCfg := &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	}
	if n.tlsConfig != nil {
		tlsCfg = n.tlsConfig.Clone()
		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = host
		}
	}

	dialer := &net.Dialer{Timeout: timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	deadline := time.Now().Add(timeout)
	_ = rawConn.SetDeadline(deadline)

	var conn net.Conn = rawConn
	tlsMode := strings.ToLower(strings.TrimSpace(n.cfg.SMTP.TLS))
	if tlsMode == "" {
		tlsMode = "starttls"
	}
	if tlsMode == "tls" {
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			rawConn.Close()
			return fmt.Errorf("tls handshake: %w", err)
		}
		conn = tlsConn
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("smtp client: %w", err)
	}
	defer client.Close()

	if tlsMode == "starttls" {
		ok, _ := client.Extension("STARTTLS")
		if !ok {
			return errors.New("smtp server does not support STARTTLS")
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("starttls: %w", err)
		}
	}

	if n.cfg.SMTP.Username != "" {
		auth := smtp.PlainAuth("", n.cfg.SMTP.Username, n.cfg.SMTP.Password, host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}

	if err := client.Mail(sanitizeHeader(fromAddr.Address)); err != nil {
		return fmt.Errorf("MAIL FROM: %w", err)
	}
	if err := client.Rcpt(sanitizeHeader(toAddr.Address)); err != nil {
		return fmt.Errorf("RCPT TO: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("DATA: %w", err)
	}
	if _, err := w.Write(raw); err != nil {
		w.Close()
		return fmt.Errorf("write message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("close DATA: %w", err)
	}
	return client.Quit()
}

func formatEmailMessage(from, to *mail.Address, subject, body string, now time.Time) ([]byte, error) {
	subj := strings.TrimSpace(sanitizeHeader(subject))
	if len(subj) > maxEmailSubject {
		subj = cut(subj, maxEmailSubject)
	}
	encodedSubj := sanitizeHeader(mime.QEncoding.Encode("utf-8", subj))

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\n", sanitizeHeader(from.String()))
	fmt.Fprintf(&buf, "To: %s\r\n", sanitizeHeader(to.Address))
	fmt.Fprintf(&buf, "Subject: %s\r\n", encodedSubj)
	fmt.Fprintf(&buf, "Date: %s\r\n", now.Format(time.RFC1123Z))
	buf.WriteString("MIME-Version: 1.0\r\n")
	buf.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	buf.WriteString("Auto-Submitted: auto-generated\r\n")
	buf.WriteString("X-Auto-Response-Suppress: All\r\n")
	buf.WriteString("\r\n")

	normalizedBody := strings.ReplaceAll(body, "\r\n", "\n")
	normalizedBody = strings.ReplaceAll(normalizedBody, "\r", "\n")
	buf.WriteString(strings.ReplaceAll(normalizedBody, "\n", "\r\n"))
	if !strings.HasSuffix(normalizedBody, "\n") {
		buf.WriteString("\r\n")
	}
	return buf.Bytes(), nil
}

var eventNumRe = regexp.MustCompile(`#(\d+)`)

func eventWebLink(publicURL string, ev store.Event) string {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	if base == "" || ev.Repo == "" {
		return ""
	}
	repoURL := base + "/" + ev.Repo
	switch ev.Kind {
	case "pr", "review":
		if m := eventNumRe.FindStringSubmatch(ev.Summary); len(m) == 2 {
			return repoURL + "/pulls/" + m[1]
		}
		return repoURL + "/pulls"
	case "issue":
		if m := eventNumRe.FindStringSubmatch(ev.Summary); len(m) == 2 {
			return repoURL + "/issues/" + m[1]
		}
		return repoURL + "/issues"
	case "comment", "mention", "assign":
		if m := eventNumRe.FindStringSubmatch(ev.Summary); len(m) == 2 {
			if strings.Contains(ev.Summary, "PR #") {
				return repoURL + "/pulls/" + m[1]
			}
			return repoURL + "/issues/" + m[1]
		}
		return repoURL
	case "release":
		return repoURL + "/releases"
	case "wiki":
		return repoURL + "/wiki"
	case "pipeline":
		if m := eventNumRe.FindStringSubmatch(ev.Summary); len(m) == 2 {
			return repoURL + "/runs/" + m[1]
		}
		return repoURL + "/runs"
	default:
		return repoURL
	}
}

func (f *Forge) buildNotificationEmail(ev store.Event, rcpt store.EmailRecipient) emailMessage {
	site := sanitizeHeader(f.Cfg.Name)
	if site == "" {
		site = "frg"
	}
	repo := sanitizeHeader(ev.Repo)
	summary := sanitizeHeader(ev.Summary)
	subject := fmt.Sprintf("[%s] %s: %s", site, repo, summary)

	var body strings.Builder
	fmt.Fprintf(&body, "Repository: %s\n", ev.Repo)
	fmt.Fprintf(&body, "Event: %s\n", ev.Kind)
	if ev.Actor != "" {
		fmt.Fprintf(&body, "By: %s\n", ev.Actor)
	}
	body.WriteString("\n")
	body.WriteString(ev.Summary)
	body.WriteString("\n")
	if link := eventWebLink(f.Cfg.HTTP.PublicURL, ev); link != "" {
		fmt.Fprintf(&body, "\nView: %s\n", link)
	}
	why, hint := "you are watching "+ev.Repo, ""
	const unwatch = "To get no more of this conversation, unwatch it on its page.\n"
	switch rcpt.Reason {
	case store.ReasonReview:
		why = ev.Actor + " asked you for a review in " + ev.Repo
	case store.ReasonAssigned:
		why = ev.Actor + " changed what you are assigned to in " + ev.Repo
	case store.ReasonAutoMerge:
		why = "you asked to merge this in " + ev.Repo + " when its checks pass"
	case store.ReasonMentioned:
		why, hint = ev.Actor+" mentioned you in "+ev.Repo, unwatch
	case store.ReasonTakesPart:
		why, hint = "you take part in this conversation in "+ev.Repo, unwatch
	}
	fmt.Fprintf(&body, "\n--\nYou received this email because %s on %s.\n%s", why, site, hint)

	return emailMessage{
		to:      rcpt.Email,
		subject: subject,
		body:    body.String(),
	}
}

func (f *Forge) enqueueNotificationEmails(ev store.Event, recipients []store.EmailRecipient) {
	if f.email == nil {
		return
	}
	for _, rcpt := range recipients {
		if strings.TrimSpace(rcpt.Email) == "" {
			continue
		}
		f.email.enqueue(f.buildNotificationEmail(ev, rcpt))
	}
}
