package webui

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

// Everything here changes something for the signed-in user. The forge
// package decides what they may do; pages only hide what it would refuse.

func see(w http.ResponseWriter, r *http.Request, to string) error {
	http.Redirect(w, r, to, http.StatusSeeOther)
	return nil
}

// owners lists the accounts a user can create repositories in.
func (u *UI) owners(r *http.Request) ([]string, error) {
	me := viewer(r)
	all, err := u.F.Store.ListUsers(r.Context())
	if err != nil {
		return nil, err
	}
	out := []string{me.Name}
	for _, o := range all {
		if o.IsOrg && u.F.Store.CanCreateIn(r.Context(), me, o) {
			out = append(out, o.Name)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- repositories

type newRepoPage struct {
	page
	Owners            []string
	Owner, Name, Desc string
	Private, LFS      bool
	Err               string
}

func (u *UI) newRepo(w http.ResponseWriter, r *http.Request) error {
	own, err := u.owners(r)
	if err != nil {
		return err
	}
	d := newRepoPage{page: u.page(r, "New repository"), Owners: own, Owner: r.FormValue("owner"), Private: true}
	if r.Method != http.MethodPost {
		return u.render(w, 200, "newrepo", d)
	}
	d.Name, d.Desc, d.Private, d.LFS = line(r, "name"), line(r, "description"), ticked(r, "private"), ticked(r, "lfs")
	rp, err := u.F.CreateRepoWith(r.Context(), viewer(r), d.Owner, d.Name, d.Desc, forge.RepoOptions{Private: d.Private, LFS: d.LFS})
	if err != nil {
		d.Err = err.Error()
		return u.render(w, http.StatusUnprocessableEntity, "newrepo", d)
	}
	return see(w, r, "/"+rp.FullName())
}

func (u *UI) fork(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "code", "Fork")
	if err != nil {
		return err
	}
	if r.Method == http.MethodPost {
		f, err := u.F.Fork(r.Context(), viewer(r), p.Repo.Repo, r.PostFormValue("owner"))
		if err != nil {
			return err
		}
		return see(w, r, "/"+f.FullName())
	}
	own, err := u.owners(r)
	if err != nil {
		return err
	}
	own = slices.DeleteFunc(own, func(o string) bool { return strings.EqualFold(o, p.Repo.Owner) })
	return u.render(w, 200, "fork", struct {
		page
		Owners []string
	}{p, own})
}

func (u *UI) watch(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "code", "")
	if err != nil {
		return err
	}
	if err := u.F.WatchRepo(r.Context(), viewer(r), p.Repo.Repo, r.PostFormValue("on") != ""); err != nil {
		return err
	}
	return see(w, r, p.Repo.Path())
}

// ---------------------------------------------------------------- issues

type newIssuePage struct {
	page
	Subject, Body, Err string
	Column             string // of the board, for writers
	Assignees          string
	MayAssign          bool
	Assign             []string // whom to suggest for that

	Templates []*forge.IssueTemplate
	Choose    bool                 // one of them, first
	Template  *forge.IssueTemplate // the chosen one
	Assigns   []string             // whom it assigns, if the viewer can't choose
}

// From is the link to the form with a template, or without one.
func (d newIssuePage) From(id string) string {
	q := url.Values{"template": {id}}
	if d.Column != "" {
		q.Set("column", d.Column)
	}
	return "?" + q.Encode()
}

func (u *UI) newIssue(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "issues", "New issue")
	if err != nil {
		return err
	}
	if r.Method != http.MethodPost && p.Repo.Archived {
		return see(w, r, escapePath(p.Repo.Path()+"/issues"))
	}
	d := newIssuePage{page: p, Subject: r.FormValue("title"), Body: r.FormValue("body"), Column: r.FormValue("column"), Assignees: r.FormValue("assignees")}
	if d.MayAssign = u.F.MayAssign(r.Context(), p.Me, p.Repo.Repo); d.MayAssign {
		if d.Assign, err = u.F.SuggestedAssignees(r.Context(), p.Me, p.Repo.Repo, nil); err != nil {
			return err
		}
	}
	if d.Templates, err = u.F.IssueTemplates(r.Context(), p.Me, p.Repo.Repo); err != nil {
		return err
	}
	id := r.FormValue("template")
	if id != "" {
		if d.Template, err = u.F.IssueTemplate(r.Context(), p.Me, p.Repo.Repo, id); err != nil {
			d.Err = err.Error() // the form goes on without it
		}
	}
	if t := d.Template; t != nil {
		names := u.F.TemplateAssignees(r.Context(), p.Me, p.Repo.Repo, t)
		if !d.MayAssign {
			d.Assigns = names
		} else if r.Method != http.MethodPost && d.Assignees == "" {
			d.Assignees = strings.Join(names, ", ")
		}
		if r.Method != http.MethodPost {
			d.Subject, d.Body = cmp.Or(d.Subject, t.Title), cmp.Or(d.Body, t.Body)
		}
	}
	if r.Method != http.MethodPost {
		d.Choose = len(d.Templates) > 0 && d.Template == nil && d.Subject == "" && d.Body == "" && (id != "" || !r.URL.Query().Has("template"))
		code := http.StatusOK
		if d.Err != "" {
			code = http.StatusNotFound
		}
		return u.render(w, code, "newissue", d)
	}
	var col int64
	if d.Column != "" {
		if col, err = strconv.ParseInt(d.Column, 10, 64); err != nil {
			return errors.New("invalid column")
		}
	}
	n := forge.NewIssue{Title: d.Subject, Assignees: forge.SplitNames(d.Assignees), Template: id}
	if d.MayAssign && n.Assignees == nil {
		n.Assignees = []string{} // nobody, whatever the template says
	}
	var i *store.Issue
	if d.Body, err = u.addFiles(r, p.Repo.Repo, d.Body); err == nil {
		n.Body = d.Body
		i, err = u.F.OpenIssue(r.Context(), viewer(r), p.Repo.Repo, n)
	}
	if err != nil && i != nil {
		return err // it is open: don't offer to do that again
	}
	if err != nil {
		d.Err = err.Error()
		return u.render(w, http.StatusUnprocessableEntity, "newissue", d)
	}
	if d.Column != "" && p.Repo.CanWrite() { // at its top
		if err := u.F.MoveCard(r.Context(), p.Me, p.Repo.Repo, i, col, 0); err != nil {
			return fmt.Errorf("issue #%d is open, but it could not be put into that column: %w", i.Number, err)
		}
		return see(w, r, escapePath(p.Repo.Path()+"/board"))
	}
	return see(w, r, fmt.Sprintf("%s/issues/%d", p.Repo.Path(), i.Number))
}

func parseLabels(s string) []string {
	out := []string{}
	for _, l := range strings.Split(s, ",") {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

func (u *UI) issueAction(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	p, _, err := u.repo(r, "issues", "")
	if err != nil {
		return err
	}
	rp := p.Repo.Repo
	n, err := pathNum(r)
	if err != nil {
		return err
	}
	i, err := u.F.Store.IssueByNumber(ctx, rp.ID, n)
	if err != nil {
		return err
	}
	kind := "issues"
	if i.IsPR {
		kind = "pulls"
	}
	at := fmt.Sprintf("%s/%s/%d", p.Repo.Path(), kind, n)
	body := strings.TrimSpace(strings.ReplaceAll(r.PostFormValue("body"), "\r\n", "\n"))
	state := r.PostFormValue("state")
	if state != "" && state != "open" && state != "closed" {
		return errors.New("the state must be open or closed")
	}
	action := r.PathValue("action")
	if action == "comment" || action == "edit" || action == "edit-comment" || action == "review" {
		if body, err = u.addFiles(r, rp, body); err != nil {
			return err
		}
	}

	switch {
	case action == "comment": // and optionally close or reopen
		c := &store.Comment{Body: body}
		if file := r.PostFormValue("path"); file != "" && i.IsPR {
			line, err := strconv.Atoi(r.PostFormValue("line"))
			if err != nil || line < 1 {
				return errors.New("invalid line")
			}
			if body == "" {
				return errors.New("comment is empty")
			}
			c.Path, c.Line, c.Review, c.CommitSHA = file, line, "comment", r.PostFormValue("head")
			at += "/files"
		}
		if to := r.PostFormValue("reply_to"); to != "" {
			if c.ReplyTo, err = strconv.ParseInt(to, 10, 64); err != nil || body == "" {
				return errors.New("the reply is empty")
			}
			if r.PostFormValue("view") == "files" {
				at += "/files"
			}
		}
		if body != "" || state == "" {
			if err := u.F.Comment(ctx, me, rp, i, c); err != nil {
				return err
			}
			if c.ReplyTo != 0 && r.PostFormValue("resolve") != "" {
				if err := u.F.ResolveThread(ctx, me, rp, i, c.ReplyTo, true); err != nil {
					return err
				}
			}
			at += fmt.Sprintf("#c%d", c.ID)
		}
		if state != "" && state != i.State {
			if err := u.F.SetIssueState(ctx, me, rp, i, state); err != nil {
				return err
			}
		}
	case action == "edit":
		title := strings.TrimSpace(r.PostFormValue("title"))
		if title == "" {
			return errors.New("title is required")
		}
		i.Title, i.Body, i.Labels = title, body, parseLabels(r.PostFormValue("labels"))
		if err := u.F.EditIssue(ctx, me, rp, i); err != nil {
			return err
		}
	case action == "edit-comment":
		id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
		if err != nil {
			return errors.New("invalid comment")
		}
		if err := u.F.EditComment(ctx, me, rp, i, id, body); err != nil {
			return err
		}
		at += fmt.Sprintf("#c%d", id)
	case action == "apply-suggestion":
		id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
		if err != nil {
			return errors.New("invalid comment")
		}
		if _, err := u.F.ApplySuggestion(ctx, me, rp, i, id, r.PostFormValue("seen")); err != nil {
			return err
		}
		if r.PostFormValue("view") == "files" {
			at += "/files"
		}
		at += fmt.Sprintf("#c%d", id)
	case action == "resolve-thread":
		id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
		if err != nil {
			return errors.New("invalid comment")
		}
		if err := u.F.ResolveThread(ctx, me, rp, i, id, r.PostFormValue("on") != ""); err != nil {
			return err
		}
		if r.PostFormValue("view") == "files" {
			at += "/files"
		}
		at += fmt.Sprintf("#t%d", id)
	case action == "watch":
		if err := u.F.WatchIssue(ctx, me, rp, i, r.PostFormValue("on") != ""); err != nil {
			return err
		}
	case action == "move" && !i.IsPR:
		if err := u.moveCard(r, rp, i); err != nil {
			return err
		}
	case action == "review" && i.IsPR:
		ev := r.PostFormValue("event")
		if ev != "approve" && ev != "changes" && ev != "comment" {
			return errors.New("choose what to do: comment, approve or request changes")
		}
		if ev == "comment" && body == "" {
			return errors.New("comment is empty")
		}
		head, err := shownHead(r)
		if err != nil {
			return err
		}
		c := &store.Comment{Body: body, Review: ev, CommitSHA: head}
		if err := u.F.Comment(ctx, me, rp, i, c); err != nil {
			return err
		}
		at += fmt.Sprintf("#c%d", c.ID)
	case action == "assign":
		if _, err := u.F.Assign(ctx, me, rp, i, forge.SplitNames(r.PostFormValue("add")), forge.SplitNames(r.PostFormValue("remove"))); err != nil {
			return err
		}
	case action == "ask-review" && i.IsPR:
		if _, err := u.F.RequestReviews(ctx, me, rp, i, forge.SplitNames(r.PostFormValue("reviewers"))); err != nil {
			return err
		}
	case action == "withdraw-review" && i.IsPR:
		if err := u.F.WithdrawReviewRequest(ctx, me, rp, i, r.PostFormValue("user")); err != nil {
			return err
		}
	case action == "draft" && i.IsPR:
		if err := u.F.SetDraft(ctx, me, rp, i, r.PostFormValue("on") != ""); err != nil {
			return err
		}
	case action == "merge" && i.IsPR:
		m := r.PostFormValue("method")
		if m != "merge" && m != "squash" && m != "ff" {
			return errors.New("unknown merge method")
		}
		head, err := shownHead(r)
		if err != nil {
			return err
		}
		o := forge.MergeOptions{Method: m, Head: head, DeleteBranch: r.PostFormValue("delete") != ""}
		if r.PostFormValue("when") == "ready" {
			_, _, err = u.F.MergeWhenReady(ctx, me, rp, i, o)
		} else {
			_, err = u.F.Merge(ctx, me, rp, i, o)
		}
		if err != nil {
			return err
		}
	case action == "cancel-merge" && i.IsPR:
		if err := u.F.CancelAutoMerge(ctx, me, rp, i); err != nil {
			return err
		}
	case (action == "revert" || action == "cherry-pick") && i.IsPR:
		do := u.F.RevertPR
		if action == "cherry-pick" {
			do = u.F.CherryPickPR
		}
		res, err := do(ctx, me, rp, i, applyOptions(r))
		if err != nil {
			return err
		}
		return applied(w, r, p, res)
	default:
		return store.ErrNotFound
	}
	return see(w, r, escapeAnchored(at))
}

// shownHead is the head commit that the page showed: only that one is approved
// or merged, not what somebody pushed since then.
func shownHead(r *http.Request) (string, error) {
	head := r.PostFormValue("head")
	if head == "" {
		return "", errors.New("the form doesn't say which commit it is about. Go back, reload and try again")
	}
	return head, nil
}

// escapeAnchored escapes a path that may end in #anchor.
func escapeAnchored(p string) string {
	p, frag, _ := strings.Cut(p, "#")
	return (&url.URL{Path: p, Fragment: frag}).String()
}

func (u *UI) moveCard(r *http.Request, rp *store.Repo, i *store.Issue) error {
	col, err := strconv.ParseInt(r.PostFormValue("column"), 10, 64)
	if err != nil {
		return errors.New("invalid column")
	}
	index, _ := strconv.Atoi(r.PostFormValue("index"))
	return u.F.MoveCard(r.Context(), viewer(r), rp, i, col, index)
}

func (u *UI) preview(w http.ResponseWriter, r *http.Request) error {
	var resolve resolver
	if full := r.PostFormValue("repo"); full != "" {
		if rp, _, err := u.F.ResolveRepo(r.Context(), viewer(r), full, store.AccessRead); err == nil {
			resolve = u.resolver(r, rp)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, err := w.Write([]byte(comments(resolve, r.PostFormValue("body"))[0]))
	return err
}

// ---------------------------------------------------------------- pull requests

type headBranch struct{ Value, Label string }

type newPullPage struct {
	page
	Bases                    []string
	Heads                    []headBranch
	Base, Head               string
	Subject, Body, Err, Note string
	Days                     []commitDay
	Diff                     []diffFile
	Ready                    bool // both branches are chosen and differ
}

func (u *UI) newPull(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	p, g, err := u.repo(r, "pulls", "New pull request")
	if err != nil {
		return err
	}
	if r.Method != http.MethodPost && p.Repo.Archived {
		return see(w, r, escapePath(p.Repo.Path()+"/pulls"))
	}
	rp := p.Repo.Repo
	d := newPullPage{page: p, Base: r.FormValue("base"), Head: r.FormValue("head"), Subject: r.FormValue("title"), Body: r.FormValue("body")}
	if d.Base == "" {
		d.Base = rp.DefaultBranch
	}
	own, err := g.Branches(ctx)
	if err != nil {
		return err
	}
	for _, b := range own {
		d.Bases = append(d.Bases, b.Name)
		d.Heads = append(d.Heads, headBranch{b.Name, b.Name})
	}
	all, err := u.F.VisibleRepos(ctx, me)
	if err != nil {
		return err
	}
	for _, f := range all {
		if f.ForkOf != rp.ID || u.F.AccessLevel(ctx, me, f) < store.AccessWrite {
			continue
		}
		bs, err := u.F.Git(f).Branches(ctx)
		if err != nil {
			return err
		}
		for _, b := range bs {
			v := f.FullName() + ":" + b.Name
			d.Heads = append(d.Heads, headBranch{v, v})
		}
	}

	head, branch := rp, d.Head
	if full, b, ok := strings.Cut(d.Head, ":"); ok {
		if head, _, err = u.F.ResolveRepo(ctx, me, full, store.AccessRead); err != nil {
			return store.ErrNotFound
		}
		branch = b
	}
	if r.Method == http.MethodPost {
		var i *store.Issue
		if d.Body, err = u.addFiles(r, rp, d.Body); err == nil {
			i, err = u.F.CreatePR(ctx, me, rp, d.Base, head, branch, d.Subject, d.Body, r.PostFormValue("draft") != "")
		}
		if err == nil {
			return see(w, r, fmt.Sprintf("%s/pulls/%d", p.Repo.Path(), i.Number))
		}
		d.Err = err.Error()
	}
	if branch != "" && !(head.ID == rp.ID && branch == d.Base) {
		if err := u.compare(r, &d, g, head, branch); err != nil {
			return err
		}
	}
	code := 200
	if d.Err != "" {
		code = http.StatusUnprocessableEntity
	}
	return u.render(w, code, "newpull", d)
}

// compare fills in what a pull request would contain.
func (u *UI) compare(r *http.Request, d *newPullPage, g *gitx.Repo, head *store.Repo, branch string) error {
	ctx := r.Context()
	d.Ready = true
	if head.ID != d.Repo.ID {
		if d.Subject == "" {
			if c, err := u.F.Git(head).Commit(ctx, "refs/heads/"+branch); err == nil {
				d.Subject = c.Subject
			}
		}
		d.Note = "The commits and changes show up once the pull request is open."
		return nil
	}
	base, err1 := g.ResolveRef(ctx, "refs/heads/"+d.Base)
	tip, err2 := g.ResolveRef(ctx, "refs/heads/"+branch)
	if err1 != nil || err2 != nil {
		return store.ErrNotFound
	}
	mb, err := g.MergeBase(ctx, base, tip)
	if err != nil {
		d.Ready, d.Note = false, "These branches have no common history."
		return nil
	}
	cs, err := g.CommitsBetween(ctx, mb, tip)
	if err != nil {
		return err
	}
	if len(cs) == 0 {
		d.Ready, d.Note = false, fmt.Sprintf("%s already contains everything in %s.", d.Base, branch)
		return nil
	}
	if d.Subject == "" && r.Method != http.MethodPost {
		d.Subject = cs[0].Subject
	}
	u.F.VerifyCommits(ctx, cs)
	files, err := g.Diff(ctx, mb, tip)
	if err != nil {
		return err
	}
	d.Days, d.Diff = groupByDay(cs), renderDiff(files)
	return nil
}

// ---------------------------------------------------------------- pipelines

func parseKeyValueLines(raw string) map[string]string {
	var out map[string]string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func (u *UI) trigger(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "runs", "")
	if err != nil {
		return err
	}
	inputs := parseKeyValueLines(r.PostFormValue("inputs"))
	env := parseKeyValueLines(r.PostFormValue("env"))
	runs, err := u.F.TriggerManualWithOptions(r.Context(), viewer(r), p.Repo.Repo, r.PostFormValue("ref"), strings.TrimSpace(r.PostFormValue("pipeline")), inputs, env)
	if err != nil {
		return err
	}
	to := p.Repo.Path() + "/runs"
	if len(runs) == 1 {
		to += fmt.Sprintf("/%d", runs[0].Number)
	}
	return see(w, r, to)
}

func (u *UI) runAction(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	p, _, err := u.repo(r, "runs", "")
	if err != nil {
		return err
	}
	n, err := pathNum(r)
	if err != nil {
		return err
	}
	run, err := u.F.Store.RunByNumber(ctx, p.Repo.ID, n)
	if err != nil {
		return err
	}
	switch r.PathValue("action") {
	case "cancel":
		err = u.F.CancelRun(ctx, me, p.Repo.Repo, run)
	case "cancel-job":
		id, e := strconv.ParseInt(r.PostFormValue("job"), 10, 64)
		if e != nil {
			return store.ErrNotFound
		}
		if e := u.F.CancelJob(ctx, me, p.Repo.Repo, run, id); e != nil {
			return e
		}
		return see(w, r, fmt.Sprintf("%s/runs/%d?job=%d", p.Repo.Path(), n, id))
	case "approve":
		err = u.F.ApproveRun(ctx, me, p.Repo.Repo, run)
	case "rerun":
		err = u.F.RerunRun(ctx, me, p.Repo.Repo, run, false)
	case "start":
		id, e := strconv.ParseInt(r.PostFormValue("job"), 10, 64)
		if e != nil {
			return store.ErrNotFound
		}
		j, e := u.F.StartJob(ctx, me, p.Repo.Repo, run, id)
		if e != nil {
			return e
		}
		return see(w, r, fmt.Sprintf("%s/runs/%d?job=%d", p.Repo.Path(), n, j.ID))
	case "retry":
		id, e := strconv.ParseInt(r.PostFormValue("job"), 10, 64)
		if e != nil {
			return store.ErrNotFound
		}
		nj, e := u.F.RetryJob(ctx, me, p.Repo.Repo, run, id)
		if e != nil {
			return e
		}
		return see(w, r, fmt.Sprintf("%s/runs/%d?job=%d", p.Repo.Path(), n, nj.ID))
	case "approve-deployment":
		id, e := strconv.ParseInt(r.PostFormValue("job"), 10, 64)
		if e != nil {
			return store.ErrNotFound
		}
		j, e := u.F.ApproveDeployment(ctx, me, p.Repo.Repo, run, id)
		if e != nil {
			return e
		}
		return see(w, r, fmt.Sprintf("%s/runs/%d?job=%d", p.Repo.Path(), n, j.ID))
	case "reject-deployment":
		id, e := strconv.ParseInt(r.PostFormValue("job"), 10, 64)
		if e != nil {
			return store.ErrNotFound
		}
		j, e := u.F.RejectDeployment(ctx, me, p.Repo.Repo, run, id, line(r, "comment"))
		if e != nil {
			return e
		}
		return see(w, r, fmt.Sprintf("%s/runs/%d?job=%d", p.Repo.Path(), n, j.ID))
	case "rerun-failed":
		err = u.F.RerunRun(ctx, me, p.Repo.Repo, run, true)
	case "keep-artifact", "unkeep-artifact":
		id, e := strconv.ParseInt(r.PostFormValue("artifact"), 10, 64)
		if e != nil {
			return store.ErrNotFound
		}
		_, err = u.F.SetArtifactKept(ctx, me, p.Repo.Repo, id, r.PathValue("action") == "keep-artifact")
	case "delete-artifact":
		id, e := strconv.ParseInt(r.PostFormValue("artifact"), 10, 64)
		if e != nil {
			return store.ErrNotFound
		}
		err = u.F.DeleteArtifact(ctx, me, p.Repo.Repo, id)
	default:
		err = store.ErrNotFound
	}
	if err != nil {
		return err
	}
	return see(w, r, fmt.Sprintf("%s/runs/%d", p.Repo.Path(), n))
}

func (u *UI) rollbackDeployment(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	p, _, err := u.repo(r, "runs", "")
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	dep, err := u.F.RollbackDeployment(ctx, me, p.Repo.Repo, line(r, "env"), id)
	if err != nil {
		return err
	}
	return see(w, r, fmt.Sprintf("%s/runs/%d?job=%d", p.Repo.Path(), dep.RunNumber, dep.JobID))
}

func (u *UI) stopDeploymentEnv(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	p, _, err := u.repo(r, "runs", "")
	if err != nil {
		return err
	}
	envName := line(r, "env")
	if _, err := u.F.StopEnvironment(ctx, me, p.Repo.Repo, envName, line(r, "reason")); err != nil {
		return err
	}
	return saved(w, r, fmt.Sprintf("%s/deployments?env=%s", p.Repo.Path(), url.QueryEscape(envName)))
}

// jobOf finds a job and makes sure it belongs to the run in the URL.
func (u *UI) jobOf(r *http.Request, id int64) (page, *store.Job, error) {
	p, _, err := u.repo(r, "runs", "")
	if err != nil {
		return p, nil, err
	}
	n, err := pathNum(r)
	if err != nil {
		return p, nil, err
	}
	run, err := u.F.Store.RunByNumber(r.Context(), p.Repo.ID, n)
	if err != nil {
		return p, nil, err
	}
	j, err := u.F.Store.JobByID(r.Context(), id)
	if err != nil {
		return p, nil, err
	}
	if j.RunID != run.ID {
		return p, nil, store.ErrNotFound
	}
	return p, j, nil
}

func (u *UI) rawLog(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	_, j, err := u.jobOf(r, id)
	if err != nil {
		return err
	}
	b, err := u.F.Logs.Read(j.ID)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, err = w.Write(b)
	return err
}

func (u *UI) artifact(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	a, err := u.F.Store.ArtifactByID(r.Context(), id)
	if err != nil {
		return err
	}
	if _, _, err := u.jobOf(r, a.JobID); err != nil {
		return err
	}
	rc, size, err := u.F.OpenArtifact(r.Context(), a)
	if err != nil {
		if storage.IsNotFound(err) {
			return store.ErrNotFound
		}
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(a.Name)))
	if a.SHA256 != "" {
		w.Header().Set("X-FRG-SHA256", a.SHA256)
	}
	storage.Serve(w, r, rc, "", a.CreatedAt, size)
	return nil
}

func (u *UI) artifactFiles(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "runs", "")
	if err != nil {
		return err
	}
	n, err := pathNum(r)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	a, entries, err := u.F.BrowseArtifact(r.Context(), p.Me, p.Repo.Repo, id)
	if err != nil {
		return err
	}
	p.Title = fmt.Sprintf("Files in %s · %s", a.Name, p.Title)
	return u.render(w, 200, "artifact_files", struct {
		page
		RunNumber int64
		Artifact  *store.Artifact
		Entries   []forge.ArtifactEntry
	}{page: p, RunNumber: n, Artifact: a, Entries: entries})
}

func (u *UI) artifactFileEntry(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "runs", "")
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	entryPath := r.PathValue("path")
	a, rc, size, err := u.F.OpenArtifactEntry(r.Context(), p.Me, p.Repo.Repo, id, entryPath)
	if err != nil {
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(entryPath)))
	storage.Serve(w, r, rc, "", a.CreatedAt, size)
	return nil
}

// ---------------------------------------------------------------- inbox

func (u *UI) inbox(w http.ResponseWriter, r *http.Request) error {
	evs, err := u.F.Notifications(r.Context(), viewer(r), 100)
	if err != nil {
		return err
	}
	wanted, err := u.F.ReviewsWanted(r.Context(), viewer(r))
	if err != nil {
		return err
	}
	return u.render(w, 200, "inbox", struct {
		page
		Events []store.Event
		Wanted []forge.WantedReview
	}{u.page(r, "Inbox"), evs, wanted})
}

func (u *UI) inboxRead(w http.ResponseWriter, r *http.Request) error {
	if err := u.F.ReadNotifications(r.Context(), viewer(r)); err != nil {
		return err
	}
	return see(w, r, "/-/inbox")
}

// failPost answers a refused action. Unlike page errors, those of the forge
// say what to do about it, so they are shown.
func (u *UI) failPost(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errStale) && r.Header.Get("X-Requested-With") != "fetch" {
		see(w, r, verifyURL(r))
		return
	}
	d := errorPage{page: u.page(r, "That didn't work"), Code: http.StatusUnprocessableEntity, Msg: err.Error()}
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host {
		d.Back = localPath(ref.RequestURI())
	}
	var tooBig *http.MaxBytesError
	var pathErr *os.PathError
	var urlErr *url.Error
	var netErr *net.OpError
	lower := strings.ToLower(d.Msg)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, gitx.ErrNotFound), errors.Is(err, forge.ErrNotFound):
		u.fail(w, r, err)
		return
	case errors.Is(err, errStale):
		d.Code = http.StatusForbidden
	case errors.Is(err, forge.ErrForbidden):
		d.Code = http.StatusForbidden
		if err == forge.ErrForbidden {
			d.Msg = "You don't have permission to do that."
		}
	case errors.As(err, &tooBig):
		d.Code, d.Msg = http.StatusRequestEntityTooLarge, "That is too much text."
		if strings.HasPrefix(r.URL.Path, picturePath) {
			d.Msg = fmt.Sprintf("The picture is larger than %d MB.", forge.MaxAvatarUpload>>20)
		} else if takesFiles(r) {
			d.Msg = fmt.Sprintf("The files are larger than %d MB.", u.F.Cfg.Attachments.MaxFileMB)
		}
	case errors.Is(err, forge.ErrAttachmentTooLarge):
		d.Code = http.StatusRequestEntityTooLarge
	case errors.As(err, &pathErr), errors.As(err, &urlErr), errors.As(err, &netErr),
		strings.Contains(lower, "s3 "), strings.Contains(lower, "sqlite"), strings.Contains(lower, "sql:"):
		u.F.Log.Error().Err(err).Str("path", r.URL.Path).Msg("web ui post error")
		d.Code, d.Msg = http.StatusInternalServerError, "Something went wrong. The server log has the details."
	}
	if r.Header.Get("X-Requested-With") == "fetch" {
		http.Error(w, d.Msg, d.Code)
		return
	}
	var b bytes.Buffer
	if err := u.pages["error"].Execute(&b, d); err != nil {
		http.Error(w, d.Msg, d.Code)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(d.Code)
	w.Write(b.Bytes())
}
