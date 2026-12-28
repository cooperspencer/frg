package sshd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type ciCmds struct {
	Runs     ciRunsCmd     `cmd:"" help:"List pipeline runs."`
	View     ciViewCmd     `cmd:"" help:"Show the jobs of a run."`
	Logs     ciLogsCmd     `cmd:"" help:"Print (or follow) job logs."`
	Trigger  ciTriggerCmd  `cmd:"" help:"Start a pipeline manually."`
	Approve  ciApproveCmd  `cmd:"" help:"Run a held pull request run from a fork."`
	Cancel   ciCancelCmd   `cmd:"" help:"Cancel a run."`
	Start    ciStartCmd    `cmd:"" help:"Start a waiting manual or delayed job."`
	Rerun    ciRerunCmd    `cmd:"" help:"Re-run a run."`
	Retry    ciRetryCmd    `cmd:"" help:"Retry one finished job of a run (and its skipped dependents)."`
	Debug    ciDebugCmd    `cmd:"" help:"Attach an interactive debug shell to a running job."`
	Artifact ciArtifactCmd `cmd:"" help:"Write an artifact to stdout."`
	Lint     ciLintCmd     `cmd:"" help:"Validate pipeline files."`
}

type secretCmds struct {
	List secretListCmd `cmd:"" help:"List CI secret names (of a repository, or a user's/organization's inherited ones)."`
	Set  secretSetCmd  `cmd:"" help:"Set a secret (the value is read from stdin if omitted)."`
	Rm   secretRmCmd   `cmd:"" help:"Delete a secret."`

	Protect   secretProtectCmd   `cmd:"" help:"Give a secret only to runs on protected branches and tags."`
	Unprotect secretUnprotectCmd `cmd:"" help:"Give a secret to runs on every branch and tag again."`
}

type runArgs struct {
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:"" name:"run" help:"Run number."`
}

type ciRunsCmd struct {
	N    int    `short:"n" name:"limit" default:"20" help:"Number of runs."`
	Repo string `arg:"" help:"owner/name"`
}

func (x *ciRunsCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	runs, err := c.F.Store.Runs(c.Ctx, r.ID, x.N)
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "RUN\tSTATUS\tPIPELINE\tTRIGGER\tREF\tSHA\tDURATION\tCREATED")
	for _, run := range runs {
		fmt.Fprintf(w, "#%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", run.Number, run.Status, run.Pipeline, run.Trigger, run.Ref, short(run.SHA, 8), run.Duration(), ts(run.CreatedAt))
	}
	return w.Flush()
}

type ciViewCmd struct {
	runArgs `embed:""`
}

func (x *ciViewCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s #%d: %s (%s %s @ %s)\n", run.Pipeline, run.Number, run.Status, run.Trigger, run.Ref, short(run.SHA, 8))
	if parent := c.F.ParentRunLink(c.Ctx, c.User, run); parent != nil {
		fmt.Fprintf(c.Out, "parent: %s #%d (%s, %s)\n", parent.Repo, parent.Number, parent.Pipeline, parent.Status)
	}
	if run.Error != "" {
		if run.File != "" {
			fmt.Fprintf(c.Out, "error (%s): %s\n", run.File, run.Error)
		} else {
			fmt.Fprintf(c.Out, "error: %s\n", run.Error)
		}
	}
	c.printWarnings(run.Warnings)
	jobs, err := c.F.Store.JobHistory(c.Ctx, run.ID)
	if err != nil {
		return err
	}
	children := c.F.ChildRunLinks(c.Ctx, c.User, jobs)
	w := c.table()
	fmt.Fprintln(w, "ID\tJOB\tENV\tATTEMPT\tSTATUS\tRUNNER\tDURATION")
	for _, j := range jobs {
		attempt := strconv.Itoa(j.Attempt)
		if j.RetryReason != "" {
			attempt += " (" + j.RetryReason + ")"
		}
		if j.Archived {
			attempt += " (previous)"
		}
		runner := j.Runner
		if runner == "" && j.TriggerJSON != "" {
			if links := children[j.ID]; len(links) > 0 {
				runner = fmt.Sprintf("-> %s #%d (%s)", links[0].Repo, links[0].Number, links[0].Status)
			} else {
				runner = "trigger"
			}
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.Name, j.Environment, attempt, j.Status, runner, j.Duration())
	}
	if err := w.Flush(); err != nil {
		return err
	}
	artifacts, err := c.F.Store.RunArtifacts(c.Ctx, run.ID)
	if err != nil {
		return err
	}
	for _, a := range artifacts {
		fmt.Fprintf(c.Out, "Artifact %d (job %d, attempt %d): %s (%d bytes)\n", a.ID, a.JobID, a.Attempt, a.Name, a.Size)
	}
	waiting := c.F.WaitingFor(c.Ctx, r, run, jobs)
	for _, j := range jobs {
		for _, ch := range children[j.ID] {
			fmt.Fprintf(c.Out, "%s (#%d): triggered %s #%d (%s, %s)\n", j.Name, j.ID, ch.Repo, ch.Number, ch.Pipeline, ch.Status)
		}
		if j.ManualBy != "" {
			fmt.Fprintf(c.Out, "%s (#%d): started by %s\n", j.Name, j.ID, j.ManualBy)
		}
		if j.Environment != "" && j.ApprovedBy != "" {
			fmt.Fprintf(c.Out, "%s (#%d): environment %s approved by %s\n", j.Name, j.ID, j.Environment, j.ApprovedBy)
		}
		if s := waiting[j.ID]; s != "" {
			fmt.Fprintf(c.Out, "%s: %s\n", j.Name, s)
		}
	}
	if reports, err := c.F.RunReports(c.Ctx, c.User, r, run); err == nil {
		for _, rep := range reports {
			fmt.Fprintf(c.Out, "\nreport %s: %s\n", rep.Job, rep.Summary())
			c.printReportDetails(rep, "  ")
		}
	}
	return nil
}

func (c *CLI) printReportDetails(rep *forge.JobReport, indent string) {
	for _, f := range rep.Failures {
		if f.Message != "" {
			fmt.Fprintf(c.Out, "%sFAIL %s: %s\n", indent, f.Title(), f.Message)
		} else {
			fmt.Fprintf(c.Out, "%sFAIL %s\n", indent, f.Title())
		}
	}
	if more := rep.Failed - len(rep.Failures); more > 0 {
		fmt.Fprintf(c.Out, "%s... and %d more failed test(s)\n", indent, more)
	}
	if rep.Security != nil {
		for _, f := range rep.Security.Findings {
			fmt.Fprintf(c.Out, "%s%s\n", indent, f.Headline())
		}
		if more := rep.Security.MoreFindings(); more > 0 {
			fmt.Fprintf(c.Out, "%s... and %d more security finding(s)\n", indent, more)
		}
	}
	for _, prob := range rep.Problems {
		fmt.Fprintf(c.Out, "%snote: %s\n", indent, prob)
	}
}

func (c *CLI) printWarnings(ws []string) {
	if len(ws) == 0 {
		return
	}
	fmt.Fprintln(c.Out, "warning:", ci.WarningNote)
	for _, w := range ws {
		fmt.Fprintln(c.Out, "  "+w)
	}
}

type ciLogsCmd struct {
	Follow  bool `short:"f" help:"Follow the logs until the jobs finish."`
	Attempt int  `help:"Read the log of this attempt number (optional; you can also pass a previous attempt's job ID)."`
	runArgs `embed:""`
	Job     string `arg:"" optional:"" help:"Only this job (key, name or id)."`
}

func (x *ciLogsCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	jobs, err := c.F.Store.JobHistory(c.Ctx, run.ID)
	if err != nil {
		return err
	}
	var sel []*store.Job
	for _, j := range jobs {
		if x.Attempt > 0 {
			if j.Attempt == x.Attempt && (x.Job == "" || x.Job == j.Key || x.Job == j.Name || x.Job == strconv.FormatInt(j.ID, 10)) {
				sel = append(sel, j)
			}
			continue
		}
		if (!j.Archived && (x.Job == "" || x.Job == j.Key || x.Job == j.Name)) || (x.Job != "" && x.Job == strconv.FormatInt(j.ID, 10)) {
			sel = append(sel, j)
		}
	}
	if len(sel) == 0 {
		return fmt.Errorf("no matching job")
	}
	for _, j := range sel {
		if len(sel) > 1 {
			fmt.Fprintf(c.Out, "\n===== %s =====\n", j.Name)
		}
		n, err := c.writeLog(r, j, x.Follow)
		if err != nil {
			return err
		}
		if note := c.F.LogNote(r, run); note != "" && n == 0 && j.StartedAt.Unix() > 0 {
			fmt.Fprintln(c.Err, note)
		}
	}
	return nil
}

func (c *CLI) writeLog(r *store.Repo, j *store.Job, follow bool) (int64, error) {
	if !follow {
		b, err := c.F.Logs.Read(j.ID)
		if err != nil {
			return 0, err
		}
		n, err := c.Out.Write(b)
		return int64(n), err
	}
	opt := forge.LogOptions{User: func(ctx context.Context) (*store.User, error) {
		if c.User == nil || c.Local {
			return c.User, nil
		}
		return c.F.SessionUser(ctx, c.User.ID, c.PubKey, (*store.SSHKey).AllowsCLI)
	}}
	if c.Local {
		opt.Poll = time.Second
	}
	st, err := c.F.FollowLog(c.Ctx, r, j, opt)
	if err != nil {
		return 0, err
	}
	defer st.Close()
	return io.Copy(c.Out, st)
}

type ciTriggerCmd struct {
	Pipeline string `short:"p" help:"Pipeline name."`
	Repo     string `arg:"" help:"owner/name"`
	Ref      string `arg:"" optional:"" help:"Branch, tag or commit (default: the default branch)."`
}

func (x *ciTriggerCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	runs, err := c.F.TriggerManual(c.Ctx, c.User, r, x.Ref, x.Pipeline)
	if err != nil {
		return err
	}
	for _, run := range runs {
		fmt.Fprintf(c.Out, "started %s #%d\n", run.Pipeline, run.Number)
	}
	return nil
}

type ciApproveCmd struct {
	runArgs `embed:""`
}

func (x *ciApproveCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	if err := c.F.ApproveRun(c.Ctx, c.User, r, run); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "approved %s #%d (%s); it will run without secrets\n", run.Pipeline, run.Number, short(run.SHA, 8))
	return nil
}

type ciCancelCmd struct {
	runArgs `embed:""`
}

func (x *ciCancelCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	return c.F.CancelRun(c.Ctx, c.User, r, run)
}

type ciStartCmd struct {
	runArgs `embed:""`
	Job     string `arg:"" help:"The waiting manual or delayed job to start (key, name or id)."`
}

func (x *ciStartCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	jobs, err := c.F.Store.Jobs(c.Ctx, run.ID)
	if err != nil {
		return err
	}
	var sel []*store.Job
	for _, j := range jobs {
		if x.Job == j.Key || x.Job == j.Name || x.Job == strconv.FormatInt(j.ID, 10) {
			sel = append(sel, j)
		}
	}
	if len(sel) == 0 {
		return fmt.Errorf("no matching current job")
	}
	if len(sel) > 1 {
		return fmt.Errorf("%q matches %d jobs: pass the job id from ci view", x.Job, len(sel))
	}
	j, err := c.F.StartJob(c.Ctx, c.User, r, run, sel[0].ID)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s (#%d): %s\n", j.Name, j.ID, j.Status)
	return nil
}

type ciRerunCmd struct {
	Failed  bool   `help:"Only the failed jobs."`
	Job     *int64 `help:"Retry only this job ID."`
	runArgs `embed:""`
}

func (x *ciRerunCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	if x.Job != nil {
		if x.Failed {
			return fmt.Errorf("choose --job or --failed")
		}
		nj, err := c.F.RetryJob(c.Ctx, c.User, r, run, *x.Job)
		if err != nil {
			return err
		}
		fmt.Fprintf(c.Out, "%s: attempt %d (#%d) %s\n", nj.Name, nj.Attempt, nj.ID, nj.Status)
		return nil
	}
	return c.F.RerunRun(c.Ctx, c.User, r, run, x.Failed)
}

type ciRetryCmd struct {
	runArgs `embed:""`
	Job     string `arg:"" help:"The job to retry (key, name or id)."`
}

func (x *ciRetryCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	jobs, err := c.F.Store.Jobs(c.Ctx, run.ID)
	if err != nil {
		return err
	}
	var sel []*store.Job
	for _, j := range jobs {
		if x.Job == j.Key || x.Job == j.Name || x.Job == strconv.FormatInt(j.ID, 10) {
			sel = append(sel, j)
		}
	}
	if len(sel) == 0 {
		return fmt.Errorf("no matching current job")
	}
	if len(sel) > 1 {
		return fmt.Errorf("%q matches %d jobs: pass the job id from ci view", x.Job, len(sel))
	}
	nj, err := c.F.RetryJob(c.Ctx, c.User, r, run, sel[0].ID)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s: attempt %d (#%d) %s\n", nj.Name, nj.Attempt, nj.ID, nj.Status)
	return nil
}

type ciDebugCmd struct {
	runArgs `embed:""`
	Job     string `arg:"" help:"The running job to attach to (key, name or id)."`
}

func (x *ciDebugCmd) Run(c *CLI) error {
	if c.Local {
		return fmt.Errorf("ci debug must be run over SSH against a running server")
	}
	if err := c.needUser(); err != nil {
		return err
	}
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	jobs, err := c.F.Store.Jobs(c.Ctx, run.ID)
	if err != nil {
		return err
	}
	var sel []*store.Job
	for _, j := range jobs {
		if x.Job == j.Key || x.Job == j.Name || x.Job == strconv.FormatInt(j.ID, 10) {
			sel = append(sel, j)
		}
	}
	if len(sel) == 0 {
		return fmt.Errorf("no matching current job")
	}
	if len(sel) > 1 {
		return fmt.Errorf("%q matches %d jobs: pass the job id from ci view", x.Job, len(sel))
	}
	sess, err := c.F.StartJobDebug(c.Ctx, c.User, r, run, sel[0].ID, forge.DebugOptions{
		PTY:  c.PTY,
		Term: c.Term,
		Cols: c.Cols,
		Rows: c.Rows,
	})
	if err != nil {
		return err
	}
	defer sess.Close()

	var winCh chan forge.WindowSize
	if c.WinCh != nil {
		winCh = make(chan forge.WindowSize, 4)
		winCtx, stopWin := context.WithCancel(c.Ctx)
		defer stopWin()
		go func() {
			defer close(winCh)
			for {
				select {
				case <-winCtx.Done():
					return
				case w, ok := <-c.WinCh:
					if !ok {
						return
					}
					select {
					case winCh <- forge.WindowSize{Cols: w.Width, Rows: w.Height}:
					case <-winCtx.Done():
						return
					}
				}
			}
		}()
	}

	code, err := sess.Run(c.Ctx, c.In, c.Out, winCh)
	if err != nil {
		return err
	}
	if code != 0 {
		return exitCodeError{code: code}
	}
	return nil
}

type ciArtifactCmd struct {
	Repo string `arg:"" help:"owner/name"`
	ID   string `arg:"" name:"artifact-id"`
}

func (x *ciArtifactCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	id, err := atoi64(x.ID, "artifact id")
	if err != nil {
		return err
	}
	a, err := c.F.Store.ArtifactByID(c.Ctx, id)
	if err != nil {
		return err
	}
	j, err := c.F.Store.JobByID(c.Ctx, a.JobID)
	if err != nil {
		return err
	}
	run, err := c.F.Store.RunByID(c.Ctx, j.RunID)
	if err != nil || run.RepoID != r.ID {
		return store.ErrNotFound
	}
	f, err := os.Open(c.F.ArtifactPath(a))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(c.Out, f)
	return err
}

type ciLintCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Ref  string `arg:"" optional:""`
}

func (x *ciLintCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	ref := x.Ref
	if ref == "" {
		ref = r.DefaultBranch
	}
	g := c.F.Git(r)
	sha, err := g.ResolveRef(c.Ctx, ref)
	if err != nil {
		return err
	}
	pipes, errs := c.F.CI.LintPipelines(c.Ctx, g, sha)
	for _, f := range slices.Sorted(maps.Keys(pipes)) {
		p := pipes[f]
		jobs := p.Expand("")
		fmt.Fprintf(c.Out, "ok    %s (%d job(s) after matrix expansion)\n", f, len(jobs))
		for _, j := range jobs {
			if len(p.Include) > 0 {
				if j.Trigger != nil {
					target := j.Trigger.Include
					if target == "" {
						target = j.Trigger.Project
					}
					fmt.Fprintf(c.Out, "      %s (trigger: %s)\n", j.Name, target)
				} else {
					fmt.Fprintf(c.Out, "      %s (%s)\n", j.Name, j.Image)
				}
			}
			if needs := j.RunnerNeeds(); needs != "" {
				fmt.Fprintf(c.Out, "      note: %s: %s\n", j.Name, needs)
			}
		}
		c.printWarnings(p.Warnings)
	}
	for _, f := range slices.Sorted(maps.Keys(errs)) {
		fmt.Fprintf(c.Out, "error %s: %v\n", f, errs[f])
	}
	if len(pipes)+len(errs) == 0 {
		fmt.Fprintln(c.Out, "no pipeline files found (.frg.yml or .frg/pipelines/*.yml)")
	}
	if len(errs) > 0 {
		return fmt.Errorf("%d invalid pipeline file(s)", len(errs))
	}
	return nil
}

// ---------------------------------------------------------------- secrets

// secretTarget resolves "owner/name" to a repository or a bare "owner" to a
// user or organization whose secrets all its repositories inherit.
func (c *CLI) secretTarget(arg string) (*store.Repo, *store.User, error) {
	if err := c.needUser(); err != nil {
		return nil, nil, err
	}
	if strings.Contains(arg, "/") {
		r, err := c.repo(arg, store.AccessAdmin)
		return r, nil, err
	}
	o, err := c.F.Store.UserByName(c.Ctx, arg)
	if err != nil {
		return nil, nil, fmt.Errorf("no user or organization %q", arg)
	}
	return nil, o, nil
}

type secretListCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
}

func (x *secretListCmd) Run(c *CLI) error {
	r, o, err := c.secretTarget(x.Target)
	if err != nil {
		return err
	}
	var ss []forge.SecretInfo
	if r != nil {
		ss, err = c.F.RepoSecrets(c.Ctx, c.User, r)
	} else {
		ss, err = c.F.OwnerSecrets(c.Ctx, c.User, o)
	}
	if err != nil {
		return err
	}
	for _, s := range ss {
		from := ""
		if s.Protected {
			from = "\tprotected"
		}
		if s.Owner != "" {
			from += "\tinherited from " + s.Owner
			if s.Overridden {
				from += " (overridden by repo)"
			}
		}
		fmt.Fprintf(c.Out, "%s\t(updated %s)%s\n", s.Name, ts(s.UpdatedAt), from)
	}
	if r != nil && slices.ContainsFunc(ss, func(s forge.SecretInfo) bool { return s.Protected }) {
		return c.secretRefs(r)
	}
	return nil
}

// secretRefs tells where a repository's protected secrets go, and what to do
// if that is nowhere.
func (c *CLI) secretRefs(r *store.Repo) error {
	refs, err := c.F.SecretRefs(c.Ctx, c.User, r)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		fmt.Fprintln(c.Out, "no run gets the protected secrets yet: "+forge.NoSecretRefs)
		return nil
	}
	fmt.Fprintln(c.Out, "runs that get the protected secrets: "+strings.Join(refs, ", "))
	return nil
}

type secretSetCmd struct {
	Target string   `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	Name   string   `arg:""`
	Value  []string `arg:"" optional:"" help:"The value (default: read from stdin, which keeps it out of shell history)."`

	Protected *bool `negatable:"" help:"Only for runs on protected branches and tags (default: as before; no for a new secret)."`
}

func (x *secretSetCmd) Run(c *CLI) error {
	r, o, err := c.secretTarget(x.Target)
	if err != nil {
		return err
	}
	var val string
	if len(x.Value) > 0 {
		val = strings.Join(x.Value, " ")
	} else {
		b, err := io.ReadAll(io.LimitReader(c.In, 64<<10+1))
		if err != nil {
			return err
		}
		val = strings.TrimRight(string(b), "\r\n")
	}
	if r != nil {
		err = c.F.SetRepoSecret(c.Ctx, c.User, r, x.Name, val, x.Protected)
	} else {
		err = c.F.SetOwnerSecret(c.Ctx, c.User, o, x.Name, val, x.Protected)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Out, "secret", strings.ToUpper(x.Name), "saved")
	if r != nil && x.Protected != nil && *x.Protected {
		return c.secretRefs(r)
	}
	return nil
}

type secretProtectCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	Name   string `arg:""`
}

func (x *secretProtectCmd) Run(c *CLI) error { return c.protectSecret(x.Target, x.Name, true) }

type secretUnprotectCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	Name   string `arg:""`
}

func (x *secretUnprotectCmd) Run(c *CLI) error { return c.protectSecret(x.Target, x.Name, false) }

func (c *CLI) protectSecret(target, name string, on bool) error {
	r, o, err := c.secretTarget(target)
	if err != nil {
		return err
	}
	if r == nil {
		return c.F.ProtectOwnerSecret(c.Ctx, c.User, o, name, on)
	}
	if err := c.F.ProtectRepoSecret(c.Ctx, c.User, r, name, on); err != nil || !on {
		return err
	}
	return c.secretRefs(r)
}

type secretRmCmd struct {
	Target string `arg:"" placeholder:"owner/name|owner" help:"A repository, or a user or organization."`
	Name   string `arg:""`
}

func (x *secretRmCmd) Run(c *CLI) error {
	r, o, err := c.secretTarget(x.Target)
	if err != nil {
		return err
	}
	if r != nil {
		return c.F.DeleteRepoSecret(c.Ctx, c.User, r, x.Name)
	}
	return c.F.DeleteOwnerSecret(c.Ctx, c.User, o, x.Name)
}
