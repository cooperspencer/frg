package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/tui"
)

func TestAssigneesEverywhere(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	r, bob := reviewPR(t, e)
	carol, err := e.f.Store.CreateUser(ctx, "carol", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r.Private = false
	if err := e.f.UpdateRepo(ctx, e.admin, r); err != nil {
		t.Fatal(err)
	}
	tok, err := e.f.Store.CreateAccessToken(ctx, bob.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	const issues, api = "/admin/app/issues", "/api/v1/repos/admin/app"
	a, c, anon := e.signIn(t, e.admin), e.signIn(t, carol), e.browser(t)

	// web: a new issue, and its page
	page := a.ok("the form", 200, "")(a.get(issues + "/new"))
	has(t, "the form", page, `name="assignees"`, `<option value="bob">`)
	hasNot(t, "a reader's form", c.ok("the form", 200, "")(c.get(issues+"/new")), `name="assignees"`)
	page = a.ok("nobody of that name", 422, "")(a.post(issues+"/new", "title", "Two", "body", "keep this", "assignees", "nosuch"))
	has(t, "nobody of that name", page, "keep this", `value="nosuch"`, "can&#39;t be assigned")
	page = a.ok("a new issue", 200, issues+"/2")(a.post(issues+"/new", "title", "Two", "assignees", "bob"))
	has(t, "a new issue", page, "<b>bob</b>", "Unassign", "Assign to me")
	page = a.ok("assign to me", 200, issues+"/2")(a.post(issues+"/2/assign", "add", "@me"))
	has(t, "assign to me", page, "<b>admin</b>", "<b>bob</b>")
	hasNot(t, "assign to me", page, "Assign to me")
	page = a.ok("unassign", 200, issues+"/2")(a.post(issues+"/2/assign", "remove", "admin"))
	hasNot(t, "unassign", page, "<b>admin</b></li>", "<li><b>admin</b>")
	a.ok("labels", 200, issues+"/2")(a.post(issues+"/2/edit", "title", "Two", "labels", "bug, a&b"))
	has(t, "labels", a.ok("labels", 200, "")(a.get(issues+"/2")), `href="/admin/app/issues?label=bug"`, `href="/admin/app/issues?label=a%26b"`)
	page = c.ok("a reader's page", 200, "")(c.get(issues + "/2"))
	has(t, "a reader's page", page, "<b>bob</b>")
	hasNot(t, "a reader's page", page, ">Assign<", "Unassign", "Assign to me")
	if code, _, _ := c.post(issues+"/2/assign", "add", "@me"); code != 403 {
		t.Errorf("a reader assigns: %d", code)
	}

	// web: the lists
	c.ok("another issue", 200, issues+"/3")(c.post(issues+"/new", "title", "Three"))
	list := func(b *browser, q string) string {
		t.Helper()
		return b.ok(q, 200, "")(b.get(issues + "?" + q))
	}
	page = list(a, "")
	has(t, "the list", page, "assigned to bob", ">Two<", ">Three<", "<option>a&amp;b</option>", "<option>bob</option>", `value="@me"`)
	hasNot(t, "the list", page, ">Clear<")
	page = list(a, "label=a%26b&assignee=bob")
	has(t, "filtered", page, ">Two<", ">Clear<", "<option selected>a&amp;b</option>", "<option selected>bob</option>", `href="?state=closed&amp;assignee=bob&amp;label=a%26b"`)
	hasNot(t, "filtered", page, ">Three<")
	hasNot(t, "two labels", list(a, "label=bug&label=nosuch"), ">Two<")
	has(t, "two labels", list(a, "label=bug&label=nosuch"), `<input type="hidden" name="label" value="nosuch">`, "No open issues match this filter.")
	page = list(anon, "assignee=@none")
	has(t, "signed out", page, ">Three<")
	hasNot(t, "signed out", page, ">Two<", `value="@me"`)
	hasNot(t, "mine", list(a, "assignee=@me"), ">Two<", ">Three<")
	has(t, "the board", a.ok("the board", 200, "")(a.get("/admin/app/board")), "Assigned to bob")

	// API
	type issue struct {
		Number    int64
		Assignees []string
	}
	var i issue
	if code := e.apiAs(tok, "POST", api+"/issues", map[string]any{"title": "Four", "assignees": []string{"@me"}}, &i); code != 201 || !slices.Equal(i.Assignees, []string{"bob"}) {
		t.Errorf("POST: %d %+v", code, i)
	}
	if code := e.apiAs(tok, "PUT", api+"/pulls/1/assignees/admin", nil, &i); code != 200 || !slices.Equal(i.Assignees, []string{"admin"}) {
		t.Errorf("PUT: %d %+v", code, i)
	}
	if code := e.apiAs(tok, "DELETE", api+"/issues/4/assignees/@me", nil, &i); code != 200 || len(i.Assignees) != 0 {
		t.Errorf("DELETE: %d %+v", code, i)
	}
	var is []issue
	if code := e.apiAs(tok, "GET", api+"/issues?assignee=@me&label=bug", nil, &is); code != 200 || len(is) != 1 || is[0].Number != 2 {
		t.Errorf("GET: %d %+v", code, is)
	}

	// SSH
	if code, out := e.cliAs(bob, "issue", "assign", "admin/app", "3", "@me", "carol"); code != 0 || !strings.Contains(out, "#3 is assigned to bob, carol") {
		t.Errorf("issue assign: %d %s", code, out)
	}
	if code, out := e.cliAs(carol, "issue", "assign", "--remove", "admin/app", "3", "@me"); code != 0 || !strings.Contains(out, "#3 is assigned to bob\n") {
		t.Errorf("issue assign --remove: %d %s", code, out)
	}
	if code, out := e.cliAs(bob, "issue", "create", "-t", "Five", "--assign", "admin", "admin/app"); code != 0 {
		t.Errorf("issue create: %s", out)
	}
	if _, out := e.cliAs(bob, "issue", "view", "admin/app", "5"); !strings.Contains(out, "assigned to: admin\n") {
		t.Errorf("issue view: %s", out)
	}
	if _, out := e.cliAs(bob, "issue", "list", "--assignee", "@me", "--label", "bug,a&b", "admin/app"); !strings.Contains(out, "Two") || strings.Contains(out, "Three") || strings.Contains(out, "Five") {
		t.Errorf("issue list:\n%s", out)
	}
	if _, out := e.cliAs(bob, "pr", "list", "--assignee", "admin", "admin/app"); !strings.Contains(out, "Add <b>") {
		t.Errorf("pr list:\n%s", out)
	}

	// TUI
	st := tui.NewStyles(colorprofile.Ascii, false)
	defer st.Close()
	cur, err := e.f.Store.IssueByNumber(ctx, r.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	p := tui.NewIssuePage(&tui.Ctx{F: e.f, User: bob, St: st, Ctx: ctx}, r, cur)
	p.Init()
	p.SetSize(140, 40)
	if got := ansi.Strip(p.View()); !strings.Contains(got, "assigned to bob") {
		t.Errorf("TUI:\n%s", got)
	}
}
