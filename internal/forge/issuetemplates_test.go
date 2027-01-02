package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

func TestParseIssueTemplate(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		text    string
		want    IssueTemplate
		problem string
	}{
		"plain":       {"What?\n", IssueTemplate{Body: "What?"}, ""},
		"empty":       {"", IssueTemplate{}, ""},
		"everything":  {"---\nname:  Bug  report\nabout: It broke\ntitle: '[Bug] '\nlabels: bug, ui,,bug\nassignees: [bob, '@me']\nprojects: x\n---\n\nWhat?\n\n---\nmore\n", IssueTemplate{Name: "Bug report", About: "It broke", Title: "[Bug] ", Labels: []string{"bug", "ui"}, Assignees: []string{"bob", "@me"}, Body: "What?\n\n---\nmore"}, ""},
		"windows":     {"\ufeff---\r\nname: Bug\r\nlabels:\r\n  - a b\r\n---\r\nWhat?\r\n", IssueTemplate{Name: "Bug", Labels: []string{"a b"}, Body: "What?"}, ""},
		"no text":     {"---\nname: Bug\ndescription: d\nassignees: ''\nlabels:\n---", IssueTemplate{Name: "Bug", About: "d"}, ""},
		"only a line": {"---\nWhat?\n", IssueTemplate{Body: "---\nWhat?"}, ""},
		"empty head":  {"---\n---\nWhat?", IssueTemplate{Body: "What?"}, ""},
		"not YAML":    {"---\nname: [Bug\n---\nWhat?", IssueTemplate{}, "can't be read"},
		"wrong kind":  {"---\nlabels: {a: b}\n---\nWhat?", IssueTemplate{}, "can't be read"},
		"long title":  {"---\ntitle: " + strings.Repeat("x", 2000) + "\n---\n", IssueTemplate{}, "too long"},
	} {
		var got IssueTemplate
		got.parse(c.text)
		if c.problem != "" {
			if !strings.Contains(got.Problem, c.problem) || strings.Contains(got.Problem, "\n") {
				t.Errorf("%s: problem %q", name, got.Problem)
			}
			continue
		}
		if fmt.Sprintf("%+q", got) != fmt.Sprintf("%+q", c.want) {
			t.Errorf("%s:\n got %+q\nwant %+q", name, got, c.want)
		}
	}
}

// putFiles commits to main of e's repository.
func (e *reviewEnv) putFiles(files map[string]string) {
	e.t.Helper()
	b := map[string][]byte{}
	for p, s := range files {
		b[p] = []byte(s)
	}
	_, err := e.Git(e.r).WriteFiles(context.Background(), "main", b, "templates", gitx.Signature{Name: "a", Email: "a@b.c"}, "")
	e.must(err)
}

func TestIssueTemplates(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default())
	ctx := context.Background()
	list := func() string {
		t.Helper()
		ts, err := e.IssueTemplates(ctx, e.dave, e.r)
		e.must(err)
		var out []string
		for _, p := range ts {
			s := p.ID + "=" + p.Name
			if p.Problem != "" {
				s += "!"
			}
			out = append(out, s)
		}
		return strings.Join(out, " ")
	}
	if got := list(); got != "" {
		t.Errorf("at first: %q", got)
	}
	e.putFiles(map[string]string{".github/ISSUE_TEMPLATE/old.md": "x", ".github/ISSUE_TEMPLATE/config.yml": "x: y", ".gitlab/issue_templates/Other.md": "x"})
	if got := list(); got != "old=old" {
		t.Errorf("another forge's: %q", got)
	}
	e.putFiles(map[string]string{
		".frg/issue_templates/z.md":       "---\nname: A bug\nlabels: bug,ui\nassignees: bob, dave, nosuch, BOB, @me\n---\nWhat?",
		".frg/issue_templates/idea.MD":    "Why?",
		".frg/issue_templates/broken.md":  "---\na: [\n---\n",
		".frg/issue_templates/huge.md":    strings.Repeat("x", maxTextBytes+1),
		".frg/issue_templates/sub/no.md":  "x",
		".frg/issue_templates/readme.txt": "x",
	})
	if got := list(); got != "z=A bug broken=broken! huge=huge! idea=idea" {
		t.Errorf("its own: %q", got)
	}
	if _, err := e.IssueTemplates(ctx, e.guest, e.r); !errors.Is(err, ErrForbidden) {
		t.Errorf("a guest: %v", err)
	}
	empty, err := e.CreateRepo(ctx, e.admin, "admin", "empty", "", false)
	e.must(err)
	if ts, err := e.IssueTemplates(ctx, e.admin, empty); err != nil || len(ts) != 0 {
		t.Errorf("an empty repository: %v, %v", ts, err)
	}

	// what an issue takes from one
	e.told()
	open := func(who *store.User, n NewIssue) *store.Issue {
		t.Helper()
		n.Title = "x"
		i, err := e.OpenIssue(ctx, who, e.r, n)
		e.must(err)
		return i
	}
	is := func(what string, i *store.Issue, body, labels, assignees string) {
		t.Helper()
		if i.Body != body || strings.Join(i.Labels, ",") != labels || strings.Join(i.Assignees, ",") != assignees {
			t.Errorf("%s: body %q, labels %q, assignees %q", what, i.Body, i.Labels, i.Assignees)
		}
	}
	is("a reader's", open(e.dave, NewIssue{Template: "Z", TemplateBody: true}), "What?", "bug,ui", "bob")
	if got := e.told(); !strings.Contains(got, "bob:assigned") {
		t.Errorf("told %q", got)
	}
	is("by name", open(e.carol, NewIssue{Template: "a BUG", Body: "This"}), "This", "bug,ui", "bob,carol")
	is("other people", open(e.bob, NewIssue{Template: "z", Assignees: []string{"carol"}}), "", "bug,ui", "carol")
	is("nobody", open(e.bob, NewIssue{Template: "z", Assignees: []string{}}), "", "bug,ui", "")
	is("a reader can't choose nobody", open(e.dave, NewIssue{Template: "z", Assignees: []string{}}), "", "bug,ui", "bob")
	is("without one", open(e.dave, NewIssue{Body: "b"}), "b", "", "")
	n, err := e.Store.CountIssues(ctx, e.r.ID, store.IssueFilter{Labels: []string{"ui"}})
	e.must(err)
	if n != 5 {
		t.Errorf("%d issues have the label", n)
	}
	for _, x := range []NewIssue{{Template: "nosuch"}, {Template: "broken"}, {Template: "huge"}, {Template: "z", Assignees: []string{"carol"}}} {
		x.Title = "x"
		if i, err := e.OpenIssue(ctx, e.dave, e.r, x); err == nil || i != nil {
			t.Errorf("%+v was accepted", x)
		}
	}
	z, err := e.IssueTemplate(ctx, e.carol, e.r, "z")
	e.must(err)
	if got := e.TemplateAssignees(ctx, e.carol, e.r, z); !slices.Equal(got, []string{"bob", "carol"}) {
		t.Errorf("assignees %q", got)
	}

	many := map[string]string{}
	for n := range maxIssueTemplates + 5 {
		many[fmt.Sprintf(".frg/issue_templates/t%d.md", n)] = "x"
	}
	e.putFiles(many)
	if n := len(strings.Fields(strings.ReplaceAll(list(), "A bug", "A"))); n != maxIssueTemplates {
		t.Errorf("%d templates", n)
	}
}
