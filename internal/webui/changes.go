package webui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// ---------------------------------------------------------------- branches & tags

func (u *UI) saveRefs(w http.ResponseWriter, r *http.Request) error {
	ctx, me := r.Context(), viewer(r)
	p, _, err := u.repo(r, "code", "")
	if err != nil {
		return err
	}
	rp, kind := p.Repo.Repo, path.Base(r.URL.Path)
	switch kind + ":" + r.PostFormValue("do") {
	case "branches:create":
		err = u.F.CreateBranch(ctx, me, rp, line(r, "name"), line(r, "from"))
	case "branches:delete":
		err = u.F.DeleteBranch(ctx, me, rp, r.PostFormValue("id"))
	case "tags:create":
		err = u.F.CreateTag(ctx, me, rp, line(r, "name"), line(r, "from"), text(r, "message"))
	case "tags:delete":
		err = u.F.DeleteTag(ctx, me, rp, r.PostFormValue("id"))
	default:
		err = store.ErrNotFound
	}
	if err != nil {
		return err
	}
	return saved(w, r, p.Repo.Path()+"/"+kind)
}

// ---------------------------------------------------------------- revert & cherry-pick

// applyForm asks where a revert or cherry-pick goes.
type applyForm struct {
	Branches []string
	Revert   string // the branch to revert on by default
	PR       bool   // it takes changes from pull requests only
}

// applyForm is nil for those who can't change the repository.
func (u *UI) applyForm(r *http.Request, p page, g *gitx.Repo, branch string) (*applyForm, error) {
	if !p.Repo.CanPush() {
		return nil, nil
	}
	refs, err := g.RefMap(r.Context())
	if err != nil {
		return nil, err
	}
	rule, ok, err := u.F.BranchRule(r.Context(), p.Repo.Repo, branch)
	if err != nil {
		return nil, err
	}
	return &applyForm{listRefs(refs).Branches, branch, ok && rule.Push == protect.PushNone}, nil
}

func applyOptions(r *http.Request) forge.RevertOptions {
	return forge.RevertOptions{Branch: line(r, "branch"), PullRequest: r.PostFormValue("how") == "pr"}
}

// applied shows what a revert or cherry-pick made.
func applied(w http.ResponseWriter, r *http.Request, p page, res *forge.RevertResult) error {
	if res.PR != nil {
		return see(w, r, escapePath(fmt.Sprintf("%s/pulls/%d", p.Repo.Path(), res.PR.Number)))
	}
	return see(w, r, escapePath(p.Repo.Path()+"/commit/"+res.SHA))
}

func (u *UI) commitAction(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "code", "")
	if err != nil {
		return err
	}
	sha := r.PathValue("sha")
	if !isSHA(sha) {
		return store.ErrNotFound
	}
	do := u.F.RevertCommit
	switch r.PathValue("action") {
	case "revert":
	case "cherry-pick":
		do = u.F.CherryPick
	default:
		return store.ErrNotFound
	}
	res, err := do(r.Context(), p.Me, p.Repo.Repo, sha, applyOptions(r))
	if err != nil {
		return err
	}
	return applied(w, r, p, res)
}

// ---------------------------------------------------------------- pull request revisions

type changeRow struct {
	forge.ChangeDiff
	Now  *gitx.Commit // the new commit, or the old one if it was dropped
	Was  string       // its subject, if that changed
	Diff []diffFile
}

type interdiff struct {
	*forge.Interdiff
	Rows []changeRow
	Diff []diffFile
}

// interdiffOf compares the revisions chosen in the URL, nil if none are.
func (u *UI) interdiffOf(r *http.Request, p page, i *store.Issue, revisions int) (*interdiff, error) {
	q := r.URL.Query()
	if !q.Has("to") {
		return nil, nil
	}
	from, err1 := strconv.Atoi(q.Get("from"))
	to, err2 := strconv.Atoi(q.Get("to"))
	if err1 != nil || err2 != nil || from < 1 || to <= from || to > revisions {
		return nil, store.ErrNotFound
	}
	d, err := u.F.PRInterdiff(r.Context(), viewer(r), p.Repo.Repo, i, from, to)
	if err != nil {
		return nil, err
	}
	out := &interdiff{Interdiff: d, Diff: renderDiff(d.Files)}
	for n, c := range d.Changes {
		x := changeRow{ChangeDiff: c, Now: c.New, Diff: renderDiff(c.Files)}
		for k := range x.Diff { // anchors are unique on a page
			x.Diff[k].ID = fmt.Sprintf("c%d%s", n+1, x.Diff[k].ID)
		}
		if x.Now == nil {
			x.Now = c.Old
		} else if c.Old != nil && c.Old.Subject != c.New.Subject {
			x.Was = c.Old.Subject
		}
		out.Rows = append(out.Rows, x)
	}
	return out, nil
}

// ---------------------------------------------------------------- releases

type newReleasePage struct {
	page
	Tags, Branches           []string
	Tag, Target, Name, Notes string
	Err                      string
	Edit                     bool // one that there is, of Tag
}

func (u *UI) newRelease(w http.ResponseWriter, r *http.Request) error {
	p, g, err := u.repo(r, "releases", "New release")
	if err != nil {
		return err
	}
	if !p.Repo.CanWrite() {
		return forge.ErrForbidden
	}
	refs, err := g.RefMap(r.Context())
	if err != nil {
		return err
	}
	n := listRefs(refs)
	d := newReleasePage{page: p, Tags: n.Tags, Branches: n.Branches, Tag: r.URL.Query().Get("tag"), Target: p.Repo.DefaultBranch}
	code := 200
	if r.Method == http.MethodPost {
		d.Tag, d.Target, d.Name, d.Notes = line(r, "tag"), line(r, "target"), line(r, "title"), strings.TrimSpace(text(r, "body"))
		if d.Tag == "" {
			err = errors.New("tag is required")
		} else {
			_, err = u.F.CreateRelease(r.Context(), p.Me, p.Repo.Repo, d.Tag, d.Target, d.Name, d.Notes)
		}
		if err == nil {
			return saved(w, r, p.Repo.Path()+"/releases")
		}
		d.Err, code = err.Error(), http.StatusUnprocessableEntity
	}
	return u.render(w, code, "newrelease", d)
}

func (u *UI) editRelease(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "releases", "Edit release")
	if err != nil {
		return err
	}
	if !p.Repo.CanWrite() {
		return forge.ErrForbidden
	}
	rel, err := u.F.Store.Release(r.Context(), p.Repo.ID, r.URL.Query().Get("tag"))
	if err != nil {
		return err
	}
	d := newReleasePage{page: p, Edit: true, Tag: rel.Tag, Name: rel.Title, Notes: rel.Notes}
	code := 200
	if r.Method == http.MethodPost {
		d.Name, d.Notes = line(r, "title"), strings.TrimSpace(text(r, "body"))
		if err = u.F.UpdateRelease(r.Context(), p.Me, p.Repo.Repo, rel.Tag, d.Name, d.Notes); err == nil {
			return saved(w, r, p.Repo.Path()+"/releases")
		}
		d.Err, code = err.Error(), http.StatusUnprocessableEntity
	}
	return u.render(w, code, "newrelease", d)
}

func (u *UI) deleteRelease(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "releases", "")
	if err != nil {
		return err
	}
	if r.PostFormValue("do") != "delete" {
		return store.ErrNotFound
	}
	if err := u.F.DeleteRelease(r.Context(), p.Me, p.Repo.Repo, r.PostFormValue("id"), r.PostFormValue("also") != ""); err != nil {
		return err
	}
	return saved(w, r, p.Repo.Path()+"/releases")
}

// ---------------------------------------------------------------- board

func (u *UI) saveBoard(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, _, err := u.repo(r, "board", "")
	if err != nil {
		return err
	}
	rp, do := p.Repo.Repo, r.PostFormValue("do")
	if do == "add" {
		_, err = u.F.AddBoardColumn(ctx, p.Me, rp, line(r, "name"))
	} else {
		var id int64
		if id, err = formID(r); err != nil {
			return err
		}
		switch do {
		case "rename":
			err = u.F.RenameBoardColumn(ctx, p.Me, rp, id, line(r, "name"))
		case "left":
			err = u.F.MoveBoardColumn(ctx, p.Me, rp, id, -1)
		case "right":
			err = u.F.MoveBoardColumn(ctx, p.Me, rp, id, 1)
		case "delete":
			err = u.F.DeleteBoardColumn(ctx, p.Me, rp, id)
		default:
			err = store.ErrNotFound
		}
	}
	if err != nil {
		return err
	}
	return see(w, r, escapePath(p.Repo.Path()+"/board"))
}

// ---------------------------------------------------------------- pipelines

type lintFile struct {
	File, Name string
	Jobs       []string
	Err        string
	Warnings   []string
}

// lint checks the pipeline files of a branch, tag or commit and optionally
// renders a dry-run execution plan for a simulated event.
func (u *UI) lint(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, g, err := u.repo(r, "runs", "Pipeline files")
	if err != nil {
		return err
	}
	refs, err := g.RefMap(ctx)
	if err != nil {
		return err
	}
	event := strings.TrimSpace(r.URL.Query().Get("event"))
	pathsRaw := strings.TrimSpace(r.URL.Query().Get("paths"))
	d := struct {
		page
		Branches []string
		Ref      string
		Event    string
		Paths    string
		Files    []lintFile
		Plans    []ci.PipelinePlan
	}{page: p, Branches: listRefs(refs).Branches, Ref: r.URL.Query().Get("ref"), Event: event, Paths: pathsRaw}
	if len(refs) > 0 {
		at, err := splitRef(ctx, g, refs, d.Ref, p.Repo.DefaultBranch)
		if err != nil || at.Path != "" {
			return store.ErrNotFound
		}
		d.Ref = at.Name
		sha, err := g.ResolveRef(ctx, at.Rev)
		if err != nil {
			return err
		}
		pipes, errs := u.F.CI.LintPipelines(ctx, g, sha)
		for _, f := range slices.Sorted(maps.Keys(pipes)) {
			x := lintFile{File: f, Name: pipes[f].Name, Warnings: pipes[f].Warnings}
			for _, j := range pipes[f].Expand("") {
				if needs := j.RunnerNeeds(); needs != "" {
					x.Jobs = append(x.Jobs, j.Name+" ("+needs+")")
				} else {
					x.Jobs = append(x.Jobs, j.Name)
				}
			}
			d.Files = append(d.Files, x)
		}
		for _, f := range slices.Sorted(maps.Keys(errs)) {
			d.Files = append(d.Files, lintFile{File: f, Err: errs[f].Error()})
		}
		if event != "" {
			var changed []string
			for _, part := range strings.Split(pathsRaw, ",") {
				if part = strings.TrimSpace(part); part != "" {
					changed = append(changed, part)
				}
			}
			if plans, perr := u.F.PlanPipelines(ctx, viewer(r), p.Repo.Repo, at.Rev, ci.PlanRequest{
				Event:        event,
				Ref:          at.Rev,
				ChangedFiles: changed,
			}); perr == nil {
				d.Plans = plans
			}
		}
	}
	return u.render(w, 200, "lint", d)
}

// spec is a job as the runner gets it: matrix, defaults and variables applied.
func (u *UI) spec(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	_, j, err := u.jobOf(r, id)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	if json.Indent(&b, []byte(j.Spec), "", "  ") != nil {
		b.Reset()
		b.WriteString(j.Spec)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, err = w.Write(b.Bytes())
	return err
}

// ---------------------------------------------------------------- wiki

type wikiEditPage struct {
	page
	Old, Name, Text, Message string // Old "": a new page
	Head                     string // of the wiki when editing started
	Err                      string
}

func (u *UI) wiki(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, _, err := u.repo(r, "wiki", "Wiki")
	if err != nil {
		return err
	}
	rp, q, name := p.Repo.Repo, r.URL.Query(), r.PathValue("page")
	if q.Has("new") || q.Has("edit") {
		if p.Me == nil {
			http.Redirect(w, r, p.Login, http.StatusSeeOther)
			return nil
		}
		if !p.Repo.CanWrite() {
			return forge.ErrForbidden
		}
		d := wikiEditPage{page: p, Name: name, Head: u.F.WikiHead(ctx, rp)}
		if q.Has("edit") {
			cur, src, err := u.F.WikiPageContent(ctx, p.Me, rp, name, "")
			if err != nil {
				return err
			}
			d.Old, d.Name, d.Text = cur.Path, cur.Name, src
		} else if name != "" {
			d.Name = forge.WikiName(name)
		}
		return u.render(w, 200, "wikiedit", d)
	}
	pages, err := u.F.WikiPages(ctx, p.Me, rp)
	if err != nil {
		return err
	}
	data := struct {
		page
		Pages   []forge.WikiPage
		Cur     *forge.WikiPage
		HTML    template.HTML
		Missing string // the page asked for doesn't exist
		History bool
		Commits []gitx.Commit
		Rev     string // an old version
	}{page: p, Pages: pages, History: q.Has("history"), Rev: q.Get("rev")}
	if name == "" && len(pages) > 0 {
		name = pages[0].Path // Home comes first
	}
	if data.Rev != "" && !isSHA(data.Rev) {
		return store.ErrNotFound
	}
	if name == "" {
		return u.render(w, 200, "wiki", data)
	}
	cur, src, err := u.F.WikiPageContent(ctx, p.Me, rp, name, data.Rev)
	if err != nil {
		if data.Rev != "" || !p.Repo.CanWrite() {
			return store.ErrNotFound
		}
		data.Missing = name
		return u.render(w, http.StatusNotFound, "wiki", data)
	}
	data.Cur = cur
	data.Title = cur.Name + " · " + data.Title
	if data.History {
		if data.Commits, err = u.F.WikiHistory(ctx, p.Me, rp, cur.Path); err != nil {
			return err
		}
		return u.render(w, 200, "wiki", data)
	}
	data.HTML = markdown(mdDocs, wikiLinks(src), func(q string, _ bool) string {
		return p.Repo.Path() + "/wiki/" + strings.TrimPrefix(strings.TrimSuffix(q, ".md"), "/")
	}, u.resolver(r, rp))
	return u.render(w, 200, "wiki", data)
}

func (u *UI) saveWiki(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, _, err := u.repo(r, "wiki", "Wiki")
	if err != nil {
		return err
	}
	at, rp, old := p.Repo.Path()+"/wiki", p.Repo.Repo, r.PathValue("page")
	switch r.PostFormValue("do") {
	case "delete":
		if err := u.F.DeleteWikiPage(ctx, p.Me, rp, old); err != nil {
			return err
		}
		return saved(w, r, at)
	case "save":
		if !p.Repo.CanWrite() {
			return forge.ErrForbidden
		}
		d := wikiEditPage{page: p, Old: old, Name: line(r, "name"), Text: text(r, "body"), Message: line(r, "message"), Head: r.PostFormValue("head")}
		file, err := u.F.SaveWikiPage(ctx, p.Me, rp, forge.WikiEdit{OldName: old, Name: d.Name, Content: d.Text, Message: d.Message, Expect: d.Head})
		if err != nil { // keep what was written
			d.Err = err.Error()
			return u.render(w, http.StatusUnprocessableEntity, "wikiedit", d)
		}
		return see(w, r, escapePath(at+"/"+file))
	}
	return store.ErrNotFound
}
