package tui

import (
	"fmt"
	"path"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/sigverify"
	"github.com/cooperspencer/frg/internal/store"
)

type repoState struct {
	ctx  *Ctx
	repo *store.Repo
	git  *gitx.Repo
	ref  string // branch / tag / sha being browsed
	path string // directory in Code tab
	page *TabPage

	issueState string // open | closed | all
	prState    string

	readme readmeCache // README of the directory shown in the Code tab
	langs  []forge.LanguageStat

	running, queued int // pipelines at work, for the summary
}

func NewRepoPage(ctx *Ctx, r *store.Repo) Page {
	s := &repoState{ctx: ctx, repo: r, git: ctx.F.Git(r), ref: "refs/heads/" + r.DefaultBranch, issueState: "open", prState: "open"}
	tabs := []*Tab{s.codeTab(), s.commitsTab(), s.branchesTab(), s.tagsTab(), s.issuesTab(false), s.boardTab(), s.issuesTab(true), s.wikiTab(), s.pipelinesTab(), s.releasesTab()}
	if ctx.F.Cfg.Packages.Enabled {
		tabs = append(tabs, packagesTab(ctx, "No packages. Images pushed to "+ctx.F.Cfg.RegistryHost()+"/"+strings.ToLower(r.FullName())+" show up here.",
			func() []*store.Package { ps, _ := ctx.F.RepoPackages(ctx.Ctx, r); return ps }))
	}
	tabs = append(tabs, s.activityTab())
	if ctx.F.CanManageRepo(ctx.Ctx, ctx.User, r) {
		tabs = append(tabs, guardKeys(s.settingsTab(), func() bool { return ctx.F.CanManageRepo(ctx.Ctx, ctx.User, r) }))
	}
	p := NewTabPage(ctx, r.FullName(), tabs)
	s.page = p
	p.top = s.summary
	s.countRuns()
	p.onRefresh = func(refreshMsg) bool { s.countRuns(); return true }
	p.global = s.globalKeys
	p.globalKeys = []Key{{"w", "watch"}, {"f", "fork"}, {"S", "search code"}}
	p.recheckFn = func() bool {
		cur, err := ctx.F.Store.RepoByID(ctx.Ctx, s.repo.ID)
		if err != nil {
			return false
		}
		if ctx.F.AccessLevel(ctx.Ctx, ctx.User, cur) < store.AccessRead {
			return false
		}
		*s.repo = *cur
		return true
	}
	return p
}

// summary heads every tab of the repository (its name is in the header bar):
// the description with the repository's state, and how to clone it.
func (s *repoState) summary() string {
	st := s.ctx.St
	r := s.repo
	dot := st.Faint.Render(" · ")
	desc := st.Subtle.Render(SanitizeLine(r.Description))
	if r.Description == "" {
		desc = st.Faint.Render("No description")
	}
	tags := []string{st.Faint.Render("public")}
	if r.Private {
		tags[0] = st.StatusRun.Render("private")
	}
	if r.Archived {
		tags = append(tags, st.StatusWait.Render("archived, read-only"))
	}
	tags = append(tags, st.Subtle.Render(s.ctx.Access(r).String()+" access"))
	if r.LFS {
		tags = append(tags, st.Accent.Render("LFS"))
	}
	if forkOf := s.ctx.F.VisibleForkOf(s.ctx.Ctx, s.ctx.User, r); forkOf != "" {
		tags = append(tags, st.Faint.Render("⑂ fork of "+SanitizeLine(forkOf)))
	}
	if s.ctx.User != nil && s.ctx.F.Store.IsWatching(s.ctx.Ctx, s.ctx.User.ID, r.ID) {
		tags = append(tags, st.Label.Render("◉ watching"))
	}
	if s.running > 0 {
		tags = append(tags, st.StatusRun.Render(fmt.Sprintf("● %d running", s.running)))
	}
	if s.queued > 0 {
		tags = append(tags, st.Subtle.Render(fmt.Sprintf("● %d waiting for a runner", s.queued)))
	}
	line1 := " " + desc + "   " + strings.Join(tags, dot)
	if r.Mirror {
		line1 += "   " + mirrorStatus(st, s.ctx, r)
	}
	line2 := " " + st.Faint.Render("clone  ") + st.Accent.Render(s.ctx.F.Cfg.SSHCloneURL(r.FullName())) + st.Faint.Render("  or  ") + st.Accent.Render(s.ctx.F.Cfg.HTTPCloneURL(r.FullName()))
	if len(s.langs) == 0 {
		return line1 + "\n" + line2
	}
	parts := make([]string, len(s.langs))
	for i, l := range s.langs {
		parts[i] = st.Bold.Render(l.Name) + " " + st.Subtle.Render(fmt.Sprintf("%.1f%%", l.Percent))
	}
	line3 := " " + st.Faint.Render("langs  ") + strings.Join(parts, dot)
	return line1 + "\n" + line2 + "\n" + line3
}

func (s *repoState) countRuns() {
	s.running, s.queued, _ = s.ctx.F.Store.ActiveRuns(s.ctx.Ctx, s.repo.ID)
}

func (s *repoState) globalKeys(k string) (tea.Cmd, bool) {
	f, c, u := s.ctx.F, s.ctx.Ctx, s.ctx.User
	switch k {
	case "S":
		return push(NewSearchPage(s.ctx, s.repo)), true
	case "w":
		if u == nil {
			return toastErr(fmt.Errorf("sign in to watch repositories")), true
		}
		on := !f.Store.IsWatching(c, u.ID, s.repo.ID)
		msg := "watching " + s.repo.FullName()
		if !on {
			msg = "stopped watching"
		}
		return do(func() error { return f.WatchRepo(c, u, s.repo, on) }, msg), true
	case "f":
		if u == nil {
			return toastErr(fmt.Errorf("sign in to fork")), true
		}
		return push(NewConfirm(s.ctx, "Fork "+s.repo.FullName()+" to "+u.Name+"/"+s.repo.Name+"?", func() tea.Cmd {
			return func() tea.Msg {
				r, err := f.Fork(c, u, s.repo, "")
				if err != nil {
					return toastErr(err)()
				}
				return batchMsg{toast("forked to " + r.FullName()), push(NewRepoPage(s.ctx, r))}
			}
		})), true
	}
	return nil, false
}

// ---------------------------------------------------------------- code

func (s *repoState) codeTab() *Tab {
	st := s.ctx.St
	t := &Tab{Name: "Code", List: NewList(st, Column{Title: "NAME", Flex: 2}, Column{Title: "SIZE", Width: 10, Right: true})}
	t.List.NoHeader = true
	t.Header = func() string {
		p := "/" + s.path
		return " " + st.Label.Render(" "+trimRef(s.ref)+" ") + " " + st.Bold.Render(p)
	}
	t.Load = func() []Row {
		ctx := s.ctx.Ctx
		if s.git.IsEmpty(ctx) {
			s.readme = readmeCache{}
			s.langs = nil
			t.List.Empty = "This repository is empty. Push your first commit:\n\n" +
				"    git remote add origin " + s.ctx.F.Cfg.SSHCloneURL(s.repo.FullName()) + "\n" +
				"    git push -u origin main\n\n" +
				"or with jj:\n\n" +
				"    jj git remote add origin " + s.ctx.F.Cfg.SSHCloneURL(s.repo.FullName()) + "\n" +
				"    jj bookmark create main -r @- && jj git push --bookmark main"
			return nil
		}
		if ls, err := s.ctx.F.RepoLanguages(ctx, s.ctx.User, s.repo, s.ref); err == nil {
			s.langs = forge.SummarizeLanguages(ls, 5)
		}
		entries, err := s.git.Tree(ctx, s.ref, s.path)
		if err != nil {
			t.List.Empty = "Cannot read tree: " + err.Error()
			return nil
		}
		s.loadReadme(entries)
		var rows []Row
		if s.path != "" {
			rows = append(rows, Row{Cols: []string{st.Faint.Render("📁 ..")}, Data: gitx.TreeEntry{Type: "up"}})
		}
		for _, e := range entries {
			switch e.Type {
			case "tree":
				rows = append(rows, Row{Cols: []string{st.Accent.Render("📁 " + e.Name + "/"), ""}, Filter: e.Name, Data: e})
			case "commit":
				rows = append(rows, Row{Cols: []string{st.Faint.Render("⎘ " + e.Name + " (submodule)"), ""}, Filter: e.Name, Data: e})
			default:
				rows = append(rows, Row{Cols: []string{"  " + e.Name, st.Faint.Render(humanSize(e.Size))}, Filter: e.Name, Data: e})
			}
		}
		return rows
	}
	t.Below = s.readmeView
	t.BelowMore = "… press v to read the whole README"
	t.Keys = []Key{{"enter", "open"}, {"b", "branch/tag"}, {"-", "parent dir"}, {"v", "README"}}
	if s.ctx.Access(s.repo) >= store.AccessWrite && !s.repo.Mirror {
		t.Keys = append(t.Keys, Key{"N", "new file"})
	}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "N":
			if s.ctx.Access(s.repo) < store.AccessWrite || s.repo.Mirror {
				return nil, false
			}
			branch := s.currentBranch()
			if branch == "" {
				return toast("switch to a branch to create a file"), true
			}
			prefix := ""
			if s.path != "" {
				prefix = s.path + "/"
			}
			return push(s.fileEditForm(branch, "", prefix, "")), true
		case "v":
			if s.readme.name == "" {
				return toast("no README in this directory"), true
			}
			return push(NewTextPage(s.ctx, s.readme.name, s.readmeView(s.page.w))), true
		case "b":
			return push(s.refPicker()), true
		case "-":
			if s.path != "" {
				s.path = path.Dir(s.path)
				if s.path == "." {
					s.path = ""
				}
				t.List.ClearFilter() // a filter was for the directory left behind
				t.List.SetCursor(0)
				s.page.reload()
				return nil, true
			}
		case "enter":
			if row == nil {
				return nil, true
			}
			e := row.Data.(gitx.TreeEntry)
			switch e.Type {
			case "up":
				return t.Handle("-", nil)
			case "tree":
				s.path = path.Join(s.path, e.Name)
				t.List.ClearFilter()
				t.List.SetCursor(0)
				s.page.reload()
				return nil, true
			case "blob":
				return push(s.filePage(path.Join(s.path, e.Name))), true
			}
		}
		return nil, false
	}
	return t
}

func (s *repoState) filePage(p string) Page { return s.filePageAt(p, 0) }

// filePageAt shows a file with line mark highlighted and in view.
func (s *repoState) filePageAt(p string, mark int) Page {
	data, trunc, err := s.git.Blob(s.ctx.Ctx, s.ref, p, 2<<20)
	var content string
	lfsNote := ""
	size := int64(len(data))
	if ptr, ok := gitx.ParseLFSPointer(data); ok && err == nil {
		// show the real file instead of its pointer, if the server has it
		st := s.ctx.St
		lfsNote = st.Accent.Render("◆ Git LFS") + st.Faint.Render(fmt.Sprintf(" · %s · sha256:%s", humanSize(ptr.Size), ptr.OID[:12]))
		if obj, otrunc, oerr := s.ctx.F.ReadLFSObject(s.ctx.Ctx, s.repo, ptr.OID, 2<<20); oerr == nil {
			data, trunc, size = obj, otrunc, ptr.Size
		} else {
			data, trunc = nil, false
			content = lfsNote + "\n\n" + st.Faint.Render("The file's content has not been uploaded to this server (git lfs push).")
		}
	}
	switch {
	case content != "":
	case err != nil:
		content = s.ctx.St.Error.Render(err.Error())
	case gitx.IsBinary(data):
		content = s.ctx.St.Faint.Render(fmt.Sprintf("Binary file (%s) not shown.", humanSize(size)))
	default:
		content = s.ctx.St.Highlight(p, expandTabs(strings.TrimRight(string(data), "\n")))
		if trunc {
			content += "\n" + s.ctx.St.Faint.Render("… file truncated at 2 MB")
		}
	}
	if lfsNote != "" && !strings.HasPrefix(content, lfsNote) {
		content = lfsNote + "\n\n" + content
	}
	tp := NewTextPage(s.ctx, path.Base(p), content)
	editable := err == nil && !gitx.IsBinary(data) && lfsNote == "" && !trunc
	tp.gutter = err == nil && !gitx.IsBinary(data) && lfsNote == ""
	tp.mark = mark
	branch := s.currentBranch()
	canWrite := s.ctx.Access(s.repo) >= store.AccessWrite && !s.repo.Mirror && branch != ""
	tp.keys = []Key{{"L", "history"}}
	if tp.gutter && !trunc {
		tp.keys = append(tp.keys, Key{"B", "blame"})
	}
	if canWrite && editable {
		tp.keys = append(tp.keys, Key{"e", "edit"})
	}
	if canWrite {
		tp.keys = append(tp.keys, Key{"D", "delete"})
	}
	tp.handle = func(k string) (tea.Cmd, bool) {
		switch k {
		case "L":
			return push(s.historyPage(p)), true
		case "B":
			if tp.gutter {
				return push(s.blamePage(s.ref, p, 0)), true
			}
		case "e":
			if canWrite && editable {
				return push(s.fileEditForm(branch, p, p, strings.ReplaceAll(string(data), "\r\n", "\n"))), true
			}
		case "D":
			if canWrite {
				head, _ := s.git.ResolveRef(s.ctx.Ctx, "refs/heads/"+branch)
				return push(NewConfirm(s.ctx, fmt.Sprintf("Delete %s from %s?", p, branch), func() tea.Cmd {
					return do(func() error {
						_, err := s.ctx.F.DeleteFile(s.ctx.Ctx, s.ctx.User, s.repo, forge.FileDelete{Branch: branch, Path: p, Expect: head})
						return err
					}, "deleted "+p, pop, refreshCmd)
				})), true
			}
		}
		return nil, false
	}
	return tp
}

// currentBranch returns the branch name currently browsed, or "" if viewing a
// tag or detached commit.
func (s *repoState) currentBranch() string {
	if s.git.IsEmpty(s.ctx.Ctx) {
		return s.repo.DefaultBranch
	}
	if b, ok := strings.CutPrefix(s.ref, "refs/heads/"); ok {
		return b
	}
	if strings.HasPrefix(s.ref, "refs/tags/") {
		return ""
	}
	if _, err := s.git.ResolveRef(s.ctx.Ctx, "refs/heads/"+s.ref); err == nil {
		return s.ref
	}
	return ""
}

func (s *repoState) fileEditForm(branch, oldPath, filePath, content string) Page {
	head, _ := s.git.ResolveRef(s.ctx.Ctx, "refs/heads/"+branch)
	title := "New file on " + branch
	if oldPath != "" {
		title = "Edit " + oldPath + " on " + branch
	}
	fields := []*Field{
		{Label: "Path", Value: filePath, Placeholder: "README.md or src/main.go"},
		{Label: "Content", Value: content, Multiline: true, Tall: true},
		{Label: "Message", Placeholder: "optional commit message"},
	}
	if head != "" {
		fields = append(fields, &Field{Label: "Pull request", Checkbox: true, Value: "false", Placeholder: "commit to a new branch and open a PR"})
	}
	return NewForm(s.ctx, title, fields, func(v map[string]string) (tea.Cmd, error) {
		res, err := s.ctx.F.EditFile(s.ctx.Ctx, s.ctx.User, s.repo, forge.FileEdit{
			Branch:      branch,
			OldPath:     oldPath,
			Path:        v["Path"],
			Content:     []byte(v["Content"]),
			Message:     v["Message"],
			Expect:      head,
			PullRequest: v["Pull request"] == "true",
		})
		if err != nil {
			return nil, err
		}
		if res.PR != nil {
			return tea.Sequence(pop, toast(fmt.Sprintf("opened PR #%d", res.PR.Number)), refreshCmd), nil
		}
		if oldPath != "" {
			return tea.Sequence(pop, replace(s.filePage(res.Path)), toast("committed "+res.Path)), nil
		}
		return tea.Sequence(pop, toast("created "+res.Path), refreshCmd), nil
	})
}

func (s *repoState) historyPage(p string) Page {
	t := s.commitList(p)
	return NewTabPage(s.ctx, "history: "+path.Base(p), []*Tab{t})
}

func (s *repoState) refPicker() Page {
	st := s.ctx.St
	t := &Tab{Name: "Switch branch or tag", List: NewList(st, Column{Title: "REF", Flex: 1}, Column{Title: "TYPE", Width: 6}, Column{Title: "UPDATED", Width: 10, Right: true})}
	t.Load = func() []Row {
		var rows []Row
		bs, _ := s.git.Branches(s.ctx.Ctx)
		for _, b := range bs {
			rows = append(rows, Row{Cols: []string{b.Name, "branch", st.Faint.Render(ago(b.When))}, Filter: b.Name, Data: b.Full})
		}
		ts, _ := s.git.Tags(s.ctx.Ctx)
		for _, tg := range ts {
			rows = append(rows, Row{Cols: []string{tg.Name, "tag", st.Faint.Render(ago(tg.When))}, Filter: tg.Name, Data: tg.Full})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "select"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if k == "enter" && row != nil {
			s.ref = row.Data.(string)
			s.path = ""
			return pop, true
		}
		return nil, false
	}
	return NewTabPage(s.ctx, "refs", []*Tab{t})
}

// ---------------------------------------------------------------- commits

func sigBadge(st *Styles, v *sigverify.Verification) string {
	if v == nil || v.Reason == sigverify.ReasonUnsigned {
		return " "
	}
	if v.Verified {
		return st.StatusOK.Render("✓")
	}
	switch v.Reason {
	case sigverify.ReasonBadSignature, sigverify.ReasonRevokedKey, sigverify.ReasonExpiredKey:
		return st.StatusFail.Render("✗")
	default:
		return st.StatusRun.Render("?")
	}
}

func sigDetailLine(st *Styles, v *sigverify.Verification) string {
	if v == nil || v.Reason == sigverify.ReasonUnsigned {
		return ""
	}
	fmtLabel := strings.ToUpper(v.Format)
	if v.Verified {
		return st.StatusOK.Render("✓ Verified") + st.Subtle.Render(fmt.Sprintf(" · %s key %s · signed by %s", fmtLabel, v.KeyID, SanitizeLine(v.Signer)))
	}
	var parts []string
	parts = append(parts, v.HumanReason())
	if fmtLabel != "" && v.KeyID != "" {
		parts = append(parts, fmt.Sprintf("%s key %s", fmtLabel, v.KeyID))
	} else if fmtLabel != "" {
		parts = append(parts, fmtLabel)
	}
	if v.Signer != "" {
		parts = append(parts, "signer "+SanitizeLine(v.Signer))
	}
	return st.StatusFail.Render("✗ Unverified") + st.Subtle.Render(" · "+strings.Join(parts, " · "))
}

func (s *repoState) commitList(p string) *Tab {
	st := s.ctx.St
	t := &Tab{Name: "Commits", List: NewList(st, Column{Title: "SHA", Width: 8}, Column{Title: "", Width: 1}, Column{Title: "MESSAGE", Flex: 3}, Column{Title: "AUTHOR", Width: 16}, Column{Title: "WHEN", Width: 10, Right: true})}
	t.Header = func() string { return " " + st.Label.Render(" "+trimRef(s.ref)+" ") }
	t.Load = func() []Row {
		cs, err := s.git.Log(s.ctx.Ctx, s.ref, 0, 500, p)
		if err != nil {
			t.List.Empty = "No commits."
		}
		s.ctx.F.VerifyCommits(s.ctx.Ctx, cs)
		var rows []Row
		for _, c := range cs {
			c := c
			subj := SanitizeLine(c.Subject)
			rows = append(rows, Row{Cols: []string{st.Accent.Render(c.Short()), sigBadge(st, c.Verification), changeLabel(st, c.ChangeID) + subj, st.Subtle.Render(SanitizeLine(c.Who())), st.Faint.Render(ago(c.When))},
				Filter: c.SHA + " " + c.ChangeID + " " + subj + " " + c.Account + " " + c.Author, Data: &c})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "view diff"}, {"b", "branch/tag"}, {"R", "revert"}, {"P", "cherry-pick"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "b":
			return push(s.refPicker()), true
		case "R":
			if row == nil {
				return nil, true
			}
			if s.ctx.Access(s.repo) < store.AccessWrite {
				return toastErr(forgeForbidden), true
			}
			cm := row.Data.(*gitx.Commit)
			branch := s.repo.DefaultBranch
			if b, ok := strings.CutPrefix(s.ref, "refs/heads/"); ok {
				branch = b
			}
			return push(revertForm(s.ctx, s.repo, "Revert "+cm.Short()+" "+cm.Subject, branch, func(o forge.RevertOptions) (*forge.RevertResult, error) {
				return s.ctx.F.RevertCommit(s.ctx.Ctx, s.ctx.User, s.repo, cm.SHA, o)
			})), true
		case "P":
			if row == nil {
				return nil, true
			}
			if s.ctx.Access(s.repo) < store.AccessWrite {
				return toastErr(forgeForbidden), true
			}
			cm := row.Data.(*gitx.Commit)
			// viewing another branch: offer the default branch as the target
			target := ""
			if trimRef(s.ref) != s.repo.DefaultBranch {
				target = s.repo.DefaultBranch
			}
			return push(pickForm(s.ctx, s.repo, "Cherry-pick "+cm.Short()+" "+cm.Subject, target, func(o forge.RevertOptions) (*forge.RevertResult, error) {
				return s.ctx.F.CherryPick(s.ctx.Ctx, s.ctx.User, s.repo, cm.SHA, o)
			})), true
		case "enter":
			if row != nil {
				return push(s.commitPage(row.Data.(*gitx.Commit))), true
			}
		}
		return nil, false
	}
	return t
}

func (s *repoState) commitsTab() *Tab { return s.commitList("") }

func (s *repoState) commitPage(c *gitx.Commit) Page {
	st := s.ctx.St
	diffs, err := s.git.Diff(s.ctx.Ctx, "", c.SHA)
	var b strings.Builder
	b.WriteString(st.Title.Render(SanitizeLine(c.Subject)) + "\n")
	if c.Body != "" {
		b.WriteString("\n")
		md := st.withRefs(s.ctx.refs(s.repo, c.Body))
		for _, l := range strings.Split(SanitizeText(c.Body), "\n") {
			b.WriteString(md.markRefs(l, lipgloss.NewStyle()) + "\n")
		}
	}
	if c.Verification == nil {
		s.ctx.F.VerifyCommit(s.ctx.Ctx, c)
	}
	who := ""
	if c.Account != "" {
		who = c.Account + " · "
	}
	b.WriteString("\n" + st.Subtle.Render(fmt.Sprintf("%s%s <%s> · %s · %s", who, SanitizeLine(c.Author), SanitizeLine(c.AuthorEmail), c.When.Format("2006-01-02 15:04"), c.SHA)) + "\n")
	if line := sigDetailLine(st, c.Verification); line != "" {
		b.WriteString(line + "\n")
	}
	if c.ChangeID != "" {
		b.WriteString(st.Faint.Render("jj change ") + st.Label.Render(c.ChangeID) + "\n")
	}
	if len(c.Parents) > 0 {
		b.WriteString(st.Faint.Render("parents "+strings.Join(c.Parents, " ")) + "\n")
	}
	if runs, _ := s.ctx.F.Store.RunsForSHA(s.ctx.Ctx, s.repo.ID, c.SHA); len(runs) > 0 {
		b.WriteString("\n")
		for _, r := range runs {
			b.WriteString(fmt.Sprintf("%s %s #%d\n", st.StatusIcon(r.Status), r.Pipeline, r.Number))
		}
	}
	if err != nil {
		b.WriteString(st.Error.Render(err.Error()))
	} else {
		b.WriteString("\n" + renderDiffs(st, diffs))
	}
	return NewTextPage(s.ctx, c.Short(), b.String())
}

func renderDiffs(st *Styles, diffs []gitx.FileDiff) string {
	var b strings.Builder
	add, del := 0, 0
	for _, d := range diffs {
		add += d.Additions
		del += d.Deletions
	}
	b.WriteString(st.Subtle.Render(fmt.Sprintf("%d file(s) changed, ", len(diffs))) + st.Add.Render(fmt.Sprintf("+%d", add)) + " " + st.Del.Render(fmt.Sprintf("-%d", del)) + "\n")
	for _, d := range diffs {
		b.WriteString(fmt.Sprintf("  %s %s %s\n", st.Faint.Render(d.Status), SanitizeLine(d.NewPath), st.Add.Render(fmt.Sprintf("+%d", d.Additions))+st.Del.Render(fmt.Sprintf(" -%d", d.Deletions))))
	}
	budget := maxHighlight
	for _, d := range diffs {
		name := d.NewPath
		if d.Status == "R" {
			name = d.OldPath + " → " + d.NewPath
		}
		b.WriteString("\n" + st.FileHdr.Render("━━ "+d.Status+" "+SanitizeLine(name)) + "\n")
		if d.Truncated {
			b.WriteString(st.Error.Render("not all changes of this file are shown: it is too large; fetch the branch to review it") + "\n")
		}
		if d.Binary {
			b.WriteString(st.Faint.Render("binary file") + "\n")
			continue
		}
		if len(d.Patch) <= budget {
			b.WriteString(st.HighlightDiff(d.NewPath, d.Patch))
			budget -= len(d.Patch)
		} else {
			b.WriteString(st.colorDiff(d.Patch, 0))
		}
	}
	return b.String()
}

// ---------------------------------------------------------------- branches & tags

func (s *repoState) branchesTab() *Tab {
	st, f, c := s.ctx.St, s.ctx.F, s.ctx.Ctx
	t := &Tab{Name: "Branches", List: NewList(st, Column{Title: "", Width: 1}, Column{Title: "BRANCH", Flex: 1}, Column{Title: "SHA", Width: 8}, Column{Title: "LAST COMMIT", Flex: 2}, Column{Title: "UPDATED", Width: 10, Right: true})}
	t.List.Empty = "No branches yet. Push one."
	t.Load = func() []Row {
		var rows []Row
		bs, _ := s.git.Branches(c)
		rules, _ := f.Store.Protections(c, s.repo.ID)
		for _, b := range bs {
			mark := " "
			if b.Name == s.repo.DefaultBranch {
				mark = st.Label.Render("★")
			}
			name := st.Bold.Render(b.Name)
			if _, ok := protect.Effective(rules, b.Name); ok {
				name += st.StatusRun.Render(" 🔒")
			}
			icon := ""
			if runs, _ := f.Store.RunsForSHA(c, s.repo.ID, b.SHA); len(runs) > 0 {
				icon = st.StatusIcon(runs[0].Status) + " "
			}
			rows = append(rows, Row{Cols: []string{mark, name, st.Accent.Render(shortSHA(b.SHA)), icon + b.Subject, st.Faint.Render(ago(b.When))}, Filter: b.Name, Data: b})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "browse"}, {"n", "new branch"}, {"p", "open PR"}, {"d", "delete"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if k == "n" {
			from := s.repo.DefaultBranch
			if row != nil {
				from = row.Data.(gitx.Ref).Name
			}
			return push(NewForm(s.ctx, "New branch", []*Field{
				{Label: "Name", Placeholder: "feature/login"},
				{Label: "From", Value: from, Hint: "branch, tag or commit"},
			}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.CreateBranch(c, s.ctx.User, s.repo, v["Name"], v["From"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("created branch "+v["Name"]), refreshCmd), nil
			})), true
		}
		if row == nil {
			return nil, false
		}
		ref := row.Data.(gitx.Ref)
		if k == "p" {
			return push(s.newPRForm(ref.Name)), true
		}
		return s.refKey(k, ref)
	}
	return t
}

func (s *repoState) tagsTab() *Tab {
	st, f, c := s.ctx.St, s.ctx.F, s.ctx.Ctx
	t := &Tab{Name: "Tags", List: NewList(st, Column{Title: "TAG", Flex: 1}, Column{Title: "SHA", Width: 8}, Column{Title: "COMMIT", Flex: 2}, Column{Title: "RELEASE", Flex: 1}, Column{Title: "DATE", Width: 10, Right: true})}
	t.List.Empty = "No tags. Press n to create one, or push one (git push origin v1.0)."
	t.Load = func() []Row {
		released := map[string]string{}
		if rs, err := f.Store.Releases(c, s.repo.ID); err == nil {
			for _, r := range rs {
				released[r.Tag] = r.Title
				if r.Title == "" {
					released[r.Tag] = r.Tag
				}
			}
		}
		var rows []Row
		ts, _ := s.git.Tags(c)
		rules, _ := f.Store.Protections(c, s.repo.ID)
		for _, tg := range ts {
			rel := ""
			if title, ok := released[tg.Name]; ok {
				rel = st.StatusOK.Render("● ") + title
			}
			name := st.Label.Render(tg.Name)
			if _, ok := protect.EffectiveTag(rules, tg.Name); ok {
				name += st.StatusRun.Render(" 🔒")
			}
			rows = append(rows, Row{Cols: []string{name, st.Accent.Render(shortSHA(tg.SHA)), tg.Subject, rel, st.Faint.Render(ago(tg.When))}, Filter: tg.Name, Data: tg})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "browse"}, {"n", "new tag"}, {"d", "delete"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if k == "n" {
			return push(NewForm(s.ctx, "New tag", []*Field{
				{Label: "Name", Placeholder: "v1.2.0"},
				{Label: "Target", Value: s.repo.DefaultBranch, Hint: "branch, tag or commit"},
				{Label: "Message", Hint: "optional; makes it an annotated tag"},
			}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.CreateTag(c, s.ctx.User, s.repo, v["Name"], v["Target"], v["Message"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("created tag "+v["Name"]), refreshCmd), nil
			})), true
		}
		if row == nil {
			return nil, false
		}
		return s.refKey(k, row.Data.(gitx.Ref))
	}
	return t
}

// refKey handles the keys the Branches and Tags tabs share.
func (s *repoState) refKey(k string, ref gitx.Ref) (tea.Cmd, bool) {
	f, c := s.ctx.F, s.ctx.Ctx
	switch k {
	case "enter":
		s.ref, s.path = ref.Full, ""
		s.page.invalidate()
		return s.page.Switch(0), true
	case "d":
		if ref.Name == s.repo.DefaultBranch && !ref.IsTag {
			return toastErr(fmt.Errorf("cannot delete the default branch")), true
		}
		if s.ctx.Access(s.repo) < store.AccessWrite {
			return toastErr(forgeForbidden), true
		}
		if s.repo.Mirror {
			return toastErr(f.ReadOnlyError(c, s.repo)), true
		}
		return push(NewConfirm(s.ctx, "Delete "+ref.Full+"?", func() tea.Cmd {
			return do(func() error {
				if !ref.IsTag {
					return f.DeleteBranch(c, s.ctx.User, s.repo, ref.Name) // checks protection
				}
				return f.DeleteTag(c, s.ctx.User, s.repo, ref.Name)
			}, "deleted "+ref.Name, refreshCmd)
		})), true
	}
	return nil, false
}

// ---------------------------------------------------------------- issues & PRs

func (s *repoState) boardTab() *Tab {
	b := newBoardPane(s.ctx, s.repo)
	return &Tab{Name: "Board", Custom: b, Header: b.Header}
}

func (s *repoState) issuesTab(prs bool) *Tab {
	st, f, c := s.ctx.St, s.ctx.F, s.ctx.Ctx
	name := "Issues"
	state := &s.issueState
	if prs {
		name, state = "Pull requests", &s.prState
	}
	cols := []Column{{Title: "", Width: 1}, {Title: "#", Width: 5, Right: true}, {Title: "TITLE", Flex: 3}}
	if prs {
		cols = append(cols, Column{Title: "BRANCH", Flex: 1}, Column{Title: "CI", Width: 2})
	}
	cols = append(cols, Column{Title: "AUTHOR", Width: 12}, Column{Title: "ASSIGNED", Width: 14, HideBelow: 110}, Column{Title: "💬", Width: 3, Right: true}, Column{Title: "UPDATED", Width: 10, Right: true})
	t := &Tab{Name: name, List: NewList(st, cols...)}
	var suggest string // a branch just pushed, for a pull request
	t.Header = func() string {
		var parts []string
		for _, sname := range []string{"open", "closed", "all"} {
			if sname == *state {
				parts = append(parts, st.Label.Render("["+sname+"]"))
			} else {
				parts = append(parts, st.Faint.Render(sname))
			}
		}
		h := " " + strings.Join(parts, " ") + st.Faint.Render("   (s to switch)")
		if suggest != "" {
			h += st.Faint.Render(" · ") + "You pushed to " + st.Accent.Render(SanitizeLine(suggest)) + st.Subtle.Render(": press n to open a pull request")
		}
		return h
	}
	t.Load = func() []Row {
		if prs {
			suggest = ""
			if ss, _ := f.PRSuggestions(c, s.ctx.User, s.repo); len(ss) > 0 {
				suggest = ss[0].Branch
			}
		}
		fs := *state
		if fs == "all" {
			fs = ""
		}
		is, _ := f.Store.ListIssues(c, s.repo.ID, store.IssueFilter{PRs: prs, State: fs, NoBody: true})
		var rows []Row
		for _, i := range is {
			cols := []string{st.StatusIcon(i.Status()), st.Faint.Render(fmt.Sprint(i.Number)), st.Bold.Render(SanitizeLine(i.Title)) + labelsView(st, i.Labels)}
			if prs {
				br := i.PR.HeadBranch + " → " + i.PR.BaseBranch
				if i.PR.HeadRepoID != s.repo.ID {
					br = i.PR.HeadRepo + ":" + br
				}
				ci := ""
				if runs, _ := f.Store.RunsForSHA(c, s.repo.ID, i.PR.HeadSHA); len(runs) > 0 {
					ci = st.StatusIcon(runs[0].Status)
				}
				cols = append(cols, st.Accent.Render(br), ci)
			}
			cols = append(cols, st.Subtle.Render(i.Author), st.Accent.Render(strings.Join(i.Assignees, ", ")), st.Faint.Render(fmt.Sprint(i.Comments)), st.Faint.Render(ago(i.UpdatedAt)))
			rows = append(rows, Row{Cols: cols, Filter: fmt.Sprintf("#%d %s %s %s %s", i.Number, i.Title, i.Author, strings.Join(i.Labels, " "), strings.Join(i.Assignees, " ")), Data: i})
		}
		if prs {
			t.List.Empty = "No pull requests. Press n to open one, or p on a branch in Branches."
		} else {
			t.List.Empty = "No issues. Press n to open one."
		}
		return rows
	}
	t.Keys = []Key{{"enter", "open"}, {"n", "new"}, {"s", "state filter"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "s":
			switch *state {
			case "open":
				*state = "closed"
			case "closed":
				*state = "all"
			default:
				*state = "open"
			}
			s.page.reload()
			return nil, true
		case "n":
			if s.ctx.User == nil {
				return toastErr(fmt.Errorf("sign in to participate")), true
			}
			if prs {
				return push(s.newPRForm(suggest)), true
			}
			return push(newIssueForm(s.ctx, s.repo, "New issue in "+s.repo.FullName(), func(i *store.Issue) (tea.Cmd, error) {
				return tea.Sequence(pop, toast(fmt.Sprintf("opened #%d", i.Number)), push(NewIssuePage(s.ctx, s.repo, i))), nil
			})), true
		case "enter":
			if row != nil {
				return push(NewIssuePage(s.ctx, s.repo, row.Data.(*store.Issue))), true
			}
		}
		return nil, false
	}
	return t
}

func labelsView(st *Styles, labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	var parts []string
	for _, l := range labels {
		parts = append(parts, st.Label.Render("["+l+"]"))
	}
	return " " + strings.Join(parts, " ")
}

func (s *repoState) newPRForm(head string) Page {
	f, c := s.ctx.F, s.ctx.Ctx
	if s.ctx.User == nil {
		return NewConfirm(s.ctx, "Sign in to open pull requests.", func() tea.Cmd { return nil })
	}
	var branches []string
	bs, _ := s.git.Branches(c)
	for _, b := range bs {
		if b.Name == head {
			branches = append([]string{b.Name}, branches...)
		} else {
			branches = append(branches, b.Name)
		}
	}
	if len(branches) == 0 {
		return NewConfirm(s.ctx, "Push a branch first.", func() tea.Cmd { return nil })
	}
	targets := []string{s.repo.FullName()}
	if forkOf := s.ctx.F.VisibleForkOf(s.ctx.Ctx, s.ctx.User, s.repo); forkOf != "" {
		targets = []string{forkOf, s.repo.FullName()}
	}
	base := s.repo.DefaultBranch
	return NewForm(s.ctx, "Open pull request", []*Field{
		{Label: "From branch", Options: branches, Hint: "in " + s.repo.FullName()},
		{Label: "Into repository", Options: targets},
		{Label: "Into branch", Value: base},
		{Label: "Title", Placeholder: "defaults to the head commit subject"},
		{Label: "Description", Multiline: true},
		{Label: "Draft", Checkbox: true, Placeholder: "not ready to be merged yet"},
	}, func(v map[string]string) (tea.Cmd, error) {
		baseRepo, _, err := f.ResolveRepo(c, s.ctx.User, v["Into repository"], store.AccessRead)
		if err != nil {
			return nil, err
		}
		i, err := f.CreatePR(c, s.ctx.User, baseRepo, v["Into branch"], s.repo, v["From branch"], v["Title"], v["Description"], v["Draft"] == "true")
		if err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast(fmt.Sprintf("opened PR #%d", i.Number)), push(NewIssuePage(s.ctx, baseRepo, i))), nil
	})
}

// ---------------------------------------------------------------- pipelines

func (s *repoState) pipelinesTab() *Tab {
	st, f, c := s.ctx.St, s.ctx.F, s.ctx.Ctx
	t := &Tab{Name: "Pipelines", List: NewList(st, Column{Title: "", Width: 1}, Column{Title: "RUN", Width: 6}, Column{Title: "PIPELINE", Flex: 1}, Column{Title: "JOBS", Width: 12},
		Column{Title: "TRIGGER", Width: 18}, Column{Title: "REF", Flex: 1}, Column{Title: "SHA", Width: 8, HideBelow: 110}, Column{Title: "DURATION", Width: 8, Right: true},
		Column{Title: "CREATED", Width: 10, Right: true, HideBelow: 96})}
	t.List.Empty = "No pipeline runs. Add a .frg.yml (or .frg/pipelines/*.yml) and push."
	t.Load = func() []Row {
		runs, _ := f.Store.Runs(c, s.repo.ID, 300)
		var rows []Row
		for i, r := range runs {
			trig := st.Trigger(r.Trigger)
			if r.Actor != "" {
				trig += st.Faint.Render(" · " + r.Actor)
			}
			ref := trimRef(r.Ref)
			if r.PRNumber > 0 {
				ref = fmt.Sprintf("PR #%d", r.PRNumber)
			}
			strip := ""
			if i < 100 { // one query per run: only for the recent ones
				if jobs, err := f.Store.Jobs(c, r.ID); err == nil {
					strip = st.JobStrip(jobs)
				}
			}
			rows = append(rows, Row{Cols: []string{st.StatusIcon(r.Status), st.statusStyle(r.Status).Render(fmt.Sprintf("#%d", r.Number)), st.Bold.Render(r.Pipeline), strip, trig,
				st.Accent.Render(ref), st.Faint.Render(shortSHA(r.SHA)), st.Duration(dur(r.Duration()), r.Status), st.Faint.Render(ago(r.CreatedAt))},
				Filter: fmt.Sprintf("#%d %s %s %s %s %s", r.Number, r.Pipeline, r.Trigger, r.Ref, r.Status, r.SHA), Data: r})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "inspect"}, {"t", "trigger"}, {"D", "deployments"}, {"i", "analytics"}, {"A", "approve"}, {"c", "cancel"}, {"R", "rerun"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "t":
			return push(s.triggerForm()), true
		case "D":
			return push(deploymentsPage(s.ctx, s.repo, "")), true
		case "i":
			return push(analyticsPage(s.ctx, s.repo)), true
		case "enter":
			if row != nil {
				return push(NewRunPage(s.ctx, s.repo, row.Data.(*store.Run))), true
			}
		case "c":
			if row != nil {
				r := row.Data.(*store.Run)
				return do(func() error { return f.CancelRun(c, s.ctx.User, s.repo, r) }, fmt.Sprintf("cancelling #%d", r.Number), refreshCmd), true
			}
		case "R":
			if row != nil {
				r := row.Data.(*store.Run)
				return do(func() error { return f.RerunRun(c, s.ctx.User, s.repo, r, false) }, fmt.Sprintf("re-running #%d", r.Number), refreshCmd), true
			}
		case "A":
			if row != nil {
				return approveRun(s.ctx, s.repo, row.Data.(*store.Run)), true
			}
		}
		return nil, false
	}
	return t
}

func (s *repoState) triggerForm() Page {
	f, c := s.ctx.F, s.ctx.Ctx
	names := []string{"(all manual pipelines)"}
	if sha, err := s.git.ResolveRef(c, s.ref); err == nil {
		pipes, _ := f.CI.LoadPipelines(c, s.git, sha)
		for file, p := range pipes {
			n := p.Name
			if n == "" {
				n = file
			}
			names = append(names, n)
		}
	}
	return NewForm(s.ctx, "Run pipeline", []*Field{
		{Label: "Ref", Value: trimRef(s.ref), Hint: "branch, tag or SHA"},
		{Label: "Pipeline", Options: names},
	}, func(v map[string]string) (tea.Cmd, error) {
		p := v["Pipeline"]
		if strings.HasPrefix(p, "(") {
			p = ""
		}
		runs, err := f.TriggerManual(c, s.ctx.User, s.repo, v["Ref"], p)
		if err != nil {
			return nil, err
		}
		if len(runs) == 1 {
			return tea.Sequence(pop, toast(fmt.Sprintf("started #%d", runs[0].Number)), push(NewRunPage(s.ctx, s.repo, runs[0]))), nil
		}
		return tea.Sequence(pop, toast(fmt.Sprintf("started %d run(s)", len(runs)))), nil
	})
}

// ---------------------------------------------------------------- releases

func (s *repoState) releasesTab() *Tab {
	st, f, c := s.ctx.St, s.ctx.F, s.ctx.Ctx
	t := &Tab{Name: "Releases", List: NewList(st, Column{Title: "TAG", Width: 16}, Column{Title: "TITLE", Flex: 2}, Column{Title: "FILES", Width: 5, Right: true}, Column{Title: "AUTHOR", Width: 12}, Column{Title: "PUBLISHED", Width: 10, Right: true})}
	t.List.Empty = "No releases. Press n to publish one."
	var files map[int64][]*store.ReleaseFile
	t.Load = func() []Row {
		rs, _ := f.Store.Releases(c, s.repo.ID)
		files, _ = f.ReleaseFiles(c, s.ctx.User, s.repo, "")
		var rows []Row
		for _, r := range rs {
			n := ""
			if l := len(files[r.ID]); l > 0 {
				n = itoa(l)
			}
			rows = append(rows, Row{Cols: []string{st.Label.Render(r.Tag), st.Bold.Render(r.Title), st.Faint.Render(n), st.Subtle.Render(r.Author), st.Faint.Render(ago(r.CreatedAt))}, Data: r})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "notes & files"}, {"n", "new release"}, {"e", "edit"}, {"d", "delete"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "n":
			return push(NewForm(s.ctx, "New release", []*Field{
				{Label: "Tag", Placeholder: "v1.0.0", Hint: "created if it doesn't exist"},
				{Label: "Target", Value: s.repo.DefaultBranch, Hint: "for new tags"},
				{Label: "Title"},
				{Label: "Notes", Multiline: true},
			}, func(v map[string]string) (tea.Cmd, error) {
				if v["Tag"] == "" {
					return nil, fmt.Errorf("tag is required")
				}
				if _, err := f.CreateRelease(c, s.ctx.User, s.repo, v["Tag"], v["Target"], v["Title"], v["Notes"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("release published")), nil
			})), true
		case "enter":
			if row != nil {
				r := row.Data.(*store.Release)
				body := st.Title.Render(r.Title) + "  " + st.Label.Render(r.Tag) + "\n" + st.Subtle.Render("by "+r.Author+" · "+r.CreatedAt.Format("2006-01-02")) + "\n\n" + r.Notes
				if fs := files[r.ID]; len(fs) > 0 {
					body = strings.TrimRight(body, "\n") + "\n\n" + st.Bold.Render("Files") + "\n"
					for _, x := range fs {
						body += "\n" + st.Label.Render(x.Filename) + "  " + st.Subtle.Render(humanSize(x.Size)) +
							"\n  " + f.GenericURL(x.Package, x.Version, x.Filename) + "\n  " + st.Faint.Render(x.Digest) + "\n"
					}
				}
				return push(NewTextPage(s.ctx, r.Tag, body)), true
			}
		case "e":
			if row != nil {
				r := row.Data.(*store.Release)
				if s.ctx.Access(s.repo) < store.AccessWrite {
					return toastErr(forgeForbidden), true
				}
				return push(NewForm(s.ctx, "Edit release "+r.Tag, []*Field{
					{Label: "Title", Value: r.Title},
					{Label: "Notes", Value: r.Notes, Multiline: true},
				}, func(v map[string]string) (tea.Cmd, error) {
					if err := f.UpdateRelease(c, s.ctx.User, s.repo, r.Tag, v["Title"], v["Notes"]); err != nil {
						return nil, err
					}
					return tea.Sequence(pop, toast("release saved")), nil
				})), true
			}
		case "d":
			if row != nil {
				r := row.Data.(*store.Release)
				if s.ctx.Access(s.repo) < store.AccessWrite {
					return toastErr(forgeForbidden), true
				}
				if n := len(files[r.ID]); n > 0 {
					return push(NewForm(s.ctx, "Delete release "+r.Tag+"?", []*Field{
						{Label: "Files", Checkbox: true, Placeholder: fmt.Sprintf("also delete its files (%d)", n), Hint: "the tag is kept"},
					}, func(v map[string]string) (tea.Cmd, error) {
						if err := f.DeleteRelease(c, s.ctx.User, s.repo, r.Tag, v["Files"] == "true"); err != nil {
							return nil, err
						}
						return tea.Sequence(pop, toast("release deleted")), nil
					})), true
				}
				return push(NewConfirm(s.ctx, "Delete release "+r.Tag+"? (the tag is kept)", func() tea.Cmd {
					return do(func() error { return f.DeleteRelease(c, s.ctx.User, s.repo, r.Tag, false) }, "release deleted", refreshCmd)
				})), true
			}
		}
		return nil, false
	}
	return t
}

func (s *repoState) activityTab() *Tab {
	st := s.ctx.St
	t := &Tab{Name: "Activity", List: NewList(st, Column{Title: "EVENT", Flex: 1}, Column{Title: "WHEN", Width: 10, Right: true})}
	t.Load = func() []Row {
		evs, _ := s.ctx.F.Store.RepoEvents(s.ctx.Ctx, s.repo.ID, 300)
		var rows []Row
		for _, e := range evs {
			rows = append(rows, Row{Cols: []string{e.Summary, st.Faint.Render(ago(e.CreatedAt))}})
		}
		return rows
	}
	return t
}

// mirrorStatus is the pull mirror's state for the repository header.
func mirrorStatus(st *Styles, ctx *Ctx, r *store.Repo) string {
	m, err := ctx.F.Store.PullMirror(ctx.Ctx, r.ID)
	if err != nil {
		return ""
	}
	out := st.Accent.Render("⇣ mirror of "+logging.RedactURL(m.URL)) + st.Faint.Render(" · read-only")
	switch {
	case m.LastError != "":
		out += "  " + st.StatusFail.Render("✗ sync failed "+ago(m.LastTry)+": "+m.LastError)
	case m.LastSync.IsZero():
		out += "  " + st.StatusRun.Render("syncing…")
	default:
		out += st.Faint.Render(" · synced " + ago(m.LastSync))
	}
	return out
}
