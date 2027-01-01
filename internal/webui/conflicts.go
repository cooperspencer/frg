package webui

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// ---------------------------------------------------------------- resolving conflicts

type conflictsPage struct {
	page
	Issue *store.Issue
	*forge.PRConflicts
	Shown []conflictFile
	Err   string
}

type conflictFile struct {
	*forge.ConflictFile
	N      int
	Use    string // what was chosen for the whole file
	Text   string // its whole text, to be edited
	Pieces []conflictPiece
}

// conflictPiece is a conflict, or some of the lines between two.
type conflictPiece struct {
	Text string
	Skip int // or so many lines that aren't shown

	Conflict     bool
	N            int // from 0
	Line         int
	Head, Base   string
	Use, Current string // what was chosen, and the text for UseText
	Rows         int
}

const conflictContext = 4 // lines shown before and after a conflict

func (u *UI) conflicts(w http.ResponseWriter, r *http.Request) error {
	return u.showConflicts(w, r, "", nil, nil)
}

// showConflicts shows the conflicts of a pull request, after a failed attempt
// with what was chosen: for the same commit of the base branch.
func (u *UI) showConflicts(w http.ResponseWriter, r *http.Request, base string, chosen []forge.FileResolution, failed error) error {
	p, i, err := u.pull(r)
	if err != nil {
		return err
	}
	if i.State != "open" {
		return see(w, r, escapePath(fmt.Sprintf("%s/pulls/%d", p.Repo.Path(), i.Number)))
	}
	cs, err := u.F.PRConflicts(r.Context(), p.Me, p.Repo.Repo, i, base)
	if err != nil {
		return err
	}
	p.Title = fmt.Sprintf("Conflicts · #%d · %s", i.Number, p.Title)
	d := conflictsPage{page: p, Issue: i, PRConflicts: cs}
	code := http.StatusOK
	if failed != nil {
		d.Err, code = failed.Error(), http.StatusUnprocessableEntity
		if errors.Is(failed, forge.ErrHeadMoved) {
			code = http.StatusConflict
		}
	}
	by := map[string]forge.FileResolution{}
	for _, c := range chosen {
		by[c.Path] = c
	}
	for n := range cs.Files {
		c := &cs.Files[n]
		x := by[c.Path]
		f := conflictFile{ConflictFile: c, N: n, Use: x.Use}
		if c.Parts != nil {
			f.Text = c.Marked(cs.HeadName, cs.BaseName)
			if x.Use == forge.UseText {
				f.Text = x.Text
			}
			f.Pieces = conflictPieces(c, x.Hunks)
		}
		d.Shown = append(d.Shown, f)
	}
	return u.render(w, code, "conflicts", d)
}

func conflictPieces(c *forge.ConflictFile, chosen []forge.HunkResolution) []conflictPiece {
	var out []conflictPiece
	n := 0
	for i, p := range c.Parts {
		if p.Conflict {
			x := conflictPiece{Conflict: true, N: n, Line: p.Line, Head: p.Ours, Base: p.Theirs, Current: p.Ours}
			if p.Ours != "" && !strings.HasSuffix(p.Ours, "\n") {
				x.Current += "\n"
			}
			x.Current += p.Theirs
			if n < len(chosen) {
				x.Use = chosen[n].Use
				if x.Use == forge.UseText {
					x.Current = chosen[n].Text
				}
			}
			x.Rows = min(max(strings.Count(x.Current, "\n")+1, 4), 24)
			out = append(out, x)
			n++
			continue
		}
		lines := strings.SplitAfter(p.Text, "\n")
		if lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		after, before := conflictContext, conflictContext // of the conflicts around it
		if i == 0 {
			after = 0
		}
		if i == len(c.Parts)-1 {
			before = 0
		}
		if len(lines) <= after+before+1 {
			out = append(out, conflictPiece{Text: p.Text})
			continue
		}
		if after > 0 {
			out = append(out, conflictPiece{Text: strings.Join(lines[:after], "")})
		}
		out = append(out, conflictPiece{Skip: len(lines) - after - before})
		if before > 0 {
			out = append(out, conflictPiece{Text: strings.Join(lines[len(lines)-before:], "")})
		}
	}
	return out
}

func (u *UI) resolveConflicts(w http.ResponseWriter, r *http.Request) error {
	p, i, err := u.pull(r)
	if err != nil {
		return err
	}
	res := forge.Resolution{HeadSHA: r.PostFormValue("head"), BaseSHA: r.PostFormValue("base")}
	for n := 0; ; n++ {
		file := r.PostFormValue(fmt.Sprintf("path_%d", n))
		if file == "" {
			break
		}
		// browsers send every line end as \r\n
		typed := func(name string) string {
			t := text(r, name)
			if r.PostFormValue(fmt.Sprintf("crlf_%d", n)) != "" {
				t = strings.ReplaceAll(t, "\n", "\r\n")
			}
			return t
		}
		x := forge.FileResolution{Path: file, Use: r.PostFormValue(fmt.Sprintf("use_%d", n))}
		if x.Use == forge.UseText {
			x.Text = typed(fmt.Sprintf("text_%d", n))
		}
		for h := 0; ; h++ {
			name := fmt.Sprintf("text_%d_%d", n, h)
			if _, ok := r.PostForm[name]; !ok {
				break
			}
			x.Hunks = append(x.Hunks, forge.HunkResolution{Use: r.PostFormValue(fmt.Sprintf("use_%d_%d", n, h)), Text: typed(name)})
		}
		res.Files = append(res.Files, x)
	}
	if _, err := u.F.ResolveConflicts(r.Context(), p.Me, p.Repo.Repo, i, res); err != nil {
		if errors.Is(err, forge.ErrForbidden) || errors.Is(err, store.ErrNotFound) {
			return err
		}
		if errors.Is(err, forge.ErrHeadMoved) { // other commits, other conflicts
			return u.showConflicts(w, r, "", nil, err)
		}
		return u.showConflicts(w, r, res.BaseSHA, res.Files, err)
	}
	return see(w, r, escapePath(fmt.Sprintf("%s/pulls/%d", p.Repo.Path(), i.Number)))
}

// pull finds the pull request of a page.
func (u *UI) pull(r *http.Request) (page, *store.Issue, error) {
	p, _, err := u.repo(r, "pulls", "")
	if err != nil {
		return p, nil, err
	}
	n, err := pathNum(r)
	if err != nil {
		return p, nil, err
	}
	i, err := u.F.Store.IssueByNumber(r.Context(), p.Repo.ID, n)
	if err == nil && !i.IsPR {
		err = store.ErrNotFound
	}
	return p, i, err
}
