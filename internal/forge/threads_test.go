package forge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

func TestReviewThreads(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	ctx := context.Background()
	say := func(who *store.User, c store.Comment) (int64, error) {
		err := e.Comment(ctx, who, e.r, e.pr, &c)
		return c.ID, err
	}
	post := func(who *store.User, c store.Comment) int64 {
		t.Helper()
		id, err := say(who, c)
		e.must(err)
		return id
	}
	open := func(want int) {
		t.Helper()
		st, err := e.PRStatus(ctx, e.r, e.pr)
		e.must(err)
		if st.Unresolved != want {
			t.Errorf("%d open threads, want %d", st.Unresolved, want)
		}
	}
	e.reload()

	first := post(e.dave, store.Comment{Body: "why?", Review: "comment", Path: "a", Line: 1})
	plain := post(e.carol, store.Comment{Body: "nice"})
	reply := post(e.bob, store.Comment{Body: "because", ReplyTo: first})
	nested := post(e.dave, store.Comment{Body: "I see", ReplyTo: reply, Path: "b", Line: 7})
	open(1)
	cs, err := e.Store.Comments(ctx, e.pr.ID)
	e.must(err)
	ts := Threads(cs)
	if len(ts) != 2 || ts[0].ID != first || ts[1].ID != plain || len(ts[0].Replies) != 2 || ts[0].Replies[1].ID != nested {
		t.Fatalf("threads: %+v", ts)
	}
	if c := ts[0].Replies[1]; c.ReplyTo != first || c.Path != "" || c.Line != 0 || c.Review != "" {
		t.Errorf("a reply to a reply: %+v", c)
	}
	if ts[0].CommitSHA != e.pr.PR.HeadSHA {
		t.Errorf("the comment is for %q", ts[0].CommitSHA)
	}
	for what, c := range map[string]store.Comment{
		"a reply to a plain comment":   {Body: "x", ReplyTo: plain},
		"a reply to nothing":           {Body: "x", ReplyTo: 999},
		"an approval as reply":         {Body: "x", ReplyTo: first, Review: "approve"},
		"a comment on an unknown head": {Body: "x", Review: "comment", Path: "a", Line: 1, CommitSHA: strings.Repeat("a", 40)},
	} {
		if _, err := say(e.carol, c); err == nil {
			t.Errorf("%s works", what)
		}
	}
	other, err := e.CreateIssue(ctx, e.bob, e.r, "An issue", "")
	e.must(err)
	if err := e.Comment(ctx, e.bob, e.r, other, &store.Comment{Body: "x", ReplyTo: first}); err == nil {
		t.Error("a reply to a comment of something else")
	}

	// who resolves it
	byCarol := post(e.carol, store.Comment{Body: "and this?", Review: "comment", Path: "a"})
	for name, u := range map[string]*store.User{"a reader": e.dave, "a guest": e.guest, "nobody": nil} {
		if err := e.ResolveThread(ctx, u, e.r, e.pr, byCarol, true); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := e.ResolveThread(ctx, e.carol, e.r, e.pr, plain, true); err == nil {
		t.Error("resolved a plain comment")
	}
	if err := e.ResolveThread(ctx, e.carol, e.r, other, first, true); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("through another issue: %v", err)
	}
	open(2)

	// a branch may want them resolved; the request to merge waits for it
	e.must(e.SetProtection(ctx, e.admin, e.r, protect.Rule{Pattern: "main", Push: protect.PushWrite, BlockOnThreads: true}))
	rules, err := e.Store.Protections(ctx, e.r.ID)
	e.must(err)
	if !slices.ContainsFunc(rules, func(r protect.Rule) bool { return r.Pattern == "main" && r.BlockOnThreads }) {
		t.Errorf("rules: %+v", rules)
	}
	if _, err := e.MergePR(ctx, e.carol, e.r, e.pr, "merge"); err == nil || !strings.Contains(err.Error(), "2 review thread(s) not resolved") {
		t.Errorf("merging with open threads: %v", err)
	}
	e.set(e.carol, MergeOptions{})
	e.must(e.ResolveThread(ctx, e.dave, e.r, e.pr, nested, true)) // who started it
	e.must(e.ResolveThread(ctx, e.carol, e.r, e.pr, first, true))
	e.loop()
	e.is("one is open", "open", true)
	c, err := e.Store.Comment(ctx, e.pr.ID, first)
	e.must(err)
	if c.ResolvedBy != "dave" || c.ResolvedAt.IsZero() {
		t.Errorf("resolved by %q at %v", c.ResolvedBy, c.ResolvedAt)
	}
	e.must(e.ResolveThread(ctx, e.bob, e.r, e.pr, first, false)) // the author of the pull request
	e.must(e.ResolveThread(ctx, e.bob, e.r, e.pr, byCarol, true))
	open(1)
	e.loop()
	e.is("one is open again", "open", true)
	e.must(e.ResolveThread(ctx, e.bob, e.r, e.pr, first, true))
	e.loop()
	e.is("all are resolved", "merged", false)
}

func TestParseSuggestion(t *testing.T) {
	t.Parallel()
	for _, x := range []struct {
		body, rest string
		lines      []string
		none       bool
	}{
		{body: "no suggestion", none: true},
		{body: "```suggestion\nx\n```", lines: []string{"x"}},
		{body: "better:\r\n\r\n```suggestion\r\n  a\r\n\r\n\tb\r\n```\r\nok?", rest: "better:\n\nok?", lines: []string{"  a", "", "\tb"}},
		{body: "```suggestion\n```", lines: []string{}},
		{body: "````suggestion\n```\nx\n```\n````", lines: []string{"```", "x", "```"}},
		{body: "```suggestion\nx", none: true},
		{body: "```suggestion\nx\n```\n```suggestion\ny\n```", none: true},
		{body: "````md\n```suggestion\nx\n```\n````", none: true},
		{body: "```go\nx\n```", none: true},
		{body: "    ```suggestion\n    x\n    ```", none: true},
	} {
		s := ParseSuggestion(x.body)
		if (s == nil) != x.none || s != nil && (s.Rest != x.rest || !slices.Equal(s.Lines, x.lines)) {
			t.Errorf("%q: %+v", x.body, s)
		}
	}
}

func TestReplaceLine(t *testing.T) {
	t.Parallel()
	for _, x := range []struct {
		text  string
		n     int
		lines []string
		want  string // "" = refused
	}{
		{"a\nb\nc\n", 2, []string{"x", "y"}, "a\nx\ny\nc\n"},
		{"a\nb\nc\n", 2, nil, "a\nc\n"},
		{"a\r\nb\r\n", 1, []string{"x", "y"}, "x\r\ny\r\nb\r\n"},
		{"a\nb", 2, []string{"x", "y"}, "a\nx\ny"},
		{"a\r\nb", 2, []string{"x", "y"}, "a\r\nx\r\ny"},
		{"a\n", 2, []string{"x"}, ""},
		{"a\n", 3, []string{"x"}, ""},
		{"", 1, []string{"x"}, ""},
	} {
		got, err := replaceLine([]byte(x.text), x.n, x.lines)
		if string(got) != x.want || (err != nil) != (x.want == "") {
			t.Errorf("%q, line %d: %q, %v", x.text, x.n, got, err)
		}
	}
}

func TestApplySuggestion(t *testing.T) {
	t.Parallel()
	e := newAutoEnv(t)
	ctx := context.Background()
	e.save("feat", "", "one\ntwo\nthree\nfour\nfive\n")
	e.reload()
	suggest := func(line int, text string) int64 {
		t.Helper()
		c := store.Comment{Body: "try\n```suggestion\n" + text + "```", Review: "comment", Path: "a", Line: line}
		e.must(e.Comment(ctx, e.dave, e.r, e.pr, &c))
		return c.ID
	}
	apply := func(who *store.User, id int64) error {
		_, err := e.ApplySuggestion(ctx, who, e.r, e.pr, id, "")
		return err
	}
	file := func() string {
		t.Helper()
		b, _, err := e.Git(e.r).Blob(ctx, "refs/heads/feat", "a", 1<<10)
		e.must(err)
		return string(b)
	}
	two, four, five := suggest(2, "2\n2b\n"), suggest(4, ""), suggest(5, "5\n")
	again := suggest(2, "zwei\n")
	for name, u := range map[string]*store.User{"a reader": e.dave, "a guest": e.guest, "nobody": nil} {
		if err := apply(u, two); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	e.must(e.EditComment(ctx, e.dave, e.r, e.pr, five, "```suggestion\nFIVE\n```"))
	if _, err := e.ApplySuggestion(ctx, e.bob, e.r, e.pr, five, ParseSuggestion("```suggestion\n5\n```").Seen); err == nil || !strings.Contains(err.Error(), "edited") {
		t.Errorf("applied another text than was shown: %v", err)
	}

	// they are all for the version before the first one is applied
	sha, err := e.ApplySuggestion(ctx, e.bob, e.r, e.pr, two, "")
	e.must(err)
	e.must(apply(e.bob, five))
	e.must(apply(e.bob, four))
	if got := file(); got != "one\n2\n2b\nthree\nFIVE\n" {
		t.Errorf("the file: %q", got)
	}
	if ci, err := e.Git(e.r).Commit(ctx, sha); err != nil || ci.Author != "bob" || !strings.Contains(ci.Subject, "suggestion by dave") {
		t.Errorf("commit: %+v, %v", ci, err)
	}
	c, err := e.Store.Comment(ctx, e.pr.ID, two)
	e.must(err)
	if c.ResolvedBy != "bob" {
		t.Errorf("resolved by %q", c.ResolvedBy)
	}
	if err := apply(e.bob, two); err == nil || !strings.Contains(err.Error(), "resolved") {
		t.Errorf("twice: %v", err)
	}
	if err := apply(e.bob, again); !errors.Is(err, ErrOutdated) {
		t.Errorf("for a line that is gone: %v", err)
	}

	// in a reply
	e.reload()
	r := store.Comment{Body: "or\n```suggestion\nONE\n```", ReplyTo: again}
	e.must(e.Comment(ctx, e.carol, e.r, e.pr, &r))
	if err := apply(e.bob, r.ID); !errors.Is(err, ErrOutdated) {
		t.Errorf("a reply is about the line of its thread: %v", err)
	}
	root := suggest(1, "eins\n")
	r = store.Comment{Body: "or\n```suggestion\nONE\n```", ReplyTo: root}
	e.must(e.Comment(ctx, e.carol, e.r, e.pr, &r))
	e.must(e.SetProtection(ctx, e.admin, e.r, protect.Rule{Pattern: "feat", Push: protect.PushAdmin}))
	if err := apply(e.bob, r.ID); err == nil || file() != "one\n2\n2b\nthree\nFIVE\n" {
		t.Errorf("past the branch protection: %v", err)
	}
	e.must(e.RemoveProtection(ctx, e.admin, e.r, "feat"))
	e.must(apply(e.bob, r.ID))
	if got := file(); got != "ONE\n2\n2b\nthree\nFIVE\n" {
		t.Errorf("the file: %q", got)
	}

	last := suggest(1, "x\n")
	e.reload()
	e.must(e.SetIssueState(ctx, e.bob, e.r, e.pr, "closed"))
	e.reload()
	if err := apply(e.bob, last); err == nil {
		t.Error("applied to a closed pull request")
	}
}
