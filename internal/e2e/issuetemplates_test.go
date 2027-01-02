package e2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/gitx"
)

func TestIssueTemplatesEverywhere(t *testing.T) {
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
	tok, err := e.f.Store.CreateAccessToken(ctx, carol.ID, "t")
	if err != nil {
		t.Fatal(err)
	}
	const issues, api = "/admin/app/issues", "/api/v1/repos/admin/app"
	a, c := e.signIn(t, e.admin), e.signIn(t, carol)
	has(t, "without templates", a.ok("the form", 200, "")(a.get(issues+"/new")), `name="title"`)
	put := func(files map[string][]byte) {
		t.Helper()
		if _, err := e.f.Git(r).WriteFiles(ctx, "main", files, "templates", gitx.Signature{Name: "a", Email: "a@b.c"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	put(map[string][]byte{
		".frg/issue_templates/bug.md":    []byte("---\nname: Bug <report>\nabout: It broke\ntitle: '[Bug] '\nlabels: bug\nassignees: bob, gone\n---\nWhat <happened>?\n"),
		".frg/issue_templates/broken.md": []byte("---\nname: [\n---\n"),
	})

	// web
	page := c.ok("the choice", 200, "")(c.get(issues + "/new?column=3"))
	has(t, "the choice", page, "Bug &lt;report&gt;", "It broke", `href="?column=3&amp;template=bug"`, `href="?column=3&amp;template="`, "Blank issue", "can't be used")
	hasNot(t, "the choice", page, `name="title"`, "template=broken")
	page = c.ok("a reader's form", 200, "")(c.get(issues + "/new?template=bug"))
	has(t, "a reader's form", page, `value="[Bug] "`, "What &lt;happened&gt;?", "will be assigned to bob", `name="template" value="bug"`)
	has(t, "a writer's form", a.ok("a writer's form", 200, "")(a.get(issues+"/new?template=bug")), `name="assignees" value="bob"`)
	page = c.ok("a blank one", 200, "")(c.get(issues + "/new?template="))
	has(t, "a blank one", page, `name="title" value=""`, `name="template" value=""`)
	has(t, "a link with a title", c.ok("a link with a title", 200, "")(c.get(issues+"/new?title=Hi")), `name="title" value="Hi"`)
	has(t, "no such template", c.ok("no such template", 404, "")(c.get(issues+"/new?template=x")), "no issue template", "Blank issue")
	page = c.ok("a reader's issue", 200, issues+"/2")(c.post(issues+"/new", "title", "[Bug] Two", "body", "This", "template", "bug"))
	has(t, "a reader's issue", page, "<b>bob</b>", "?label=bug", "This")
	page = a.ok("a writer's issue", 200, issues+"/3")(a.post(issues+"/new", "title", "Three", "template", "bug", "assignees", ""))
	has(t, "a writer's issue", page, "Nobody.", "?label=bug")
	page = c.ok("a template that is gone", 422, "")(c.post(issues+"/new", "title", "Keep", "template", "x"))
	has(t, "a template that is gone", page, "no issue template", `value="Keep"`, `name="template" value=""`)

	// API, as a reader
	var ts []struct {
		ID, Name, Title, Body, Problem string
		Labels, Assignees              []string
	}
	if code := e.apiAs(tok, "GET", api+"/issue-templates", nil, &ts); code != 200 || len(ts) != 2 || ts[1].ID != "bug" || ts[1].Title != "[Bug] " || !slices.Equal(ts[1].Labels, []string{"bug"}) || ts[0].Problem == "" {
		t.Errorf("GET: %d %+v", code, ts)
	}
	var i struct {
		Body              string
		Labels, Assignees []string
	}
	if code := e.apiAs(tok, "POST", api+"/issues", map[string]any{"title": "Four", "template": "bug"}, &i); code != 201 || i.Body != "What <happened>?" || !slices.Equal(i.Labels, []string{"bug"}) || !slices.Equal(i.Assignees, []string{"bob"}) {
		t.Errorf("POST: %d %+v", code, i)
	}
	if code := e.apiAs(tok, "POST", api+"/issues", map[string]any{"title": "Five", "template": "x"}, nil); code < 400 || code > 499 {
		t.Errorf("no such template: %d", code)
	}

	// SSH
	if code, out := e.cliAs(carol, "issue", "templates", "admin/app"); code != 0 || !strings.Contains(out, "It broke") || !strings.Contains(out, "can't be used") {
		t.Errorf("issue templates: %d %s", code, out)
	}
	if code, out := e.cliAs(carol, "issue", "templates", "admin/app", "bug"); code != 0 || out != "What <happened>?\n" {
		t.Errorf("issue templates bug: %d %q", code, out)
	}
	if code, out := e.cliAs(bob, "issue", "create", "--template", "bug", "--assign", "admin", "-t", "Five", "admin/app"); code != 0 {
		t.Errorf("issue create: %s", out)
	}
	if _, out := e.cliAs(bob, "issue", "view", "admin/app", "5"); !strings.Contains(out, "assigned to: admin\n") || !strings.Contains(out, "labels: bug\n") || !strings.Contains(out, "What <happened>?") {
		t.Errorf("issue view: %s", out)
	}
}
