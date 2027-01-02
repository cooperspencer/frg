package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// viewPane is a scrollable Pane whose content is regenerated on Load.
type viewPane struct {
	st      *Styles
	title   string // non-empty on multi-tab pages to show a focus header
	vp      viewport.Model
	render  func(w int) string
	onFocus func(w int) string // optional cheap re-render when focus changes (no I/O)
	keys    []Key
	handle  func(k string) (tea.Cmd, bool)
	w, h    int
	follow  bool
	focused bool
	loaded  bool
}

func newViewPane(st *Styles, title string, render func(int) string) *viewPane {
	return &viewPane{
		st:      st,
		title:   title,
		vp:      viewport.New(viewport.WithWidth(80), viewport.WithHeight(20)),
		render:  render,
		focused: true,
	}
}

func (v *viewPane) Load() {
	v.loaded = true
	atBottom := v.vp.AtBottom()
	v.vp.SetContent(v.render(v.w))
	if v.follow && atBottom {
		v.vp.GotoBottom()
	}
}
func (v *viewPane) SetFocus(on bool) tea.Cmd {
	if v.focused != on {
		v.focused = on
		if v.loaded && v.w > 0 && v.onFocus != nil {
			v.vp.SetContent(v.onFocus(v.w))
		}
	}
	return nil
}
func (v *viewPane) SetSize(w, h int) {
	oldW := v.w
	v.w, v.h = w, h
	vh := h
	if v.title != "" {
		vh = max(1, h-1)
	}
	v.vp.SetWidth(w)
	v.vp.SetHeight(vh)
	if v.loaded && w != oldW {
		v.Load()
	}
}
func (v *viewPane) Keys() []Key     { return append(append([]Key{}, v.keys...), Key{"↑↓", "scroll"}) }
func (v *viewPane) Capturing() bool { return false }
func (v *viewPane) View() string {
	if v.title == "" {
		return v.vp.View()
	}
	st := v.st
	head := "  " + st.Subtle.Render(v.title)
	if v.focused {
		head = st.Label.Render("▍ ") + st.Bold.Render(v.title)
	}
	if v.vp.TotalLineCount() > v.vp.Height() {
		pct := st.Faint.Render(fmt.Sprintf("%3.0f%%", v.vp.ScrollPercent()*100))
		head = lipgloss.JoinHorizontal(lipgloss.Top, head, lipgloss.PlaceHorizontal(max(v.w-lipgloss.Width(head), 1), lipgloss.Right, pct))
	}
	return head + "\n" + v.vp.View()
}
func (v *viewPane) Update(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case refreshMsg:
		v.Load()
		return nil, true
	case tea.KeyPressMsg:
		if v.handle != nil {
			if cmd, ok := v.handle(msg.String()); ok {
				return cmd, true
			}
		}
		switch msg.String() {
		case "g", "home":
			v.vp.GotoTop()
			return nil, true
		case "G", "end":
			v.vp.GotoBottom()
			return nil, true
		case "ctrl+p":
			v.vp.ScrollUp(1)
			return nil, true
		case "ctrl+n":
			v.vp.ScrollDown(1)
			return nil, true
		case "up", "down", "k", "j", "pgup", "pgdown", "ctrl+u", "ctrl+d", " ", "space":
			var cmd tea.Cmd
			v.vp, cmd = v.vp.Update(msg)
			return cmd, true
		}
	}
	return nil, false
}

type issueState struct {
	ctx      *Ctx
	repo     *store.Repo
	issue    *store.Issue
	prs      *forge.PRStatus
	prsErr   error // prs is incomplete
	conv     *viewPane
	loaded   bool
	comments []store.Comment
	revs     []store.PRRevision
	below    []*store.Issue
	above    []*store.Issue
	links    []forge.ClosingLink
	refs     textRefs // in the description and the comments
	rule     protect.Rule
	hasRule  bool
	blockers []string
	auto     *forge.AutoMergeState // merging it later; nil if unknown
	watching bool                  // the user is told of what happens here

	diffCache string
	diffTheme *Theme
	diffProf  colorprofile.Profile
	diffPRS   *forge.PRStatus
}

func NewIssuePage(ctx *Ctx, r *store.Repo, i *store.Issue) Page {
	s := &issueState{ctx: ctx, repo: r, issue: i}
	convTitle := ""
	if i.IsPR {
		convTitle = "Conversation"
	}
	conv := newViewPane(ctx.St, convTitle, s.renderConversation)
	conv.onFocus = s.renderConversationCached
	s.conv = conv
	globalKeys := []Key{{"c", "comment"}, {"e", "edit"}, {"E", "edit comment"}, {"x", "close/reopen"}, {"L", "labels"}, {"a", "assign"}, {"w", "watch/unwatch"}}
	if i.IsPR {
		globalKeys = append(globalKeys, Key{"A", "approve"}, Key{"C", "request changes"}, Key{"V", "ask for reviews"}, Key{"T", "reply/resolve"}, Key{"D", "draft/ready"}, Key{"m", "merge"}, Key{"M", "resolve conflicts"}, Key{"R", "revert"}, Key{"P", "cherry-pick"})
	}
	tabs := []*Tab{{Name: "Conversation", Custom: conv}}
	if i.IsPR {
		st := ctx.St
		commits := &Tab{
			Name: "Commits",
			List: NewList(st, Column{Title: "SHA", Width: 8}, Column{Title: "", Width: 1}, Column{Title: "MESSAGE", Flex: 3}, Column{Title: "AUTHOR", Width: 16}, Column{Title: "WHEN", Width: 10, Right: true}),
		}
		commits.List.Empty = "No commits."
		commits.Load = func() []Row {
			s.ensureLoaded()
			var rows []Row
			if s.prs != nil {
				for _, c := range s.prs.Commits {
					c := c
					subj := SanitizeLine(c.Subject)
					rows = append(rows, Row{
						Cols:   []string{st.Accent.Render(c.Short()), sigBadge(st, c.Verification), changeLabel(st, c.ChangeID) + subj, st.Subtle.Render(SanitizeLine(c.Who())), st.Faint.Render(ago(c.When))},
						Filter: c.SHA + " " + c.ChangeID + " " + subj + " " + c.Account + " " + c.Author,
						Data:   &c,
					})
				}
			}
			return rows
		}
		commits.Keys = []Key{{"enter", "view diff"}}
		commits.Handle = func(k string, row *Row) (tea.Cmd, bool) {
			if k == "enter" && row != nil {
				rs := &repoState{ctx: ctx, repo: r, git: ctx.F.Git(r)}
				return push(rs.commitPage(row.Data.(*gitx.Commit))), true
			}
			return nil, false
		}

		files := newViewPane(ctx.St, "Files", s.renderFiles)
		files.keys = []Key{{"v", "review comment"}}

		checks := &Tab{Name: "Pipelines", List: NewList(ctx.St, Column{Title: "", Width: 1}, Column{Title: "PIPELINE", Flex: 1}, Column{Title: "RUN", Width: 6}, Column{Title: "STATUS", Width: 12},
			Column{Title: "JOBS", Width: 12}, Column{Title: "VERSION", Width: 16}, Column{Title: "DURATION", Width: 9, Right: true})}
		checks.List.Empty = "No pipeline ran for this pull request."
		checks.Load = func() []Row {
			s.ensureLoaded()
			runs, _ := ctx.F.PRRuns(ctx.Ctx, ctx.User, r, s.issue)
			var rows []Row
			for _, run := range runs {
				ver := run.SHA
				if run.HeadSHA != "" {
					ver = run.HeadSHA
				}
				ver = ctx.St.Faint.Render(shortSHA(ver))
				if run.Current {
					ver += ctx.St.Subtle.Render(" latest")
				}
				rows = append(rows, Row{Cols: []string{ctx.St.StatusIcon(run.Status), ctx.St.Bold.Render(run.Pipeline), fmt.Sprintf("#%d", run.Number), ctx.St.StatusText(run.Status),
					ctx.St.JobStrip(run.Jobs), ver, dur(run.Duration())}, Data: run.Run})
			}
			return rows
		}
		checks.Keys = []Key{{"enter", "inspect run"}}
		checks.Handle = func(k string, row *Row) (tea.Cmd, bool) {
			if k == "enter" && row != nil {
				return push(NewRunPage(ctx, r, row.Data.(*store.Run))), true
			}
			return nil, false
		}
		tabs = append(tabs, commits, &Tab{Name: "Files", Custom: files}, checks, s.revisionsTab())
	}
	title := fmt.Sprintf("#%d", i.Number)
	p := NewTabPage(ctx, title, tabs)
	p.global = s.handle
	p.globalKeys = globalKeys
	p.onRefresh = func(msg refreshMsg) bool {
		switch msg.topic {
		case "local", "pop", fmt.Sprintf("issue:%d", s.issue.ID), fmt.Sprintf("issues:%d", s.repo.ID), fmt.Sprintf("runs:%d", s.repo.ID), fmt.Sprintf("repo:%d", s.repo.ID):
			s.invalidate()
			return true
		}
		if strings.HasPrefix(msg.topic, "run:") {
			s.invalidate()
			return true
		}
		return false
	}
	p.top = func() string {
		st := ctx.St
		is := s.issue
		line := " " + st.StatusText(is.Status()) + "  " + st.Title.Render(is.Title) + labelsView(st, is.Labels)
		sub := " " + st.Subtle.Render(fmt.Sprintf("#%d opened by %s %s", is.Number, is.Author, ago(is.CreatedAt)))
		if is.IsPR {
			head := is.PR.HeadBranch
			if is.PR.HeadRepoID != r.ID {
				head = is.PR.HeadRepo + ":" + head
			}
			sub += st.Subtle.Render(" · ") + st.Accent.Render(head) + st.Subtle.Render(" → ") + st.Accent.Render(is.PR.BaseBranch)
		}
		if len(is.Assignees) > 0 {
			sub += st.Subtle.Render(" · assigned to ") + st.Accent.Render(strings.Join(is.Assignees, ", "))
		}
		if s.watching {
			sub += st.Faint.Render(" · watching")
		}
		return line + "\n" + sub
	}
	return p
}

func (s *issueState) invalidate() {
	s.loaded = false
	s.diffCache = ""
	s.diffPRS = nil
}

func (s *issueState) ensureLoaded() {
	if !s.loaded {
		s.reload()
	}
}

func (s *issueState) reload() {
	if i, err := s.ctx.F.Store.IssueByNumber(s.ctx.Ctx, s.repo.ID, s.issue.Number); err == nil {
		s.issue = i
	}
	s.watching, _ = s.ctx.F.WatchesIssue(s.ctx.Ctx, s.ctx.User, s.issue)
	s.comments, _ = s.ctx.F.Store.Comments(s.ctx.Ctx, s.issue.ID)
	texts := []string{s.issue.Body}
	for _, c := range s.comments {
		texts = append(texts, c.Body)
	}
	s.refs = s.ctx.refs(s.repo, texts...)
	s.links, _ = s.ctx.F.ClosingLinks(s.ctx.Ctx, s.repo, s.issue)
	if s.issue.IsPR {
		s.prs, s.prsErr = s.ctx.F.PRStatus(s.ctx.Ctx, s.repo, s.issue)
		s.revs, _ = s.ctx.F.Store.PRRevisions(s.ctx.Ctx, s.issue.ID)
		s.below, s.above = s.ctx.F.PRStack(s.ctx.Ctx, s.repo, s.issue)
		s.rule, s.hasRule, _ = s.ctx.F.BranchRule(s.ctx.Ctx, s.repo, s.issue.PR.BaseBranch)
		if s.hasRule && s.issue.State == "open" && s.prs != nil {
			s.blockers = s.ctx.F.MergeBlockers(s.ctx.Ctx, s.ctx.User, s.repo, s.issue, s.prs)
		} else {
			s.blockers = nil
		}
		s.auto, _ = s.ctx.F.AutoMergeState(s.ctx.Ctx, s.ctx.User, s.repo, s.issue, s.prs)
	}
	s.loaded = true
}

func (s *issueState) renderConversation(w int) string {
	s.ensureLoaded()
	return s.renderConversationCached(w)
}

func (s *issueState) renderConversationCached(w int) string {
	st := s.ctx.St
	i := s.issue
	cw := w - 4
	if cw > 110 {
		cw = 110
	}
	var b strings.Builder
	md := st.withRefs(s.refs)
	body := md.Markdown(s.ctx.F.LinkAttachments(i.Body), cw-4)
	if strings.TrimSpace(i.Body) == "" {
		body = st.Faint.Render("No description provided.")
	}
	b.WriteString(commentBox(st, i.Author, i.CreatedAt.Format("2006-01-02 15:04"), "", body, cw) + "\n")
	if len(s.links) > 0 {
		b.WriteString(s.linksView(cw) + "\n")
	}
	if i.IsPR && s.prs != nil {
		b.WriteString(s.mergeBox(cw) + "\n")
	}
	show := func(c store.Comment, cw int, line bool) string {
		badge := ""
		switch c.Review {
		case "approve":
			badge = st.StatusOK.Render("✓ approved")
		case "changes":
			badge = st.StatusFail.Render("✗ requested changes")
		case "comment":
			badge = st.Accent.Render("review comment")
		}
		if c.EditedBy != "" {
			edited := "edited"
			if c.EditedBy != c.Author {
				edited += " by " + c.EditedBy
			}
			badge = strings.TrimSpace(badge + " " + st.Faint.Render(edited))
		}
		body, suggested := c.Body, ""
		if sg := forge.ParseSuggestion(c.Body); sg != nil && line { // show what would be applied
			body, suggested = sg.Rest, "\n"+st.Faint.Render("suggests to remove the line")
			if len(sg.Lines) > 0 {
				suggested = "\n" + st.Faint.Render("suggested change:")
			}
			for _, l := range sg.Lines {
				suggested += "\n" + ansi.Hardwrap(st.StatusOK.Render("+ ")+SanitizeLine(expandTabs(l)), cw-4, true)
			}
		}
		text := strings.TrimPrefix(md.Markdown(s.ctx.F.LinkAttachments(body), cw-4)+suggested, "\n")
		if c.Path != "" {
			loc := c.Path
			if c.Line > 0 {
				loc += fmt.Sprintf(":%d", c.Line)
			}
			text = wrap(st.Accent.Render(loc)+s.codeContext(c.Path, c.Line), cw-4) + "\n" + text
		}
		return commentBox(st, c.Author, c.CreatedAt.Format("2006-01-02 15:04"), badge, text, cw) + "\n"
	}
	for _, t := range forge.Threads(s.comments) {
		if t.ResolvedBy != "" {
			line := st.StatusOK.Render("✓ resolved by "+t.ResolvedBy) + st.Faint.Render(" · "+t.Author+" on ") + st.Accent.Render(SanitizeLine(threadName(&t.Comment)))
			if n := len(t.Replies); n > 0 {
				line += st.Faint.Render(fmt.Sprintf(" · %d more", n))
			}
			b.WriteString("  " + wrap(line, cw-4) + "\n")
			continue
		}
		b.WriteString(show(t.Comment, cw, t.StartsThread() && t.Line > 0))
		for _, c := range t.Replies {
			b.WriteString(lipgloss.NewStyle().MarginLeft(4).Render(strings.TrimSuffix(show(c, cw-4, t.Line > 0), "\n")) + "\n")
		}
	}
	if len(s.comments) == 0 {
		b.WriteString(st.Faint.Render("  No comments yet — press c to add one.") + "\n")
	}
	return b.String()
}

// linksView lists the issues a pull request closes, or the pull requests that
// close an issue.
func (s *issueState) linksView(w int) string {
	st := s.ctx.St
	what := "PR"
	if s.issue.IsPR {
		what = "issue"
	}
	var lines []string
	for _, l := range s.links {
		line := fmt.Sprintf("%s %s #%d %s", st.StatusText(l.State), what, l.Number, SanitizeLine(l.Title))
		if l.Note != "" {
			line += st.Faint.Render(" · " + SanitizeLine(l.Note))
		}
		lines = append(lines, "  "+wrap(line, w-4))
	}
	return strings.Join(lines, "\n")
}

// codeContext shows the referenced line from the PR head for review comments.
func (s *issueState) codeContext(p string, line int) string {
	if line <= 0 || !s.issue.IsPR {
		return ""
	}
	data, _, err := s.ctx.F.Git(s.repo).Blob(s.ctx.Ctx, fmt.Sprintf("refs/pull/%d/head", s.issue.Number), p, 1<<20)
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	if line > len(lines) {
		return ""
	}
	return "\n" + s.ctx.St.Faint.Render(fmt.Sprintf("%5d │ ", line)) + expandTabs(lines[line-1])
}

func commentBox(st *Styles, author, when, badge, body string, w int) string {
	head := st.Bold.Render(author) + " " + st.Faint.Render(when)
	if badge != "" {
		head += "  " + badge
	}
	return st.Box.Width(w).Render(head + "\n" + body)
}

func (s *issueState) mergeBox(w int) string {
	st, p, i := s.ctx.St, s.prs, s.issue
	var b strings.Builder
	switch i.State {
	case "merged":
		b.WriteString(st.Label.Render("◆ Merged") + st.Subtle.Render(fmt.Sprintf(" by %s as %s", i.PR.MergedBy, shortSHA(i.PR.MergeSHA))))
	case "closed":
		b.WriteString(st.StatusFail.Render("● Closed without merging"))
	default:
		if p.Mergeable {
			b.WriteString(st.StatusOK.Render("✓ No conflicts with " + i.PR.BaseBranch))
		} else {
			b.WriteString(st.StatusFail.Render("✗ Conflicts with " + i.PR.BaseBranch))
			for _, c := range p.Conflicts {
				b.WriteString("\n    " + st.Faint.Render(c))
			}
		}
	}
	b.WriteString(fmt.Sprintf("\n%s %d commit(s), %d file(s) changed", st.Subtle.Render("•"), len(p.Commits), len(p.Files)))
	if len(s.revs) > 1 {
		b.WriteString(st.Subtle.Render(fmt.Sprintf(" · %d revisions", len(s.revs))) + st.Faint.Render(" (Revisions tab: what changed between pushes)"))
	}
	if len(s.below)+len(s.above) > 0 {
		var parts []string
		for _, x := range s.below {
			parts = append(parts, fmt.Sprintf("#%d", x.Number))
		}
		parts = append(parts, st.Bold.Render(fmt.Sprintf("#%d", i.Number)))
		for _, x := range s.above {
			parts = append(parts, fmt.Sprintf("#%d", x.Number))
		}
		b.WriteString("\n" + st.Subtle.Render("• stack ") + strings.Join(parts, st.Faint.Render(" ← ")))
		if len(s.below) > 0 {
			b.WriteString(st.Faint.Render(fmt.Sprintf("  (merge #%d first; this PR then targets %s)", s.below[0].Number, s.below[0].PR.BaseBranch)))
		}
	}
	if len(p.Checks) == 0 {
		switch {
		case p.MergeResult && p.MergeResultStale:
			b.WriteString("\n" + st.Subtle.Render("• merge-result checks outdated for current "+i.PR.BaseBranch))
		case p.MergeResult:
			b.WriteString("\n" + st.Subtle.Render("• no merge-result checks for current "+i.PR.BaseBranch))
		default:
			b.WriteString("\n" + st.Subtle.Render("• no checks"))
		}
	}
	for _, r := range p.Checks {
		b.WriteString(fmt.Sprintf("\n%s %s #%d %s", st.StatusIcon(r.Status), r.Pipeline, r.Number, st.Faint.Render(r.Status)))
	}
	for _, rep := range p.Reports {
		icon := st.StatusOK.Render("✓")
		if rep.HasAlerts() {
			icon = st.StatusFail.Render("✗")
		} else if rep.HasWarnings() {
			icon = st.StatusRun.Render("!")
		}
		b.WriteString(fmt.Sprintf("\n%s %s (%s): %s", icon, SanitizeLine(rep.Run.Pipeline), SanitizeLine(rep.Job), SanitizeLine(rep.Summary())))
		for _, f := range rep.Failures {
			line := "✗ " + f.Title()
			if f.Message != "" {
				line += ": " + f.Message
			}
			b.WriteString("\n    " + st.StatusFail.Render(SanitizeLine(line)))
		}
		if more := rep.Failed - len(rep.Failures); more > 0 {
			b.WriteString("\n    " + st.Faint.Render(fmt.Sprintf("… and %d more failed test(s)", more)))
		}
		if rep.Security != nil {
			for _, f := range rep.Security.Findings {
				b.WriteString("\n    " + renderSecurityFindingLine(st, f))
			}
			if more := rep.Security.MoreFindings(); more > 0 {
				b.WriteString("\n    " + st.Faint.Render(fmt.Sprintf("… and %d more security finding(s)", more)))
			}
		}
		for _, prob := range rep.Problems {
			b.WriteString("\n    " + st.Faint.Render("note: "+SanitizeLine(prob)))
		}
	}
	if len(p.Approvals) > 0 {
		b.WriteString("\n" + st.StatusOK.Render("✓ approved by "+strings.Join(p.Approvals, ", ")))
	}
	if len(p.Changes) > 0 {
		b.WriteString("\n" + st.StatusFail.Render("✗ changes requested by "+strings.Join(p.Changes, ", ")))
	}
	if p.Unresolved > 0 {
		b.WriteString("\n" + st.StatusRun.Render(fmt.Sprintf("• %d open thread(s)", p.Unresolved)) + st.Faint.Render(" · T to reply or resolve"))
	}
	if len(p.Waiting) > 0 {
		b.WriteString("\n" + st.StatusRun.Render("• waiting for a review by "+strings.Join(p.Waiting, ", ")))
	}
	if i.State == "open" {
		if s.hasRule {
			b.WriteString("\n" + st.StatusRun.Render("🔒 "+i.PR.BaseBranch+" is protected") + st.Faint.Render(" · "+s.rule.Summary()))
			if len(s.blockers) > 0 {
				for _, bl := range s.blockers {
					b.WriteString("\n" + st.StatusFail.Render("  ✗ "+bl))
				}
			} else {
				b.WriteString("\n" + st.StatusOK.Render("  ✓ all merge requirements are met"))
			}
		}
		hint := ""
		if s.auto != nil && s.auto.Set != nil {
			b.WriteString("\n" + st.StatusRun.Render("• merges automatically when its checks pass") + st.Faint.Render(" · "+s.auto.Set.Method+", asked for by "+s.auto.Set.User))
			for _, w := range s.auto.Waits {
				if !slices.Contains(s.blockers, w) {
					b.WriteString("\n" + st.Faint.Render("  waits: "+w))
				}
			}
			hint = " now or cancel that"
		}
		if len(p.Conflicts) > 0 {
			hint = ", M to resolve the conflicts"
		}
		if i.PR.Draft {
			b.WriteString("\n" + st.StatusRun.Render("○ this is a draft and can't be merged") + "\n" + st.Faint.Render("press D when it is ready for review"+strings.TrimPrefix(hint, " now or cancel that")))
		} else {
			b.WriteString("\n" + st.Faint.Render("press m to merge"+hint))
		}
	}
	box := st.Box
	if s.conv == nil || s.conv.focused {
		box = st.BoxFocus
	}
	return box.Width(w).Render(b.String())
}

func (s *issueState) renderFiles(w int) string {
	s.ensureLoaded()
	if s.prs == nil {
		return ""
	}
	st := s.ctx.St
	if s.prsErr != nil {
		return st.Error.Render("the changes can't be shown: " + SanitizeLine(s.prsErr.Error()))
	}
	if s.diffPRS == s.prs && s.diffTheme == st.Theme() && s.diffProf == st.Profile() {
		return s.diffCache
	}
	s.diffCache = renderDiffs(st, s.prs.Files)
	s.diffPRS = s.prs
	s.diffTheme = st.Theme()
	s.diffProf = st.Profile()
	return s.diffCache
}

// editComment edits one of the comments that the user may edit, at first the
// last one.
func (s *issueState) editComment() tea.Cmd {
	s.ensureLoaded()
	f, r, i := s.ctx.F, s.repo, s.issue
	acc := f.AccessLevel(s.ctx.Ctx, s.ctx.User, r)
	ids, texts := map[string]int64{}, map[string]string{}
	var names []string
	for n := len(s.comments) - 1; n >= 0; n-- {
		c := s.comments[n]
		if !f.MayEdit(s.ctx.User, r, acc, &c) {
			continue
		}
		start, _, _ := strings.Cut(strings.TrimSpace(c.Body), "\n")
		name := fmt.Sprintf("%d: %s, %s: %s", n+1, c.Author, c.CreatedAt.Format("2006-01-02 15:04"), ansi.Truncate(SanitizeLine(start), 40, "…"))
		names = append(names, name)
		ids[name], texts[name] = c.ID, c.Body
	}
	if len(names) == 0 {
		return toastErr(fmt.Errorf("there is no comment that you can edit"))
	}
	shown := names[0]
	choice := &Field{Label: "Which", Options: names, One: true, OnChange: func(p *FormPage, name string) {
		texts[shown] = p.values()["Comment"] // keep what was typed
		p.Set("Comment", texts[name])
		shown = name
	}}
	fields := []*Field{choice, {Label: "Comment", Value: texts[shown], Multiline: true}}
	return push(NewForm(s.ctx, fmt.Sprintf("Edit a comment on #%d", i.Number), fields, func(v map[string]string) (tea.Cmd, error) {
		if err := f.EditComment(s.ctx.Ctx, s.ctx.User, r, i, ids[v["Which"]], v["Comment"]); err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast("saved")), nil
	}))
}

// threadName says what a thread is about: where it is, and how it starts.
func threadName(c *store.Comment) string {
	at := c.Path
	if c.Line > 0 {
		at += fmt.Sprintf(":%d", c.Line)
	}
	start, _, _ := strings.Cut(strings.TrimSpace(c.Body), "\n")
	return at + ": " + ansi.Truncate(start, 40, "…")
}

// threads replies to one of the threads of review comments, or resolves it.
// Open ones come first.
func (s *issueState) threads() tea.Cmd {
	s.ensureLoaded()
	c, f, u, r, i := s.ctx.Ctx, s.ctx.F, s.ctx.User, s.repo, s.issue
	acc := f.AccessLevel(c, u, r)
	byName := map[string]store.Comment{}
	suggested := map[int64]int64{} // thread: its last comment with a suggestion
	seen := map[int64]string{}
	var open, done []string
	for _, t := range forge.Threads(s.comments) {
		if !t.StartsThread() {
			continue
		}
		name := SanitizeLine(fmt.Sprintf("%s (comment %d)", threadName(&t.Comment), t.ID))
		byName[name] = t.Comment
		for _, c := range append([]store.Comment{t.Comment}, t.Replies...) {
			if sg := forge.ParseSuggestion(c.Body); sg != nil && t.Line > 0 && t.ResolvedBy == "" {
				suggested[t.ID], seen[t.ID] = c.ID, sg.Seen
			}
		}
		if t.ResolvedBy == "" {
			open = append(open, name)
		} else {
			done = append(done, name)
		}
	}
	names := append(open, done...)
	if len(names) == 0 {
		return toastErr(fmt.Errorf("there are no threads: v in Files comments on a line"))
	}
	fields := []*Field{
		{Label: "Thread", Options: names, One: true, OnChange: func(p *FormPage, name string) { p.Set("Resolved", fmt.Sprint(byName[name].ResolvedBy != "")) }},
		{Label: "Reply", Multiline: true},
		{Label: "Resolved", Checkbox: true, Value: fmt.Sprint(byName[names[0]].ResolvedBy != ""), Placeholder: "nothing is left to do"},
	}
	if len(suggested) > 0 && f.MayResolve(c, u, i) {
		fields = append(fields, &Field{Label: "Apply", Checkbox: true, Placeholder: "commit the last change suggested in it, and resolve it"})
	}
	return push(NewForm(s.ctx, fmt.Sprintf("Threads of #%d", i.Number), fields, func(v map[string]string) (tea.Cmd, error) {
		t := byName[v["Thread"]]
		reply, resolved := strings.TrimSpace(v["Reply"]) != "", v["Resolved"] == "true"
		change := resolved != (t.ResolvedBy != "")
		if v["Apply"] == "true" {
			if suggested[t.ID] == 0 {
				return nil, fmt.Errorf("nobody suggests a change in this thread, or it is resolved")
			}
			if reply || change {
				return nil, fmt.Errorf("applying the change resolves the thread: reply before or after it")
			}
			sha, err := f.ApplySuggestion(c, u, r, i, suggested[t.ID], seen[t.ID])
			if err != nil {
				return nil, err
			}
			return tea.Sequence(pop, toast("committed "+shortSHA(sha)), refreshCmd), nil
		}
		if change && !f.MayResolveThread(u, r, acc, i, &t) {
			return nil, fmt.Errorf("only who started the thread, the author of the pull request and people with write access can do that")
		}
		if !reply && !change {
			return nil, fmt.Errorf("write a reply, or change whether it is resolved")
		}
		if reply {
			if err := f.Comment(c, u, r, i, &store.Comment{Body: v["Reply"], ReplyTo: t.ID}); err != nil {
				return nil, err
			}
		}
		if change {
			if err := f.ResolveThread(c, u, r, i, t.ID, resolved); err != nil {
				return nil, err
			}
		}
		return tea.Sequence(pop, toast("saved"), refreshCmd), nil
	}))
}

// assign changes who is responsible for it.
func (s *issueState) assign() tea.Cmd {
	s.ensureLoaded()
	c, f, u, r, i := s.ctx.Ctx, s.ctx.F, s.ctx.User, s.repo, s.issue
	was := i.Assignees
	if !f.MayAssign(c, u, r) {
		if !slices.Contains(was, u.Name) {
			return toastErr(fmt.Errorf("only people with write access can assign somebody"))
		}
		return push(NewConfirm(s.ctx, fmt.Sprintf("You are assigned to #%d. Unassign yourself?", i.Number), func() tea.Cmd {
			return do(func() error { _, err := f.Assign(c, u, r, i, nil, []string{forge.AssigneeMe}); return err }, "unassigned", refreshCmd)
		}))
	}
	can, err := f.SuggestedAssignees(c, u, r, i)
	if err != nil {
		return toastErr(err)
	}
	hint := "separate names with commas; @me is you"
	if len(can) > 0 {
		hint += ". Also: " + strings.Join(can, ", ")
	}
	return push(NewForm(s.ctx, fmt.Sprintf("Assignees of #%d", i.Number), []*Field{{Label: "Assignees", Value: strings.Join(was, ", "), Hint: hint}}, func(v map[string]string) (tea.Cmd, error) {
		add, remove := forge.ChangedNames(was, forge.SplitNames(v["Assignees"]))
		if len(add)+len(remove) > 0 {
			if _, err := f.Assign(c, u, r, i, add, remove); err != nil {
				return nil, err
			}
		}
		return tea.Sequence(pop, toast("saved"), refreshCmd), nil
	}))
}

// newIssueForm opens an issue; then does something with it, and may return nil.
func newIssueForm(ctx *Ctx, r *store.Repo, title string, then func(*store.Issue) (tea.Cmd, error)) Page {
	f, c := ctx.F, ctx.Ctx
	fields := []*Field{{Label: "Title"}, {Label: "Description", Multiline: true, Placeholder: "Markdown welcome"}}
	mayAssign := f.MayAssign(c, ctx.User, r)
	if mayAssign {
		fields = append(fields, &Field{Label: "Assignees", Hint: "optional; separate names with commas, @me is you"})
	}
	ts, err := f.IssueTemplates(c, ctx.User, r)
	if err != nil {
		ctx.F.Log.Warn().Err(err).Str("repo", r.FullName()).Msg("issue templates can't be read")
	}
	byName := map[string]*forge.IssueTemplate{}
	if len(ts) > 0 {
		fields = append([]*Field{templateField(ctx, r, ts, byName)}, fields...)
	}
	return NewForm(ctx, title, fields, func(v map[string]string) (tea.Cmd, error) {
		n := forge.NewIssue{Title: v["Title"], Body: v["Description"], Assignees: forge.SplitNames(v["Assignees"])}
		if mayAssign && n.Assignees == nil {
			n.Assignees = []string{} // nobody, whatever the template says
		}
		if t := byName[v["Template"]]; t != nil {
			n.Template = t.ID
		}
		i, err := f.OpenIssue(c, ctx.User, r, n)
		if err != nil && i != nil { // it is open: sending the form again would open another one
			return tea.Sequence(pop, toastErr(err), push(NewIssuePage(ctx, r, i))), nil
		}
		if err != nil {
			return nil, err
		}
		return then(i)
	})
}

// templateField chooses an issue template. It fills in what wasn't changed by
// hand since the last choice.
func templateField(ctx *Ctx, r *store.Repo, ts []*forge.IssueTemplate, byName map[string]*forge.IssueTemplate) *Field {
	const none = "none"
	names, hint := []string{none}, "←/→ to start from one"
	for _, t := range ts {
		if t.Problem != "" {
			hint += "; " + t.Path + " can't be used"
			continue
		}
		name := t.Name
		if byName[name] != nil || name == none {
			name += " (" + t.ID + ")"
		}
		byName[name] = t
		names = append(names, name)
	}
	fl := &Field{Label: "Template", Options: names, One: true, Hint: hint}
	filled := map[string]string{}
	fl.OnChange = func(p *FormPage, name string) {
		now := map[string]string{"Title": "", "Description": "", "Assignees": ""}
		fl.Hint = hint
		if t := byName[name]; t != nil {
			now = map[string]string{"Title": t.Title, "Description": t.Body, "Assignees": strings.Join(ctx.F.TemplateAssignees(ctx.Ctx, ctx.User, r, t), ", ")}
			fl.Hint = t.About
			if len(t.Labels) > 0 {
				fl.Hint = strings.TrimPrefix(t.About+" · labels: "+strings.Join(t.Labels, ", "), " · ")
			}
		}
		is := p.values()
		for label, text := range now {
			if strings.TrimSpace(is[label]) == strings.TrimSpace(filled[label]) {
				p.Set(label, text)
				filled[label] = text
			}
		}
	}
	return fl
}

// askForReviews asks people to review the pull request, or not to any more.
func (s *issueState) askForReviews() tea.Cmd {
	c, f, u, r, i := s.ctx.Ctx, s.ctx.F, s.ctx.User, s.repo, s.issue
	if !f.MayRequestReviews(c, u, r, i) {
		return toastErr(fmt.Errorf("only the author and people with write access can ask for reviews of an open pull request"))
	}
	can, err := f.SuggestedReviewers(c, u, r, i)
	if err != nil {
		return toastErr(err)
	}
	hint := "separate names with commas; they need write access"
	if len(can) > 0 {
		hint = "separate names with commas: " + strings.Join(can, ", ")
	}
	fields := []*Field{{Label: "Ask", Hint: hint}}
	if s.prs != nil && len(s.prs.Requests) > 0 && f.AccessLevel(c, u, r) >= store.AccessWrite {
		var asked []string
		for _, a := range s.prs.Requests {
			asked = append(asked, a.User)
		}
		fields = append(fields, &Field{Label: "No longer ask", Hint: "asked so far: " + strings.Join(asked, ", ")})
	}
	return push(NewForm(s.ctx, fmt.Sprintf("Reviewers of #%d", i.Number), fields, func(v map[string]string) (tea.Cmd, error) {
		ask, drop := forge.SplitNames(v["Ask"]), forge.SplitNames(v["No longer ask"])
		if len(ask)+len(drop) == 0 {
			return nil, fmt.Errorf("name somebody")
		}
		for _, name := range drop {
			if err := f.WithdrawReviewRequest(c, u, r, i, name); err != nil {
				return nil, err
			}
		}
		done := "saved"
		if len(ask) > 0 {
			asked, err := f.RequestReviews(c, u, r, i, ask)
			if err != nil {
				return nil, err
			}
			done = "asked " + strings.Join(asked, ", ")
		}
		return tea.Sequence(pop, toast(done)), nil
	}))
}

func (s *issueState) handle(k string) (tea.Cmd, bool) {
	f, c, u, r, i := s.ctx.F, s.ctx.Ctx, s.ctx.User, s.repo, s.issue
	if u == nil && strings.Contains("ceExLwaACDTmMvVRP", k) && len(k) == 1 {
		return toastErr(fmt.Errorf("sign in to participate")), true
	}
	// Approve and merge what is shown here, not what is pushed meanwhile.
	head := ""
	if s.prs != nil && s.prsErr == nil {
		head = s.prs.HeadSHA
	}
	noHead := func() tea.Cmd {
		return toastErr(fmt.Errorf("the state of the pull request couldn't be loaded: open it again"))
	}
	commentForm := func(title, review string) tea.Cmd {
		return push(NewForm(s.ctx, title, []*Field{{Label: "Comment", Multiline: true}}, func(v map[string]string) (tea.Cmd, error) {
			if err := f.Comment(c, u, r, i, &store.Comment{Body: v["Comment"], Review: review, CommitSHA: head}); err != nil {
				return nil, err
			}
			return tea.Sequence(pop, toast("posted")), nil
		}))
	}
	switch k {
	case "c":
		return commentForm(fmt.Sprintf("Comment on #%d", i.Number), ""), true
	case "A":
		if !i.IsPR {
			return nil, false
		}
		if head == "" {
			return noHead(), true
		}
		return commentForm("Approve pull request", "approve"), true
	case "C":
		if !i.IsPR {
			return nil, false
		}
		return commentForm("Request changes", "changes"), true
	case "V":
		if !i.IsPR {
			return nil, false
		}
		return s.askForReviews(), true
	case "v":
		if !i.IsPR || s.prs == nil {
			return nil, false
		}
		var paths []string
		for _, fd := range s.prs.Files {
			paths = append(paths, fd.NewPath)
		}
		if len(paths) == 0 {
			return toastErr(fmt.Errorf("no changed files")), true
		}
		return push(NewForm(s.ctx, "Review comment", []*Field{{Label: "File", Options: paths}, {Label: "Line", Placeholder: "line number in the new file (optional)"}, {Label: "Comment", Multiline: true}},
			func(v map[string]string) (tea.Cmd, error) {
				line, _ := strconv.Atoi(v["Line"])
				if err := f.Comment(c, u, r, i, &store.Comment{Body: v["Comment"], Review: "comment", Path: v["File"], Line: line, CommitSHA: head}); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("review comment posted")), nil
			})), true
	case "e":
		return push(NewForm(s.ctx, fmt.Sprintf("Edit #%d", i.Number), []*Field{{Label: "Title", Value: i.Title}, {Label: "Description", Value: i.Body, Multiline: true}},
			func(v map[string]string) (tea.Cmd, error) {
				cp := *i
				cp.Title, cp.Body = v["Title"], v["Description"]
				if err := f.EditIssue(c, u, r, &cp); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("saved")), nil
			})), true
	case "E":
		return s.editComment(), true
	case "L":
		return push(NewForm(s.ctx, "Labels", []*Field{{Label: "Labels", Value: strings.Join(i.Labels, ", "), Hint: "comma separated"}},
			func(v map[string]string) (tea.Cmd, error) {
				cp := *i
				cp.Labels = nil
				for _, l := range strings.Split(v["Labels"], ",") {
					if l = strings.TrimSpace(l); l != "" {
						cp.Labels = append(cp.Labels, l)
					}
				}
				if err := f.EditIssue(c, u, r, &cp); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("labels updated")), nil
			})), true
	case "a":
		return s.assign(), true
	case "w":
		s.ensureLoaded()
		on, msg := !s.watching, "watching this"
		if !on {
			msg = "unwatched: only notified when mentioned"
		}
		return do(func() error { return f.WatchIssue(c, u, r, i, on) }, msg, refreshCmd), true
	case "x":
		next := "closed"
		if i.State == "closed" {
			next = "open"
		}
		return do(func() error { return f.SetIssueState(c, u, r, i, next) }, "issue "+next, refreshCmd), true
	case "T":
		if !i.IsPR {
			return nil, false
		}
		return s.threads(), true
	case "D":
		if !i.IsPR {
			return nil, false
		}
		draft, msg := !i.PR.Draft, "it is a draft now"
		if !draft {
			msg = "marked as ready for review"
		}
		return do(func() error { return f.SetDraft(c, u, r, i, draft) }, msg, refreshCmd), true
	case "M":
		if !i.IsPR {
			return nil, false
		}
		cs, err := f.PRConflicts(c, u, r, i, "")
		if err != nil {
			return toastErr(err), true
		}
		if len(cs.Files) == 0 {
			return toast("no conflicts with " + cs.BaseBranch), true
		}
		return push(newConflictsPage(s.ctx, r, i, cs)), true
	case "R":
		if !i.IsPR {
			return nil, false
		}
		if i.PR == nil || i.PR.MergeSHA == "" {
			return toastErr(fmt.Errorf("only merged pull requests can be reverted")), true
		}
		return push(revertForm(s.ctx, r, fmt.Sprintf("Revert #%d %s", i.Number, i.Title), i.PR.BaseBranch, func(o forge.RevertOptions) (*forge.RevertResult, error) {
			return f.RevertPR(c, u, r, i, o)
		})), true
	case "P":
		if !i.IsPR {
			return nil, false
		}
		if i.PR == nil || i.PR.MergeSHA == "" {
			return toastErr(fmt.Errorf("only merged pull requests can be cherry-picked")), true
		}
		return push(pickForm(s.ctx, r, fmt.Sprintf("Cherry-pick #%d %s", i.Number, i.Title), "", func(o forge.RevertOptions) (*forge.RevertResult, error) {
			return f.CherryPickPR(c, u, r, i, o)
		})), true
	case "m":
		if !i.IsPR {
			return nil, false
		}
		if i.State != "open" {
			return toastErr(fmt.Errorf("pull request is %s", i.State)), true
		}
		if i.PR.Draft {
			return toastErr(forge.ErrDraft), true
		}
		if head == "" {
			return noHead(), true
		}
		warn := ""
		if s.prs != nil && !s.prs.ChecksOK && len(s.prs.Checks) > 0 {
			warn = "checks have not all passed"
		}
		const now, ready, never = "now", "when its checks pass", "cancel the automatic merge"
		when := []string{now}
		if s.auto != nil && s.auto.Set != nil {
			when = append(when, never)
		} else if s.auto != nil && s.auto.Offer {
			when = append(when, ready)
		}
		fields := []*Field{{Label: "Method", Options: []string{"merge", "squash", "ff"}, Hint: warn}}
		if len(when) > 1 {
			fields = append(fields, &Field{Label: "When", Options: when})
		}
		if i.PR.HeadRepoID == r.ID {
			fields = append(fields, &Field{Label: "Branch", Checkbox: true, Placeholder: "delete " + i.PR.HeadBranch + " afterwards"})
		}
		return push(NewForm(s.ctx, fmt.Sprintf("Merge #%d into %s", i.Number, i.PR.BaseBranch), fields, func(v map[string]string) (tea.Cmd, error) {
			if v["When"] == never {
				if err := f.CancelAutoMerge(c, u, r, i); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("it no longer merges automatically"), refreshCmd), nil
			}
			o := forge.MergeOptions{Method: v["Method"], Head: head, DeleteBranch: v["Branch"] == "true"}
			var sha string
			var err error
			if v["When"] == ready {
				sha, _, err = f.MergeWhenReady(c, u, r, i, o)
			} else {
				sha, err = f.Merge(c, u, r, i, o)
			}
			if err != nil {
				return nil, err
			}
			if sha == "" {
				return tea.Sequence(pop, toast("it merges when its checks pass"), refreshCmd), nil
			}
			return tea.Sequence(pop, toast("merged as "+shortSHA(sha))), nil
		})), true
	}
	return nil, false
}
