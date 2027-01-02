package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/tui"
)

func TestReviewThreadsEverywhere(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	r, bob := reviewPR(t, e)
	tok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	const at, api = "/admin/app/pulls/1", "/api/v1/repos/admin/app/pulls/1"
	a, anon := e.signIn(t, e.admin), e.browser(t)
	head := func() string {
		t.Helper()
		pr, err := e.f.Store.IssueByNumber(ctx, r.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		return pr.PR.HeadSHA
	}
	file := func() string {
		t.Helper()
		b, _, err := e.f.Git(r).Blob(ctx, "refs/heads/feat", "a", 100)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// web: comment on a line, reply, resolve, open again
	page := a.ok("a line comment", 200, at+"/files")(a.post(at+"/comment", "path", "a", "line", "1", "head", head(), "body", "Is this <b>right</b>?"))
	has(t, "files", page, `class="thread" id="t1"`, "Reply and resolve", ">Resolve<", "Suggest a change")
	page = a.ok("a reply", 200, at+"/files")(a.post(at+"/comment", "reply_to", "1", "view", "files", "body", "Yes"))
	has(t, "files", page, `id="c2"`)
	page = a.ok("reply and resolve", 200, at)(a.post(at+"/comment", "reply_to", "1", "body", "Done", "resolve", "1"))
	has(t, "resolved", page, `class="thread done"`, "Resolved</span> by admin", "2 replies", "Open again")
	hasNot(t, "resolved", page, "1 open thread", "Reply and resolve")
	page = a.ok("open again", 200, at)(a.post(at+"/resolve-thread", "id", "1"))
	has(t, "open again", page, "1 open thread", `class="thread" id="t1"`)
	r.Private = false
	if err := e.f.UpdateRepo(ctx, e.admin, r); err != nil {
		t.Fatal(err)
	}
	hasNot(t, "signed out", anon.ok("signed out", 200, "")(anon.get(at)), ">Resolve<", ">Reply<")

	// API
	var c struct {
		ID         int64
		ReplyTo    int64  `json:"reply_to"`
		ResolvedBy string `json:"resolved_by"`
	}
	if code := e.apiAs(tok, "POST", api+"/comments", map[string]any{"body": "x", "reply_to": 1}, &c); code != 201 {
		t.Errorf("reply: %d", code)
	}
	if code := e.apiAs(tok, "PUT", api+"/comments/1/resolved", nil, nil); code/100 != 2 {
		t.Errorf("resolve: %d", code)
	}
	var d struct {
		Open int `json:"unresolved_threads"`
	}
	d.Open = -1
	if e.apiAs(tok, "GET", api, nil, &d); d.Open != 0 {
		t.Errorf("unresolved_threads %d", d.Open)
	}
	if code := e.apiAs(tok, "DELETE", api+"/comments/1/resolved", nil, nil); code/100 != 2 {
		t.Errorf("open again: %d", code)
	}
	if e.apiAs(tok, "GET", api, nil, &d); d.Open != 1 {
		t.Errorf("unresolved_threads %d", d.Open)
	}

	// SSH
	if code, out := e.cliAs(bob, "pr", "reply", "-b", "Over SSH", "--resolve", "admin/app", "1", "1"); code != 0 {
		t.Errorf("pr reply: %s", out)
	}
	if _, out := e.cliAs(bob, "pr", "view", "admin/app", "1"); !strings.Contains(out, "resolved by bob") || !strings.Contains(out, "replied to comment 1") || strings.Contains(out, "open threads") {
		t.Errorf("pr view:\n%s", out)
	}
	if code, out := e.cliAs(bob, "pr", "resolve-thread", "--undo", "admin/app", "1", "1"); code != 0 {
		t.Errorf("pr resolve-thread: %s", out)
	}
	if _, out := e.cliAs(bob, "pr", "view", "admin/app", "1"); !strings.Contains(out, "open threads: 1") {
		t.Errorf("pr view:\n%s", out)
	}

	// suggestions: what is shown is what is applied, also if Markdown would hide it
	page = a.ok("suggesting", 200, at+"/files")(a.post(at+"/comment", "path", "a", "line", "1", "head", head(), "body", "<!--\n```suggestion\n<i>3</i>\n```\n-->"))
	id := strings.Count(page, `class="thread"`)
	if id != 2 {
		t.Errorf("%d threads", id)
	}
	has(t, "a suggestion", page, "Suggested change of line 1", "&lt;i&gt;3&lt;/i&gt;", "Apply suggestion")
	cs, err := e.f.Store.Comments(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	last := fmt.Sprint(cs[len(cs)-1].ID)
	st := tui.NewStyles(colorprofile.Ascii, false)
	defer st.Close()
	view := func() string {
		i, err := e.f.Store.IssueByNumber(ctx, r.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		p := tui.NewIssuePage(&tui.Ctx{F: e.f, User: bob, St: st, Ctx: ctx}, r, i)
		p.Init()
		p.SetSize(140, 120)
		return ansi.Strip(p.View())
	}
	if got := view(); !strings.Contains(got, "+ <i>3</i>") || !strings.Contains(got, "2 open thread(s)") || !strings.Contains(got, "Over SSH") {
		t.Errorf("TUI:\n%s", got)
	}
	if code, _, _ := a.post(at+"/apply-suggestion", "id", last, "seen", strings.Repeat("0", 64)); code/100 == 2 || file() != "2" {
		t.Errorf("applied what wasn't shown: %d", code)
	}
	_, seen, _ := strings.Cut(page, `name="seen" value="`)
	page = a.ok("applying", 200, at+"/files")(a.post(at+"/apply-suggestion", "id", last, "view", "files", "seen", seen[:64]))
	if got := file(); got != "<i>3</i>" {
		t.Errorf("the file: %q", got)
	}
	hasNot(t, "applied", page, "Apply suggestion")
	if got := view(); !strings.Contains(got, "resolved by admin") || strings.Contains(got, "+ <i>3</i>") {
		t.Errorf("TUI, resolved:\n%s", got)
	}
	for n, apply := range []func(id int64) (bool, string){
		func(id int64) (bool, string) {
			var x struct{ SHA string }
			code := e.apiAs(tok, "POST", fmt.Sprintf("%s/comments/%d/apply", api, id), nil, &x)
			return code == 200 && len(x.SHA) == 40, fmt.Sprint(code)
		},
		func(id int64) (bool, string) {
			code, out := e.cliAs(bob, "pr", "apply-suggestion", "admin/app", "1", fmt.Sprint(id))
			return code == 0, out
		},
	} {
		want := fmt.Sprint("v", n)
		if code := e.apiAs(tok, "POST", api+"/comments", map[string]any{"path": "a", "line": 1, "head_sha": head(), "body": "```suggestion\n" + want + "\n```"}, &c); code != 201 {
			t.Fatalf("comment: %d", code)
		}
		if ok, out := apply(c.ID); !ok || file() != want {
			t.Errorf("%d: %s, the file: %q", n, out, file())
		}
	}

	// the rule
	if code, out := e.cliAs(e.admin, "protect", "set", "--block-on-threads", "admin/app", "main"); code != 0 {
		t.Errorf("protect set: %s", out)
	}
	if code, out := e.cliAs(bob, "pr", "merge", "admin/app", "1"); code == 0 || !strings.Contains(out, "1 review thread(s) not resolved") {
		t.Errorf("pr merge: %d %s", code, out)
	}
	e.cliAs(bob, "pr", "resolve-thread", "admin/app", "1", "1")
	page = a.ok("merging", 200, at)(a.post(at+"/merge", "method", "merge", "head", head()))
	has(t, "merged", page, `state-merged`, "Open again")
}
