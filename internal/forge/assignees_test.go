package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
)

func TestAssign(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default())
	ctx := context.Background()
	i, err := e.CreateIssue(ctx, e.dave, e.r, "Broken", "")
	e.must(err)
	e.told()
	do := func(who *store.User, add, remove []string) error {
		_, err := e.Assign(ctx, who, e.r, i, add, remove)
		return err
	}
	is := func(when string, want ...string) {
		t.Helper()
		cur, err := e.Store.IssueByID(ctx, i.ID)
		e.must(err)
		if !slices.Equal(cur.Assignees, want) {
			t.Errorf("%s: assigned to %q, want %q", when, cur.Assignees, want)
		}
	}

	// who may assign whom
	for name, u := range map[string]*store.User{"a reader": e.dave, "a guest": e.guest, "nobody": nil} {
		if err := do(u, []string{"bob"}, nil); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, n := range []string{"guest", "nosuch", ""} {
		if err := do(e.bob, []string{"carol", n}, nil); err == nil || !strings.Contains(err.Error(), "can't be assigned") {
			t.Errorf("assigned %q: %v", n, err)
		}
	}
	if _, err := e.Assign(ctx, e.bob, e.r, e.pr, []string{"dave"}, nil); err == nil {
		t.Error("assigned a reader who doesn't take part")
	}
	is("at first")

	// who is told
	e.must(do(e.bob, []string{"CAROL", "@me", "dave"}, nil))
	is("assigned", "bob", "carol", "dave")
	if got := e.told(); got != "carol:assigned dave:assigned" {
		t.Errorf("assigned: told %q", got)
	}
	if changed, err := e.Assign(ctx, e.bob, e.r, i, []string{"carol"}, nil); err != nil || changed {
		t.Errorf("again: %v, %v", changed, err)
	}
	if got := e.told(); got != "" {
		t.Errorf("again: told %q", got)
	}
	e.must(e.Comment(ctx, e.admin, e.r, i, &store.Comment{Body: "hm"}))
	if got := e.told(); got != "bob:takes_part carol:takes_part dave:takes_part" {
		t.Errorf("a comment: told %q", got)
	}

	// removing: others with write access, oneself always
	if err := do(e.dave, nil, []string{"carol"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a reader removes somebody: %v", err)
	}
	if err := do(e.dave, nil, []string{"@me", "carol"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a reader removes somebody, too: %v", err)
	}
	if err := do(e.bob, []string{"carol"}, []string{"Carol"}); err == nil {
		t.Error("both assigned and removed")
	}
	e.must(do(e.dave, nil, []string{"Dave"}))
	e.must(do(e.bob, []string{"admin"}, []string{"carol"}))
	is("changed", "admin", "bob")
	if got := e.told(); got != "admin:assigned carol:assigned" {
		t.Errorf("changed: told %q", got)
	}

	// who lost access can be removed, but isn't told
	e.must(e.RemoveCollaborator(ctx, e.admin, e.r, e.bob.ID))
	e.told()
	r, err := e.Store.RepoByID(ctx, e.r.ID)
	e.must(err)
	_, err = e.Assign(ctx, e.carol, r, i, nil, []string{"bob"})
	e.must(err)
	is("without bob", "admin")
	if got := e.told(); got != "" {
		t.Errorf("no access: told %q", got)
	}
	if _, err := e.Assign(ctx, e.carol, r, e.pr, []string{"bob"}, nil); err == nil {
		t.Error("assigned the author, who can't read it any more")
	}
}

func TestAssignLimit(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default())
	ctx := context.Background()
	var names []string
	for n := range store.MaxAssignees + 1 {
		name := fmt.Sprintf("u%d", n)
		_, err := e.Store.CreateUser(ctx, name, false, false)
		e.must(err)
		e.must(e.SetCollaborator(ctx, e.admin, e.r, name, "write"))
		names = append(names, name)
	}
	if _, err := e.Assign(ctx, e.bob, e.r, e.pr, names, nil); err == nil {
		t.Error("too many at once")
	}
	_, err := e.Assign(ctx, e.bob, e.r, e.pr, names[1:], nil)
	e.must(err)
	if _, err := e.Assign(ctx, e.bob, e.r, e.pr, names[:1], nil); err == nil {
		t.Error("one too many")
	}
	_, err = e.Assign(ctx, e.bob, e.r, e.pr, names[:1], names[1:2])
	e.must(err)
}

func TestOpenIssueWithAssignees(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default())
	ctx := context.Background()
	e.told()
	if _, err := e.OpenIssue(ctx, e.dave, e.r, NewIssue{Title: "x", Assignees: []string{"bob"}}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a reader: %v", err)
	}
	if _, err := e.OpenIssue(ctx, e.bob, e.r, NewIssue{Title: "x", Assignees: []string{"dave"}}); err == nil {
		t.Error("assigned who doesn't take part")
	}
	if n, err := e.Store.CountIssues(ctx, e.r.ID, store.IssueFilter{}); err != nil || n != 0 {
		t.Errorf("%d issues are open, %v", n, err)
	}
	i, err := e.OpenIssue(ctx, e.bob, e.r, NewIssue{Title: "x", Assignees: []string{"@me", "carol"}})
	e.must(err)
	if !slices.Equal(i.Assignees, []string{"bob", "carol"}) {
		t.Errorf("assigned to %q", i.Assignees)
	}
	if got := e.told(); !strings.Contains(got, "carol:assigned") {
		t.Errorf("told %q", got)
	}
}

func TestFilterIssues(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, config.Default())
	ctx := context.Background()
	open := func(labels string, who ...string) {
		t.Helper()
		i, err := e.OpenIssue(ctx, e.admin, e.r, NewIssue{Title: "x", Assignees: who})
		e.must(err)
		if labels != "" {
			i.Labels = strings.Split(labels, ",")
			e.must(e.EditIssue(ctx, e.admin, e.r, i))
		}
	}
	open("bug,ui", "bob") // 2; 1 is the pull request
	open("bug-fix", "bob", "carol")
	open("ui")
	open("100%,b_g")
	for _, x := range []struct {
		labels []string
		who    string
		want   []int64
	}{
		{nil, "", []int64{5, 4, 3, 2}},
		{[]string{"bug"}, "", []int64{2}},
		{[]string{"ui"}, "", []int64{4, 2}},
		{[]string{"ui", "bug"}, "", []int64{2}},
		{[]string{" ui , bug ", ""}, "", []int64{2}},
		{[]string{"b_g"}, "", []int64{5}},
		{[]string{"100%"}, "", []int64{5}},
		{[]string{"%"}, "", nil},
		{nil, "bob", []int64{3, 2}},
		{nil, "@me", []int64{3}},
		{nil, "@none", []int64{5, 4}},
		{[]string{"ui"}, "@none", []int64{4}},
		{nil, "nosuch", nil},
	} {
		f := store.IssueFilter{State: "open"}
		e.must(FilterIssues(e.carol, &f, x.labels, x.who))
		is, err := e.Store.ListIssues(ctx, e.r.ID, f)
		e.must(err)
		var got []int64
		for _, i := range is {
			got = append(got, i.Number)
		}
		n, err := e.Store.CountIssues(ctx, e.r.ID, f)
		e.must(err)
		if !slices.Equal(got, x.want) || n != len(x.want) {
			t.Errorf("labels %q, assignee %q: %v (%d), want %v", x.labels, x.who, got, n, x.want)
		}
	}
	if err := FilterIssues(nil, &store.IssueFilter{}, nil, "@me"); err == nil {
		t.Error("nobody has issues")
	}
	if err := FilterIssues(nil, &store.IssueFilter{}, []string{"a,b,c,d,e,f,g,h,i,j,k"}, ""); err == nil {
		t.Error("too many labels")
	}
	if ls, err := e.Store.IssueLabels(ctx, e.r.ID, false); err != nil || !slices.Equal(ls, []string{"100%", "b_g", "bug", "bug-fix", "ui"}) {
		t.Errorf("labels %q, %v", ls, err)
	}
	if as, err := e.Store.Assignees(ctx, e.r.ID, false); err != nil || !slices.Equal(as, []string{"bob", "carol"}) {
		t.Errorf("assignees %q, %v", as, err)
	}
	if as, err := e.Store.Assignees(ctx, e.r.ID, true); err != nil || len(as) != 0 {
		t.Errorf("assignees of pull requests %q, %v", as, err)
	}
}

func TestChangedNames(t *testing.T) {
	t.Parallel()
	add, remove := ChangedNames([]string{"bob", "carol"}, []string{"Carol", "dave"})
	if !slices.Equal(add, []string{"dave"}) || !slices.Equal(remove, []string{"bob"}) {
		t.Errorf("added %q, removed %q", add, remove)
	}
}
