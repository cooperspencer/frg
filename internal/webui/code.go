package webui

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/heatmap"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

const (
	maxFile      = 1 << 20 // largest file shown
	reposPerPage = 25
	reposFound   = 10 // most the command palette gets
)

// ---------------------------------------------------------------- home & owners

func (u *UI) home(w http.ResponseWriter, r *http.Request) error {
	repos, err := u.F.VisibleRepos(r.Context(), viewer(r))
	if err != nil {
		return err
	}
	byUpdate(repos)
	mine := 0
	var feed []store.Event
	var graph *activityGraph
	if me := viewer(r); me != nil {
		for _, rp := range repos {
			if rp.OwnerID == me.ID {
				mine++
			}
		}
		if feed, err = u.F.FeedIn(r.Context(), repos, 20); err != nil {
			return err
		}
		if graph, err = u.activityGraphIn(r, me, repos); err != nil {
			return err
		}
	}
	filter := strings.TrimSpace(r.URL.Query().Get("q"))
	filtered := filterRepos(repos, filter)
	from, to, pg := paginate(r, len(filtered), reposPerPage)
	return u.render(w, 200, "home", struct {
		page
		pager
		Repos    []*store.Repo
		Total    int
		HasRepos bool
		Filter   string
		Mine     int // of all visible repos, the viewer's own
		Feed     []store.Event
		Graph    *activityGraph
	}{u.page(r, "Repositories"), pg, filtered[from:to], len(filtered), len(repos) > 0, filter, mine, feed, graph})
}

func byUpdate(rs []*store.Repo) {
	slices.SortStableFunc(rs, func(a, b *store.Repo) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
}

func filterRepos(rs []*store.Repo, query string) []*store.Repo {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return rs
	}
	var out []*store.Repo
	for _, rp := range rs {
		text := strings.ToLower(rp.FullName() + " " + rp.Description)
		ok := true
		for _, w := range words {
			if !strings.Contains(text, w) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, rp)
		}
	}
	return out
}

// findRepos answers the command palette with the repositories that match best.
func (u *UI) findRepos(w http.ResponseWriter, r *http.Request) error {
	repos, err := u.F.VisibleRepos(r.Context(), viewer(r))
	if err != nil {
		return err
	}
	byUpdate(repos)
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	repos = filterRepos(repos, q)
	byName(repos, q)
	type found struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Path        string `json:"path"`
	}
	out := []found{}
	for _, rp := range repos[:min(len(repos), reposFound)] {
		out = append(out, found{rp.FullName(), rp.Description, escapePath("/" + rp.FullName())})
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(out)
}

// byName puts repositories whose name matches the query before those that only
// have it in their owner or description, and keeps the order otherwise.
func byName(rs []*store.Repo, query string) {
	q := strings.ToLower(query)
	rank := func(rp *store.Repo) int {
		name, full := strings.ToLower(rp.Name), strings.ToLower(rp.FullName())
		switch {
		case name == q || full == q:
			return 0
		case strings.HasPrefix(name, q) || strings.HasPrefix(full, q):
			return 1
		case strings.Contains(full, q):
			return 2
		}
		return 3
	}
	slices.SortStableFunc(rs, func(a, b *store.Repo) int { return rank(a) - rank(b) })
}

// activityGraph is a user's contributions of the last year, as in the TUI:
// one column per week, Sunday first.
type activityGraph struct {
	heatmap.Stats
	Summary string
	Weeks   []heatWeek
	Levels  []int // for the legend
}

type heatWeek struct {
	Month string
	Days  []heatDay
}

type heatDay struct {
	Level int
	Title string
}

// activityGraphIn counts contributions within repos already authorized for viewer.
func (u *UI) activityGraphIn(r *http.Request, who *store.User, repos []*store.Repo) (*activityGraph, error) {
	now := time.Now()
	since := heatmap.Since(now, time.Local, heatmap.MaxWeeks)
	cs, err := u.F.ContributionsIn(r.Context(), repos, who.ID, since)
	if err != nil {
		return nil, err
	}
	g := heatmap.New(cs, now, time.Local)
	a := &activityGraph{Stats: g.Stats(heatmap.MaxWeeks)}
	a.Summary = heatmap.Summary(a.Stats, heatmap.MaxWeeks)
	for l := range heatmap.Levels {
		a.Levels = append(a.Levels, l)
	}
	for w, month := range g.Months(heatmap.MaxWeeks) {
		wk := heatWeek{Month: month}
		for wd := range 7 {
			d := since.AddDate(0, 0, 7*w+wd)
			if d.After(g.Today) {
				break
			}
			n := g.Count(d)
			wk.Days = append(wk.Days, heatDay{heatmap.Level(n, a.Most), plural(n, "contribution") + " on " + d.Format("Jan 2, 2006")})
		}
		a.Weeks = append(a.Weeks, wk)
	}
	return a, nil
}

func (u *UI) owner(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	o, err := u.F.Store.UserByName(ctx, r.PathValue("owner"))
	if err != nil {
		return err
	}
	all, err := u.F.VisibleRepos(ctx, viewer(r))
	if err != nil {
		return err
	}
	var owned []*store.Repo
	for _, rp := range all {
		if rp.OwnerID == o.ID {
			owned = append(owned, rp)
		}
	}
	byUpdate(owned)
	filter := strings.TrimSpace(r.URL.Query().Get("q"))
	filtered := filterRepos(owned, filter)
	from, to, pg := paginate(r, len(filtered), reposPerPage)
	data := struct {
		page
		pager
		Owner    *store.User
		Repos    []*store.Repo
		Total    int
		HasRepos bool
		Filter   string
		Graph    *activityGraph
		Org      bool // the viewer is a member
	}{
		page:     u.page(r, o.Name),
		pager:    pg,
		Owner:    o,
		Repos:    filtered[from:to],
		Total:    len(filtered),
		HasRepos: len(owned) > 0,
		Filter:   filter,
		Org:      o.IsOrg && u.F.CanViewOrg(ctx, viewer(r), o),
	}
	if !o.IsOrg {
		if data.Graph, err = u.activityGraphIn(r, o, all); err != nil {
			return err
		}
	}
	return u.render(w, 200, "owner", data)
}

// ---------------------------------------------------------------- code

type crumb struct{ Name, Href string }

// crumbs links every directory above p.
func crumbs(repo, ref, p string) []crumb {
	base := "/" + repo + "/tree/" + ref
	out := []crumb{{path.Base(repo), escapePath(base)}}
	if p == "" {
		return out
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		out = append(out, crumb{s, escapePath(base + "/" + strings.Join(segs[:i+1], "/"))})
	}
	return out
}

type refNames struct{ Branches, Tags []string }

func listRefs(refs map[string]string) refNames {
	var n refNames
	for full := range refs {
		if b, ok := strings.CutPrefix(full, "refs/heads/"); ok {
			n.Branches = append(n.Branches, b)
		} else if t, ok := strings.CutPrefix(full, "refs/tags/"); ok {
			n.Tags = append(n.Tags, t)
		}
	}
	slices.Sort(n.Branches)
	slices.SortFunc(n.Tags, func(a, b string) int { return cmp.Compare(b, a) })
	return n
}

// codePage is shared by the tree, file and history pages.
type codePage struct {
	page
	Ref    refPath
	Refs   refNames
	View   string // tree | blob | commits: where the branch menu leads
	Crumbs []crumb
}

func (u *UI) codePage(r *http.Request, view string) (codePage, *gitx.Repo, error) {
	p, g, err := u.repo(r, "code", "")
	if err != nil {
		return codePage{}, nil, err
	}
	refs, err := g.RefMap(r.Context())
	if err != nil {
		return codePage{}, nil, err
	}
	c := codePage{page: p, Refs: listRefs(refs), View: view}
	if len(refs) == 0 && r.PathValue("rest") == "" {
		return c, g, nil // an empty repository: Ref.Name is ""
	}
	c.Ref, err = splitRef(r.Context(), g, refs, r.PathValue("rest"), p.Repo.DefaultBranch)
	if err != nil {
		return c, g, err
	}
	c.Crumbs = crumbs(p.Repo.FullName(), c.Ref.Name, c.Ref.Path)
	if c.Ref.Path != "" {
		c.Title = c.Ref.Path + " · " + c.Title
	}
	return c, g, nil
}

type langBarSeg struct {
	Name  string
	Color string
	Pct   string
	X, W  int // SVG coordinates in a 0..1000 viewBox
}

func langBarSegments(stats []forge.LanguageStat) []langBarSeg {
	sum := forge.SummarizeLanguages(stats, 6)
	if len(sum) == 0 {
		return nil
	}
	const totalW = 1000
	var totalBytes int64
	for _, s := range sum {
		totalBytes += s.Bytes
	}
	if totalBytes <= 0 {
		return nil
	}
	widths := make([]int, len(sum))
	used := 0
	for i, s := range sum {
		w := int(math.Round(float64(s.Bytes) * totalW / float64(totalBytes)))
		if w < 6 {
			w = 6 // keep very small languages visible on the bar
		}
		widths[i] = w
		used += w
	}
	// Adjust the largest (first) segment so widths sum cleanly to totalW.
	if diff := totalW - used; diff != 0 {
		widths[0] = max(6, widths[0]+diff)
	}
	out := make([]langBarSeg, len(sum))
	x := 0
	for i, s := range sum {
		out[i] = langBarSeg{
			Name:  s.Name,
			Color: s.Color,
			Pct:   fmt.Sprintf("%.1f", s.Percent),
			X:     x,
			W:     widths[i],
		}
		x += widths[i]
	}
	return out
}

// commitCI sums up the pipelines of a commit.
type commitCI struct {
	Status string
	Title  string // each pipeline with its status
}

// summarizeRuns takes the runs of one commit, newest first. Of each pipeline
// only the latest counts. A failure is shown first, then what isn't done yet.
func summarizeRuns(runs []*store.Run) *commitCI {
	rank := func(status string) int {
		switch status {
		case store.StatusFailure, store.StatusError:
			return 0
		case store.StatusRunning:
			return 1
		case store.StatusCancelled:
			return 3
		case store.StatusSuccess:
			return 4
		case store.StatusSkipped:
			return 5
		}
		return 2 // waits for a runner or a person
	}
	var ci *commitCI
	seen := map[string]bool{}
	for _, run := range runs {
		if seen[run.Pipeline] {
			continue
		}
		seen[run.Pipeline] = true
		text := run.Pipeline + ": " + run.Status
		if ci == nil {
			ci = &commitCI{Status: run.Status, Title: text}
			continue
		}
		ci.Title += ", " + text
		if rank(run.Status) < rank(ci.Status) {
			ci.Status = run.Status
		}
	}
	return ci
}

func (u *UI) code(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	if name, ok := strings.CutSuffix(r.PathValue("repo"), ".git"); ok { // a pasted clone URL
		http.Redirect(w, r, escapePath("/"+r.PathValue("owner")+"/"+name), http.StatusFound)
		return nil
	}
	c, g, err := u.codePage(r, "tree")
	if err != nil {
		return err
	}
	data := struct {
		codePage
		Entries    []gitx.TreeEntry
		Last       *gitx.Commit
		CI         *commitCI // of Last
		ReadmeName string
		Readme     template.HTML
		Release    *store.Release
		Langs      []langBarSeg
		CanEdit    bool
		Suggest    []suggestion
	}{codePage: c}
	if c.Ref.Name == "" {
		data.CanEdit = c.Repo.CanWrite() && !c.Repo.Mirror
		return u.render(w, 200, "tree", data)
	}
	data.CanEdit = c.Repo.CanWrite() && !c.Repo.Mirror && c.Ref.Kind == "branch"
	if data.Entries, err = g.Tree(ctx, c.Ref.Rev, c.Ref.Path); err != nil {
		if _, _, berr := g.Blob(ctx, c.Ref.Rev, c.Ref.Path, 1); berr == nil {
			http.Redirect(w, r, escapePath(c.Repo.Path()+"/blob/"+c.Ref.Name+"/"+c.Ref.Path), http.StatusFound)
			return nil
		}
		return store.ErrNotFound
	}
	if cs, err := g.Log(ctx, c.Ref.Rev, 0, 1, c.Ref.Path); err == nil && len(cs) > 0 {
		u.F.VerifyCommits(ctx, cs)
		data.Last = &cs[0]
		runs, err := u.F.Store.RunsForSHA(ctx, c.Repo.ID, cs[0].SHA)
		if err != nil {
			return err
		}
		data.CI = summarizeRuns(runs)
	}
	if name := pickReadme(data.Entries); name != "" {
		if b, _, err := g.Blob(ctx, c.Ref.Rev, path.Join(c.Ref.Path, name), maxFile); err == nil && !gitx.IsBinary(b) {
			data.ReadmeName = name
			data.Readme = u.document(r, c, c.Ref.Path, name, b)
		}
	}
	if c.Ref.Path == "" {
		if rs, err := u.F.Store.Releases(ctx, c.Repo.ID); err == nil && len(rs) > 0 {
			data.Release = rs[0]
		}
		langRef := c.Ref.SHA
		if langRef == "" {
			langRef = c.Ref.Rev
		}
		if ls, err := u.F.RepoLanguages(ctx, viewer(r), c.Repo.Repo, langRef); err == nil {
			data.Langs = langBarSegments(ls)
		}
		data.Suggest = u.suggestions(ctx, c.page)
	}
	return u.render(w, 200, "tree", data)
}

func pickReadme(es []gitx.TreeEntry) string {
	for _, want := range []string{"readme.md", "readme.markdown", "readme", "readme.txt", "readme.rst", "readme.org", "readme.adoc"} {
		for _, e := range es {
			if e.Type == "blob" && strings.EqualFold(e.Name, want) {
				return e.Name
			}
		}
	}
	return ""
}

// document renders a text file for reading: Markdown, or preformatted.
func (u *UI) document(r *http.Request, c codePage, dir, name string, b []byte) template.HTML {
	if isMarkdown(name) {
		return markdown(mdDocs, string(b), repoLinks(c.Repo.FullName(), c.Ref.Name, dir), u.resolver(r, c.Repo.Repo))
	}
	return template.HTML("<pre>" + template.HTMLEscapeString(string(b)) + "</pre>")
}

func (u *UI) blob(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	c, g, err := u.codePage(r, "blob")
	if err != nil {
		return err
	}
	if c.Ref.Path == "" {
		return store.ErrNotFound
	}
	b, more, err := g.Blob(ctx, c.Ref.Rev, c.Ref.Path, maxFile)
	if err != nil {
		if _, terr := g.Tree(ctx, c.Ref.Rev, c.Ref.Path); terr == nil {
			http.Redirect(w, r, escapePath(c.Repo.Path()+"/tree/"+c.Ref.Name+"/"+c.Ref.Path), http.StatusFound)
			return nil
		}
		return store.ErrNotFound
	}
	data := struct {
		codePage
		Kind      string // text | doc | image | binary | large
		Size      int64
		LFS       bool
		Lines     []template.HTML
		Doc       template.HTML
		Markdown  bool
		Plain     bool
		CanEdit   bool
		CanDelete bool
	}{codePage: c, Size: int64(len(b)), Markdown: isMarkdown(c.Ref.Path), Plain: r.URL.Query().Has("plain")}
	if ptr, ok := gitx.ParseLFSPointer(b); ok {
		data.LFS, data.Size = true, ptr.Size
		if b, more, err = u.F.ReadLFSObject(ctx, c.Repo.Repo, ptr.OID, maxFile); err != nil {
			b, more = nil, true
		}
	}
	switch {
	case imageTypes[strings.ToLower(path.Ext(c.Ref.Path))] != "":
		data.Kind = "image"
	case gitx.IsBinary(b):
		data.Kind = "binary"
	case more:
		data.Kind = "large"
	case data.Markdown && !data.Plain:
		data.Kind = "doc"
		data.Doc = u.document(r, c, path.Dir("/" + c.Ref.Path)[1:], c.Ref.Path, b)
	default:
		data.Kind = "text"
		data.Lines = u.highlighted(c, string(b))
	}
	if c.Repo.CanWrite() && !c.Repo.Mirror && c.Ref.Kind == "branch" {
		data.CanDelete = true
		if !data.LFS && (data.Kind == "text" || data.Kind == "doc") {
			data.CanEdit = true
		}
	}
	return u.render(w, 200, "blob", data)
}

// highlighted returns the lines of the file that c shows.
func (u *UI) highlighted(c codePage, text string) []template.HTML {
	hk := hlKey{repoID: c.Repo.ID, sha: c.Ref.SHA, path: c.Ref.Path}
	if c.Ref.SHA != "" {
		if cached, ok := u.hl.get(hk); ok {
			return cached
		}
	}
	lines := highlightFile(c.Ref.Path, strings.ToValidUTF8(text, "\uFFFD"))
	if c.Ref.SHA != "" {
		u.hl.put(hk, lines)
	}
	return lines
}

// blameRow is a line of code; the first one of a change says who made it.
type blameRow struct {
	N    int
	Code template.HTML
	By   *gitx.BlameHunk
}

func (u *UI) blame(w http.ResponseWriter, r *http.Request) error {
	c, _, err := u.codePage(r, "blame")
	if err != nil {
		return err
	}
	if c.Ref.Path == "" {
		return store.ErrNotFound
	}
	data := struct {
		codePage
		Rows    []blameRow
		Commits int
		No      string // why there is nothing to see
	}{codePage: c}
	data.Title = "Blame · " + data.Title
	b, err := u.F.Blame(r.Context(), viewer(r), c.Repo.Repo, c.Ref.Rev, c.Ref.Path, 0, 0)
	if errors.Is(err, forge.ErrNoBlame) {
		data.No = err.Error()
		return u.render(w, 200, "blame", data)
	}
	if err != nil {
		return err
	}
	var text strings.Builder
	for _, h := range b.Hunks {
		for _, l := range h.Text {
			text.WriteString(l + "\n")
		}
	}
	lines := u.highlighted(c, text.String())
	for i := range b.Hunks {
		h := &b.Hunks[i]
		for k := range h.Text {
			row := blameRow{N: h.Line + k}
			if row.N <= len(lines) {
				row.Code = lines[row.N-1]
			}
			if k == 0 {
				row.By = h
			}
			data.Rows = append(data.Rows, row)
		}
	}
	data.Commits = len(b.Commits)
	return u.render(w, 200, "blame", data)
}

type fileEditPage struct {
	page
	Branch    string
	Head      string
	OldPath   string
	Path      string
	Dir       string
	Text      string
	Message   string
	NewBranch string
	CreatePR  bool
	Markdown  bool
	CRLF      bool
	Empty     bool
	Err       string
}

func (u *UI) editFile(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	c, g, err := u.codePage(r, "blob")
	if err != nil {
		return err
	}
	if !c.Repo.CanWrite() {
		return forge.ErrForbidden
	}
	if c.Repo.Mirror {
		return u.F.ReadOnlyError(ctx, c.Repo.Repo)
	}
	if c.Ref.Kind != "branch" || c.Ref.Path == "" {
		return store.ErrNotFound
	}
	b, more, err := g.Blob(ctx, c.Ref.Rev, c.Ref.Path, forge.MaxWebEditBytes)
	if err != nil {
		return store.ErrNotFound
	}
	if more {
		return fmt.Errorf("file is larger than the %d MiB web editing limit", forge.MaxWebEditBytes>>20)
	}
	if _, ok := gitx.ParseLFSPointer(b); ok {
		return fmt.Errorf("cannot edit Git LFS files in the browser")
	}
	if gitx.IsBinary(b) {
		return fmt.Errorf("binary files cannot be edited in the browser")
	}
	crlf := bytes.Contains(b, []byte("\r\n"))
	src := strings.ReplaceAll(string(b), "\r\n", "\n")
	d := fileEditPage{
		page:     c.page,
		Branch:   c.Ref.Name,
		Head:     c.Ref.SHA,
		OldPath:  c.Ref.Path,
		Path:     c.Ref.Path,
		Text:     src,
		Markdown: isMarkdown(c.Ref.Path),
		CRLF:     crlf,
	}
	d.Title = "Edit " + c.Ref.Path + " · " + c.Repo.FullName()
	return u.render(w, 200, "fileedit", d)
}

func (u *UI) newFile(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, g, err := u.repo(r, "code", "New file")
	if err != nil {
		return err
	}
	if !p.Repo.CanWrite() {
		return forge.ErrForbidden
	}
	if p.Repo.Mirror {
		return u.F.ReadOnlyError(ctx, p.Repo.Repo)
	}
	refs, err := g.RefMap(ctx)
	if err != nil {
		return err
	}
	d := fileEditPage{page: p}
	if len(refs) == 0 {
		d.Empty = true
		d.Branch = p.Repo.DefaultBranch
	} else {
		rp, err := splitRef(ctx, g, refs, r.PathValue("rest"), p.Repo.DefaultBranch)
		if err != nil || rp.Kind != "branch" {
			return store.ErrNotFound
		}
		d.Branch = rp.Name
		d.Head = rp.SHA
		if rp.Path != "" {
			d.Dir = rp.Path
			d.Path = rp.Path + "/"
		}
	}
	d.Title = "New file · " + p.Repo.FullName()
	return u.render(w, 200, "fileedit", d)
}

func (u *UI) saveFile(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, _, err := u.repo(r, "code", "Edit file")
	if err != nil {
		return err
	}
	if !p.Repo.CanWrite() {
		return forge.ErrForbidden
	}
	branch := line(r, "branch")
	oldPath := line(r, "old_path")
	filePath := line(r, "path")
	dir := line(r, "dir")
	head := line(r, "head")
	msg := line(r, "message")
	newBranch := line(r, "new_branch")
	createPR := r.PostFormValue("target") == "pr"
	crlf := r.PostFormValue("crlf") == "1"
	empty := r.PostFormValue("empty") == "1"
	body := text(r, "body")
	content := []byte(body)
	if crlf {
		content = []byte(strings.ReplaceAll(body, "\n", "\r\n"))
	}

	res, err := u.F.EditFile(ctx, p.Me, p.Repo.Repo, forge.FileEdit{
		Branch:      branch,
		OldPath:     oldPath,
		Path:        filePath,
		Content:     content,
		Message:     msg,
		Expect:      head,
		NewBranch:   newBranch,
		PullRequest: createPR,
	})
	if err != nil {
		d := fileEditPage{
			page:      p,
			Branch:    branch,
			Head:      head,
			OldPath:   oldPath,
			Path:      filePath,
			Dir:       dir,
			Text:      body,
			Message:   msg,
			NewBranch: newBranch,
			CreatePR:  createPR,
			Markdown:  isMarkdown(filePath) || isMarkdown(oldPath),
			CRLF:      crlf,
			Empty:     empty,
			Err:       err.Error(),
		}
		if oldPath != "" {
			d.Title = "Edit " + oldPath + " · " + p.Repo.FullName()
		} else {
			d.Title = "New file · " + p.Repo.FullName()
		}
		return u.render(w, http.StatusUnprocessableEntity, "fileedit", d)
	}
	if res.PR != nil {
		return see(w, r, escapePath(fmt.Sprintf("%s/pulls/%d", p.Repo.Path(), res.PR.Number)))
	}
	return see(w, r, escapePath(fmt.Sprintf("%s/blob/%s/%s", p.Repo.Path(), res.Branch, res.Path)))
}

func (u *UI) deleteFile(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	c, _, err := u.codePage(r, "blob")
	if err != nil {
		return err
	}
	if !c.Repo.CanWrite() {
		return forge.ErrForbidden
	}
	if c.Ref.Kind != "branch" || c.Ref.Path == "" {
		return store.ErrNotFound
	}
	res, err := u.F.DeleteFile(ctx, c.Me, c.Repo.Repo, forge.FileDelete{
		Branch:  c.Ref.Name,
		Path:    c.Ref.Path,
		Message: line(r, "message"),
		Expect:  line(r, "head"),
	})
	if err != nil {
		return err
	}
	dir := path.Dir(c.Ref.Path)
	if dir == "." || dir == "/" {
		return see(w, r, escapePath(fmt.Sprintf("%s/tree/%s", c.Repo.Path(), res.Branch)))
	}
	return see(w, r, escapePath(fmt.Sprintf("%s/tree/%s/%s", c.Repo.Path(), res.Branch, dir)))
}

var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".avif": "image/avif", ".ico": "image/x-icon", ".svg": "image/svg+xml"}

// rawWriter sets the content type when the first bytes arrive.
type rawWriter struct {
	w     http.ResponseWriter
	name  string
	wrote bool
}

func (rw *rawWriter) Write(p []byte) (int, error) {
	if !rw.wrote {
		rw.wrote = true
		h := rw.w.Header()
		if t := imageTypes[strings.ToLower(path.Ext(rw.name))]; t != "" {
			h.Set("Content-Type", t)
		} else if gitx.IsBinary(p) {
			h.Set("Content-Type", "application/octet-stream")
			h.Set("Content-Disposition", "attachment")
		} else {
			h.Set("Content-Type", "text/plain; charset=utf-8")
		}
	}
	return rw.w.Write(p)
}

// raw serves a file as it is. Its content belongs to whoever pushed it, so it
// is never HTML and, for SVG, runs in a sandbox without scripts.
func (u *UI) raw(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	c, g, err := u.codePage(r, "blob")
	if err != nil {
		return err
	}
	if c.Ref.Path == "" {
		return store.ErrNotFound
	}
	head, more, err := g.Blob(ctx, c.Ref.Rev, c.Ref.Path, gitx.MaxLFSPointerSize)
	if err != nil {
		return store.ErrNotFound
	}
	pageCSP := w.Header().Get("Content-Security-Policy")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox")
	rw := &rawWriter{w: w, name: c.Ref.Path}
	if ptr, ok := gitx.ParseLFSPointer(head); ok {
		if f, _, err := u.F.OpenLFSObject(ctx, c.Repo.Repo, ptr.OID); err == nil {
			defer f.Close()
			_, err = io.Copy(rw, f)
			return u.rawDone(w, rw, pageCSP, err)
		}
	}
	if !more {
		_, err = io.Copy(rw, bytes.NewReader(head))
		if len(head) == 0 {
			rw.Write(nil)
		}
	} else {
		err = g.StreamBlob(ctx, c.Ref.Rev, c.Ref.Path, rw)
	}
	return u.rawDone(w, rw, pageCSP, err)
}

// rawDone turns an error into an error page only if nothing was sent yet.
func (u *UI) rawDone(w http.ResponseWriter, rw *rawWriter, pageCSP string, err error) error {
	if err == nil || rw.wrote {
		return nil
	}
	w.Header().Set("Content-Security-Policy", pageCSP)
	return err
}

// ---------------------------------------------------------------- history

type commitDay struct {
	Day     string
	Commits []gitx.Commit
}

func groupByDay(cs []gitx.Commit) []commitDay {
	var out []commitDay
	for _, c := range cs {
		d := c.When.UTC().Format("Monday, January 2, 2006")
		if len(out) == 0 || out[len(out)-1].Day != d {
			out = append(out, commitDay{Day: d})
		}
		l := &out[len(out)-1]
		l.Commits = append(l.Commits, c)
	}
	return out
}

type pageItem struct {
	Num  int    // 0 = ellipsis
	Href string // "" for current page or ellipsis
}

type pager struct {
	Page  int
	Pages int
	Prev  string
	Next  string
	Items []pageItem
}

func pageNum(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("page"))
	return min(max(n, 1), 100000)
}

func paginate(r *http.Request, total, per int) (from, to int, pg pager) {
	if total <= 0 {
		return 0, 0, pager{}
	}
	pages := (total + per - 1) / per
	n := min(pageNum(r), pages)
	from = (n - 1) * per
	to = min(from+per, total)
	if pages <= 1 {
		return from, to, pager{Page: 1, Pages: 1}
	}
	pg = pager{
		Page:  n,
		Pages: pages,
		Prev:  pageLink(r, n-1),
		Items: pageItems(r, n, pages),
	}
	if n < pages {
		pg.Next = pageLink(r, n+1)
	}
	return from, to, pg
}

func pageItems(r *http.Request, cur, pages int) []pageItem {
	var want []int
	add := func(p int) {
		if p >= 1 && p <= pages && !slices.Contains(want, p) {
			want = append(want, p)
		}
	}
	if pages <= 7 {
		for p := 1; p <= pages; p++ {
			add(p)
		}
	} else {
		add(1)
		if cur <= 3 {
			for p := 2; p <= 4; p++ {
				add(p)
			}
		} else if cur >= pages-2 {
			for p := pages - 3; p < pages; p++ {
				add(p)
			}
		} else {
			add(cur - 1)
			add(cur)
			add(cur + 1)
		}
		add(pages)
		slices.Sort(want)
	}
	var out []pageItem
	prev := 0
	for _, p := range want {
		if prev > 0 {
			if p-prev == 2 {
				mid := prev + 1
				out = append(out, pageItem{Num: mid, Href: pageLink(r, mid)})
			} else if p-prev > 2 {
				out = append(out, pageItem{})
			}
		}
		href := ""
		if p != cur {
			href = pageLink(r, p)
		}
		out = append(out, pageItem{Num: p, Href: href})
		prev = p
	}
	return out
}

func (u *UI) commits(w http.ResponseWriter, r *http.Request) error {
	const per = 50
	c, g, err := u.codePage(r, "commits")
	if err != nil {
		return err
	}
	data := struct {
		codePage
		pager
		Days []commitDay
	}{codePage: c}
	if c.Ref.Name != "" {
		n := pageNum(r)
		cs, err := g.Log(r.Context(), c.Ref.Rev, (n-1)*per, per+1, c.Ref.Path)
		if err != nil {
			return store.ErrNotFound
		}
		if len(cs) > per {
			cs, data.Next = cs[:per], pageLink(r, n+1)
		}
		data.Prev = pageLink(r, n-1)
		u.F.VerifyCommits(r.Context(), cs)
		data.Days = groupByDay(cs)
	}
	data.Title = "Commits · " + data.Title
	return u.render(w, 200, "commits", data)
}

func (u *UI) commit(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, g, err := u.repo(r, "code", "")
	if err != nil {
		return err
	}
	if !isSHA(r.PathValue("sha")) {
		return store.ErrNotFound
	}
	sha, err := g.ResolveRef(ctx, r.PathValue("sha"))
	if err != nil {
		return err
	}
	c, err := g.Commit(ctx, sha)
	if err != nil {
		return err
	}
	u.F.VerifyCommit(ctx, c)
	parent := gitx.EmptyTree
	if len(c.Parents) > 0 {
		parent = c.Parents[0]
	}
	files, err := g.Diff(ctx, parent, c.SHA)
	if err != nil {
		return err
	}
	runs, err := u.F.Store.RunsForSHA(ctx, p.Repo.ID, c.SHA)
	if err != nil {
		return err
	}
	apply, err := u.applyForm(r, p, g, p.Repo.DefaultBranch)
	if err != nil {
		return err
	}
	p.Title = c.Subject + " · " + p.Title
	return u.render(w, 200, "commit", struct {
		page
		Commit  *gitx.Commit
		Message template.HTML // without the subject
		Runs    []*store.Run
		Diff    []diffFile
		Apply   *applyForm
	}{p, c, plainText(c.Body, u.resolver(r, p.Repo.Repo)), runs, renderDiff(files), apply})
}

type refRow struct {
	gitx.Ref
	Protected bool
	Run       *store.Run // the latest pipeline of the branch
	Release   *store.Release
}

func (u *UI) refs(w http.ResponseWriter, r *http.Request) error {
	kind := path.Base(r.URL.Path)
	p, g, err := u.repo(r, "code", strings.ToUpper(kind[:1])+kind[1:])
	if err != nil {
		return err
	}
	list := g.Branches
	if kind == "tags" {
		list = g.Tags
	}
	refs, err := list(r.Context())
	if err != nil {
		return err
	}
	d := struct {
		page
		Kind     string
		List     []refRow
		Branches []string
	}{page: p, Kind: kind}
	ctx := r.Context()
	rules, err := u.F.Protections(ctx, p.Me, p.Repo.Repo)
	if err != nil {
		return err
	}
	rels, err := u.F.Store.Releases(ctx, p.Repo.ID)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		x := refRow{Ref: ref}
		if ref.IsTag {
			i := slices.IndexFunc(rels, func(l *store.Release) bool { return l.Tag == ref.Name })
			if i >= 0 {
				x.Release = rels[i]
			}
			_, x.Protected = protect.EffectiveTag(rules, ref.Name)
		} else {
			d.Branches = append(d.Branches, ref.Name)
			_, x.Protected = protect.Effective(rules, ref.Name)
			if runs, err := u.F.Store.RunsForSHA(ctx, p.Repo.ID, ref.SHA); err != nil {
				return err
			} else if len(runs) > 0 {
				x.Run = runs[0]
			}
		}
		d.List = append(d.List, x)
	}
	if kind == "tags" && p.Repo.CanPush() {
		bs, err := g.Branches(ctx)
		if err != nil {
			return err
		}
		for _, b := range bs {
			d.Branches = append(d.Branches, b.Name)
		}
	}
	return u.render(w, 200, "refs", d)
}
