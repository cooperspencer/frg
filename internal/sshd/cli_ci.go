package sshd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type ciCmds struct {
	Runs           ciRunsCmd           `cmd:"" help:"List pipeline runs."`
	View           ciViewCmd           `cmd:"" help:"Show the jobs of a run."`
	Logs           ciLogsCmd           `cmd:"" help:"Print (or follow) job logs."`
	Trigger        ciTriggerCmd        `cmd:"" help:"Start a pipeline manually."`
	Approve        ciApproveCmd        `cmd:"" help:"Run a held pull request run from a fork."`
	Cancel         ciCancelCmd         `cmd:"" help:"Cancel a run or a single job."`
	Start          ciStartCmd          `cmd:"" help:"Start a waiting manual or delayed job."`
	Rerun          ciRerunCmd          `cmd:"" help:"Re-run a run."`
	Retry          ciRetryCmd          `cmd:"" help:"Retry one finished job of a run (and its skipped dependents)."`
	Debug          ciDebugCmd          `cmd:"" help:"Attach an interactive debug shell to a running job."`
	Artifact       ciArtifactCmd       `cmd:"" help:"Write an artifact to stdout."`
	ArtifactFiles  ciArtifactFilesCmd  `cmd:"" name:"artifact-files" help:"List files inside an archive artifact, or extract one file to stdout."`
	ArtifactKeep   ciArtifactKeepCmd   `cmd:"" name:"artifact-keep" help:"Preserve (or unpreserve) an artifact from expiration."`
	ArtifactDelete ciArtifactDeleteCmd `cmd:"" name:"artifact-delete" help:"Delete an artifact."`
	Caches         ciCachesCmd         `cmd:"" help:"List shared CI dependency caches for a repository."`
	CacheDelete    ciCacheDeleteCmd    `cmd:"" name:"cache-delete" help:"Delete a shared CI cache entry."`
	CachePurge     ciCachePurgeCmd     `cmd:"" name:"cache-purge" help:"Purge all CI caches and rotate cache scope for a repository."`
	Lint           ciLintCmd           `cmd:"" help:"Validate pipeline files (use '-' as ref to read YAML from stdin)."`
	Plan           ciPlanCmd           `cmd:"" help:"Dry-run a pipeline event and print the resolved execution plan."`
	Schedules      ciSchedulesCmd      `cmd:"" help:"List active scheduled pipelines for a repository."`
	Trends         ciTrendsCmd         `cmd:"" help:"Show historical CI report trends for a repository."`
	Analytics      ciAnalyticsCmd      `cmd:"" help:"Show success rates, durations and runner time of pipelines and jobs."`
	Queue          ciQueueCmd          `cmd:"" help:"Show active and queued CI jobs across visible repositories."`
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
	PR   int64  `name:"pr" placeholder:"N" help:"Only the runs of this pull request, also of its earlier versions."`
	Repo string `arg:"" help:"owner/name"`
}

func (x *ciRunsCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	var runs []*store.Run
	if x.PR != 0 {
		runs, err = c.F.PRRunList(c.Ctx, c.User, r, x.PR, x.N)
	} else {
		runs, err = c.F.Store.Runs(c.Ctx, r.ID, x.N)
	}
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
	if run.CancelReason != "" {
		if run.CancelledBy != "" {
			fmt.Fprintf(c.Out, "cancelled: %s (by %s)\n", run.CancelReason, run.CancelledBy)
		} else {
			fmt.Fprintf(c.Out, "cancelled: %s\n", run.CancelReason)
		}
	}
	if !run.TimeoutAt.IsZero() && !store.IsTerminal(run.Status) {
		fmt.Fprintf(c.Out, "timeout at: %s\n", run.TimeoutAt.UTC().Format(time.RFC3339))
	}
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
	fmt.Fprintln(w, "ID\tSTAGE\tJOB\tNEEDS\tATTEMPT\tSTATUS\tRUNNER\tDURATION\tNOTES")
	for _, j := range jobs {
		attempt := strconv.Itoa(j.Attempt)
		if j.RetryReason != "" {
			attempt += " (" + j.RetryReason + ")"
		}
		if j.Archived {
			attempt += " (previous)"
		}
		status := j.Status
		if j.CancelReq && j.Status == store.StatusRunning {
			status = "cancelling"
		}
		runner := j.Runner
		if runner == "" && j.TriggerJSON != "" {
			if links := children[j.ID]; len(links) > 0 {
				runner = fmt.Sprintf("-> %s #%d (%s)", links[0].Repo, links[0].Number, links[0].Status)
			} else {
				runner = "trigger"
			}
		}
		var notes []string
		if j.Environment != "" {
			notes = append(notes, "env="+j.Environment)
		}
		if j.ResourceGroup != "" {
			notes = append(notes, "lock="+j.ResourceGroup)
		}
		if j.AllowFailure && j.Status == store.StatusFailure {
			notes = append(notes, "allowed_failure")
		}
		if j.FailureReason != "" {
			notes = append(notes, j.FailureReason)
		}
		if store.IsTerminal(j.Status) && j.ExitCode != 0 {
			notes = append(notes, fmt.Sprintf("exit=%d", j.ExitCode))
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.Stage, j.Name, strings.Join(j.Needs, ","), attempt, status, runner, j.Duration(), strings.Join(notes, ", "))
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
	Pipeline string   `short:"p" help:"Pipeline name."`
	Input    []string `short:"i" help:"Pipeline input (name=value); repeatable."`
	Env      []string `short:"e" help:"Pipeline variable override (NAME=value); repeatable."`
	Repo     string   `arg:"" help:"owner/name"`
	Ref      string   `arg:"" optional:"" help:"Branch, tag or commit (default: the default branch)."`
}

func parseKVFlags(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, kv := range pairs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("invalid key=value %q", kv)
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}

func (x *ciTriggerCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	inputs, err := parseKVFlags(x.Input)
	if err != nil {
		return err
	}
	env, err := parseKVFlags(x.Env)
	if err != nil {
		return err
	}
	runs, err := c.F.TriggerManualWithOptions(c.Ctx, c.User, r, x.Ref, x.Pipeline, inputs, env)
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
	Job     *int64 `help:"Cancel only this job ID instead of the entire run."`
	runArgs `embed:""`
}

func (x *ciCancelCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	if x.Job != nil {
		return c.F.CancelJob(c.Ctx, c.User, r, run, *x.Job)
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
	rc, _, err := c.F.OpenArtifact(c.Ctx, a)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(c.Out, rc)
	return err
}

type ciArtifactFilesCmd struct {
	Repo string `arg:"" help:"owner/name"`
	ID   string `arg:"" help:"Artifact ID."`
	Path string `arg:"" optional:"" help:"Optional file path inside the archive to write to stdout."`
}

func (x *ciArtifactFilesCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	id, err := atoi64(x.ID, "artifact id")
	if err != nil {
		return err
	}
	if x.Path != "" {
		_, rc, _, err := c.F.OpenArtifactEntry(c.Ctx, c.User, r, id, x.Path)
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = io.Copy(c.Out, rc)
		return err
	}
	a, entries, err := c.F.BrowseArtifact(c.Ctx, c.User, r, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s (%d bytes, %d entries)\n", a.Name, a.Size, len(entries))
	for _, e := range entries {
		if e.IsDir {
			fmt.Fprintf(c.Out, "d  %10s  %s/\n", "-", e.Path)
		} else {
			fmt.Fprintf(c.Out, "-  %10d  %s\n", e.Size, e.Path)
		}
	}
	return nil
}

type ciArtifactKeepCmd struct {
	Repo   string `arg:"" help:"owner/name"`
	ID     string `arg:"" help:"Artifact ID."`
	Unkeep bool   `help:"Allow the artifact to expire normally again."`
}

func (x *ciArtifactKeepCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := atoi64(x.ID, "artifact id")
	if err != nil {
		return err
	}
	a, err := c.F.SetArtifactKept(c.Ctx, c.User, r, id, !x.Unkeep)
	if err != nil {
		return err
	}
	if a.Kept {
		fmt.Fprintf(c.Out, "kept artifact #%d (%s)\n", a.ID, a.Name)
	} else {
		fmt.Fprintf(c.Out, "unkept artifact #%d (%s)\n", a.ID, a.Name)
	}
	return nil
}

type ciArtifactDeleteCmd struct {
	Repo string `arg:"" help:"owner/name"`
	ID   string `arg:"" help:"Artifact ID."`
}

func (x *ciArtifactDeleteCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := atoi64(x.ID, "artifact id")
	if err != nil {
		return err
	}
	if err := c.F.DeleteArtifact(c.Ctx, c.User, r, id); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "deleted artifact #%d\n", id)
	return nil
}

type ciCachesCmd struct {
	Repo string `arg:"" help:"owner/name"`
}

func (x *ciCachesCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	usage, err := c.F.CacheUsage(c.Ctx, r)
	if err != nil {
		return err
	}
	entries, err := c.F.ListCaches(c.Ctx, c.User, r)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "caches: %d entries, %d bytes", usage.Count, usage.Bytes)
	if usage.Limit > 0 {
		fmt.Fprintf(c.Out, " (limit %d bytes)", usage.Limit)
	}
	fmt.Fprintln(c.Out)
	tw := c.table()
	fmt.Fprintln(tw, "ID\tARCH\tCOMP\tSIZE\tUSED\tKEY")
	for _, ce := range entries {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%s\t%s\n", ce.ID, ce.OSArch, ce.Compression, ce.Size, ce.LastUsedAt.Format(time.RFC3339), ce.CacheKey)
	}
	return tw.Flush()
}

type ciCacheDeleteCmd struct {
	Repo string `arg:"" help:"owner/name"`
	ID   string `arg:"" help:"Cache entry ID."`
}

func (x *ciCacheDeleteCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := atoi64(x.ID, "cache id")
	if err != nil {
		return err
	}
	if err := c.F.DeleteCache(c.Ctx, c.User, r, id); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "deleted cache #%d\n", id)
	return nil
}

type ciCachePurgeCmd struct {
	Repo string `arg:"" help:"owner/name"`
}

func (x *ciCachePurgeCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	n, err := c.F.PurgeRepoCaches(c.Ctx, c.User, r)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "purged %d shared cache entries and rotated cache scope\n", n)
	return nil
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
	if ref == "-" {
		data, err := io.ReadAll(io.LimitReader(c.In, (1<<20)+1))
		if err != nil {
			return err
		}
		p, err := c.F.LintRawPipeline(c.Ctx, c.User, r, data)
		if err != nil {
			fmt.Fprintf(c.Out, "error <stdin>: %v\n", err)
			return fmt.Errorf("1 invalid pipeline file(s)")
		}
		jobs := p.Expand(p.Name)
		fmt.Fprintf(c.Out, "ok    <stdin> (%d job(s) after expansion)\n", len(jobs))
		for _, j := range jobs {
			if needs := j.RunnerNeeds(); needs != "" {
				fmt.Fprintf(c.Out, "      note: %s: %s\n", j.Name, needs)
			}
		}
		c.printWarnings(p.Warnings)
		return nil
	}
	g := c.F.Git(r)
	_, sha, err := c.F.FindRef(c.Ctx, r, ref)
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

type ciPlanCmd struct {
	Event    string   `short:"E" default:"push" help:"Event to simulate (push, pull_request, manual, tag, schedule)."`
	Pipeline string   `short:"p" help:"Filter to a single pipeline file or name."`
	Path     []string `help:"Changed file path for path-filter simulation; repeatable."`
	Input    []string `short:"i" help:"Pipeline input (name=value); repeatable."`
	Env      []string `short:"e" help:"Variable override (NAME=value); repeatable."`
	Repo     string   `arg:"" help:"owner/name"`
	Ref      string   `arg:"" optional:"" help:"Branch, tag or '-' for stdin YAML (default: default branch)."`
}

func (x *ciPlanCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	inputs, err := parseKVFlags(x.Input)
	if err != nil {
		return err
	}
	env, err := parseKVFlags(x.Env)
	if err != nil {
		return err
	}
	req := ci.PlanRequest{
		Event:        x.Event,
		Ref:          x.Ref,
		ChangedFiles: x.Path,
		Inputs:       inputs,
		Env:          env,
		Pipeline:     x.Pipeline,
	}
	ref := x.Ref
	if ref == "-" {
		data, err := io.ReadAll(io.LimitReader(c.In, (1<<20)+1))
		if err != nil {
			return err
		}
		req.YAML = string(data)
		req.Ref = r.DefaultBranch
		ref = r.DefaultBranch
	}
	plans, err := c.F.PlanPipelines(c.Ctx, c.User, r, ref, req)
	if err != nil {
		return err
	}
	if len(plans) == 0 {
		fmt.Fprintln(c.Out, "no pipeline files found")
		return nil
	}
	for _, pl := range plans {
		if pl.Error != "" {
			fmt.Fprintf(c.Out, "error %s: %s\n", pl.File, pl.Error)
			continue
		}
		if !pl.Matched {
			fmt.Fprintf(c.Out, "skip  %s (%s): %s\n", pl.File, pl.Name, pl.SkipReason)
			continue
		}
		fmt.Fprintf(c.Out, "plan  %s (%s): %d job(s)\n", pl.File, pl.Name, len(pl.Jobs))
		w := c.table()
		fmt.Fprintln(w, "DEPTH\tSTAGE\tJOB\tNEEDS\tSTATUS\tRUNNERS\tNOTES")
		for _, j := range pl.Jobs {
			rn := "-"
			if j.Status != store.StatusSkipped && j.Trigger == nil {
				rn = strconv.Itoa(j.EligibleRunners)
			}
			var notes []string
			if j.Reason != "" {
				notes = append(notes, j.Reason)
			}
			if j.RunnerNote != "" {
				notes = append(notes, j.RunnerNote)
			}
			if j.ResourceGroup != "" {
				notes = append(notes, "lock="+j.ResourceGroup)
			}
			if !j.Interruptible {
				notes = append(notes, "non-interruptible")
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", j.Depth, j.Stage, j.Name, strings.Join(j.Needs, ","), j.Status, rn, strings.Join(notes, "; "))
		}
		_ = w.Flush()
	}
	return nil
}

type ciSchedulesCmd struct {
	Repo string `arg:"" help:"owner/name"`
}

func (x *ciSchedulesCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	scheds, err := c.F.RepoSchedules(c.Ctx, c.User, r)
	if err != nil {
		return err
	}
	if len(scheds) == 0 {
		fmt.Fprintln(c.Out, "no scheduled pipelines")
		return nil
	}
	w := c.table()
	fmt.Fprintln(w, "FILE\tCRON\tTIMEZONE\tNEXT RUN")
	for _, sc := range scheds {
		tz := sc.Timezone
		if tz == "" {
			tz = "UTC"
		}
		next := "-"
		if sc.NextAt != nil {
			next = sc.NextAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", sc.File, sc.Cron, tz, next)
	}
	return w.Flush()
}

type ciQueueCmd struct {
	N int `short:"n" name:"limit" default:"50" help:"Maximum number of active jobs to list."`
}

func (x *ciQueueCmd) Run(c *CLI) error {
	items, err := c.F.ActiveQueue(c.Ctx, c.User, x.N)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Fprintln(c.Out, "no active or queued CI jobs")
		return nil
	}
	w := c.table()
	fmt.Fprintln(w, "REPO\tRUN\tID\tSTAGE\tJOB\tSTATUS\tRUNNER\tLABELS")
	for _, it := range items {
		st := it.Job.Status
		if it.Job.CancelReq && st == store.StatusRunning {
			st = "cancelling"
		}
		fmt.Fprintf(w, "%s\t#%d\t%d\t%s\t%s\t%s\t%s\t%s\n", it.Repo, it.RunNumber, it.Job.ID, it.Job.Stage, it.Job.Name, st, it.Job.Runner, strings.Join(it.Job.Labels, ","))
	}
	return w.Flush()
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

type ciAnalyticsCmd struct {
	Repo     string `arg:"" help:"owner/name"`
	Days     int    `short:"d" default:"30" help:"Days up to today (1-365)."`
	Ref      string `help:"Branch filter (e.g. main); leaves out pull requests."`
	Pipeline string `help:"Pipeline name filter."`
}

func (x *ciAnalyticsCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	if x.Days == 0 {
		x.Days = -1 // not the default
	}
	a, err := c.F.PipelineAnalytics(c.Ctx, c.User, r, forge.AnalyticsQuery{Days: x.Days, Ref: x.Ref, Pipeline: x.Pipeline})
	if err != nil {
		return err
	}
	t := a.Total
	if t.Runs == 0 {
		fmt.Fprintln(c.Out, "no pipeline finished in that time")
		return nil
	}
	fmt.Fprintf(c.Out, "%d runs in %d day(s): %d passed, %d failed, %d cancelled\n", t.Runs, a.Days, t.Passed, t.Failed, t.Cancelled)
	if a.Truncated {
		fmt.Fprintf(c.Out, "there are more: only the newest count, back to %s\n", ts(a.Since))
	}
	fmt.Fprintln(c.Out)
	w := c.table()
	fmt.Fprintln(w, "PIPELINE\tRUNS\tSUCCESS\tMEDIAN\tP95\tWAIT\tRUNNER TIME")
	row := func(name string, s forge.RunStats) {
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n", name, s.Runs, s.SuccessRate(), forge.SecondsText(s.Median),
			forge.SecondsText(s.P95), forge.SecondsText(s.Wait), forge.SecondsText(&s.RunnerSeconds))
	}
	for _, p := range a.Pipelines {
		row(p.Name, p.RunStats)
	}
	if len(a.Pipelines) > 1 {
		row("(all)", t)
	}
	if err := w.Flush(); err != nil || len(a.Jobs) == 0 {
		return err
	}
	fmt.Fprintln(c.Out)
	w = c.table()
	fmt.Fprintln(w, "JOB\tATTEMPTS\tFAILED\tFLAKY\tMEDIAN\tP95\tRUNNER TIME")
	for _, j := range a.Jobs {
		fmt.Fprintf(w, "%s / %s\t%d\t%s\t%d\t%s\t%s\t%s\n", j.Pipeline, j.Name, j.Attempts, j.FailureRate(), j.Flaky,
			forge.SecondsText(j.Median), forge.SecondsText(j.P95), forge.SecondsText(&j.RunnerSeconds))
	}
	return w.Flush()
}

type ciTrendsCmd struct {
	Repo     string `arg:"" help:"owner/name"`
	Ref      string `help:"Branch filter (e.g. main)."`
	Pipeline string `help:"Pipeline name filter."`
	N        int    `short:"n" name:"limit" default:"20" help:"Number of runs."`
}

func (x *ciTrendsCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	trends, err := c.F.ReportTrends(c.Ctx, c.User, r, x.Ref, x.Pipeline, x.N)
	if err != nil {
		return err
	}
	if len(trends) == 0 {
		fmt.Fprintln(c.Out, "no report trends recorded yet")
		return nil
	}
	w := c.table()
	fmt.Fprintln(w, "RUN\tPIPELINE\tREF\tTESTS\tFAILED\tCOVERAGE\tCRIT/HIGH\tSECRETS\tSBOM\tWHEN")
	for _, t := range trends {
		cov := "-"
		if pct, ok := t.Coverage(); ok {
			cov = fmt.Sprintf("%.1f%%", pct)
		}
		fmt.Fprintf(w, "#%d\t%s\t%s\t%d\t%d\t%s\t%d/%d\t%d\t%d\t%s\n",
			t.RunNumber, t.Pipeline, strings.TrimPrefix(t.Ref, "refs/heads/"),
			t.Tests, t.Failed, cov, t.VulnCritical, t.VulnHigh, t.Secrets, t.SBOMComponents, ts(t.CreatedAt))
	}
	return w.Flush()
}
