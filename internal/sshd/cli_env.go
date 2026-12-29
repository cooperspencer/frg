package sshd

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type envCmds struct {
	List        envListCmd        `cmd:"" help:"List deployment environments of a repository."`
	Set         envSetCmd         `cmd:"" help:"Create or update a deployment environment (repo admin)."`
	Rm          envRmCmd          `cmd:"" help:"Delete a deployment environment and its secrets (repo admin)."`
	Stop        envStopCmd        `cmd:"" help:"Stop an active environment and trigger its on_stop cleanup job."`
	Lock        envLockCmd        `cmd:"" help:"Lock an environment to freeze new deployments (repo admin)."`
	Unlock      envUnlockCmd      `cmd:"" help:"Unlock an environment to resume deployments (repo admin)."`
	Var         envVarCmds        `cmd:"" help:"Manage environment-scoped plaintext variables."`
	Secret      envSecretCmds     `cmd:"" help:"Manage environment-scoped CI secrets (repo admin)."`
	Deployments envDeploymentsCmd `cmd:"" help:"List deployment history."`
	Audit       envAuditCmd       `cmd:"" help:"List structured deployment audit log."`
	Approve     envApproveCmd     `cmd:"" help:"Approve a deployment job waiting for review."`
	Reject      envRejectCmd      `cmd:"" help:"Reject a deployment job waiting for review."`
	Rollback    envRollbackCmd    `cmd:"" help:"Roll back an environment to a previous successful deployment."`
}

type envVarCmds struct {
	List envVarListCmd `cmd:"" help:"List variables scoped to an environment."`
	Set  envVarSetCmd  `cmd:"" help:"Set an environment variable (repo admin)."`
	Rm   envVarRmCmd   `cmd:"" help:"Delete an environment variable (repo admin)."`
}

type envSecretCmds struct {
	List envSecretListCmd `cmd:"" help:"List secret names scoped to an environment."`
	Set  envSecretSetCmd  `cmd:"" help:"Set an environment secret (reads value from stdin if omitted)."`
	Rm   envSecretRmCmd   `cmd:"" help:"Delete an environment secret."`
}

type envListCmd struct {
	Repo string `arg:"" help:"owner/name"`
}

func (x *envListCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	envs, err := c.F.Environments(c.Ctx, c.User, r)
	if err != nil {
		return err
	}
	if len(envs) == 0 {
		fmt.Fprintln(c.Out, "no deployment environments configured")
		return nil
	}
	w := c.table()
	fmt.Fprintln(w, "NAME\tSTATE\tREFS\tAPPROVERS\tWAIT\tRULES\tURL")
	for _, e := range envs {
		refs := strings.Join(e.Refs, ",")
		if refs == "" {
			refs = "*"
		}
		approvers := strings.Join(e.Approvers, ",")
		if approvers == "" {
			approvers = "-"
		} else if e.RequiredApprovals > 1 {
			approvers += fmt.Sprintf(" (need %d)", e.RequiredApprovals)
		}
		wait := "-"
		if e.WaitSeconds > 0 {
			wait = fmt.Sprintf("%ds", e.WaitSeconds)
		}
		state := e.State
		if e.Ephemeral {
			state += " (review)"
		}
		if e.Locked {
			state += " (locked)"
		}
		var rules []string
		if e.ProtectedOnly {
			rules = append(rules, "protected")
		}
		if e.AllowSelfApprove {
			rules = append(rules, "self-approve")
		}
		ruleStr := "-"
		if len(rules) > 0 {
			ruleStr = strings.Join(rules, ",")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Name, state, refs, approvers, wait, ruleStr, e.URL)
	}
	return w.Flush()
}

type envSetCmd struct {
	Repo              string   `arg:"" help:"owner/name"`
	Name              string   `arg:"" help:"Environment name (e.g. production, staging)."`
	Ref               []string `name:"ref" help:"Allowed branch or tag pattern (repeatable, e.g. refs/heads/main, refs/tags/v*)."`
	Approver          []string `name:"approver" help:"Required approver username (repeatable)."`
	RequiredApprovals int      `name:"required-approvals" default:"1" help:"Number of distinct approvers required."`
	Wait              string   `name:"wait" default:"0" help:"Wait timer before deployment (seconds or duration like 30s, 5m)."`
	URL               string   `name:"url" help:"Default deployment URL (http:// or https://)."`
	AllowSelfApprove  bool     `name:"allow-self-approve" help:"Allow the pusher or triggerer to approve their own deployment."`
	Protected         bool     `name:"protected" help:"Require the ref to also be a protected branch or tag."`
	Locked            bool     `name:"locked" help:"Lock deployments to this environment."`
}

func (x *envSetCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	wait, err := forge.ParseEnvironmentWait(x.Wait)
	if err != nil {
		return err
	}
	e, err := c.F.SetEnvironment(c.Ctx, c.User, r, store.Environment{
		Name:              x.Name,
		URL:               x.URL,
		Refs:              x.Ref,
		Approvers:         x.Approver,
		RequiredApprovals: x.RequiredApprovals,
		WaitSeconds:       wait,
		AllowSelfApprove:  x.AllowSelfApprove,
		ProtectedOnly:     x.Protected,
		Locked:            x.Locked,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "environment %s saved\n", e.Name)
	return nil
}

type envStopCmd struct {
	Repo   string `arg:"" help:"owner/name"`
	Name   string `arg:"" help:"Environment name."`
	Reason string `help:"Optional stop reason."`
}

func (x *envStopCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	e, err := c.F.StopEnvironment(c.Ctx, c.User, r, x.Name, x.Reason)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "environment %s is %s\n", e.Name, e.State)
	return nil
}

type envLockCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Name string `arg:"" help:"Environment name."`
}

func (x *envLockCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	if _, err := c.F.SetEnvironmentLocked(c.Ctx, c.User, r, x.Name, true); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "environment %s locked\n", x.Name)
	return nil
}

type envUnlockCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Name string `arg:"" help:"Environment name."`
}

func (x *envUnlockCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	if _, err := c.F.SetEnvironmentLocked(c.Ctx, c.User, r, x.Name, false); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "environment %s unlocked\n", x.Name)
	return nil
}

type envVarListCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Env  string `arg:"" help:"Environment name."`
}

func (x *envVarListCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	vs, err := c.F.EnvironmentVariables(c.Ctx, c.User, r, x.Env)
	if err != nil {
		return err
	}
	w := c.table()
	for _, v := range vs {
		fmt.Fprintf(w, "%s\t%s\n", v.Name, v.Value)
	}
	return w.Flush()
}

type envVarSetCmd struct {
	Repo  string   `arg:"" help:"owner/name"`
	Env   string   `arg:"" help:"Environment name."`
	Name  string   `arg:"" help:"Variable name."`
	Value []string `arg:"" help:"Variable value."`
}

func (x *envVarSetCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	if err := c.F.SetEnvironmentVariable(c.Ctx, c.User, r, x.Env, x.Name, strings.Join(x.Value, " ")); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "variable %s saved on environment %s\n", strings.ToUpper(x.Name), x.Env)
	return nil
}

type envVarRmCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Env  string `arg:"" help:"Environment name."`
	Name string `arg:"" help:"Variable name."`
}

func (x *envVarRmCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	return c.F.DeleteEnvironmentVariable(c.Ctx, c.User, r, x.Env, x.Name)
}

type envAuditCmd struct {
	N    int    `short:"n" name:"limit" default:"30" help:"Number of audit records."`
	Repo string `arg:"" help:"owner/name"`
	Env  string `arg:"" optional:"" help:"Filter to one environment."`
}

func (x *envAuditCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	entries, err := c.F.DeploymentAudit(c.Ctx, c.User, r, x.Env, x.N)
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "WHEN\tENV\tACTION\tACTOR\tDETAIL")
	for _, a := range entries {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", ts(a.CreatedAt), a.Environment, a.Action, a.Actor, a.Detail)
	}
	return w.Flush()
}

type envRmCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Name string `arg:"" help:"Environment name."`
}

func (x *envRmCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	if err := c.F.DeleteEnvironment(c.Ctx, c.User, r, x.Name); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "environment %s removed\n", x.Name)
	return nil
}

type envSecretListCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Env  string `arg:"" help:"Environment name."`
}

func (x *envSecretListCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	ss, err := c.F.EnvironmentSecrets(c.Ctx, c.User, r, x.Env)
	if err != nil {
		return err
	}
	for _, s := range ss {
		fmt.Fprintf(c.Out, "%s\t(updated %s)\n", s.Name, ts(s.UpdatedAt))
	}
	return nil
}

type envSecretSetCmd struct {
	Repo  string   `arg:"" help:"owner/name"`
	Env   string   `arg:"" help:"Environment name."`
	Name  string   `arg:"" help:"Secret name."`
	Value []string `arg:"" optional:"" help:"Secret value (reads from stdin if omitted)."`
}

func (x *envSecretSetCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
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
	if err := c.F.SetEnvironmentSecret(c.Ctx, c.User, r, x.Env, x.Name, val); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "secret %s saved on environment %s\n", strings.ToUpper(x.Name), x.Env)
	return nil
}

type envSecretRmCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Env  string `arg:"" help:"Environment name."`
	Name string `arg:"" help:"Secret name."`
}

func (x *envSecretRmCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	return c.F.DeleteEnvironmentSecret(c.Ctx, c.User, r, x.Env, x.Name)
}

type envDeploymentsCmd struct {
	N    int    `short:"n" name:"limit" default:"20" help:"Number of deployments."`
	Repo string `arg:"" help:"owner/name"`
	Env  string `arg:"" optional:"" help:"Filter to one environment."`
}

func (x *envDeploymentsCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	ds, err := c.F.Deployments(c.Ctx, c.User, r, x.Env, x.N, 0)
	if err != nil {
		return err
	}
	if len(ds) == 0 {
		fmt.Fprintln(c.Out, "no deployments")
		return nil
	}
	w := c.table()
	fmt.Fprintln(w, "ID\tENV\tSTATUS\tRUN\tJOB\tSHA\tREF\tACTOR\tAPPROVER\tCREATED")
	for _, d := range ds {
		approver := d.Approver
		if approver == "" && d.RejectedBy != "" {
			approver = "rejected:" + d.RejectedBy
		}
		if approver == "" {
			approver = "-"
		}
		actor := d.Actor
		if actor == "" {
			actor = "-"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t#%d\t%d\t%s\t%s\t%s\t%s\t%s\n",
			d.ID, d.Environment, d.Status, d.RunNumber, d.JobID, short(d.SHA, 8), d.Ref, actor, approver, ts(d.CreatedAt))
	}
	return w.Flush()
}

type envApproveCmd struct {
	runArgs `embed:""`
	Job     string `arg:"" help:"The deployment job to approve (key, name or id)."`
}

func (x *envApproveCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	j, err := c.findCurrentJob(run.ID, x.Job)
	if err != nil {
		return err
	}
	j, err = c.F.ApproveDeployment(c.Ctx, c.User, r, run, j.ID)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "approved %s (#%d) for %s: %s\n", j.Name, j.ID, j.Environment, j.Status)
	return nil
}

type envRejectCmd struct {
	Comment string `short:"m" name:"comment" help:"Optional rejection reason."`
	runArgs `embed:""`
	Job     string `arg:"" help:"The deployment job to reject (key, name or id)."`
}

func (x *envRejectCmd) Run(c *CLI) error {
	r, run, err := c.run(x.Repo, x.Number)
	if err != nil {
		return err
	}
	j, err := c.findCurrentJob(run.ID, x.Job)
	if err != nil {
		return err
	}
	j, err = c.F.RejectDeployment(c.Ctx, c.User, r, run, j.ID, x.Comment)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "rejected %s (#%d) for %s: %s\n", j.Name, j.ID, j.Environment, j.Status)
	return nil
}

type envRollbackCmd struct {
	Repo       string `arg:"" help:"owner/name"`
	Env        string `arg:"" help:"Environment name."`
	Deployment string `arg:"" name:"deployment-id" help:"ID of a previous successful deployment."`
}

func (x *envRollbackCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := atoi64(x.Deployment, "deployment id")
	if err != nil {
		return err
	}
	dep, err := c.F.RollbackDeployment(c.Ctx, c.User, r, x.Env, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "rollback deployment #%d queued for %s (run #%d, job %d, %s): %s\n",
		dep.ID, dep.Environment, dep.RunNumber, dep.JobID, short(dep.SHA, 8), dep.Status)
	return nil
}

func (c *CLI) findCurrentJob(runID int64, selector string) (*store.Job, error) {
	jobs, err := c.F.Store.Jobs(c.Ctx, runID)
	if err != nil {
		return nil, err
	}
	var sel []*store.Job
	for _, j := range jobs {
		if selector == j.Key || selector == j.Name || selector == strconv.FormatInt(j.ID, 10) {
			sel = append(sel, j)
		}
	}
	if len(sel) == 0 {
		return nil, fmt.Errorf("no matching current job")
	}
	if len(sel) > 1 {
		return nil, fmt.Errorf("%q matches %d jobs: pass the job id from ci view", selector, len(sel))
	}
	return sel[0], nil
}
