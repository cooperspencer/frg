package tui

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func runPage(t testing.TB) (*forge.Forge, *store.User, *RunPage, *store.Job) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	owner, _ := f.Store.CreateUser(ctx, "owner", false, false)
	u, _ := f.Store.CreateUser(ctx, "writer", false, false)
	r, err := f.CreateRepo(ctx, owner, "owner", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, u.ID, "write"); err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "ci"}, 0, []store.NewJob{{Key: "build", Name: "build", Spec: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	jobs, _ := f.Store.Jobs(ctx, run.ID)
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	p := NewRunPage(&Ctx{F: f, User: u, St: st, Ctx: ctx}, r, run)
	t.Cleanup(p.Close)
	p.SetSize(120, 20)
	return f, u, p, jobs[0]
}

func lines(from, to int) []byte {
	var b bytes.Buffer
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, "line %06d of the output of a job, as long as they usually are\n", i)
	}
	return b.Bytes()
}

// TestRunPageLog: a page keeps the end of a log, stays where the reader
// scrolled to, and shows a new attempt.
func TestRunPageLog(t *testing.T) {
	t.Parallel()

	f, u, p, j := runPage(t)
	ctx := context.Background()
	view := func() string { return ansi.Strip(p.log.View()) }
	next := func(cmd tea.Cmd) tea.Cmd {
		t.Helper()
		_, cmd = p.Update(cmd())
		return cmd
	}
	cmd := p.Init()
	f.Logs.Append(j.ID, lines(0, 100))
	cmd = next(cmd)
	if v := view(); !strings.Contains(v, "line 000099") {
		t.Fatalf("new output: %s", v)
	}

	// scrolled up a bit, to a line that stays
	p.follow = false
	f.Logs.Append(j.ID, lines(100, 19000))
	for p.logBuf.Len() < len(lines(0, 19000)) {
		cmd = next(cmd)
	}
	p.log.SetYOffset(15000)
	if v := view(); !strings.HasPrefix(v, "line 015000") {
		t.Fatalf("scrolled to: %s", v)
	}
	for i := 19000; !p.logCut; i += 1000 {
		f.Logs.Append(j.ID, lines(i, i+1000))
		cmd = next(cmd)
	}
	if v := view(); !strings.HasPrefix(v, "line 015000") {
		t.Errorf("after dropping old output: %s", v)
	}
	if n := p.logBuf.Len(); n > maxLogShown*5/4 {
		t.Errorf("keeps %d bytes", n)
	}
	p.log.GotoTop()
	if v := view(); !strings.HasPrefix(v, "Only the end") {
		t.Errorf("top: %s", v)
	}

	// opened again: starts at a whole line of the end
	p.follow = true
	cmd = p.subscribe()
	if v := p.logBuf.String(); !p.logCut || !strings.HasPrefix(v, "line 0") || len(v) > maxLogShown {
		t.Errorf("opened again: %v, %d bytes, %.20q", p.logCut, len(v), v)
	}

	// another attempt
	if err := f.CancelRun(ctx, u, p.repo, p.run); err != nil {
		t.Fatal(err)
	}
	if err := f.RerunRun(ctx, u, p.repo, p.run, false); err != nil {
		t.Fatal(err)
	}
	if _, next := p.Update(tickMsg{}); next != nil { // the event got lost
		p.Update(cmd()) // of the old attempt: ignored
		cmd = next
	} else {
		t.Fatal("still shows the old attempt")
	}
	if p.logCut || p.logBuf.Len() > 0 {
		t.Errorf("old output after a rerun: %d bytes", p.logBuf.Len())
	}
	if p.jobID == j.ID {
		t.Fatal("new attempt reused old job ID")
	}
	f.Logs.Append(p.jobID, []byte("second attempt\n"))
	cmd = next(cmd)
	if v := view(); !strings.HasPrefix(v, "second attempt") {
		t.Errorf("new attempt: %s", v)
	}

	// not a collaborator any more
	if err := f.Store.RemoveCollaborator(ctx, p.repo.ID, u.ID); err != nil {
		t.Fatal(err)
	}
	f.CI.Advance(ctx, p.run.ID)
	if next(cmd) != nil {
		t.Error("still reads")
	}
	if v := view(); strings.Contains(v, "attempt") || !strings.Contains(v, "not found") {
		t.Errorf("without access: %s", v)
	}
}

func BenchmarkRunPageLog(b *testing.B) {
	f, _, p, j := runPage(b)
	f.Logs.Append(j.ID, lines(0, 16000)) // 1 MB
	p.Init()
	for b.Loop() {
		p.renderLog()
	}
}

func TestRunPageStartManualJob(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	owner, _ := f.Store.CreateUser(ctx, "owner", false, false)
	u, _ := f.Store.CreateUser(ctx, "writer", false, false)
	r, err := f.CreateRepo(ctx, owner, "owner", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, u.ID, "write"); err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "ci"}, 0, []store.NewJob{
		{Key: "deploy", Name: "deploy", Spec: `{"when":"manual"}`, Blocked: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	p := NewRunPage(&Ctx{F: f, User: u, St: st, Ctx: ctx}, r, run)
	t.Cleanup(p.Close)
	p.SetSize(140, 20)
	p.Init()
	if v := ansi.Strip(p.View()); !strings.Contains(v, "manual") || !strings.Contains(v, "Waiting for a writer") {
		t.Fatalf("manual view:\n%s", v)
	}
	_, cmd := p.Update(tea.KeyPressMsg{Code: 'm', Text: "m"})
	if cmd == nil {
		t.Fatal("m key returned nil cmd")
	}
	cmd()
	jobs, err := f.Store.Jobs(ctx, run.ID)
	if err != nil || len(jobs) != 1 || jobs[0].Status != store.StatusQueued || jobs[0].ManualBy != "writer" {
		t.Fatalf("after pressing m: %+v %v", jobs, err)
	}
	p.reload()
	if v := ansi.Strip(p.View()); !strings.Contains(v, "started by writer") {
		t.Fatalf("started view missing starter:\n%s", v)
	}
}

func TestRunPageDeploymentApprovalAndRejection(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	admin, err := f.Store.CreateUser(ctx, "admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	approver, err := f.Store.CreateUser(ctx, "approver", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, approver.ID, "write"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.SetEnvironment(ctx, admin, r, store.Environment{
		Name:      "production",
		Refs:      []string{"refs/heads/main"},
		Approvers: []string{"approver"},
	}); err != nil {
		t.Fatal(err)
	}
	run, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "deploy", Ref: "refs/heads/main", SHA: "abc12345"}, admin.ID, []store.NewJob{
		{Key: "deploy", Name: "deploy", Spec: `{"environment":"production"}`, Blocked: true, Environment: "production"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	p := NewRunPage(&Ctx{F: f, User: approver, St: st, Ctx: ctx}, r, run)
	t.Cleanup(p.Close)
	p.SetSize(140, 20)
	p.Init()
	v := ansi.Strip(p.View())
	if !strings.Contains(v, "[production]") || !strings.Contains(v, "Waiting for deployment approval for production") {
		t.Fatalf("review view:\n%s", v)
	}
	// Press A -> confirm dialog -> confirm approves the deployment.
	_, cmd := p.Update(tea.KeyPressMsg{Code: 'A', Text: "A"})
	if cmd == nil {
		t.Fatal("A key returned nil cmd")
	}
	pm, ok := cmd().(pushMsg)
	if !ok {
		t.Fatalf("expected pushMsg for confirm dialog")
	}
	cp, ok := pm.p.(*ConfirmPage)
	if !ok {
		t.Fatalf("expected *ConfirmPage, got %T", pm.p)
	}
	cp.onYes()()
	jobs, err := f.Store.Jobs(ctx, run.ID)
	if err != nil || len(jobs) != 1 || jobs[0].Status != store.StatusQueued || jobs[0].ApprovedBy != "approver" {
		t.Fatalf("after approving: %+v %v", jobs, err)
	}
	p.reload()
	if v := ansi.Strip(p.View()); !strings.Contains(v, "approved by approver") {
		t.Fatalf("approved view missing approver:\n%s", v)
	}

	// Second run: press x -> reject form -> rejects deployment.
	run2, err := f.Store.CreateRun(ctx, &store.Run{RepoID: r.ID, Pipeline: "deploy", Ref: "refs/heads/main", SHA: "def67890"}, admin.ID, []store.NewJob{
		{Key: "deploy", Name: "deploy", Spec: `{"environment":"production"}`, Blocked: true, Environment: "production"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CI.Advance(ctx, run2.ID); err != nil {
		t.Fatal(err)
	}
	p2 := NewRunPage(&Ctx{F: f, User: approver, St: st, Ctx: ctx}, r, run2)
	t.Cleanup(p2.Close)
	p2.SetSize(140, 20)
	p2.Init()
	_, xcmd := p2.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	if xcmd == nil {
		t.Fatal("x key returned nil cmd")
	}
	xpm, ok := xcmd().(pushMsg)
	if !ok {
		t.Fatalf("expected pushMsg for reject form")
	}
	fp, ok := xpm.p.(*FormPage)
	if !ok {
		t.Fatalf("expected *FormPage, got %T", xpm.p)
	}
	if _, err := fp.submit(map[string]string{"Reason": "not ready"}); err != nil {
		t.Fatalf("reject submit: %v", err)
	}
	jobs2, _ := f.Store.Jobs(ctx, run2.ID)
	if len(jobs2) != 1 || jobs2[0].Status != store.StatusCancelled {
		t.Fatalf("after rejecting: %+v", jobs2)
	}
}
