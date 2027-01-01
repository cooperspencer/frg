package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/store"
)

// TestClosingIssues: merging a pull request that says "Closes #1" into the
// default branch closes the issue, and both show each other.
func TestClosingIssues(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	f := e.f
	r, err := f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := e.push(t, "admin/app", map[string]string{"README.md": "x"})
	git(t, dir, "push", "-q", "origin", "HEAD:release")
	branch := func(name string) {
		t.Helper()
		git(t, dir, "checkout", "-q", "-b", name)
		must(os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644))
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", name)
		git(t, dir, "push", "-q", "origin", name)
	}
	get := func(n int64) *store.Issue {
		t.Helper()
		i, err := f.Store.IssueByNumber(ctx, r.ID, n)
		must(err)
		return i
	}
	notes := func(n int64) string {
		t.Helper()
		ls, err := f.ClosingLinks(ctx, r, get(n))
		must(err)
		var out []string
		for _, l := range ls {
			out = append(out, l.State+" "+l.Title+": "+l.Note)
		}
		return strings.Join(out, " | ")
	}
	check := func(n int64, want string) {
		t.Helper()
		if got := notes(n); got != want {
			t.Errorf("#%d\n got: %s\nwant: %s", n, got, want)
		}
	}
	for _, title := range []string{"one", "two", "three", "four"} {
		_, err := f.CreateIssue(ctx, e.admin, r, title, "")
		must(err)
	}

	branch("feat")
	// 99 doesn't exist, and 5 is the pull request itself
	pr, err := f.OpenPR(ctx, e.admin, r, "main", r, "feat", "feature", "Closes #1, #99 and #5. See #4.")
	must(err)
	check(5, "open one: will be closed by merging this")
	check(1, "open feature: will close this issue when merged")
	check(4, "")

	// what counts is the description when it is merged
	pr.Body = "Fixes #2 and #3, `closes #4`"
	must(f.EditIssue(ctx, e.admin, r, pr))
	check(1, "")
	check(5, "open two: will be closed by merging this | open three: will be closed by merging this")

	// one that is closed already stays as it was
	must(f.SetIssueState(ctx, e.admin, r, get(3), "closed"))

	b := e.signIn(t, e.admin)
	if page := b.ok("the pull request", 200, "")(b.get("/admin/app/pulls/5")); !strings.Contains(page, `<a href="/admin/app/issues/2">#2 two</a>`) || !strings.Contains(page, "will be closed by merging this") {
		t.Error("the page of the pull request doesn't show the issue")
	}
	if page := b.ok("the issue", 200, "")(b.get("/admin/app/issues/2")); !strings.Contains(page, `<a href="/admin/app/pulls/5">#5 feature</a>`) {
		t.Error("the page of the issue doesn't show the pull request")
	}

	_, err = f.MergePR(ctx, e.admin, r, get(5), "merge")
	must(err)
	for n, want := range map[int64]string{1: "open", 2: "closed", 3: "closed", 4: "open", 5: "merged"} {
		if got := get(n).State; got != want {
			t.Errorf("#%d is %s, want %s", n, got, want)
		}
	}
	check(2, "merged feature: closed this issue")
	check(3, "merged feature: ")
	check(5, "closed two: closed by merging this | closed three: ")
	evs, err := f.Store.RepoEvents(ctx, r.ID, 100)
	must(err)
	n := 0
	for _, ev := range evs {
		if ev.Kind == "issue" && ev.Summary == "admin closed #2 by merging PR #5" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d events for closing #2", n)
	}

	// editing it afterwards changes nothing
	merged := get(5)
	merged.Body = "Closes #4"
	must(f.EditIssue(ctx, e.admin, r, merged))
	check(4, "")
	check(2, "merged feature: closed this issue")

	var issue struct {
		State   string
		Closing []struct {
			Number int64
			State  string
			Closed bool `json:"closed_by_merge"`
		} `json:"closing_pull_requests"`
	}
	if code := e.api("GET", "/api/v1/repos/admin/app/issues/2", nil, &issue); code != 200 || issue.State != "closed" ||
		len(issue.Closing) != 1 || issue.Closing[0].Number != 5 || !issue.Closing[0].Closed {
		t.Errorf("API: issue %d %+v", code, issue)
	}
	var pull struct {
		Closes []struct{ Number int64 } `json:"closes_issues"`
	}
	if code := e.api("GET", "/api/v1/repos/admin/app/pulls/5", nil, &pull); code != 200 || len(pull.Closes) != 2 || pull.Closes[0].Number != 2 {
		t.Errorf("API: pull request %d %+v", code, pull)
	}
	if code, out := e.cliAs(e.admin, "issue", "view", "admin/app", "2"); code != 0 || !strings.Contains(out, "pull request #5 feature [merged]: closed this issue") {
		t.Errorf("issue view: %d\n%s", code, out)
	}

	// another branch than the default one closes nothing
	branch("fix")
	_, err = f.OpenPR(ctx, e.admin, r, "release", r, "fix", "backport", "Resolves #4")
	must(err)
	check(6, "open four: stays open: only merging into main closes issues")
	check(4, "open backport: won't close this issue: it targets release, not main")
	_, err = f.MergePR(ctx, e.admin, r, get(6), "merge")
	must(err)
	if s := get(4).State; s != "open" {
		t.Errorf("#4 is %s after a merge into release", s)
	}
}
