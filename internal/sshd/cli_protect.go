package sshd

import (
	"fmt"
	"strings"

	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

type protectCmds struct {
	List protectListCmd `cmd:"" help:"List protected branches and tags."`
	Set  protectSetCmd  `cmd:"" help:"Protect branches, or tags with --tag (repository admin)."`
	Rm   protectRmCmd   `cmd:"" help:"Remove a protection rule (repository admin)."`
}

type protectListCmd struct {
	Repo string `arg:"" help:"owner/name"`
}

func (x *protectListCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	rules, err := c.F.Protections(c.Ctx, c.User, r)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		fmt.Fprintln(c.Out, "no protected branches or tags")
		return nil
	}
	w := c.table()
	for _, pr := range rules {
		fmt.Fprintf(w, "%s\t%s\n", pr.Title(), pr.Summary())
	}
	return w.Flush()
}

type protectSetCmd struct {
	Tag                 bool    `help:"Protect tags: --push is who may create them, --allow-force lets them be moved."`
	Push                string  `default:"write" enum:"write,admin,none" help:"Who may push directly: write, admin, or none (pull requests only)."`
	Approvals           int     `help:"Approvals required to merge a pull request (the author's and the last pusher's don't count)."`
	Checks              string  `placeholder:"ci,lint|*" help:"Pipelines that must pass to merge, comma separated (* = all)."`
	AllowForce          bool    `help:"Allow force pushes."`
	AllowDelete         bool    `help:"Allow deleting the branch or tag."`
	BlockOnChanges      bool    `default:"true" negatable:"" help:"No merging while changes are requested."`
	BlockOnThreads      bool    `help:"No merging while threads of review comments are open."`
	AdminsBypass        bool    `help:"Repository admins can bypass the rules."`
	RequireSigned       bool    `help:"Require all commits to have a verified GPG or SSH signature."`
	MergeResult         bool    `help:"Run pull request pipelines against a temporary merge commit with the target branch."`
	MaxCriticalVulns    int     `default:"-1" help:"Maximum allowed critical security findings (-1 disables, 0 blocks any)."`
	MaxHighVulns        int     `default:"-1" help:"Maximum allowed high security findings (-1 disables, 0 blocks any)."`
	BlockOnSecrets      bool    `help:"Block merge when secret scanners report potential secrets."`
	BlockOnTestFailures bool    `help:"Block merge when test reports contain failures."`
	MinCoverage         float64 `default:"-1" help:"Minimum required coverage percentage (-1 disables)."`
	MaxCoverageDrop     float64 `default:"-1" help:"Maximum allowed coverage drop in percentage points vs base branch (-1 disables)."`
	Repo                string  `arg:"" help:"owner/name"`
	Pattern             string  `arg:"" help:"Branch or tag name or pattern, e.g. main, release/* or v*."`
}

func (x *protectSetCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	rule := protect.Rule{Pattern: x.Pattern, Push: x.Push, Approvals: x.Approvals, AllowForce: x.AllowForce, AllowDelete: x.AllowDelete,
		BlockOnChanges: x.BlockOnChanges, BlockOnThreads: x.BlockOnThreads, AdminBypass: x.AdminsBypass, RequireSigned: x.RequireSigned, MergeResult: x.MergeResult,
		BlockOnSecrets: x.BlockOnSecrets, BlockOnTestFailures: x.BlockOnTestFailures}
	if x.MaxCriticalVulns >= 0 {
		v := x.MaxCriticalVulns
		rule.MaxCriticalVulns = &v
	}
	if x.MaxHighVulns >= 0 {
		v := x.MaxHighVulns
		rule.MaxHighVulns = &v
	}
	if x.MinCoverage >= 0 {
		v := x.MinCoverage
		rule.MinCoverage = &v
	}
	if x.MaxCoverageDrop >= 0 {
		v := x.MaxCoverageDrop
		rule.MaxCoverageDrop = &v
	}
	if x.Tag {
		rule.Pattern = protect.TagPattern(x.Pattern)
	}
	if x.Checks != "" {
		rule.Checks = strings.Split(x.Checks, ",")
	}
	if err := c.F.SetProtection(c.Ctx, c.User, r, rule); err != nil {
		return err
	}
	rule.Validate()
	fmt.Fprintf(c.Out, "protected %s: %s\n", rule.Title(), rule.Summary())
	return nil
}

type protectRmCmd struct {
	Tag     bool   `help:"Remove a rule for tags."`
	Repo    string `arg:"" help:"owner/name"`
	Pattern string `arg:""`
}

func (x *protectRmCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessAdmin)
	if err != nil {
		return err
	}
	if x.Tag {
		x.Pattern = protect.TagPattern(x.Pattern)
	}
	return c.F.RemoveProtection(c.Ctx, c.User, r, x.Pattern)
}
