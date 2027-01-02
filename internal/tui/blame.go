package tui

import (
	"fmt"
	"path"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/cooperspencer/frg/internal/gitx"
)

// blamePage shows who last changed each line of a file, with the cursor on
// line at.
func (s *repoState) blamePage(ref, p string, at int) Page {
	st := s.ctx.St
	t := &Tab{Name: "Blame", List: NewList(st,
		Column{Title: "COMMIT", Width: 8, HideBelow: 60}, Column{Title: "AUTHOR", Width: 14}, Column{Title: "WHEN", Width: 9, HideBelow: 90},
		Column{Title: "LINE", Width: 5, Right: true}, Column{Title: path.Base(p), Flex: 1})}
	t.Header = func() string {
		head := " " + st.Label.Render(" "+SanitizeLine(trimRef(shortRef(ref)))+" ")
		if row := t.List.Selected(); row != nil {
			c := row.Data.(*gitx.BlameHunk).Commit
			head += " " + st.Accent.Render(c.Short()) + " " + SanitizeLine(c.Subject) + st.Faint.Render(" · "+SanitizeLine(c.Who())+", "+ago(c.When))
		}
		return head
	}
	t.Load = func() []Row {
		b, err := s.ctx.F.Blame(s.ctx.Ctx, s.ctx.User, s.repo, ref, p, 0, 0)
		if err != nil {
			t.List.Empty = err.Error()
			return nil
		}
		t.List.Empty = "This file is empty."
		var text strings.Builder
		for _, h := range b.Hunks {
			for _, l := range h.Text {
				text.WriteString(SanitizeLine(expandTabs(l)) + "\n")
			}
		}
		code := strings.Split(st.Highlight(p, text.String()), "\n")
		var rows []Row
		for i := range b.Hunks {
			h := &b.Hunks[i]
			c := h.Commit
			for k, l := range h.Text {
				cols := []string{"", "", "", st.Faint.Render(fmt.Sprint(h.Line + k)), code[h.Line+k-1]}
				if k == 0 {
					cols[0], cols[1], cols[2] = st.Accent.Render(c.Short()), st.Subtle.Render(SanitizeLine(c.Who())), st.Faint.Render(ago(c.When))
				}
				rows = append(rows, Row{Cols: cols, Filter: c.SHA + " " + c.Author + " " + c.Account + " " + c.Subject + " " + l, Data: h})
			}
		}
		return rows
	}
	t.Keys = []Key{{"enter", "view commit"}, {"b", "blame before this change"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if row == nil || k != "enter" && k != "b" {
			return nil, false
		}
		h := row.Data.(*gitx.BlameHunk)
		if k == "b" {
			if h.Before == "" {
				return toastErr(fmt.Errorf("%s added this line with the file: there is nothing before it", h.Commit.Short())), true
			}
			return push(s.blamePage(h.Before, h.BeforePath, h.Orig)), true
		}
		c, err := s.git.Commit(s.ctx.Ctx, h.Commit.SHA)
		if err != nil {
			return toastErr(err), true
		}
		return push(s.commitPage(c)), true
	}
	page := NewTabPage(s.ctx, "blame: "+path.Base(p), []*Tab{t})
	return &focusedPage{TabPage: page, init: func() tea.Cmd { t.List.SetCursor(max(0, at-1)); return nil }}
}

// shortRef cuts the hash of a commit.
func shortRef(ref string) string {
	if len(ref) == 40 && strings.Trim(ref, "0123456789abcdef") == "" {
		return ref[:8]
	}
	return ref
}
