package webui

import (
	"bytes"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

func pathNum(r *http.Request) (int64, error) {
	n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	if err != nil {
		return 0, store.ErrNotFound
	}
	return n, nil
}

// ---------------------------------------------------------------- issues & pull requests

func (u *UI) issues(w http.ResponseWriter, r *http.Request) error {
	const per = 50
	prs := strings.HasSuffix(r.URL.Path, "/pulls")
	tab, title := "issues", "Issues"
	if prs {
		tab, title = "pulls", "Pull requests"
	}
	p, _, err := u.repo(r, tab, title)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	state := q.Get("state")
	if state != "closed" && state != "all" {
		state = "open"
	}
	f := store.IssueFilter{PRs: prs, State: state, Query: q.Get("q"), NoBody: true}
	if state == "all" {
		f.State = ""
	}
	if err := forge.FilterIssues(p.Me, &f, q["label"], q.Get("assignee")); err != nil {
		return err
	}
	total, err := u.F.Store.CountIssues(r.Context(), p.Repo.ID, f)
	if err != nil {
		return err
	}
	from, _, pg := paginate(r, total, per)
	f.Limit, f.Offset = per, from
	list, err := u.F.Store.ListIssues(r.Context(), p.Repo.ID, f)
	if err != nil {
		return err
	}
	data := struct {
		page
		pager
		PRs    bool
		State  string
		States []string
		Filter string
		List   []*store.Issue
		Total  int

		Label     string // to filter by, and others that the URL asks for
		AndLabels []string
		Labels    []string // to choose from
		Assignee  string
		Assignees []string
		Keep      template.URL // the filters, for links to other states

		Suggest []suggestion
	}{page: p, pager: pg, PRs: prs, State: state, States: []string{"open", "closed", "all"}, Filter: f.Query, List: list, Total: total}
	if len(f.Labels) > 0 {
		data.Label, data.AndLabels = f.Labels[0], f.Labels[1:]
	}
	data.Assignee = strings.TrimSpace(q.Get("assignee"))
	if data.Labels, err = u.F.Store.IssueLabels(r.Context(), p.Repo.ID, prs); err != nil {
		return err
	}
	if data.Assignees, err = u.F.Store.Assignees(r.Context(), p.Repo.ID, prs); err != nil {
		return err
	}
	keep := url.Values{}
	if f.Query != "" {
		keep.Set("q", f.Query)
	}
	if len(f.Labels) > 0 {
		keep["label"] = f.Labels
	}
	if data.Assignee != "" {
		keep.Set("assignee", data.Assignee)
	}
	data.Keep = template.URL(keep.Encode())
	if prs {
		data.Suggest = u.suggestions(r.Context(), p)
	}
	return u.render(w, 200, "issues", data)
}

type comment struct {
	store.Comment
	HTML template.HTML
	Edit string // where to edit it, "" if the viewer may not
	Form *commentForm

	Suggest *forge.Suggestion // HTML is without it
	Apply   bool              // the viewer may apply it: post it to To, and return to View
	To      string
	View    string

	Thread  *threadForm // if it starts one
	Replies []comment
}

// threadForm is what the viewer can do with a thread.
type threadForm struct {
	To, Repo string
	View     string // where to return to
	Reply    bool
	Resolve  bool
}

func (c *comment) mayApply(t *threadForm) {
	if c.Suggest != nil {
		c.Apply, c.To, c.View = true, t.To, t.View
	}
}

// commentForm replaces a comment while it is edited.
type commentForm struct{ To, Repo string }

func (u *UI) issue(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	isPR := strings.HasPrefix(strings.TrimPrefix(r.URL.Path, "/"+r.PathValue("owner")+"/"+r.PathValue("repo")), "/pulls/")
	tab := "issues"
	if isPR {
		tab = "pulls"
	}
	view := r.PathValue("view")
	if view != "" && view != "commits" && view != "files" && view != "revisions" && view != "pipelines" {
		return store.ErrNotFound
	}
	p, g, err := u.repo(r, tab, "")
	if err != nil {
		return err
	}
	n, err := pathNum(r)
	if err != nil {
		return err
	}
	i, err := u.F.Store.IssueByNumber(ctx, p.Repo.ID, n)
	if err != nil {
		return err
	}
	if i.IsPR != isPR { // issues and pull requests share their numbers
		to := "issues"
		if i.IsPR {
			to = "pulls"
		}
		http.Redirect(w, r, escapePath(fmt.Sprintf("%s/%s/%d", p.Repo.Path(), to, n)), http.StatusFound)
		return nil
	}
	cs, err := u.F.Store.Comments(ctx, i.ID)
	if err != nil {
		return err
	}
	p.Title = fmt.Sprintf("%s · #%d · %s", i.Title, i.Number, p.Title)
	data := struct {
		page
		Issue     *store.Issue
		View      string
		Body      template.HTML
		Comments  []comment       // replies are in them
		Count     int             // with the replies
		Status    *forge.PRStatus // nil if the commits are gone
		Days      []commitDay
		Diff      []diffFile
		CanEdit   bool // the author, or someone with write access
		Reviewer  bool // may approve or request changes
		Blockers  []string
		Auto      *forge.AutoMergeState // merging it later
		Watching  bool                  // the viewer is told of what happens here
		AskOK     bool                  // may ask for reviews
		Reviewers []string              // whom to suggest for that
		MayAssign bool
		Assign    []string // whom to suggest for that
		Lanes     []forge.BoardLane
		Lane      int64 // the column the issue is in

		Revisions    []store.PRRevision
		Inter        *interdiff
		Below, Above []*store.Issue      // the stack: pull requests this one builds on, and those built on it
		Apply        *applyForm          // to revert or cherry-pick it
		Links        []forge.ClosingLink // the issues this closes, or the pull requests that close this

		Runs []forge.PRRun
		Live bool // some of them aren't finished

		Resolve bool // the viewer may resolve its conflicts
	}{page: p, Issue: i, View: view}
	texts := []string{i.Body}
	threads := forge.Threads(cs)
	suggest := map[int64]*forge.Suggestion{}
	for _, t := range threads {
		if !isPR || t.Line <= 0 || !t.StartsThread() {
			continue
		}
		for _, c := range append([]store.Comment{t.Comment}, t.Replies...) {
			if s := forge.ParseSuggestion(c.Body); s != nil {
				suggest[c.ID] = s
			}
		}
	}
	mayApply := len(suggest) > 0 && u.F.MayResolve(ctx, p.Me, i)
	for _, c := range cs {
		if s := suggest[c.ID]; s != nil {
			c.Body = s.Rest
		}
		texts = append(texts, c.Body)
	}
	rendered := comments(u.resolver(r, p.Repo.Repo), texts...)
	data.Body = rendered[0]
	at := escapePath(fmt.Sprintf("%s/%s/%d", p.Repo.Path(), tab, i.Number))
	editing, _ := strconv.ParseInt(r.URL.Query().Get("edit"), 10, 64)
	html := map[int64]template.HTML{}
	for n, c := range cs {
		html[c.ID] = rendered[n+1]
	}
	data.Count = len(cs)
	show := func(c store.Comment) comment {
		cm := comment{Comment: c, HTML: html[c.ID], Suggest: suggest[c.ID]}
		if u.F.MayEdit(p.Me, p.Repo.Repo, p.Repo.Access, &c) {
			cm.Edit = fmt.Sprintf("%s?edit=%d#c%d", at, c.ID, c.ID)
			if c.ID == editing && view == "" {
				cm.Form = &commentForm{at, p.Repo.FullName()}
			}
		}
		return cm
	}
	for _, t := range threads {
		cm := show(t.Comment)
		if isPR && t.StartsThread() {
			cm.Thread = &threadForm{at, p.Repo.FullName(), view, p.Repo.CanDiscuss(), u.F.MayResolveThread(p.Me, p.Repo.Repo, p.Repo.Access, i, &t.Comment)}
		}
		for _, c := range t.Replies {
			cm.Replies = append(cm.Replies, show(c))
		}
		if mayApply && t.ResolvedBy == "" {
			cm.mayApply(cm.Thread)
			for n := range cm.Replies {
				cm.Replies[n].mayApply(cm.Thread)
			}
		}
		data.Comments = append(data.Comments, cm)
	}
	if view == "" {
		if data.MayAssign = u.F.MayAssign(ctx, p.Me, p.Repo.Repo); data.MayAssign {
			if data.Assign, err = u.F.SuggestedAssignees(ctx, p.Me, p.Repo.Repo, i); err != nil {
				return err
			}
		}
	}
	if p.Me != nil {
		if data.Watching, err = u.F.WatchesIssue(ctx, p.Me, i); err != nil {
			return err
		}
		data.CanEdit = p.Repo.CanDiscuss() && p.Me.ID == i.AuthorID || p.Repo.CanWrite()
		data.Reviewer = i.IsPR && p.Me.ID != i.AuthorID && p.Repo.CanWrite()
	}
	if view == "" {
		if data.Links, err = u.F.ClosingLinks(ctx, p.Repo.Repo, i); err != nil {
			return err
		}
	}
	if data.CanEdit && !i.IsPR {
		b, err := u.F.Board(ctx, p.Me, p.Repo.Repo)
		if err != nil {
			return err
		}
		data.Lanes = b.Lanes
		if li, _ := b.Find(i.Number); li >= 0 {
			data.Lane = b.Lanes[li].Column.ID
		}
	}
	if i.IsPR {
		if view == "pipelines" {
			if data.Runs, err = u.F.PRRuns(ctx, p.Me, p.Repo.Repo, i); err != nil {
				return err
			}
			for _, run := range data.Runs {
				data.Live = data.Live || !store.IsTerminal(run.Status)
			}
			if r.URL.Query().Has("part") {
				// an open page asks for its live part only: spare git the rest
				return u.render(w, 200, "issue", data)
			}
		}
		if data.Revisions, err = u.F.PRRevisions(ctx, p.Me, p.Repo.Repo, i); err != nil {
			return err
		}
		data.Below, data.Above = u.F.PRStack(ctx, p.Repo.Repo, i)
		if view == "revisions" {
			if data.Inter, err = u.interdiffOf(r, p, i, len(data.Revisions)); err != nil {
				return err
			}
			slices.Reverse(data.Revisions)
		}
		if i.PR.MergeSHA != "" && view == "" {
			if data.Apply, err = u.applyForm(r, p, g, i.PR.BaseBranch); err != nil {
				return err
			}
		}
		if st, err := u.F.PRStatus(ctx, p.Repo.Repo, i); err == nil {
			data.Status = st
			if view == "" {
				if data.AskOK = u.F.MayRequestReviews(ctx, p.Me, p.Repo.Repo, i); data.AskOK {
					if data.Reviewers, err = u.F.SuggestedReviewers(ctx, p.Me, p.Repo.Repo, i); err != nil {
						return err
					}
				}
			}
			data.Resolve = len(st.Conflicts) > 0 && u.F.MayResolve(ctx, p.Me, i)
			if data.Auto, err = u.F.AutoMergeState(ctx, p.Me, p.Repo.Repo, i, st); err != nil {
				return err
			}
			if i.State == "open" && p.Repo.CanWrite() {
				data.Blockers = u.F.MergeBlockers(ctx, p.Me, p.Repo.Repo, i, st)
			}
		} else {
			u.F.Log.Debug().Err(err).Str("repo", p.Repo.FullName()).Int64("pr", i.Number).Msg("web ui: pull request status")
		}
	}
	if data.Status != nil {
		switch view {
		case "commits":
			data.Days = groupByDay(data.Status.Commits)
		case "files":
			data.Diff = renderDiff(data.Status.Files)
			placeComments(data.Diff, data.Comments)
			placeAnnotations(data.Diff, forge.AnnotationsFromReports(data.Status.Reports))
		}
	}
	return u.render(w, 200, "issue", data)
}

// placeComments puts review comments below the line they are about, or on
// top of the file when that line isn't shown.
func placeComments(files []diffFile, cs []comment) {
next:
	for _, c := range cs {
		if c.Path == "" {
			continue
		}
		for i := range files {
			f := &files[i]
			if f.NewPath != c.Path {
				continue
			}
			for j := range f.Rows {
				if c.Line > 0 && f.Rows[j].New == c.Line {
					f.Rows[j].Comments = append(f.Rows[j].Comments, c)
					continue next
				}
			}
			f.Outdated = append(f.Outdated, c)
			continue next
		}
	}
}

func placeAnnotations(files []diffFile, anns []forge.PRAnnotation) {
next:
	for _, a := range anns {
		if a.File == "" || a.Line <= 0 {
			continue
		}
		for i := range files {
			f := &files[i]
			if f.NewPath != a.File {
				continue
			}
			for j := range f.Rows {
				if f.Rows[j].New == a.Line {
					f.Rows[j].Annotations = append(f.Rows[j].Annotations, a)
					continue next
				}
			}
			continue next
		}
	}
}

func (u *UI) board(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "board", "Board")
	if err != nil {
		return err
	}
	b, err := u.F.Board(r.Context(), viewer(r), p.Repo.Repo)
	if err != nil {
		return err
	}
	return u.render(w, 200, "board", struct {
		page
		Board *forge.Board
	}{p, b})
}

// ---------------------------------------------------------------- pipelines

func (u *UI) runs(w http.ResponseWriter, r *http.Request) error {
	p, g, err := u.repo(r, "runs", "Pipelines")
	if err != nil {
		return err
	}
	rs, err := u.F.Store.Runs(r.Context(), p.Repo.ID, 300)
	if err != nil {
		return err
	}
	live := false
	for _, x := range rs {
		live = live || !store.IsTerminal(x.Status)
	}
	var branches []string // to run a pipeline on
	if p.Repo.CanWrite() {
		refs, err := g.RefMap(r.Context())
		if err != nil {
			return err
		}
		branches = listRefs(refs).Branches
	}
	scheds, _ := u.F.RepoSchedules(r.Context(), viewer(r), p.Repo.Repo)
	return u.render(w, 200, "runs", struct {
		page
		Runs      []*store.Run
		Live      bool
		Branches  []string
		Schedules []ci.ScheduleInfo
	}{p, rs, live, branches, scheds})
}

const maxLogShown = 512 << 10

func (u *UI) run(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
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
	jobs, err := u.F.Store.JobHistory(ctx, run.ID)
	if err != nil {
		return err
	}
	arts, err := u.F.Store.RunArtifacts(ctx, run.ID)
	if err != nil {
		return err
	}
	reps, _ := u.F.RunReports(ctx, p.Me, p.Repo.Repo, run)
	var repSummary *forge.PipelineReportSummary
	if len(reps) > 0 {
		sum := forge.SummarizeReports(reps)
		repSummary = &sum
	}
	parentRun := u.F.ParentRunLink(ctx, p.Me, run)
	childRuns := u.F.ChildRunLinks(ctx, p.Me, jobs)
	p.Title = fmt.Sprintf("%s #%d · %s", run.Pipeline, run.Number, p.Title)
	data := struct {
		page
		Run           *store.Run
		ParentRun     *forge.RunLink
		ChildRuns     map[int64][]*forge.RunLink
		JobChildren   []*forge.RunLink
		Jobs          []*store.Job
		Job           *store.Job
		ReportSummary *forge.PipelineReportSummary
		JobReport     *forge.JobReport
		Deployment    *store.Deployment
		WaitingNote   string
		Log           template.HTML
		LogNote       string
		Cut           bool
		Artifacts     []store.Artifact
		ArtNote       string
		DebugCmd      string
		Live          bool
	}{page: p, Run: run, ParentRun: parentRun, ChildRuns: childRuns, Jobs: jobs, Job: pickJob(jobs, r.URL.Query().Get("job")), ReportSummary: repSummary, Artifacts: arts, Live: !store.IsTerminal(run.Status)}
	if data.Job != nil {
		data.JobChildren = childRuns[data.Job.ID]
		if u.F.CanDebugJob(ctx, p.Me, p.Repo.Repo, run, data.Job) {
			data.DebugCmd = u.F.DebugCommand(p.Repo.Repo, run.Number, data.Job.ID)
		}
		for _, rep := range reps {
			if rep.JobID == data.Job.ID {
				data.JobReport = rep
				break
			}
		}
	}
	if len(arts) == 0 {
		data.ArtNote = u.F.ArtifactNote(p.Repo.Repo, run, jobs)
	}
	if data.Job != nil {
		if data.Job.Environment != "" {
			if dep, err := u.F.Store.DeploymentByJob(ctx, data.Job.ID); err == nil {
				data.Deployment = dep
			}
		}
		b, cut, err := u.F.Logs.ReadTail(data.Job.ID, maxLogShown)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if cut {
			data.Cut = true
			if i := bytes.IndexByte(b, '\n'); i >= 0 {
				b = b[i+1:]
			}
		}
		data.Log = ansiHTML(b)
		if !store.IsTerminal(data.Job.Status) {
			data.WaitingNote = u.F.WaitingFor(ctx, p.Repo.Repo, run, []*store.Job{data.Job})[data.Job.ID]
		}
		if len(b) == 0 {
			data.LogNote = "No output."
			if x := u.F.LogNote(p.Repo.Repo, run); x != "" {
				data.LogNote = x
			} else if !store.IsTerminal(data.Job.Status) {
				data.LogNote = "Waiting for output…"
				if data.WaitingNote != "" {
					data.LogNote = data.WaitingNote
					data.WaitingNote = ""
				}
			}
		}
	}
	return u.render(w, 200, "run", data)
}

// pickJob is the job asked for, else the first failed, else the first
// running, else the first one.
func pickJob(jobs []*store.Job, id string) *store.Job {
	for _, want := range []func(*store.Job) bool{
		func(j *store.Job) bool { return strconv.FormatInt(j.ID, 10) == id },
		func(j *store.Job) bool {
			return !j.Archived && (j.Status == store.StatusFailure || j.Status == store.StatusError)
		},
		func(j *store.Job) bool { return j.Status == store.StatusRunning },
		func(*store.Job) bool { return true },
	} {
		for _, j := range jobs {
			if want(j) {
				return j
			}
		}
	}
	return nil
}

func (u *UI) deployments(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, _, err := u.repo(r, "runs", "Deployments")
	if err != nil {
		return err
	}
	envName := strings.TrimSpace(r.URL.Query().Get("env"))
	envs, err := u.F.Environments(ctx, viewer(r), p.Repo.Repo)
	if err != nil {
		return err
	}
	ds, err := u.F.Deployments(ctx, viewer(r), p.Repo.Repo, envName, 100, 0)
	if err != nil {
		return err
	}
	audit, _ := u.F.DeploymentAudit(ctx, viewer(r), p.Repo.Repo, envName, 50)
	var curEnv *store.Environment
	for i := range envs {
		if envs[i].Name == envName {
			curEnv = &envs[i]
			break
		}
	}
	return u.render(w, 200, "deployments", struct {
		page
		Envs        []store.Environment
		SelectedEnv string
		CurrentEnv  *store.Environment
		Deployments []store.Deployment
		Audit       []store.DeploymentAuditEntry
	}{p, envs, envName, curEnv, ds, audit})
}

func (u *UI) reportTrends(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, _, err := u.repo(r, "runs", "Report trends")
	if err != nil {
		return err
	}
	q := r.URL.Query()
	ref := strings.TrimSpace(q.Get("ref"))
	pipeline := strings.TrimSpace(q.Get("pipeline"))
	trends, err := u.F.ReportTrends(ctx, viewer(r), p.Repo.Repo, ref, pipeline, 60)
	if err != nil {
		return err
	}
	return u.render(w, 200, "trends", struct {
		page
		Ref      string
		Pipeline string
		Trends   []store.ReportTrend
	}{p, ref, pipeline, trends})
}

// ---------------------------------------------------------------- releases

func (u *UI) releases(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "releases", "Releases")
	if err != nil {
		return err
	}
	rs, err := u.F.Store.Releases(r.Context(), p.Repo.ID)
	if err != nil {
		return err
	}
	files, err := u.F.ReleaseFiles(r.Context(), p.Me, p.Repo.Repo, "")
	if err != nil {
		return err
	}
	type file struct {
		*store.ReleaseFile
		Href string
	}
	type release struct {
		*store.Release
		HTML  template.HTML
		Files []file
	}
	var list []release
	var notes []string
	for _, x := range rs {
		notes = append(notes, x.Notes)
	}
	rendered := comments(u.resolver(r, p.Repo.Repo), notes...)
	for n, x := range rs {
		rel := release{Release: x, HTML: rendered[n]}
		for _, f := range files[x.ID] {
			rel.Files = append(rel.Files, file{f, pkgPath(f.Package) + "?" + url.Values{"file": {f.Digest}, "name": {f.Filename}}.Encode()})
		}
		list = append(list, rel)
	}
	return u.render(w, 200, "releases", struct {
		page
		List []release
	}{p, list})
}

// ---------------------------------------------------------------- search

type searchFile struct {
	Repo, Ref, Path string
	Lines           []searchLine
}

type searchLine struct {
	N    int
	HTML template.HTML
}

func (u *UI) search(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	in := r.URL.Query().Get("in")
	data := struct {
		page
		In    string
		Err   string
		Res   *forge.CodeResult
		Files []*searchFile
	}{page: u.page(r, "Search"), In: in}
	data.Query = q
	var scope *store.Repo
	if in != "" {
		rp, _, err := u.F.ResolveRepo(ctx, viewer(r), in, store.AccessRead)
		if err != nil {
			return store.ErrNotFound
		}
		scope = rp
	}
	if q != "" {
		cq, err := forge.ParseCodeQuery(q)
		if err != nil {
			data.Err = err.Error()
			return u.render(w, 200, "search", data)
		}
		if data.Res, err = u.F.SearchCode(ctx, viewer(r), scope, cq); err != nil {
			return err
		}
		re := cq.Matcher()
		for _, m := range data.Res.Matches {
			full := m.Repo.FullName()
			var f *searchFile
			if n := len(data.Files); n > 0 && data.Files[n-1].Repo == full && data.Files[n-1].Path == m.Path {
				f = data.Files[n-1]
			} else {
				f = &searchFile{Repo: full, Ref: m.Ref, Path: m.Path}
				data.Files = append(data.Files, f)
			}
			f.Lines = append(f.Lines, searchLine{m.Line, mark(re, m.Text)})
		}
	}
	return u.render(w, 200, "search", data)
}

// mark escapes a line and highlights the matches in it.
func mark(re *regexp.Regexp, s string) template.HTML {
	var b strings.Builder
	at := 0
	for _, m := range re.FindAllStringIndex(s, -1) {
		if m[0] == m[1] {
			continue
		}
		b.WriteString(html.EscapeString(s[at:m[0]]) + "<mark>" + html.EscapeString(s[m[0]:m[1]]) + "</mark>")
		at = m[1]
	}
	b.WriteString(html.EscapeString(s[at:]))
	return template.HTML(b.String())
}

func shortRef(ref string) string {
	for _, p := range []string{"refs/heads/", "refs/tags/"} {
		if s, ok := strings.CutPrefix(ref, p); ok {
			return s
		}
	}
	return ref
}

func shortSHA(s string) string {
	c := gitx.Commit{SHA: s}
	return c.Short()
}

// shortVersion is the version of frg for the footer. A build without a tag can
// have a whole commit ID as its version.
func shortVersion(v string) string {
	if isSHA(v) {
		return shortSHA(v)
	}
	return v
}
