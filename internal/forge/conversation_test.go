package forge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
)

// told lists what is new in people's inboxes, as "bob:mentioned carol:", and
// marks it as read.
func (e *reviewEnv) told() string {
	e.t.Helper()
	ctx := context.Background()
	var out []string
	for _, u := range []*store.User{e.admin, e.bob, e.carol, e.dave, e.guest} {
		evs, err := e.Store.Notifications(ctx, u.ID, 100)
		e.must(err)
		for _, ev := range evs {
			if !ev.Read {
				out = append(out, u.Name+":"+ev.Reason)
			}
		}
		e.must(e.Store.MarkNotificationsRead(ctx, u.ID))
	}
	return strings.Join(out, " ")
}

func TestConversationNotifications(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default()) // admin watches the repository, as its creator
	ctx := context.Background()
	e.told()
	want := func(what, who string) {
		t.Helper()
		if got := e.told(); got != who {
			t.Errorf("%s: told %q, want %q", what, got, who)
		}
	}
	say := func(who *store.User, i *store.Issue, text string) *store.Comment {
		t.Helper()
		c := &store.Comment{Body: text}
		e.must(e.Comment(ctx, who, e.r, i, c))
		return c
	}

	i, err := e.CreateIssue(ctx, e.dave, e.r, "It breaks", "As @Carol said. Not @guest, @nobody or `@bob`.")
	e.must(err)
	want("opened", "admin: carol:mentioned")
	say(e.admin, i, "why?")
	want("answered", "carol:takes_part dave:takes_part")
	c := say(e.bob, i, "@dave @admin look")
	want("mentioned who takes part or watches", "admin:mentioned carol:takes_part dave:mentioned")

	// edits tell those who weren't mentioned yet, once
	e.must(e.EditComment(ctx, e.bob, e.r, i, c.ID, "@dave @admin @carol @guest look again"))
	want("edited without anybody new", "")
	j, err := e.CreateIssue(ctx, e.bob, e.r, "Another", "")
	e.must(err)
	e.told()
	for _, text := range []string{"@carol", "", "@carol"} {
		x := *j
		x.Body = text
		e.must(e.EditIssue(ctx, e.bob, e.r, &x))
		if j, err = e.Store.IssueByID(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
	}
	want("mentioned by editing, and again", "carol:mentioned")
	say(e.bob, j, "so?")
	want("carol takes part since", "admin: carol:takes_part")

	// not any more
	watching := func(u *store.User, i *store.Issue, want bool) {
		t.Helper()
		if got, err := e.WatchesIssue(ctx, u, i); err != nil || got != want {
			t.Errorf("%s watches #%d: %v, %v, want %v", u.Name, i.Number, got, err, want)
		}
	}
	watching(e.admin, i, true) // the repository
	watching(e.dave, i, true)  // wrote it
	watching(e.dave, j, false)
	for _, u := range []*store.User{e.admin, e.dave} {
		e.must(e.WatchIssue(ctx, u, e.r, i, false))
		watching(u, i, false)
	}
	say(e.bob, i, "anybody?")
	want("unwatched", "carol:takes_part")
	say(e.bob, i, "@dave?")
	want("mentioned after all", "carol:takes_part dave:mentioned")
	watching(e.dave, i, false)
	e.must(e.WatchIssue(ctx, e.dave, e.r, i, true))
	e.must(e.WatchIssue(ctx, e.dave, e.r, j, true))
	e.must(e.SetIssueState(ctx, e.bob, e.r, i, "closed"))
	want("closed", "carol:takes_part dave:takes_part")
	say(e.bob, j, "hm")
	want("watched by hand", "admin: carol:takes_part dave:takes_part")

	// pull requests: reviews and merging, but not every push
	e.must(e.ask(e.bob, "carol"))
	want("asked for a review", "carol:review")
	e.save("feat", "", "2")
	want("pushed by admin, who is the only one watching", "")
	e.reload()
	e.review(e.carol, "approve")
	want("approved", "admin: bob:takes_part")
	if _, err := e.MergePR(ctx, e.admin, e.r, e.pr, "merge"); err != nil {
		t.Fatal(err)
	}
	want("merged", "bob:takes_part carol:takes_part")

	// without access, nothing
	e.must(e.RemoveCollaborator(ctx, e.admin, e.r, e.dave.ID))
	say(e.bob, j, "@dave secret")
	if evs, err := e.Store.Notifications(ctx, e.dave.ID, 100); err != nil || len(evs) != 0 {
		t.Errorf("dave lost access and sees %d, %v", len(evs), err)
	}
	for what, u := range map[string]*store.User{"guest": e.guest, "dave": e.dave, "nobody": nil} {
		if err := e.WatchIssue(ctx, u, e.r, j, true); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s watches: %v", what, err)
		}
	}
	e.told()
	e.must(e.SetCollaborator(ctx, e.admin, e.r, "dave", "read"))
	want("dave is back, and wasn't told meanwhile", "")
}

// A merge tells those who take part in the issues it closes, once, even if it is
// worked off twice.
func TestMergeTellsClosedIssues(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default())
	ctx := context.Background()
	i, err := e.CreateIssue(ctx, e.dave, e.r, "It breaks", "")
	e.must(err)
	x := *e.pr
	x.Body = fmt.Sprintf("Closes #%d", i.Number)
	e.must(e.EditIssue(ctx, e.bob, e.r, &x))
	e.told()
	_, err = e.MergePR(ctx, e.admin, e.r, e.pr, "merge")
	e.must(err)
	if got := e.told(); got != "bob:takes_part dave:takes_part" {
		t.Errorf("told %q", got)
	}
}

func TestConversationEmail(t *testing.T) {
	t.Parallel()
	srv, host, port := startMockSMTP(t, false, false, nil, "", "")
	cfg := config.Default()
	cfg.HTTP.PublicURL = "https://git.example.com"
	cfg.SMTP.Enabled, cfg.SMTP.Host, cfg.SMTP.Port, cfg.SMTP.From, cfg.SMTP.TLS = true, host, port, "frg <noreply@example.com>", "none"
	e := newReviewEnv(t, cfg)
	ctx := context.Background()
	on := true
	for _, u := range []*store.User{e.admin, e.bob, e.dave} {
		e.must(e.UpdateAccount(ctx, u, u, "", u.Name+"@example.com", &on))
	}
	e.must(e.Comment(ctx, e.carol, e.r, e.pr, &store.Comment{Body: "@dave?"}))
	e.must(e.Close())
	why := map[string]string{
		"admin@example.com": "because you are watching admin/app on",
		"bob@example.com":   "because you take part in this conversation in admin/app on",
		"dave@example.com":  "because carol mentioned you in admin/app on",
	}
	msgs := srv.messages()
	if len(msgs) != len(why) {
		t.Errorf("%d emails, want %d", len(msgs), len(why))
	}
	for _, m := range msgs {
		to := strings.Trim(m.To[0], "<>")
		if !strings.Contains(m.Data, why[to]) || !strings.Contains(m.Data, "https://git.example.com/admin/app/pulls/1") {
			t.Errorf("to %s, want %q:\n%s", to, why[to], m.Data)
		}
		if strings.Contains(m.Data, "unwatch it on its page") != (to != "admin@example.com") {
			t.Errorf("to %s: how to stop it\n%s", to, m.Data)
		}
	}
}
