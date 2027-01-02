package forge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/store"
)

// Webhooks. A webhook of a repository, or of an owner for all its
// repositories, receives events as signed JSON POSTs. Every delivery is
// stored before it is sent, so a receiver that is down gets it when it is
// back, within the retry window, also after a restart. Deliveries go out a
// few at a time; one timer waits for the next retry.
//
// Receivers are checked like mirror remotes: no loopback, private or
// link-local addresses unless mirror.allow_loopback or mirror.allow_private
// say so, checked again when connecting. Redirects are not followed.

// Events a webhook can receive. "ping" is sent only by hand.
var WebhookEvents = []string{"push", "tag", "pull_request", "issue", "comment", "pipeline"}

const (
	webhookWorkers      = 4                // deliveries at a time
	webhookTimeout      = 10 * time.Second // per attempt
	webhookLease        = webhookTimeout + 30*time.Second
	webhookFirstRetry   = 15 * time.Second
	webhookMaxRetry     = time.Hour
	WebhookRetryWindow  = 24 * time.Hour // a delivery that fails that long gives up
	webhookKeep         = 100            // finished deliveries kept per webhook
	maxWebhookPayload   = 64 << 10
	maxWebhookResponse  = 2 << 10
	maxWebhookCommits   = 20
	maxWebhookText      = 4 << 10
	webhookSignature    = "X-Frg-Signature-256"
	webhookEventHeader  = "X-Frg-Event"
	webhookDeliveryHead = "X-Frg-Delivery"
)

// WebhookScope is where webhooks belong: a repository, or an owner (a user or
// an organization) for all of its repositories.
type WebhookScope struct {
	Repo  *store.Repo
	Owner *store.User
}

func (sc WebhookScope) owns(h *store.Webhook) bool {
	if sc.Repo != nil {
		return h.RepoID == sc.Repo.ID
	}
	return sc.Owner != nil && h.OwnerID == sc.Owner.ID
}

// WebhookOptions are the settings of a new or changed webhook.
type WebhookOptions struct {
	URL    string
	Secret string // "" keeps the current one; a new webhook gets a random one
	Events []string
	Active bool
}

// webhookAdmin: repository admins manage a repository's webhooks; whoever
// manages an owner's secrets manages its webhooks.
func (f *Forge) webhookAdmin(ctx context.Context, actor *store.User, sc WebhookScope) error {
	switch {
	case actor == nil:
		return ErrForbidden
	case sc.Repo != nil:
		return f.mirrorAdmin(ctx, actor, sc.Repo)
	case sc.Owner != nil && f.CanManageOwnerSecrets(ctx, actor, sc.Owner):
		return nil
	}
	return ErrForbidden
}

// ParseWebhookURL checks a receiver's URL.
func (f *Forge) ParseWebhookURL(ctx context.Context, raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.Opaque != "" {
		return nil, fmt.Errorf("invalid webhook URL %q: use https://host/path", raw)
	}
	if u.User != nil {
		return nil, fmt.Errorf("the webhook URL can't contain a username or password: deliveries are signed with the secret")
	}
	if strings.ContainsAny(raw, " \t\r\n\x00") || len(raw) > 2048 {
		return nil, fmt.Errorf("invalid webhook URL")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("invalid port in webhook URL")
		}
	}
	u.Fragment = ""
	if _, err := f.resolveMirrorIPs(ctx, u.Hostname()); err != nil {
		return nil, err
	}
	return u, nil
}

// ParseWebhookEvents reads a list such as "push,pull_request"; empty means push.
func ParseWebhookEvents(list []string) ([]string, error) {
	var out []string
	for _, item := range list {
		for e := range strings.SplitSeq(item, ",") {
			e = strings.TrimSpace(strings.ToLower(e))
			switch {
			case e == "":
			case e == "*" || e == "all":
				return slices.Clone(WebhookEvents), nil
			case !slices.Contains(WebhookEvents, e):
				return nil, fmt.Errorf("unknown webhook event %q (use %s)", e, strings.Join(WebhookEvents, ", "))
			case !slices.Contains(out, e):
				out = append(out, e)
			}
		}
	}
	if len(out) == 0 {
		return []string{"push"}, nil
	}
	slices.SortFunc(out, func(a, b string) int { return slices.Index(WebhookEvents, a) - slices.Index(WebhookEvents, b) })
	return out, nil
}

func webhookAD(h *store.Webhook) string { return fmt.Sprintf("webhook:%d:secret", h.ID) }

func newWebhookSecret() string {
	b := make([]byte, 24)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func validateWebhookSecret(secret string) error {
	if secret != "" && (len(secret) < 16 || len(secret) > 256) {
		return fmt.Errorf("the webhook secret must have 16 to 256 characters")
	}
	return nil
}

func (f *Forge) fillWebhook(ctx context.Context, h *store.Webhook, o WebhookOptions) (secret string, err error) {
	u, err := f.ParseWebhookURL(ctx, o.URL)
	if err != nil {
		return "", err
	}
	events, err := ParseWebhookEvents(o.Events)
	if err != nil {
		return "", err
	}
	if err := validateWebhookSecret(o.Secret); err != nil {
		return "", err
	}
	h.URL, h.Events, h.Active = u.String(), events, o.Active
	secret = o.Secret
	if secret == "" && h.Secret == "" {
		secret = newWebhookSecret()
	}
	if secret != "" {
		h.Secret = f.box.Seal(secret, webhookAD(h))
	}
	return secret, nil
}

// AddWebhook creates a webhook and returns it with its secret, which is
// shown only now.
func (f *Forge) AddWebhook(ctx context.Context, actor *store.User, sc WebhookScope, o WebhookOptions) (*store.Webhook, string, error) {
	if err := f.webhookAdmin(ctx, actor, sc); err != nil {
		return nil, "", err
	}
	u, err := f.ParseWebhookURL(ctx, o.URL)
	if err != nil {
		return nil, "", err
	}
	events, err := ParseWebhookEvents(o.Events)
	if err != nil {
		return nil, "", err
	}
	if err := validateWebhookSecret(o.Secret); err != nil {
		return nil, "", err
	}
	secret := o.Secret
	if secret == "" {
		secret = newWebhookSecret()
	}
	h := &store.Webhook{URL: u.String(), Events: events, Active: o.Active}
	if sc.Repo != nil {
		h.RepoID = sc.Repo.ID
	} else {
		h.OwnerID = sc.Owner.ID
	}
	if err := f.Store.CreateWebhook(ctx, h); err != nil { // the id binds the encrypted secret
		return nil, "", err
	}
	h.Secret = f.box.Seal(secret, webhookAD(h))
	if err := f.Store.UpdateWebhook(ctx, h); err != nil {
		f.Store.DeleteWebhook(ctx, h.ID)
		return nil, "", err
	}
	f.webhookEvent(ctx, actor, sc, "added a webhook to "+logging.RedactPath(h.URL))
	f.audited(ctx, actor, "webhook.add", sc.name(), "id=%d host=%s events=%s", h.ID, logging.RedactPath(h.URL), strings.Join(h.Events, ","))
	return h, secret, nil
}

// name is the repository or owner of the webhooks.
func (sc WebhookScope) name() string {
	if sc.Repo != nil {
		return sc.Repo.FullName()
	}
	return sc.Owner.Name
}

func (f *Forge) webhookEvent(ctx context.Context, actor *store.User, sc WebhookScope, what string) {
	if sc.Repo != nil {
		f.Store.RecordEvent(ctx, sc.Repo.ID, actor.ID, "settings", actor.Name+" "+what)
	}
}

// Webhooks lists the webhooks of a repository or owner.
func (f *Forge) Webhooks(ctx context.Context, actor *store.User, sc WebhookScope) ([]*store.Webhook, error) {
	if err := f.webhookAdmin(ctx, actor, sc); err != nil {
		return nil, err
	}
	if sc.Repo != nil {
		return f.Store.RepoWebhooks(ctx, sc.Repo.ID)
	}
	return f.Store.OwnerWebhooks(ctx, sc.Owner.ID)
}

// Webhook returns one webhook of the scope.
func (f *Forge) Webhook(ctx context.Context, actor *store.User, sc WebhookScope, id int64) (*store.Webhook, error) {
	if err := f.webhookAdmin(ctx, actor, sc); err != nil {
		return nil, err
	}
	h, err := f.Store.WebhookByID(ctx, id)
	if err != nil || !sc.owns(h) {
		return nil, ErrNotFound
	}
	return h, nil
}

// UpdateWebhook changes a webhook; an empty secret keeps the current one.
func (f *Forge) UpdateWebhook(ctx context.Context, actor *store.User, sc WebhookScope, id int64, o WebhookOptions) error {
	h, err := f.Webhook(ctx, actor, sc, id)
	if err != nil {
		return err
	}
	if _, err := f.fillWebhook(ctx, h, o); err != nil {
		return err
	}
	if err := f.Store.UpdateWebhook(ctx, h); err != nil {
		return err
	}
	f.audited(ctx, actor, "webhook.update", sc.name(), "id=%d host=%s events=%s active=%v", h.ID, logging.RedactPath(h.URL), strings.Join(h.Events, ","), h.Active)
	return nil
}

// RemoveWebhook deletes a webhook with its deliveries.
func (f *Forge) RemoveWebhook(ctx context.Context, actor *store.User, sc WebhookScope, id int64) error {
	h, err := f.Webhook(ctx, actor, sc, id)
	if err != nil {
		return err
	}
	if err := f.Store.DeleteWebhook(ctx, id); err != nil {
		return err
	}
	f.webhookEvent(ctx, actor, sc, "removed the webhook to "+logging.RedactPath(h.URL))
	f.audited(ctx, actor, "webhook.remove", sc.name(), "id=%d host=%s", h.ID, logging.RedactPath(h.URL))
	return nil
}

// WebhookDeliveries lists the latest deliveries of a webhook, newest first.
func (f *Forge) WebhookDeliveries(ctx context.Context, actor *store.User, sc WebhookScope, id int64) ([]*store.Delivery, error) {
	if _, err := f.Webhook(ctx, actor, sc, id); err != nil {
		return nil, err
	}
	return f.Store.Deliveries(ctx, id, webhookKeep)
}

// WebhookDelivery returns one delivery of a webhook, with its payload and the
// start of the response.
func (f *Forge) WebhookDelivery(ctx context.Context, actor *store.User, sc WebhookScope, id, delivery int64) (*store.Delivery, error) {
	if _, err := f.Webhook(ctx, actor, sc, id); err != nil {
		return nil, err
	}
	d, err := f.Store.DeliveryByID(ctx, delivery)
	if err != nil || d.HookID != id {
		return nil, ErrNotFound
	}
	return d, nil
}

// RedeliverWebhook sends a delivery again, as a new delivery that is due now.
func (f *Forge) RedeliverWebhook(ctx context.Context, actor *store.User, sc WebhookScope, id, delivery int64) (int64, error) {
	if _, err := f.WebhookDelivery(ctx, actor, sc, id, delivery); err != nil {
		return 0, err
	}
	n, err := f.Store.Redeliver(ctx, delivery)
	if err == nil {
		f.wakeWebhooks()
	}
	return n, err
}

// PingWebhook sends a "ping" event to one webhook, whatever its events.
func (f *Forge) PingWebhook(ctx context.Context, actor *store.User, sc WebhookScope, id int64) (int64, error) {
	h, err := f.Webhook(ctx, actor, sc, id)
	if err != nil {
		return 0, err
	}
	p := webhookPayload{Event: "ping", Sender: actor.Name, Hook: &webhookInfo{ID: h.ID, Events: h.Events}}
	if sc.Repo != nil {
		p.Repository = f.webhookRepo(sc.Repo)
	} else {
		p.Owner = sc.Owner.Name
	}
	b, err := json.Marshal(p)
	if err != nil {
		return 0, err
	}
	n, err := f.Store.PingDelivery(ctx, h.ID, string(b))
	if err == nil {
		f.wakeWebhooks()
	}
	return n, err
}

// ------------------------------------------------------------------ payloads

type webhookRepo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	Owner         string `json:"owner"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
	URL           string `json:"url,omitempty"`
}

type webhookCommit struct {
	ID      string    `json:"id"`
	Message string    `json:"message"`
	Author  string    `json:"author"`
	Email   string    `json:"email"`
	When    time.Time `json:"timestamp"`
}

type webhookIssue struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Author string `json:"author"`
	URL    string `json:"url,omitempty"`

	Assignees []string `json:"assignees,omitempty"`
	// pull requests
	HeadRepo   string `json:"head_repo,omitempty"`
	HeadBranch string `json:"head_branch,omitempty"`
	HeadSHA    string `json:"head_sha,omitempty"`
	BaseBranch string `json:"base_branch,omitempty"`
	MergeSHA   string `json:"merge_sha,omitempty"`
	Draft      bool   `json:"draft,omitempty"`
}

type webhookComment struct {
	ID     int64  `json:"id"`
	Author string `json:"author"`
	Body   string `json:"body"`
	Review string `json:"review,omitempty"`
	// of review comments
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	ReplyTo int64  `json:"reply_to,omitempty"`
}

type webhookRun struct {
	Number   int64  `json:"number"`
	Pipeline string `json:"pipeline"`
	Status   string `json:"status"`
	Trigger  string `json:"trigger"`
	Ref      string `json:"ref"`
	SHA      string `json:"sha"`
	PR       int64  `json:"pull_request,omitempty"`
	URL      string `json:"url,omitempty"`
}

type webhookInfo struct {
	ID     int64    `json:"id"`
	Events []string `json:"events"`
}

type webhookPayload struct {
	Event      string       `json:"event"`
	Action     string       `json:"action,omitempty"`
	Repository webhookRepo  `json:"repository,omitzero"`
	Owner      string       `json:"owner,omitempty"` // ping of an owner's webhook
	Sender     string       `json:"sender,omitempty"`
	Hook       *webhookInfo `json:"hook,omitempty"`
	// push and tag
	Ref     string          `json:"ref,omitempty"`
	Before  string          `json:"before,omitempty"`
	After   string          `json:"after,omitempty"`
	Created bool            `json:"created,omitempty"`
	Deleted bool            `json:"deleted,omitempty"`
	Commits []webhookCommit `json:"commits,omitempty"`
	// total number of commits, also those left out of Commits
	CommitCount int `json:"commit_count,omitempty"`

	Issue       *webhookIssue   `json:"issue,omitempty"`
	PullRequest *webhookIssue   `json:"pull_request,omitempty"`
	Comment     *webhookComment `json:"comment,omitempty"`
	Pipeline    *webhookRun     `json:"pipeline,omitempty"`
}

func (f *Forge) webURL(parts ...string) string {
	if f.Cfg.HTTP.PublicURL == "" || !f.Cfg.Web.Enabled {
		return ""
	}
	return strings.TrimRight(f.Cfg.HTTP.PublicURL, "/") + "/" + strings.Join(parts, "/")
}

func (f *Forge) webhookRepo(r *store.Repo) webhookRepo {
	return webhookRepo{ID: r.ID, FullName: r.FullName(), Owner: r.Owner, Private: r.Private, DefaultBranch: r.DefaultBranch, URL: f.webURL(r.Owner, r.Name)}
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func (f *Forge) webhookIssue(r *store.Repo, i *store.Issue) *webhookIssue {
	out := &webhookIssue{Number: i.Number, Title: cut(i.Title, maxWebhookText), State: i.State, Author: i.Author, Assignees: i.Assignees}
	kind := "issues"
	if i.PR != nil {
		kind = "pulls"
		out.Draft = i.PR.Draft
		out.HeadRepo, out.HeadBranch, out.HeadSHA, out.BaseBranch, out.MergeSHA = i.PR.HeadRepo, i.PR.HeadBranch, i.PR.HeadSHA, i.PR.BaseBranch, i.PR.MergeSHA
	}
	out.URL = f.webURL(r.Owner, r.Name, kind, strconv.FormatInt(i.Number, 10))
	return out
}

// hasWebhooks tells whether anyone wants event of r, before the work of
// putting it together is done.
func (f *Forge) hasWebhooks(ctx context.Context, r *store.Repo, event string) bool {
	ok, err := f.Store.HasWebhooks(ctx, r.ID, r.OwnerID, event)
	if err != nil {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Msg("webhooks")
	}
	return ok
}

// emitWebhook stores deliveries of p to the webhooks of r and its owner that
// want them. With a key, it can be called again for the same event (after a
// restart) without sending it twice.
func (f *Forge) emitWebhook(ctx context.Context, r *store.Repo, key string, p webhookPayload) error {
	p.Repository = f.webhookRepo(r)
	b, err := json.Marshal(p)
	if err == nil && len(b) > maxWebhookPayload {
		p.Commits = p.Commits[:0]
		if p.Comment != nil {
			p.Comment.Body = cut(p.Comment.Body, 256)
		}
		b, err = json.Marshal(p)
	}
	if err != nil {
		return err
	}
	if len(b) > maxWebhookPayload {
		return fmt.Errorf("webhook payload of %d bytes is too large", len(b))
	}
	n, err := f.Store.EnqueueDeliveries(ctx, r.ID, r.OwnerID, p.Event, key, string(b))
	if err != nil {
		return fmt.Errorf("storing webhook deliveries: %w", err)
	}
	if n > 0 {
		f.wakeWebhooks()
	}
	return nil
}

// emitWebhookLogged is emitWebhook for events that nothing repeats.
func (f *Forge) emitWebhookLogged(ctx context.Context, r *store.Repo, p webhookPayload) {
	if !f.hasWebhooks(ctx, r, p.Event) {
		return
	}
	if err := f.emitWebhook(ctx, r, "", p); err != nil {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Str("event", p.Event).Msg("webhook lost")
	}
}

// pushWebhook is the push or tag event of ref change c.
func (f *Forge) pushWebhook(ctx context.Context, r *store.Repo, c store.RefChange, who string, commits []gitx.Commit) error {
	event := "push"
	if strings.HasPrefix(c.Ref, "refs/tags/") {
		event = "tag"
	}
	if !f.hasWebhooks(ctx, r, event) {
		return nil
	}
	p := webhookPayload{Event: event, Sender: who, Ref: c.Ref, Before: c.Old, After: c.New,
		Created: c.Old == gitx.ZeroSHA, Deleted: c.New == gitx.ZeroSHA, CommitCount: len(commits)}
	for i, cm := range commits {
		if i == maxWebhookCommits {
			break
		}
		msg := cm.Subject
		if cm.Body != "" {
			msg += "\n\n" + cm.Body
		}
		p.Commits = append(p.Commits, webhookCommit{ID: cm.SHA, Message: cut(msg, maxWebhookText/4), Author: cm.Author, Email: cm.AuthorEmail, When: cm.When})
	}
	return f.emitWebhook(ctx, r, fmt.Sprintf("change:%d:%s", c.ID, event), p)
}

// prWebhook is a pull_request event; a key makes it unique.
func (f *Forge) prWebhook(ctx context.Context, r *store.Repo, i *store.Issue, action, who, key string) error {
	if !f.hasWebhooks(ctx, r, "pull_request") {
		return nil
	}
	return f.emitWebhook(ctx, r, key, webhookPayload{Event: "pull_request", Action: action, Sender: who, PullRequest: f.webhookIssue(r, i)})
}

func (f *Forge) issueWebhook(ctx context.Context, r *store.Repo, i *store.Issue, action, who string) {
	if i.IsPR {
		if err := f.prWebhook(ctx, r, i, action, who, ""); err != nil {
			f.Log.Error().Err(err).Str("repo", r.FullName()).Msg("webhook lost")
		}
		return
	}
	f.emitWebhookLogged(ctx, r, webhookPayload{Event: "issue", Action: action, Sender: who, Issue: f.webhookIssue(r, i)})
}

func (f *Forge) commentWebhook(ctx context.Context, r *store.Repo, i *store.Issue, c *store.Comment, who string) {
	p := webhookPayload{Event: "comment", Action: "created", Sender: who,
		Comment: &webhookComment{ID: c.ID, Author: who, Body: cut(c.Body, maxWebhookText*4), Review: c.Review, Path: c.Path, Line: c.Line, ReplyTo: c.ReplyTo}}
	if i.IsPR {
		p.PullRequest = f.webhookIssue(r, i)
	} else {
		p.Issue = f.webhookIssue(r, i)
	}
	f.emitWebhookLogged(ctx, r, p)
}

// runWebhook is the pipeline event of a run that finished.
func (f *Forge) runWebhook(ctx context.Context, run *store.Run) {
	r, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return
	}
	f.emitWebhookLogged(ctx, r, webhookPayload{Event: "pipeline", Action: "finished", Sender: run.Actor, Pipeline: &webhookRun{
		Number: run.Number, Pipeline: run.Pipeline, Status: run.Status, Trigger: run.Trigger, Ref: run.Ref, SHA: run.SHA, PR: run.PRNumber,
		URL: f.webURL(r.Owner, r.Name, "runs", strconv.FormatInt(run.Number, 10))}})
}

// ------------------------------------------------------------------ sending

type webhookSender struct {
	once   sync.Once
	wake   chan struct{}
	client *http.Client
	// tests: shorter retries
	firstRetry time.Duration
}

func (f *Forge) webhookState() *webhookSender {
	f.webhooks.once.Do(func() {
		f.webhooks.wake = make(chan struct{}, 1)
		f.webhooks.client = &http.Client{
			Timeout: webhookTimeout,
			Transport: &http.Transport{
				Proxy: nil, // a proxy would connect where the checks don't look
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					return f.dialMirror(ctx, "", "", network, addr)
				},
				MaxIdleConns:          webhookWorkers,
				IdleConnTimeout:       30 * time.Second,
				TLSHandshakeTimeout:   webhookTimeout,
				ResponseHeaderTimeout: webhookTimeout,
				DisableCompression:    true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		if f.webhooks.firstRetry == 0 {
			f.webhooks.firstRetry = webhookFirstRetry
		}
	})
	return &f.webhooks
}

func (f *Forge) wakeWebhooks() {
	select {
	case f.webhookState().wake <- struct{}{}:
	default:
	}
}

// retryDelay is the wait after the attempt-th failure: exponential, at most
// an hour.
func (st *webhookSender) retryDelay(attempt int) time.Duration {
	d := st.firstRetry
	for i := 1; i < attempt && d < webhookMaxRetry; i++ {
		d *= 4
	}
	return min(d, webhookMaxRetry)
}

// WebhookLoop sends due deliveries until ctx ends, webhookWorkers at a time.
// It sleeps until a new delivery is stored or the next retry is due.
func (f *Forge) WebhookLoop(ctx context.Context) {
	st := f.webhookState()
	sem := make(chan struct{}, webhookWorkers)
	done := make(chan struct{}, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		free := webhookWorkers - len(sem)
		var due []*store.Delivery
		if free > 0 {
			var err error
			if due, err = f.Store.DueDeliveries(ctx, time.Now(), free); err != nil && ctx.Err() == nil {
				f.Log.Error().Err(err).Msg("webhooks")
			}
		}
		for _, d := range due {
			t := time.Now()
			// Hold a lease longer than webhookTimeout so an in-flight attempt is
			// never claimed twice; DeliveryResult sets the real retry delay.
			lease := max(webhookLease, st.retryDelay(d.Attempts+1))
			ok, err := f.Store.ClaimDelivery(ctx, d.ID, t, t.Add(lease))
			if err != nil || !ok {
				continue
			}
			d.Attempts++
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer func() {
					<-sem
					select {
					case done <- struct{}{}:
					default:
					}
					wg.Done()
				}()
				f.deliver(ctx, d)
			}()
		}
		var wait <-chan time.Time
		if len(sem) < webhookWorkers {
			next, err := f.Store.NextDeliveryAt(ctx)
			if err != nil && ctx.Err() == nil {
				f.Log.Error().Err(err).Msg("webhooks")
				next = time.Now().Add(time.Minute)
			}
			if !next.IsZero() {
				timer.Reset(max(time.Until(next), 10*time.Millisecond))
				wait = timer.C
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-st.wake:
		case <-done:
		case <-wait:
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
}

// deliver makes one attempt and records it.
func (f *Forge) deliver(ctx context.Context, d *store.Delivery) {
	st := f.webhookState()
	dbCtx := context.WithoutCancel(ctx)
	h, err := f.Store.WebhookByID(dbCtx, d.HookID)
	if err != nil {
		return // deleted, with its deliveries
	}
	start := time.Now()
	d.LastAt = start
	d.Code, d.Response, d.Error = 0, "", ""
	var secret string
	switch {
	case !h.Active:
		d.Error = "the webhook is turned off"
	default:
		if secret, err = f.box.Open(h.Secret, webhookAD(h)); err != nil {
			d.Error = "can't decrypt the webhook's secret: " + err.Error()
		}
	}
	if d.Error == "" {
		d.Code, d.Response, err = f.post(ctx, st.client, h.URL, secret, d)
		if err != nil {
			if ctx.Err() != nil {
				// Shutting down mid-request: shorten the lease to retryDelay
				// without overwriting any previous attempt's recorded result.
				_ = f.Store.ReleaseDelivery(dbCtx, d.ID, time.Now().Add(st.retryDelay(d.Attempts)))
				return
			}
			d.Error = err.Error()
		} else if d.Code < 200 || d.Code > 299 {
			d.Error = fmt.Sprintf("the receiver answered %d", d.Code)
		}
	}
	d.Duration = time.Since(start)
	var next time.Time
	switch {
	case d.Error == "":
		d.Status = store.DeliveryOK
	case !h.Active:
		d.Status = store.DeliveryFailed
	case time.Since(d.CreatedAt)+st.retryDelay(d.Attempts) > WebhookRetryWindow:
		d.Status = store.DeliveryFailed
		d.Error += fmt.Sprintf("; gave up after %d attempts", d.Attempts)
	default:
		d.Status = store.DeliveryPending
		next = time.Now().Add(st.retryDelay(d.Attempts))
	}
	if err := f.Store.DeliveryResult(dbCtx, d, next); err != nil {
		f.Log.Error().Err(err).Int64("delivery", d.ID).Msg("webhooks")
		return
	}
	if d.Status != store.DeliveryOK {
		f.Log.Warn().Str("url", logging.RedactPath(h.URL)).Int64("delivery", d.ID).Int("attempt", d.Attempts).Str("error", d.Error).Msg("webhook delivery failed")
	}
	if d.Status != store.DeliveryPending {
		if err := f.Store.PruneDeliveries(dbCtx, h.ID, webhookKeep); err != nil {
			f.Log.Error().Err(err).Msg("webhooks")
		}
	}
	f.Broker.Publish(fmt.Sprintf("webhook:%d", h.ID))
}

// SignWebhook is the signature header of a payload: sha256= and the
// hex-encoded HMAC-SHA256 of the body with the webhook's secret.
func SignWebhook(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func (f *Forge) post(ctx context.Context, client *http.Client, target, secret string, d *store.Delivery) (int, string, error) {
	// the dialer checks the addresses again: DNS may have changed since the
	// webhook was saved
	ctx, cancel := context.WithTimeout(ctx, webhookTimeout)
	defer cancel()
	body := []byte(d.Payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "frg-webhook")
	req.Header.Set(webhookEventHeader, d.Event)
	req.Header.Set(webhookDeliveryHead, strconv.FormatInt(d.ID, 10))
	req.Header.Set(webhookSignature, SignWebhook(secret, body))
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxWebhookResponse))
	if !utf8.Valid(b) {
		b = []byte(strings.ToValidUTF8(string(b), "?"))
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // reuse the connection if little is left
	return resp.StatusCode, string(b), nil
}

// rekeyWebhooks re-encrypts webhook secrets sealed with an old key.
func (f *Forge) rekeyWebhooks(ctx context.Context, open func(ct, ad string) (string, error), isOld func(ct string) bool) (int, error) {
	hs, err := f.Store.AllWebhooks(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, h := range hs {
		if h.Secret == "" || !isOld(h.Secret) {
			continue
		}
		pt, err := open(h.Secret, webhookAD(h))
		if err != nil {
			return n, fmt.Errorf("webhook %d: %w", h.ID, err)
		}
		h.Secret = f.box.Seal(pt, webhookAD(h))
		if err := f.Store.UpdateWebhook(ctx, h); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
