package forge

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

type reviewEnv struct {
	*Forge
	t                              *testing.T
	admin, bob, carol, dave, guest *store.User
	r                              *store.Repo
	pr                             *store.Issue
}

// newReviewEnv has a pull request by bob into admin/app, where bob and carol may
// write, dave may read and guest is nobody in particular.
func newReviewEnv(t *testing.T, cfg *config.Config) *reviewEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	cfg.DataDir = t.TempDir()
	f, err := New(cfg, zerolog.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	e := &reviewEnv{Forge: f, t: t}
	ctx := context.Background()
	for name, u := range map[string]**store.User{"admin": &e.admin, "bob": &e.bob, "carol": &e.carol, "dave": &e.dave, "guest": &e.guest} {
		*u, err = f.Store.CreateUser(ctx, name, name == "admin", false)
		e.must(err)
	}
	e.r, err = f.CreateRepo(ctx, e.admin, "admin", "app", "", true)
	e.must(err)
	e.must(f.SetCollaborator(ctx, e.admin, e.r, "bob", "write"))
	e.must(f.SetCollaborator(ctx, e.admin, e.r, "carol", "write"))
	e.must(f.SetCollaborator(ctx, e.admin, e.r, "dave", "read"))
	e.save("main", "", "0")
	e.save("main", "feat", "1")
	e.pr, err = f.OpenPR(ctx, e.bob, e.r, "main", e.r, "feat", "Feature", "")
	e.must(err)
	return e
}

func (e *reviewEnv) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *reviewEnv) save(branch, newBranch, text string) {
	e.t.Helper()
	x := FileEdit{Branch: branch, NewBranch: newBranch, Path: "a", Content: []byte(text)}
	if text != "0" {
		x.OldPath = "a"
	}
	_, err := e.EditFile(context.Background(), e.admin, e.r, x)
	e.must(err)
}

func (e *reviewEnv) reload() {
	e.t.Helper()
	pr, err := e.Store.IssueByID(context.Background(), e.pr.ID)
	e.must(err)
	e.pr = pr
}

func (e *reviewEnv) ask(who *store.User, names ...string) error {
	_, err := e.RequestReviews(context.Background(), who, e.r, e.pr, names)
	return err
}

func (e *reviewEnv) review(who *store.User, verdict string) {
	e.t.Helper()
	e.must(e.Comment(context.Background(), who, e.r, e.pr, &store.Comment{Review: verdict}))
}

// state checks who is waited for, on the pull request and in their own lists.
func (e *reviewEnv) state(when string, waiting ...string) *PRStatus {
	e.t.Helper()
	ctx := context.Background()
	st, err := e.PRStatus(ctx, e.r, e.pr)
	e.must(err)
	if got := st.Waiting; !slices.Equal(got, waiting) {
		e.t.Errorf("%s: waiting for %v, want %v", when, got, waiting)
	}
	for _, u := range []*store.User{e.admin, e.bob, e.carol, e.dave} {
		ws, err := e.ReviewsWanted(ctx, u)
		e.must(err)
		if want := slices.Contains(waiting, u.Name); (len(ws) == 1) != want {
			e.t.Errorf("%s: %s's list has %d entries, waiting: %v", when, u.Name, len(ws), want)
		}
	}
	return st
}

func (e *reviewEnv) inbox(u *store.User) (n int) {
	e.t.Helper()
	evs, err := e.Notifications(context.Background(), u, 100)
	e.must(err)
	for _, ev := range evs {
		if ev.Kind == "review" {
			n++
		}
	}
	return n
}

func TestReviewRequests(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default())
	ctx := context.Background()
	e.must(e.WatchRepo(ctx, e.dave, e.r, true))

	e.state("before")
	e.must(e.ask(e.bob, "carol", "carol", "admin"))
	e.state("asked", "admin", "carol")
	if e.inbox(e.carol) != 1 || e.inbox(e.admin) != 1 || e.inbox(e.bob) != 0 || e.inbox(e.dave) != 0 {
		t.Errorf("inboxes: carol %d, admin %d, bob %d, dave (watching) %d, want 1 1 0 0", e.inbox(e.carol), e.inbox(e.admin), e.inbox(e.bob), e.inbox(e.dave))
	}
	if err := e.ask(e.bob, "carol"); err == nil || !strings.Contains(err.Error(), "already asked") {
		t.Errorf("asked twice: %v", err)
	}
	if e.inbox(e.carol) != 1 {
		t.Error("carol was notified twice")
	}

	// a plain comment is no answer
	e.must(e.Comment(ctx, e.carol, e.r, e.pr, &store.Comment{Body: "hm"}))
	e.state("after a comment", "admin", "carol")

	e.review(e.carol, "approve")
	if st := e.state("approved", "admin"); !slices.Equal(st.Approvals, []string{"carol"}) {
		t.Errorf("approvals: %v", st.Approvals)
	}
	if err := e.ask(e.bob, "carol"); err == nil {
		t.Error("asked again about the version she approved")
	}
	e.review(e.admin, "changes")
	e.state("all answered")

	// new commits void the approval, but the other one waits for being asked
	e.save("feat", "", "2")
	e.reload()
	e.state("new commits", "carol")
	e.must(e.ask(e.bob, "carol", "admin"))
	st := e.state("asked again", "admin", "carol")
	if !slices.Equal(st.Changes, []string{"admin"}) {
		t.Errorf("asking again dropped the request for changes: %v", st.Changes)
	}
	if e.inbox(e.carol) != 2 {
		t.Errorf("carol has %d requests in her inbox, want 2", e.inbox(e.carol))
	}

	// changes requested, and asked again without new commits
	e.review(e.carol, "changes")
	e.state("carol wants changes", "admin")
	e.must(e.ask(e.bob, "carol"))
	e.state("another look", "admin", "carol")

	// withdrawn
	e.must(e.WithdrawReviewRequest(ctx, e.bob, e.r, e.pr, "admin"))
	e.state("withdrawn", "carol")
	if err := e.WithdrawReviewRequest(ctx, e.bob, e.r, e.pr, "admin"); err == nil {
		t.Error("withdrew nothing")
	}

	// who may no longer write isn't waited for
	e.must(e.SetCollaborator(ctx, e.admin, e.r, "carol", "read"))
	e.state("carol only reads")
	e.must(e.SetCollaborator(ctx, e.admin, e.r, "carol", "write"))
	e.state("carol writes again", "carol")

	e.must(e.SetIssueState(ctx, e.bob, e.r, e.pr, "closed"))
	if ws, _ := e.ReviewsWanted(ctx, e.carol); len(ws) != 0 {
		t.Error("a closed pull request waits for a review")
	}
	if err := e.ask(e.admin, "carol"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("asked about a closed pull request: %v", err)
	}
	e.reload()
	e.must(e.SetIssueState(ctx, e.bob, e.r, e.pr, "open"))

	// accounts come and go
	e.must(e.Store.DeleteUser(ctx, e.carol.ID))
	if st, err := e.PRStatus(ctx, e.r, e.pr); err != nil || len(st.Requests) != 0 {
		t.Errorf("after deleting carol: %v, %v", st.Requests, err)
	}
}

func TestReviewRequestRules(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default())
	ctx := context.Background()
	if _, err := e.CreateOrg(ctx, e.admin, "acme"); err != nil {
		t.Fatal(err)
	}

	for name, why := range map[string]string{"dave": "write access", "guest": "write access", "nobody": "write access", "acme": "write access", "bob": "author", "admin": "without asking yourself"} {
		if err := e.ask(e.admin, name); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("asking %s: %v, want %q", name, err, why)
		}
	}
	if err := e.ask(e.admin); err == nil {
		t.Error("asked nobody")
	}
	if err := e.ask(e.admin, "carol", "dave"); err == nil || e.inbox(e.carol) != 0 {
		t.Errorf("one of two can't review: %v, carol has %d requests", err, e.inbox(e.carol))
	}
	// strangers don't learn whether the name exists
	a, b := e.ask(e.admin, "guest").Error(), e.ask(e.admin, "nobody").Error()
	if strings.ReplaceAll(a, "guest", "nobody") != b {
		t.Errorf("%q and %q differ", a, b)
	}

	limited := func(scopes string, repos ...string) *store.User {
		t.Helper()
		g, err := store.ParseScopes(scopes)
		e.must(err)
		g.Repos = repos
		u := *e.admin
		u.Grant = g
		return &u
	}
	for what, who := range map[string]*store.User{"dave, who reads": e.dave, "a guest": e.guest, "nobody": nil,
		"a token that reads": limited("issues:read"), "a token for elsewhere": limited("issues:write", "admin/other")} {
		if err := e.ask(who, "carol"); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s asked: %v", what, err)
		}
		if err := e.WithdrawReviewRequest(ctx, who, e.r, e.pr, "carol"); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s withdrew: %v", what, err)
		}
		if names, err := e.SuggestedReviewers(ctx, who, e.r, e.pr); err != nil || len(names) != 0 {
			t.Errorf("%s sees who may write: %v, %v", what, names, err)
		}
	}

	// an author who only reads asks, but doesn't see whom, nor takes it back
	pr, err := e.Store.CreatePullRequest(ctx, e.r.ID, e.dave.ID, "From a fork", "", store.PullRequest{HeadRepoID: e.r.ID, HeadBranch: "feat", BaseBranch: "main", HeadSHA: "x"})
	e.must(err)
	if _, err := e.RequestReviews(ctx, e.dave, e.r, pr, []string{"bob"}); err != nil {
		t.Errorf("the author asks: %v", err)
	}
	if names, _ := e.SuggestedReviewers(ctx, e.dave, e.r, pr); len(names) != 0 {
		t.Errorf("the author sees who may write: %v", names)
	}
	if err := e.WithdrawReviewRequest(ctx, e.dave, e.r, pr, "bob"); !errors.Is(err, ErrForbidden) {
		t.Errorf("the author withdrew: %v", err)
	}
	if names, err := e.SuggestedReviewers(ctx, e.admin, e.r, e.pr); err != nil || !slices.Equal(names, []string{"carol"}) {
		t.Errorf("suggested to admin: %v, %v", names, err)
	}

	// what waits for somebody stays private to where they, and their token, get in
	e.must(e.ask(e.bob, "admin", "carol"))
	if ws, err := e.ReviewsWanted(ctx, limited("issues:read")); err != nil || len(ws) != 1 {
		t.Errorf("a token that reads: %d, %v", len(ws), err)
	}
	if ws, err := e.ReviewsWanted(ctx, limited("issues:read", "admin/other")); err != nil || len(ws) != 0 {
		t.Errorf("a token for elsewhere: %d, %v", len(ws), err)
	}
	e.must(e.RemoveCollaborator(ctx, e.admin, e.r, e.carol.ID))
	if ws, err := e.ReviewsWanted(ctx, e.carol); err != nil || len(ws) != 0 {
		t.Errorf("carol lost access: %d, %v", len(ws), err)
	}
	if ws, err := e.ReviewsWanted(ctx, nil); err != nil || len(ws) != 0 {
		t.Errorf("nobody: %d, %v", len(ws), err)
	}

	issue, err := e.CreateIssue(ctx, e.bob, e.r, "An issue", "")
	e.must(err)
	if _, err := e.RequestReviews(ctx, e.bob, e.r, issue, []string{"admin"}); err == nil {
		t.Error("asked for a review of an issue")
	}
}

func TestReviewRequestEmail(t *testing.T) {
	t.Parallel()
	srv, host, port := startMockSMTP(t, false, false, nil, "", "")
	cfg := config.Default()
	cfg.HTTP.PublicURL = "https://git.example.com"
	cfg.SMTP.Enabled, cfg.SMTP.Host, cfg.SMTP.Port, cfg.SMTP.From, cfg.SMTP.TLS = true, host, port, "frg <noreply@example.com>", "none"
	e := newReviewEnv(t, cfg)
	ctx := context.Background()
	on := true
	e.must(e.UpdateAccount(ctx, e.carol, e.carol, "", "carol@example.com", &on))
	e.must(e.UpdateAccount(ctx, e.dave, e.dave, "", "dave@example.com", &on))
	e.must(e.WatchRepo(ctx, e.dave, e.r, true))
	e.must(e.ask(e.bob, "carol", "admin")) // admin wants no emails
	e.must(e.Close())
	msgs := srv.messages()
	if len(msgs) != 1 {
		t.Fatalf("%d emails, want one to carol: %+v", len(msgs), msgs)
	}
	for _, want := range []string{"To: carol@example.com", "bob asked carol, admin to review PR #1: Feature", "https://git.example.com/admin/app/pulls/1", "because bob asked you for a review in admin/app"} {
		if !strings.Contains(msgs[0].Data, want) {
			t.Errorf("%q is missing in\n%s", want, msgs[0].Data)
		}
	}
}
