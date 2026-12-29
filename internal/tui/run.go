package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// RunPage shows a pipeline run: jobs on the left, the selected job's live
// log on the right (stacked on narrow terminals).
type RunPage struct {
	ctx  *Ctx
	repo *store.Repo
	run  *store.Run
	jobs *List
	all  []*store.Job // for the stage graph
	// waiting: what queued jobs wait for, by ID
	waiting  map[int64]string
	reports  map[int64]*forge.JobReport
	parent   *forge.RunLink
	children map[int64][]*forge.RunLink
	log      viewport.Model

	jobID    int64
	attempt  int
	warnings string       // above the log
	logBuf   bytes.Buffer // the end of the log
	logCut   bool         // logBuf isn't all of it
	stream   *forge.LogStream
	follow   bool
	focusLog bool
	w, h     int
	side     bool
}

// maxLogShown bounds what an open page keeps of a log.
const maxLogShown = 1 << 20

type logChunkMsg struct {
	from *forge.LogStream // to drop those of a job shown before
	data []byte
	err  error
}

func NewRunPage(ctx *Ctx, r *store.Repo, run *store.Run) *RunPage {
	p := &RunPage{ctx: ctx, repo: r, run: run, follow: true, log: viewport.New(viewport.WithWidth(80), viewport.WithHeight(20))}
	p.jobs = NewList(ctx.St, Column{Title: "", Width: 1}, Column{Title: "JOB", Flex: 1}, Column{Title: "TIME", Width: 7, Right: true})
	p.jobs.NoHeader = true
	return p
}

func (p *RunPage) Title() string {
	return fmt.Sprintf("%s #%d", SanitizeLine(p.run.Pipeline), p.run.Number)
}

func (p *RunPage) Keys() []Key {
	pane := "log"
	if p.focusLog {
		pane = "jobs"
	}
	if p.run.Status == store.StatusApproval {
		return []Key{{"tab", pane}, {"A", "approve"}, {"c", "cancel"}, {"s", "spec"}}
	}
	k := []Key{{"tab", pane}}
	if p.focusLog {
		k = append(k, Key{"↑↓", "scroll"}, Key{"f", "follow"})
	} else {
		k = append(k, Key{"enter", "log"}, Key{"/", "filter"}, Key{"f", "follow"})
	}
	if j := p.selectedJob(); j != nil && !j.Archived && j.Status == store.StatusReview {
		k = append(k, Key{"A", "approve deploy"}, Key{"x", "reject deploy"})
	}
	return append(k, Key{"c", "cancel"}, Key{"R", "rerun"}, Key{"F", "rerun failed"}, Key{"r", "retry job"}, Key{"m", "start job"}, Key{"a", "artifacts"}, Key{"s", "spec"})
}

func (p *RunPage) Capturing() bool { return p.jobs.Filtering() }

func (p *RunPage) Init() tea.Cmd {
	p.loadJobs()
	return p.subscribe()
}

func (p *RunPage) loadJobs() {
	st, f, c := p.ctx.St, p.ctx.F, p.ctx.Ctx
	if r, err := f.Store.RunByID(c, p.run.ID); err == nil {
		held := p.run.Status == store.StatusApproval
		p.run = r
		if held != (r.Status == store.StatusApproval) && p.w > 0 {
			defer p.SetSize(p.w, p.h) // the approval banner appeared or went away
		}
	}
	jobs, _ := f.Store.JobHistory(c, p.run.ID)
	p.all, p.waiting = nil, f.WaitingFor(c, p.repo, p.run, jobs)
	p.parent = f.ParentRunLink(c, p.ctx.User, p.run)
	p.children = f.ChildRunLinks(c, p.ctx.User, jobs)
	p.reports = map[int64]*forge.JobReport{}
	if reps, err := f.RunReports(c, p.ctx.User, p.repo, p.run); err == nil {
		for _, rep := range reps {
			p.reports[rep.JobID] = rep
		}
	}
	var rows []Row
	for _, j := range jobs {
		if !j.Archived {
			p.all = append(p.all, j)
		}
		name := st.JobName(j, SanitizeLine(j.Name))
		if j.Stage != "" {
			name = st.Faint.Render("["+SanitizeLine(j.Stage)+"] ") + name
		}
		if j.Environment != "" {
			name += st.Accent.Render(" [" + SanitizeLine(j.Environment) + "]")
		}
		if j.CancelReq && j.Status == store.StatusRunning {
			name += st.Subtle.Render(" [cancelling]")
		}
		if j.AllowFailure && j.Status == store.StatusFailure {
			name += st.Subtle.Render(" [allowed]")
		}
		if links := p.children[j.ID]; len(links) > 0 {
			ch := links[0]
			label := fmt.Sprintf(" → #%d", ch.Number)
			if ch.Repo != p.repo.FullName() {
				label = fmt.Sprintf(" → %s #%d", SanitizeLine(ch.Repo), ch.Number)
			}
			name += st.Accent.Render(label)
		}
		if j.Archived {
			extra := fmt.Sprintf(" (previous #%d, attempt %d", j.ID, j.Attempt)
			if j.RetryReason != "" {
				extra += ", " + SanitizeLine(j.RetryReason)
			}
			name += st.Faint.Render(extra + ")")
		} else if j.Attempt > 1 {
			extra := fmt.Sprintf(" (attempt %d", j.Attempt)
			if j.RetryReason != "" {
				extra += ", " + SanitizeLine(j.RetryReason)
			}
			name += st.Faint.Render(extra + ")")
		}
		durText := dur(j.Duration())
		switch j.Status {
		case store.StatusReview:
			durText = "review"
		case store.StatusManual:
			durText = "manual"
		case store.StatusDelayed:
			durText = "delayed"
		}
		rows = append(rows, Row{Cols: []string{st.StatusIcon(j.Status), name, st.Duration(durText, j.Status)}, Filter: j.Name, Data: j})
	}
	if len(jobs) == 0 {
		p.jobs.Empty = "no jobs"
	}
	p.jobs.SetRows(rows)
}

// reload shows the jobs as they are now, and the log of another job or attempt
// if one is selected now.
func (p *RunPage) reload() tea.Cmd {
	p.loadJobs()
	if j := p.selectedJob(); j != nil && (j.ID != p.jobID || j.Attempt != p.attempt) {
		return p.subscribe()
	}
	if p.logBuf.Len() == 0 {
		p.renderLog() // says what the job waits for
	}
	return nil
}

func (p *RunPage) selectedJob() *store.Job {
	if r := p.jobs.Selected(); r != nil {
		return r.Data.(*store.Job)
	}
	return nil
}

// subscribe (re)attaches the log view to the selected job.
func (p *RunPage) subscribe() tea.Cmd {
	j := p.selectedJob()
	p.Close()
	p.logBuf.Reset()
	p.warnings, p.logCut = "", false
	if j == nil {
		p.jobID, p.attempt = 0, 0
		if p.run.Error != "" {
			hdr := "Pipeline definition error:"
			if p.run.File != "" {
				hdr = fmt.Sprintf("Pipeline definition error (%s):", SanitizeLine(p.run.File))
			}
			p.logBuf.WriteString(p.ctx.St.Error.Render(hdr) + "\n\n" + SanitizeText(p.run.Error) + "\n")
		}
		p.renderLog()
		return nil
	}
	p.jobID, p.attempt = j.ID, j.Attempt
	if len(p.run.Warnings) > 0 {
		p.warnings = p.ctx.St.StatusRun.Render(ci.WarningNote) + "\n"
		for _, w := range p.run.Warnings {
			p.warnings += "  " + SanitizeText(w) + "\n"
		}
		p.warnings += "\n"
	}
	opt := forge.LogOptions{Last: maxLogShown, User: func(context.Context) (*store.User, error) { return nil, nil }}
	if c := p.ctx; c.User != nil {
		id := c.User.ID // not the pointer: reauth changes the account while the stream reads
		opt.User = func(ctx context.Context) (*store.User, error) {
			return c.F.SessionUser(ctx, id, c.PubKey, (*store.SSHKey).AllowsTUI)
		}
	}
	st, err := p.ctx.F.FollowLog(p.ctx.Ctx, p.repo, j, opt)
	var cmd tea.Cmd
	if err == nil {
		p.stream, p.logCut = st, st.Skipped()
		b := make([]byte, maxLogShown)
		var n int
		n, err = st.ReadNow(b)
		if b = b[:n]; p.logCut {
			b = b[bytes.IndexByte(b, '\n')+1:]
		}
		p.logBuf.Write(b)
		cmd = waitLog(st)
	}
	p.logEnd(err)
	p.renderLog()
	if p.follow {
		p.log.GotoBottom()
	}
	return cmd
}

func waitLog(st *forge.LogStream) tea.Cmd {
	return func() tea.Msg {
		b := make([]byte, 64<<10)
		n, err := st.Read(b)
		return logChunkMsg{st, b[:n], err}
	}
}

// logEnd shows why the log can't be read further.
func (p *RunPage) logEnd(err error) {
	if err == nil || err == io.EOF {
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		p.logBuf.Reset() // no access any more
		p.warnings, p.logCut = "", false
	}
	p.logBuf.WriteString("\n" + p.ctx.St.Error.Render(SanitizeText(err.Error())) + "\n")
}

// addLog appends output. It drops old output from time to time, and keeps the
// lines on the screen where they are.
func (p *RunPage) addLog(b []byte) {
	y := p.log.YOffset()
	p.logBuf.Write(b)
	p.renderLog()
	if n := p.logBuf.Len() - maxLogShown; n > maxLogShown/4 {
		n += bytes.IndexByte(p.logBuf.Bytes()[n:], '\n') + 1
		p.logBuf.Next(n)
		p.logCut = true
		lines := p.log.TotalLineCount()
		p.renderLog()
		y -= lines - p.log.TotalLineCount()
	}
	if p.follow {
		p.log.GotoBottom()
	} else {
		p.log.SetYOffset(max(0, y))
	}
}

func (p *RunPage) renderLog() {
	raw := p.logBuf.String()
	if raw == "" {
		j := p.selectedJob()
		switch {
		case j == nil:
		case j.Status == store.StatusQueued, j.Status == store.StatusManual, j.Status == store.StatusDelayed, j.Status == store.StatusReview:
			raw = p.ctx.St.Faint.Render(SanitizeText(p.waiting[j.ID]))
		case j.Status == store.StatusBlocked:
			raw = p.ctx.St.Faint.Render("Waiting for: " + strings.Join(j.Needs, ", "))
		case j.Status == store.StatusSkipped:
			raw = p.ctx.St.Faint.Render("Skipped because a dependency did not succeed.")
		default:
			raw = "No output."
			if note := p.ctx.F.LogNote(p.repo, p.run); note != "" {
				raw = note
			}
			raw = p.ctx.St.Faint.Render(raw)
		}
	}
	if p.logCut {
		raw = p.ctx.St.Faint.Render("Only the end of this log is shown. `ci logs` prints all of it.") + "\n\n" + raw
	}
	if j := p.selectedJob(); j != nil {
		if p.ctx.F.CanDebugJob(p.ctx.Ctx, p.ctx.User, p.repo, p.run, j) {
			raw = p.ctx.St.Faint.Render("Debug: ") + p.ctx.St.Accent.Render(p.ctx.F.DebugCommand(p.repo, p.run.Number, j.ID)) + "\n\n" + raw
		}
		if links := p.children[j.ID]; len(links) > 0 {
			var cb strings.Builder
			for _, ch := range links {
				cb.WriteString(p.ctx.St.Bold.Render("Triggered: ") + SanitizeLine(ch.Repo) + " · " + SanitizeLine(ch.Pipeline) + fmt.Sprintf(" #%d (%s)\n", ch.Number, ch.Status))
			}
			raw = cb.String() + "\n" + raw
		}
		if rep := p.reports[j.ID]; rep != nil {
			var rb strings.Builder
			rb.WriteString(p.ctx.St.Bold.Render("Report: ") + SanitizeLine(rep.Summary()) + "\n")
			for _, f := range rep.Failures {
				line := "  ✗ " + f.Title()
				if f.Message != "" {
					line += ": " + f.Message
				}
				rb.WriteString(p.ctx.St.StatusFail.Render(SanitizeLine(line)) + "\n")
			}
			if more := rep.Failed - len(rep.Failures); more > 0 {
				rb.WriteString(p.ctx.St.Faint.Render(fmt.Sprintf("  … and %d more failed test(s)", more)) + "\n")
			}
			if rep.Security != nil {
				for _, f := range rep.Security.Findings {
					rb.WriteString("  " + renderSecurityFindingLine(p.ctx.St, f) + "\n")
				}
				if more := rep.Security.MoreFindings(); more > 0 {
					rb.WriteString(p.ctx.St.Faint.Render(fmt.Sprintf("  … and %d more security finding(s)", more)) + "\n")
				}
			}
			for _, prob := range rep.Problems {
				rb.WriteString(p.ctx.St.Faint.Render("  note: "+SanitizeLine(prob)) + "\n")
			}
			raw = rb.String() + "\n" + raw
		}
	}
	raw = p.warnings + raw
	p.log.SetContent(renderTerminal(raw, p.log.Width(), p.ctx.St))
}

func renderSecurityFindingLine(st *Styles, f ci.SecurityFinding) string {
	line := SanitizeLine(f.Headline())
	switch ci.NormalizeSeverity(f.Severity) {
	case ci.SeverityCritical, ci.SeverityHigh:
		return st.StatusFail.Render(line)
	case ci.SeverityMedium:
		return st.StatusRun.Render(line)
	case ci.SeverityLow:
		return st.StatusWait.Render(line)
	default:
		return st.Subtle.Render(line)
	}
}

// renderTerminal emulates carriage returns (progress bars), strips dangerous
// terminal escapes while keeping SGR colours, colours error and warning lines
// (with st), and wraps lines.
func renderTerminal(s string, w int, st *Styles) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if strings.Contains(l, "\r") {
			parts := strings.Split(strings.TrimRight(l, "\r"), "\r")
			l = parts[len(parts)-1]
		}
		l = SanitizeSGR(expandTabs(l))
		if st != nil {
			l = st.logLine(l)
		}
		if w > 0 && ansi.StringWidth(l) > w {
			l = ansi.Hardwrap(l, w, true)
		}
		lines[i] = l
	}
	return strings.Join(lines, "\n")
}

func (p *RunPage) SetSize(w, h int) {
	p.w, p.h = w, h
	p.side = w >= 100
	body := h - 4 // header, stage graph, rule, status
	if p.run.Status == store.StatusApproval {
		body-- // approval banner
	}
	if p.side {
		jw := 36
		p.jobs.SetSize(jw, body)
		p.log.SetWidth(w - jw - 3)
		p.log.SetHeight(body)
	} else {
		jh := p.jobs.Len() + 1
		if jh > body/3 {
			jh = body / 3
		}
		if jh < 2 {
			jh = 2
		}
		p.jobs.SetSize(w, jh)
		p.log.SetWidth(w)
		p.log.SetHeight(max(2, body-jh-2))
	}
	p.renderLog()
	if p.follow {
		p.log.GotoBottom()
	}
}

func (p *RunPage) Update(msg tea.Msg) (Page, tea.Cmd) {
	f, c := p.ctx.F, p.ctx.Ctx
	switch msg := msg.(type) {
	case logChunkMsg:
		if msg.from != p.stream {
			return p, nil
		}
		if msg.err != nil {
			p.logEnd(msg.err)
			p.renderLog()
			return p, nil
		}
		p.addLog(msg.data)
		return p, waitLog(p.stream)
	case refreshMsg:
		if msg.topic == fmt.Sprintf("run:%d", p.run.ID) || msg.topic == "pop" || msg.topic == "local" {
			return p, p.reload()
		}
		return p, nil
	case tickMsg:
		if !store.IsTerminal(p.run.Status) {
			return p, p.reload()
		}
		return p, nil
	case tea.MouseMsg:
		// a click on a job shows its log, a click in the log focuses it
		if !isClick(msg) {
			return p, nil
		}
		if i := p.jobs.RowAt(msg); i >= 0 {
			p.focusLog = false
			p.jobs.Focus(true)
			prev := p.jobID
			p.jobs.SetCursor(i)
			if j := p.selectedJob(); j != nil && j.ID != prev {
				return p, p.subscribe()
			}
			return p, nil
		}
		if p.ctx.St.Hit("runlog", msg) {
			p.focusLog = true
			p.jobs.Focus(false)
		}
		return p, nil
	case tea.KeyPressMsg:
		if !p.focusLog && p.jobs.Filtering() {
			prev := p.jobID
			if ok, cmd := p.jobs.Update(msg); ok {
				if j := p.selectedJob(); j != nil && j.ID != prev {
					return p, tea.Batch(cmd, p.subscribe())
				}
				return p, cmd
			}
			return p, nil
		}
		switch msg.String() {
		case "tab", "shift+tab":
			p.focusLog = !p.focusLog
			p.jobs.Focus(!p.focusLog)
			return p, nil
		case "enter":
			if !p.focusLog {
				p.focusLog = true
				p.jobs.Focus(false)
			}
			return p, nil
		case "f":
			p.follow = !p.follow
			if p.follow {
				p.log.GotoBottom()
				return p, toast("following log")
			}
			return p, toast("follow off")
		case "c":
			return p, do(func() error { return f.CancelRun(c, p.ctx.User, p.repo, p.run) }, "cancellation requested", refreshCmd)
		case "X":
			if j := p.selectedJob(); j != nil && !j.Archived && !store.IsTerminal(j.Status) {
				run := p.run
				return p, do(func() error { return f.CancelJob(c, p.ctx.User, p.repo, run, j.ID) }, "cancelling "+SanitizeLine(j.Name), refreshCmd)
			}
			return p, nil
		case "A":
			if p.run.Status == store.StatusApproval {
				return p, approveRun(p.ctx, p.repo, p.run)
			}
			if j := p.selectedJob(); j != nil && !j.Archived && j.Status == store.StatusReview {
				run := p.run
				q := fmt.Sprintf("Approve deployment of %s (%s) to %s?", SanitizeLine(j.Name), shortSHA(run.SHA), SanitizeLine(j.Environment))
				return p, push(NewConfirm(p.ctx, q, func() tea.Cmd {
					return do(func() error { _, err := f.ApproveDeployment(c, p.ctx.User, p.repo, run, j.ID); return err }, "approved deployment to "+SanitizeLine(j.Environment), refreshCmd)
				}))
			}
			return p, approveRun(p.ctx, p.repo, p.run)
		case "x":
			if j := p.selectedJob(); j != nil && !j.Archived && j.Status == store.StatusReview {
				run := p.run
				return p, push(NewForm(p.ctx, "Reject deployment to "+SanitizeLine(j.Environment), []*Field{
					{Label: "Reason", Placeholder: "optional comment"},
				}, func(v map[string]string) (tea.Cmd, error) {
					if _, err := f.RejectDeployment(c, p.ctx.User, p.repo, run, j.ID, v["Reason"]); err != nil {
						return nil, err
					}
					return tea.Sequence(pop, toast("rejected deployment to "+SanitizeLine(j.Environment)), refreshCmd), nil
				}))
			}
			return p, nil
		case "m":
			if j := p.selectedJob(); j != nil {
				run := p.run
				return p, do(func() error { _, err := f.StartJob(c, p.ctx.User, p.repo, run, j.ID); return err }, "starting "+SanitizeLine(j.Name), refreshCmd)
			}
			return p, nil
		case "r":
			if j := p.selectedJob(); j != nil {
				run := p.run
				return p, do(func() error { _, err := f.RetryJob(c, p.ctx.User, p.repo, run, j.ID); return err }, "retrying "+SanitizeLine(j.Name), refreshCmd)
			}
			return p, nil
		case "R", "F":
			failed := msg.String() == "F"
			return p, do(func() error { return f.RerunRun(c, p.ctx.User, p.repo, p.run, failed) }, "re-running", refreshCmd)
		case "a":
			return p, push(p.artifactsPage())
		case "s":
			if j := p.selectedJob(); j != nil {
				return p, push(NewTextPage(p.ctx, "spec", SanitizeText(j.Spec)))
			}
			return p, nil
		case "g", "home":
			if p.focusLog {
				p.follow = false
				p.log.GotoTop()
				return p, nil
			}
		case "G", "end":
			if p.focusLog {
				p.follow = true
				p.log.GotoBottom()
				return p, nil
			}
		}
		if p.focusLog {
			var cmd tea.Cmd
			p.log, cmd = p.log.Update(msg)
			if !p.log.AtBottom() {
				p.follow = false
			}
			return p, cmd
		}
		prev := p.jobID
		if ok, cmd := p.jobs.Update(msg); ok {
			if j := p.selectedJob(); j != nil && j.ID != prev {
				return p, tea.Batch(cmd, p.subscribe())
			}
			return p, cmd
		}
	}
	return p, nil
}

func (p *RunPage) artifactsPage() Page {
	st, f, c := p.ctx.St, p.ctx.F, p.ctx.Ctx
	t := &Tab{Name: "Artifacts", List: NewList(st, Column{Title: "NAME", Flex: 1}, Column{Title: "JOB", Width: 8}, Column{Title: "SIZE", Width: 10, Right: true}, Column{Title: "INFO", Width: 20}, Column{Title: "URL", Flex: 2})}
	t.List.Empty = "This run has no artifacts."
	jobs, _ := f.Store.Jobs(c, p.run.ID)
	if note := f.ArtifactNote(p.repo, p.run, jobs); note != "" {
		t.List.Empty += " If it had any: " + note
	}
	t.Load = func() []Row {
		as, _ := f.Store.RunArtifacts(c, p.run.ID)
		var rows []Row
		for _, a := range as {
			url := fmt.Sprintf("%s/api/v1/repos/%s/artifacts/%d", f.Cfg.HTTP.PublicURL, p.repo.FullName(), a.ID)
			var info []string
			if a.Kept {
				info = append(info, "kept")
			} else if !a.ExpiresAt.IsZero() {
				info = append(info, "exp "+a.ExpiresAt.Format("2006-01-02"))
			}
			if a.Compression != "" {
				info = append(info, a.Compression)
			}
			if len(a.SHA256) >= 8 {
				info = append(info, a.SHA256[:8])
			}
			rows = append(rows, Row{
				Cols: []string{st.Bold.Render(SanitizeLine(a.Name)), fmt.Sprint(a.JobID), humanSize(a.Size), st.Subtle.Render(strings.Join(info, " · ")), st.Accent.Render(url)},
				Data: a,
			})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "browse files"}, {"k", "keep/unkeep"}, {"d", "delete"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if row == nil {
			return nil, true
		}
		a, ok := row.Data.(store.Artifact)
		if !ok {
			return nil, false
		}
		switch k {
		case "enter", "b":
			_, entries, err := f.BrowseArtifact(c, p.ctx.User, p.repo, a.ID)
			if err != nil {
				return toastErr(err), true
			}
			var lines strings.Builder
			for _, e := range entries {
				if e.IsDir {
					fmt.Fprintf(&lines, "d  %10s  %s/\n", "-", e.Path)
				} else {
					fmt.Fprintf(&lines, "-  %10s  %s\n", humanSize(e.Size), e.Path)
				}
			}
			if lines.Len() == 0 {
				lines.WriteString("(empty archive)\n")
			}
			return push(NewTextPage(p.ctx, "files in "+SanitizeLine(a.Name), lines.String())), true
		case "k":
			want := !a.Kept
			label := "kept"
			if !want {
				label = "unkept"
			}
			return do(func() error { _, err := f.SetArtifactKept(c, p.ctx.User, p.repo, a.ID, want); return err }, label, refreshCmd), true
		case "d":
			return push(NewConfirm(p.ctx, "Delete artifact "+SanitizeLine(a.Name)+"?", func() tea.Cmd {
				return do(func() error { return f.DeleteArtifact(c, p.ctx.User, p.repo, a.ID) }, "artifact deleted", refreshCmd)
			})), true
		}
		return nil, false
	}
	t.Header = func() string {
		return st.Faint.Render(" Download with: ") + st.Accent.Render(f.Cfg.SSHCommand()+fmt.Sprintf(" ci artifact %s <id> > file", p.repo.FullName()))
	}
	return NewTabPage(p.ctx, "artifacts", []*Tab{t})
}

func (p *RunPage) View() string {
	st := p.ctx.St
	r := p.run
	ref := trimRef(r.Ref)
	if r.PRNumber > 0 {
		ref = fmt.Sprintf("PR #%d", r.PRNumber)
	}
	sep := st.Faint.Render(" · ")
	head := " " + st.StatusBadge(r.Status) + "  " + st.Title.Render(fmt.Sprintf("%s #%d", SanitizeLine(r.Pipeline), r.Number)) + "  " +
		st.Trigger(r.Trigger) + sep + st.Accent.Render(SanitizeLine(ref)) + sep + st.Faint.Render(shortSHA(r.SHA)) + sep + st.Duration(dur(r.Duration()), r.Status)
	if r.Actor != "" {
		head += sep + st.Subtle.Render("by "+SanitizeLine(r.Actor))
	}
	if r.CancelReason != "" {
		head += sep + st.Subtle.Render("cancelled: "+SanitizeLine(r.CancelReason))
	}
	if p.parent != nil {
		plabel := fmt.Sprintf("#%d", p.parent.Number)
		if p.parent.Repo != p.repo.FullName() {
			plabel = fmt.Sprintf("%s #%d", SanitizeLine(p.parent.Repo), p.parent.Number)
		}
		head += sep + st.Accent.Render("parent "+plabel)
	}
	head = ansi.Truncate(head, p.w, "…")
	follow := st.Faint.Render("follow off")
	if p.follow {
		follow = st.Label.Render("● following")
	}
	jobTitle := "log"
	if j := p.selectedJob(); j != nil {
		jobTitle = st.StatusIcon(j.Status) + " " + st.JobName(j, SanitizeLine(j.Name))
		if j.Stage != "" {
			jobTitle += st.Faint.Render(" · stage " + SanitizeLine(j.Stage))
		}
		if j.ResourceGroup != "" {
			jobTitle += st.Faint.Render(" · lock " + SanitizeLine(j.ResourceGroup))
		}
		if j.Environment != "" {
			jobTitle += st.Accent.Render(" · env " + SanitizeLine(j.Environment))
		}
		if links := p.children[j.ID]; len(links) > 0 {
			ch := links[0]
			jobTitle += st.Accent.Render(fmt.Sprintf(" · → %s #%d (%s)", SanitizeLine(ch.Repo), ch.Number, ch.Status))
		}
		if j.Archived {
			extra := fmt.Sprintf(" · attempt %d", j.Attempt)
			if j.RetryReason != "" {
				extra += " (" + SanitizeLine(j.RetryReason) + ")"
			}
			jobTitle += st.Faint.Render(extra + " (previous)")
		} else if j.Attempt > 1 {
			extra := fmt.Sprintf(" · attempt %d", j.Attempt)
			if j.RetryReason != "" {
				extra += " (" + SanitizeLine(j.RetryReason) + ")"
			}
			jobTitle += st.Faint.Render(extra)
		}
		if j.CancelReq && j.Status == store.StatusRunning {
			jobTitle += st.Subtle.Render(" · cancelling")
		}
		if j.AllowFailure && j.Status == store.StatusFailure {
			jobTitle += st.Subtle.Render(" · allowed failure")
		}
		if j.FailureReason != "" {
			jobTitle += st.Subtle.Render(" · " + SanitizeLine(j.FailureReason))
		}
		if store.IsTerminal(j.Status) && j.ExitCode != 0 {
			jobTitle += st.Faint.Render(fmt.Sprintf(" · exit %d", j.ExitCode))
		}
		if j.ManualBy != "" {
			jobTitle += st.Faint.Render(" · started by " + SanitizeLine(j.ManualBy))
		}
		if j.ApprovedBy != "" {
			jobTitle += st.Faint.Render(" · approved by " + SanitizeLine(j.ApprovedBy))
		}
		if j.Status == store.StatusDelayed && !j.DueAt.IsZero() {
			jobTitle += st.Faint.Render(" · due " + j.DueAt.UTC().Format(time.RFC3339))
		}
		if j.Runner != "" {
			jobTitle += st.Faint.Render(" on " + SanitizeLine(j.Runner))
		}
	}
	jobsTitle := st.Subtle.Render("  Jobs")
	logPrefix := "  "
	logTitle := st.Subtle.Render(jobTitle)
	if !p.focusLog {
		jobsTitle = st.Label.Render("▍ Jobs")
	} else {
		logPrefix = st.Label.Render("▍ ")
		logTitle = st.Bold.Render(jobTitle)
	}
	logHead := logPrefix + logTitle + "  " + follow
	if r.Status == store.StatusApproval {
		who := "an outside contributor's fork"
		if r.Actor != "" {
			who = r.Actor + "'s fork"
		}
		banner := " " + st.Label.Render("◇ Runs code from "+who) + st.Subtle.Render(" · review the PR first · runs without secrets")
		head += "\n" + ansi.Truncate(banner, p.w, "…")
	}
	head += "\n" + st.StageGraph(p.all, p.w)
	head += "\n" + st.Faint.Render(strings.Repeat("─", p.w))
	jobsBox, logBox := p.jobs.View(), p.ctx.St.Zone("runlog", p.log.View())
	if p.side {
		border := st.SideBorder
		if !p.focusLog {
			border = st.SideBorderFocus
		}
		sep := strings.TrimSuffix(strings.Repeat(" "+border.Render("│")+" \n", p.log.Height()+1), "\n")
		jcol := lipgloss.JoinVertical(lipgloss.Left, jobsTitle, jobsBox)
		lcol := lipgloss.JoinVertical(lipgloss.Left, logHead, logBox)
		return head + "\n" + lipgloss.JoinHorizontal(lipgloss.Top, jcol, sep, lcol)
	}
	return head + "\n" + jobsTitle + "\n" + jobsBox + "\n" + logHead + "\n" + logBox
}

func (p *RunPage) Close() {
	if p.stream != nil {
		p.stream.Close()
		p.stream = nil
	}
}

// approveRun asks for confirmation, then releases a run that waits for
// approval.
func approveRun(ctx *Ctx, repo *store.Repo, run *store.Run) tea.Cmd {
	if run.Status != store.StatusApproval {
		return toast(fmt.Sprintf("run #%d is not waiting for approval", run.Number))
	}
	who := "an outside contributor"
	if run.Actor != "" {
		who = run.Actor
	}
	q := fmt.Sprintf("Run code by %s (%s) on this repository's runners?", who, shortSHA(run.SHA))
	return push(NewConfirm(ctx, q, func() tea.Cmd {
		return do(func() error { return ctx.F.ApproveRun(ctx.Ctx, ctx.User, repo, run) }, fmt.Sprintf("approved #%d", run.Number), refreshCmd)
	}))
}
