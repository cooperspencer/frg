package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// newConflictsPage shows the conflicts of a pull request; e chooses what
// becomes of them. Editing the text needs the web UI or a clone: the text
// fields here turn tabs into spaces.
func newConflictsPage(ctx *Ctx, r *store.Repo, i *store.Issue, cs *forge.PRConflicts) Page {
	pane := newViewPane(ctx.St, "", func(w int) string { return conflictsView(ctx.St, cs, w) })
	p := NewTabPage(ctx, fmt.Sprintf("Conflicts of #%d", i.Number), []*Tab{{Name: "Conflicts", Custom: pane}})
	p.globalKeys = []Key{{"e", "resolve"}}
	p.global = func(k string) (tea.Cmd, bool) {
		if k != "e" {
			return nil, false
		}
		if cs.Blocked != "" {
			return toastErr(fmt.Errorf("%s", cs.Blocked)), true
		}
		return push(conflictsForm(ctx, r, i, cs)), true
	}
	return p
}

func conflictsView(st *Styles, cs *forge.PRConflicts, w int) string {
	var b strings.Builder
	b.WriteString(wrap(fmt.Sprintf("Both %s (this pull request) and %s changed these places. Press e to choose what each of them should be.", cs.HeadName, cs.BaseName), w-2) + "\n")
	if cs.Blocked != "" {
		b.WriteString(st.StatusFail.Render(wrap(cs.Blocked, w-2)) + "\n")
	}
	side := func(name, text string) {
		b.WriteString(st.Accent.Render("  "+name) + "\n")
		if text == "" {
			b.WriteString(st.Faint.Render("    nothing: the lines aren't there") + "\n")
			return
		}
		for l := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
			b.WriteString("  │ " + expandTabs(SanitizeLine(l)) + "\n")
		}
	}
	for n := range cs.Files {
		f := &cs.Files[n]
		b.WriteString("\n" + st.Bold.Render(SanitizeLine(f.Path)))
		if f.Note != "" {
			b.WriteString(st.Subtle.Render("  " + f.Note))
		}
		b.WriteString("\n")
		h := 0
		for _, p := range f.Parts {
			if p.Conflict {
				h++
				b.WriteString(st.Subtle.Render(fmt.Sprintf("conflict %d of %d, line %d", h, f.Conflicts(), p.Line)) + "\n")
				side(cs.HeadName, p.Ours)
				side(cs.BaseName, p.Theirs)
			}
		}
	}
	return b.String()
}

func conflictsForm(ctx *Ctx, r *store.Repo, i *store.Issue, cs *forge.PRConflicts) Page {
	const undecided = "undecided"
	uses := map[string]string{undecided: ""}
	options := func(pairs ...string) []string {
		out := []string{undecided}
		for n := 0; n < len(pairs); n += 2 {
			uses[pairs[n]] = pairs[n+1]
			out = append(out, pairs[n])
		}
		return out
	}
	has := func(branch string, v forge.ConflictVersion) string {
		if v.Exists {
			return "the file of " + branch
		}
		return "delete it, as " + branch
	}
	var fields []*Field
	for n := range cs.Files {
		f := &cs.Files[n]
		path := SanitizeLine(f.Path)
		if f.Parts == nil {
			fields = append(fields, &Field{Label: path, One: true, Hint: f.Note,
				Options: options(has(cs.HeadName, f.Head), forge.UseHead, has(cs.BaseName, f.Base), forge.UseBase)})
			continue
		}
		h := 0
		for _, p := range f.Parts {
			if p.Conflict {
				h++
				fields = append(fields, &Field{Label: fmt.Sprintf("%s, conflict %d (line %d)", path, h, p.Line), One: true,
					Options: options(cs.HeadName, forge.UseHead, cs.BaseName, forge.UseBase,
						"both, "+cs.HeadName+" first", forge.UseHeadBase, "both, "+cs.BaseName+" first", forge.UseBaseHead)})
			}
		}
	}
	return NewForm(ctx, fmt.Sprintf("Merge %s into %s", cs.BaseName, cs.HeadName), fields, func(v map[string]string) (tea.Cmd, error) {
		res := forge.Resolution{HeadSHA: cs.HeadSHA, BaseSHA: cs.BaseSHA}
		at := 0
		next := func() string {
			use := uses[v[fields[at].Label]]
			at++
			return use
		}
		for n := range cs.Files {
			f := &cs.Files[n]
			x := forge.FileResolution{Path: f.Path}
			if f.Parts == nil {
				x.Use = next()
			}
			for range f.Conflicts() {
				x.Hunks = append(x.Hunks, forge.HunkResolution{Use: next()})
			}
			res.Files = append(res.Files, x)
		}
		if _, err := ctx.F.ResolveConflicts(ctx.Ctx, ctx.User, r, i, res); err != nil {
			return nil, err
		}
		return tea.Sequence(pop, pop, toast("conflicts resolved")), nil
	})
}
