package sshd

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
)

type issueCmds struct {
	List      issueListCmd      `cmd:"" help:"List issues."`
	Create    issueCreateCmd    `cmd:"" help:"Open an issue (-b - reads the body from stdin)."`
	Templates issueTemplatesCmd `cmd:"" help:"List the templates for new issues, or print the text of one."`
	View      issueViewCmd      `cmd:"" help:"Show an issue and its comments."`
	Edit      issueEditCmd      `cmd:"" help:"Change the title or description of an issue or pull request."`
	Comment   issueCommentCmd   `cmd:"" help:"Comment on an issue or pull request."`

	EditComment issueEditCommentCmd `cmd:"" help:"Change a comment (view shows its ID)."`
	Upload      issueUploadCmd      `cmd:"" help:"Upload a picture or file from stdin, and print the Markdown that shows it."`
	Download    issueDownloadCmd    `cmd:"" help:"Write an uploaded file to stdout."`

	Close  issueStateCmd  `cmd:"" help:"Close an issue or pull request."`
	Reopen issueStateCmd  `cmd:"" help:"Reopen an issue or pull request."`
	Label  issueLabelCmd  `cmd:"" help:"Set labels."`
	Assign issueAssignCmd `cmd:"" help:"Make people responsible for an issue or pull request (@me: you), or no longer (--remove)."`
	Watch  issueWatchCmd  `cmd:"" help:"Be notified of what happens in an issue or pull request (or no longer: off)."`
	Move   issueMoveCmd   `cmd:"" help:"Move an issue on the board (column name or 1-based position)."`
}

type prCmds struct {
	List            issueListCmd       `cmd:"" help:"List pull requests."`
	Create          prCreateCmd        `cmd:"" help:"Open a pull request."`
	View            issueViewCmd       `cmd:"" help:"Show a pull request, its checks and comments."`
	Edit            issueEditCmd       `cmd:"" help:"Change the title or description."`
	Diff            prDiffCmd          `cmd:"" help:"Print the diff."`
	Assign          issueAssignCmd     `cmd:"" help:"Make people responsible for a pull request (@me: you), or no longer (--remove)."`
	Watch           issueWatchCmd      `cmd:"" help:"Be notified of what happens in a pull request (or no longer: off)."`
	Approve         issueCommentCmd    `cmd:"" help:"Approve."`
	Reject          issueCommentCmd    `cmd:"" help:"Request changes."`
	Reply           prReplyCmd         `cmd:"" help:"Reply to a comment on a line (pr view shows the IDs)."`
	ResolveThread   prThreadCmd        `cmd:"" name:"resolve-thread" help:"Mark the thread of a comment on a line as resolved, or as open again (--undo)."`
	ApplySuggestion prApplyCmd         `cmd:"" name:"apply-suggestion" help:"Commit what a comment on a line suggests to the branch of the pull request."`
	RequestReview   prRequestReviewCmd `cmd:"" name:"request-review" help:"Ask people to review a pull request, again if it has new commits."`
	ToReview        prToReviewCmd      `cmd:"" name:"to-review" help:"List the pull requests that wait for your review."`
	Ready           prReadyCmd         `cmd:"" help:"Mark a draft as ready for review, or turn a pull request into a draft (--undo)."`
	Merge           prMergeCmd         `cmd:"" help:"Merge."`
	Revert          prRevertCmd        `cmd:"" help:"Undo a merged pull request on its base branch."`
	Pick            prPickCmd          `cmd:"" help:"Cherry-pick a merged pull request onto another branch (a backport)."`
	Conflicts       prConflictsCmd     `cmd:"" help:"Show the conflicts with the base branch."`
	Resolve         prResolveCmd       `cmd:"" help:"Merge the base branch into the pull request's, choosing a version of each file with conflicts."`
	Revisions       prRevisionsCmd     `cmd:"" help:"List the heads a pull request has had (pushes, force pushes, jj rewrites)."`
	Interdiff       prInterdiffCmd     `cmd:"" help:"What changed between two revisions (default: the last push)."`
}

type releaseCmds struct {
	List   releaseListCmd   `cmd:"" help:"List releases."`
	View   releaseViewCmd   `cmd:"" help:"Show a release with its notes and files."`
	Create releaseCreateCmd `cmd:"" help:"Publish a release."`
	Edit   releaseEditCmd   `cmd:"" help:"Change the title or notes of a release."`
	Delete releaseDeleteCmd `cmd:"" help:"Delete a release; its tag stays."`
}

// ---------------------------------------------------------------- issues

type issueListCmd struct {
	prs      bool
	State    string   `default:"open" enum:"open,closed,all" help:"open, closed or all."`
	Label    []string `placeholder:"bug,ui" help:"Only with all these labels."`
	Assignee string   `placeholder:"NAME" help:"Only assigned to this user, to you (@me) or to nobody (@none)."`
	Repo     string   `arg:"" help:"owner/name"`
}

func (x *issueListCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	st := x.State
	if st == "all" {
		st = ""
	}
	filter := store.IssueFilter{PRs: x.prs, State: st, NoBody: true}
	if err := forge.FilterIssues(c.User, &filter, x.Label, x.Assignee); err != nil {
		return err
	}
	is, err := c.F.Store.ListIssues(c.Ctx, r.ID, filter)
	if err != nil {
		return err
	}
	w := c.table()
	if x.prs {
		fmt.Fprintln(w, "#\tSTATE\tTITLE\tBRANCH\tAUTHOR\tASSIGNED\tUPDATED")
	} else {
		fmt.Fprintln(w, "#\tSTATE\tTITLE\tAUTHOR\tASSIGNED\tUPDATED")
	}
	for _, i := range is {
		if x.prs {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s→%s\t%s\t%s\t%s\n", i.Number, i.Status(), i.Title, i.PR.HeadBranch, i.PR.BaseBranch, i.Author, strings.Join(i.Assignees, ","), ts(i.UpdatedAt))
		} else {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", i.Number, i.State, i.Title, i.Author, strings.Join(i.Assignees, ","), ts(i.UpdatedAt))
		}
	}
	return w.Flush()
}

type issueCreateCmd struct {
	Title    string   `short:"t" required:"" help:"Title."`
	Body     string   `short:"b" help:"Body (- reads stdin)."`
	Assign   []string `placeholder:"NAME" help:"Who is responsible for it (@me: you; needs write access)."`
	Template string   `placeholder:"NAME" help:"Start from this issue template: it sets the labels, the assignees (unless --assign does) and the text (unless -b does)."`
	Repo     string   `arg:"" help:"owner/name"`
}

func (x *issueCreateCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	b, err := c.bodyArg(x.Body)
	if err != nil {
		return err
	}
	i, err := c.F.OpenIssue(c.Ctx, c.User, r, forge.NewIssue{Title: x.Title, Body: b, Assignees: x.Assign, Template: x.Template, TemplateBody: true})
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "opened #%d\n", i.Number)
	return nil
}

type issueTemplatesCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Name string `arg:"" optional:"" help:"Print the text of this one, to fill it in and send it with issue create -b -."`
}

func (x *issueTemplatesCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	if x.Name != "" {
		t, err := c.F.IssueTemplate(c.Ctx, c.User, r, x.Name)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.Out, t.Body)
		return nil
	}
	ts, err := c.F.IssueTemplates(c.Ctx, c.User, r)
	if err != nil {
		return err
	}
	if len(ts) == 0 {
		fmt.Fprintf(c.Out, "no issue templates (%s/*.md on %s)\n", forge.IssueTemplateDir, r.DefaultBranch)
		return nil
	}
	w := c.table()
	fmt.Fprintln(w, "TEMPLATE\tNAME\tTITLE\tLABELS\tASSIGNEES\tABOUT")
	for _, t := range ts {
		about := t.About
		if t.Problem != "" {
			about = "can't be used: " + t.Problem
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Title, strings.Join(t.Labels, ","), strings.Join(t.Assignees, ","), about)
	}
	return w.Flush()
}

type issueViewCmd struct {
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *issueViewCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "#%d %s [%s]\nby %s on %s\n", i.Number, i.Title, i.Status(), i.Author, ts(i.CreatedAt))
	if len(i.Labels) > 0 {
		fmt.Fprintf(c.Out, "labels: %s\n", strings.Join(i.Labels, ", "))
	}
	if len(i.Assignees) > 0 {
		fmt.Fprintf(c.Out, "assigned to: %s\n", strings.Join(i.Assignees, ", "))
	}
	if i.IsPR {
		fmt.Fprintf(c.Out, "%s:%s → %s\n", i.PR.HeadRepo, i.PR.HeadBranch, i.PR.BaseBranch)
		if st, err := c.F.PRStatus(c.Ctx, r, i); err == nil {
			fmt.Fprintf(c.Out, "head: %s\n", st.HeadSHA)
			fmt.Fprintf(c.Out, "%d commit(s), %d file(s) changed", len(st.Commits), len(st.Files))
			if i.State == "open" {
				if st.Mergeable {
					fmt.Fprint(c.Out, ", mergeable")
				} else {
					fmt.Fprintf(c.Out, ", CONFLICTS: %s", strings.Join(st.Conflicts, ", "))
				}
			}
			fmt.Fprintln(c.Out)
			if st.MergeResult && st.BaseSHA != "" {
				fmt.Fprintf(c.Out, "  merge-result checks for base %s\n", short(st.BaseSHA, 8))
			}
			for _, run := range st.Checks {
				fmt.Fprintf(c.Out, "  check %s #%d: %s\n", run.Pipeline, run.Number, run.Status)
			}
			for _, rep := range st.Reports {
				fmt.Fprintf(c.Out, "  report %s #%d (%s): %s\n", rep.Run.Pipeline, rep.Run.Number, rep.Job, rep.Summary())
				c.printReportDetails(rep, "    ")
			}
			if len(st.Approvals) > 0 {
				fmt.Fprintf(c.Out, "  approved by: %s\n", strings.Join(st.Approvals, ", "))
			}
			if len(st.Changes) > 0 {
				fmt.Fprintf(c.Out, "  changes requested by: %s\n", strings.Join(st.Changes, ", "))
			}
			if st.Unresolved > 0 {
				fmt.Fprintf(c.Out, "  open threads: %d\n", st.Unresolved)
			}
			if len(st.Waiting) > 0 {
				fmt.Fprintf(c.Out, "  waiting for a review by: %s\n", strings.Join(st.Waiting, ", "))
			}
			if i.State == "open" {
				for _, b := range c.F.MergeBlockers(c.Ctx, c.User, r, i, st) {
					fmt.Fprintf(c.Out, "  blocked: %s\n", b)
				}
				if a, err := c.F.AutoMergeState(c.Ctx, c.User, r, i, st); err != nil {
					return err
				} else if a.Set != nil {
					fmt.Fprintf(c.Out, "  merges automatically (%s) when its checks pass, asked for by %s\n", a.Set.Method, a.Set.User)
				}
			}
		}
		if below, above := c.F.PRStack(c.Ctx, r, i); len(below)+len(above) > 0 {
			var parts []string
			for _, p := range below {
				parts = append(parts, fmt.Sprintf("#%d", p.Number))
			}
			parts = append(parts, fmt.Sprintf("[#%d]", i.Number))
			for _, p := range above {
				parts = append(parts, fmt.Sprintf("#%d", p.Number))
			}
			fmt.Fprintf(c.Out, "stack: %s\n", strings.Join(parts, " ← "))
		}
	}
	links, err := c.F.ClosingLinks(c.Ctx, r, i)
	if err != nil {
		return err
	}
	for _, l := range links {
		what := "pull request"
		if i.IsPR {
			what = "issue"
		}
		fmt.Fprintf(c.Out, "%s #%d %s [%s]", what, l.Number, l.Title, l.State)
		if l.Note != "" {
			fmt.Fprintf(c.Out, ": %s", l.Note)
		}
		fmt.Fprintln(c.Out)
	}
	if i.Body != "" {
		fmt.Fprintf(c.Out, "\n%s\n", i.Body)
	}
	cs, _ := c.F.Store.Comments(c.Ctx, i.ID)
	show := func(cm store.Comment) {
		tag := ""
		if cm.Review != "" {
			tag = " [" + cm.Review + "]"
		}
		if cm.Path != "" {
			tag += fmt.Sprintf(" %s:%d", cm.Path, cm.Line)
		}
		if cm.ReplyTo != 0 {
			tag += fmt.Sprintf(" replied to comment %d", cm.ReplyTo)
		}
		if cm.ResolvedBy != "" {
			tag += ", resolved by " + cm.ResolvedBy
		}
		if cm.EditedBy != "" {
			tag += ", edited"
			if cm.EditedBy != cm.Author {
				tag += " by " + cm.EditedBy
			}
		}
		fmt.Fprintf(c.Out, "\n--- %s on %s%s (comment %d)\n%s\n", cm.Author, ts(cm.CreatedAt), tag, cm.ID, cm.Body)
	}
	for _, t := range forge.Threads(cs) {
		show(t.Comment)
		for _, cm := range t.Replies {
			show(cm)
		}
	}
	return nil
}

type issueEditCmd struct {
	Title  *string `short:"t" help:"Title."`
	Body   *string `short:"b" help:"Description (- reads stdin)."`
	Repo   string  `arg:"" help:"owner/name"`
	Number string  `arg:""`
}

func (x *issueEditCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	if x.Title == nil && x.Body == nil {
		return errors.New("nothing to change: give --title or --body")
	}
	if x.Title != nil {
		i.Title = *x.Title
	}
	if x.Body != nil {
		if i.Body, err = c.bodyArg(*x.Body); err != nil {
			return err
		}
	}
	if err := c.F.EditIssue(c.Ctx, c.User, r, i); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "saved #%d\n", i.Number)
	return nil
}

type issueEditCommentCmd struct {
	Body   string `short:"b" required:"" help:"The new text (- reads stdin)."`
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
	ID     int64  `arg:"" help:"ID of the comment."`
}

func (x *issueEditCommentCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	b, err := c.bodyArg(x.Body)
	if err != nil {
		return err
	}
	if err := c.F.EditComment(c.Ctx, c.User, r, i, x.ID, b); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "saved comment %d\n", x.ID)
	return nil
}

type issueUploadCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Name string `arg:"" help:"Name of the file, such as screenshot.png."`
}

func (x *issueUploadCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	a, err := c.F.AddAttachment(c.Ctx, c.User, r, x.Name, c.In)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Out, forge.AttachmentMarkdown(a))
	return nil
}

type issueDownloadCmd struct {
	Repo string `arg:"" help:"owner/name"`
	UID  string `arg:"" help:"The end of its address: /-/attachments/UID."`
}

func (x *issueDownloadCmd) Run(c *CLI) error {
	if c.PTY {
		return errors.New("a file can't be shown in a terminal: redirect it, without ssh -t")
	}
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	_, rc, err := c.F.OpenAttachment(c.Ctx, c.User, r, strings.TrimPrefix(x.UID, store.AttachmentPath))
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(c.Out, rc)
	return err
}

// issueCommentCmd is also pr approve (review "approve") and pr reject ("changes").
type issueCommentCmd struct {
	review string
	Body   string `short:"b" help:"Comment (- reads stdin)."`
	File   string `help:"Path, for a review comment on a line."`
	Line   int    `help:"Line, for a review comment."`
	Head   string `placeholder:"SHA" help:"For pr approve: the full commit you reviewed (pr view shows it). Fails if there is a newer one."`
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *issueCommentCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	b, err := c.bodyArg(x.Body)
	if err != nil {
		return err
	}
	if x.Head != "" && x.review != "approve" {
		return errors.New("--head is only for pr approve")
	}
	rv := x.review
	if rv == "" && x.File != "" {
		rv = "comment"
	}
	if err := c.F.Comment(c.Ctx, c.User, r, i, &store.Comment{Body: b, Review: rv, Path: x.File, Line: x.Line, CommitSHA: strings.ToLower(x.Head)}); err != nil {
		return err
	}
	fmt.Fprintln(c.Out, "ok")
	return nil
}

type issueStateCmd struct {
	state  string
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *issueStateCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	if err := c.F.SetIssueState(c.Ctx, c.User, r, i, x.state); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "#%d %s\n", i.Number, x.state)
	return nil
}

type issueWatchCmd struct {
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
	Off    string `arg:"" optional:"" enum:"off," default:"" help:"off: only hear of it when mentioned."`
}

func (x *issueWatchCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	return c.F.WatchIssue(c.Ctx, c.User, r, i, x.Off != "off")
}

type issueLabelCmd struct {
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
	Labels string `arg:"" help:"Comma-separated labels (replaces the current ones)."`
}

func (x *issueLabelCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	i.Labels = nil
	for _, l := range strings.Split(x.Labels, ",") {
		if l = strings.TrimSpace(l); l != "" {
			i.Labels = append(i.Labels, l)
		}
	}
	return c.F.EditIssue(c.Ctx, c.User, r, i)
}

type issueAssignCmd struct {
	Remove bool     `help:"They aren't responsible any more. You can always remove yourself."`
	Repo   string   `arg:"" help:"owner/name"`
	Number string   `arg:""`
	Users  []string `arg:"" name:"user" help:"People with write access, or who take part in it; @me is you."`
}

func (x *issueAssignCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	add, remove := x.Users, []string(nil)
	if x.Remove {
		add, remove = nil, x.Users
	}
	if _, err := c.F.Assign(c.Ctx, c.User, r, i, add, remove); err != nil {
		return err
	}
	who := "nobody"
	if len(i.Assignees) > 0 {
		who = strings.Join(i.Assignees, ", ")
	}
	fmt.Fprintf(c.Out, "#%d is assigned to %s\n", i.Number, who)
	return nil
}

// ---------------------------------------------------------------- PRs

type prCreateCmd struct {
	Base   string `help:"Base branch (default: the target's default branch)."`
	Title  string `short:"t" help:"Title (default: the first commit's subject)."`
	Body   string `short:"b" help:"Description (- reads stdin)."`
	Draft  bool   `help:"Open it as a draft, which can't be merged yet."`
	Into   string `placeholder:"owner/name" help:"Target repository (default: the parent of a fork, else the same repository)."`
	Repo   string `arg:"" help:"owner/name of the head branch"`
	Branch string `arg:"" name:"head-branch"`
}

func (x *prCreateCmd) Run(c *CLI) error {
	head, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	target := head
	if x.Into != "" {
		if target, err = c.repo(x.Into, store.AccessRead); err != nil {
			return err
		}
	} else if head.ForkOf != 0 {
		if p, err := c.F.Store.RepoByID(c.Ctx, head.ForkOf); err == nil && c.F.AccessLevel(c.Ctx, c.User, p) >= store.AccessRead {
			target = p
		}
	}
	b, err := c.bodyArg(x.Body)
	if err != nil {
		return err
	}
	i, err := c.F.CreatePR(c.Ctx, c.User, target, x.Base, head, x.Branch, x.Title, b, x.Draft)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "opened %s PR #%d: %s\n", target.FullName(), i.Number, i.Title)
	return nil
}

type prReplyCmd struct {
	Body    string `short:"b" required:"" help:"Reply (- reads stdin)."`
	Resolve bool   `help:"Resolve the thread, too."`
	Repo    string `arg:"" help:"owner/name"`
	Number  string `arg:""`
	Comment int64  `arg:"" help:"ID of a comment in the thread."`
}

func (x *prReplyCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	b, err := c.bodyArg(x.Body)
	if err != nil {
		return err
	}
	if err := c.F.Comment(c.Ctx, c.User, r, i, &store.Comment{Body: b, ReplyTo: x.Comment}); err != nil {
		return err
	}
	if x.Resolve {
		if err := c.F.ResolveThread(c.Ctx, c.User, r, i, x.Comment, true); err != nil {
			return fmt.Errorf("the reply is posted, but: %w", err)
		}
	}
	fmt.Fprintln(c.Out, "ok")
	return nil
}

type prThreadCmd struct {
	Undo    bool   `help:"Mark it as open again."`
	Repo    string `arg:"" help:"owner/name"`
	Number  string `arg:""`
	Comment int64  `arg:"" help:"ID of a comment in the thread."`
}

func (x *prThreadCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	if err := c.F.ResolveThread(c.Ctx, c.User, r, i, x.Comment, !x.Undo); err != nil {
		return err
	}
	fmt.Fprintln(c.Out, "ok")
	return nil
}

type prApplyCmd struct {
	Repo    string `arg:"" help:"owner/name"`
	Number  string `arg:""`
	Comment int64  `arg:"" help:"ID of the comment (pr view shows it)."`
}

func (x *prApplyCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	sha, err := c.F.ApplySuggestion(c.Ctx, c.User, r, i, x.Comment, "")
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Out, sha)
	return nil
}

type prReadyCmd struct {
	Undo   bool   `help:"Turn it into a draft."`
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *prReadyCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	if err := c.F.SetDraft(c.Ctx, c.User, r, i, x.Undo); err != nil {
		return err
	}
	if x.Undo {
		fmt.Fprintf(c.Out, "#%d is a draft\n", i.Number)
	} else {
		fmt.Fprintf(c.Out, "#%d is ready for review\n", i.Number)
	}
	return nil
}

type prDiffCmd struct {
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *prDiffCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	if !i.IsPR {
		return fmt.Errorf("#%d is not a pull request", i.Number)
	}
	st, err := c.F.PRStatus(c.Ctx, r, i)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "pull request #%d at %s\n", i.Number, st.HeadSHA)
	printDiffs(c.Out, st.Files)
	return nil
}

type prRequestReviewCmd struct {
	Withdraw bool     `help:"Take the request back instead (needs write access)."`
	Repo     string   `arg:"" help:"owner/name"`
	Number   string   `arg:""`
	Users    []string `arg:"" name:"user" help:"Who should review it: people with write access."`
}

func (x *prRequestReviewCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	if x.Withdraw {
		for _, u := range x.Users {
			if err := c.F.WithdrawReviewRequest(c.Ctx, c.User, r, i, u); err != nil {
				return err
			}
			fmt.Fprintf(c.Out, "%s isn't asked any more\n", u)
		}
		return nil
	}
	asked, err := c.F.RequestReviews(c.Ctx, c.User, r, i, x.Users)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "asked %s to review #%d\n", strings.Join(asked, ", "), i.Number)
	return nil
}

type prToReviewCmd struct{}

func (prToReviewCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	ws, err := c.F.ReviewsWanted(c.Ctx, c.User)
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "REPOSITORY\t#\tTITLE\tAUTHOR\tASKED BY\tASKED")
	for _, x := range ws {
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\n", x.Repo.FullName(), x.Issue.Number, x.Issue.Title, x.Issue.Author, x.By, ts(x.At))
	}
	return w.Flush()
}

type prMergeCmd struct {
	Method string `default:"merge" enum:"merge,squash,ff" help:"merge, squash or ff."`
	Head   string `placeholder:"SHA" help:"Merge only this full commit (pr view shows it). Fails if there is a newer one."`
	Auto   bool   `xor:"auto" help:"Merge as soon as the checks pass and nothing else is in the way. New commits cancel it."`
	Cancel bool   `xor:"auto" help:"Cancel the automatic merge."`
	Delete bool   `name:"delete-branch" help:"Delete the pull request's branch after merging."`
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *prMergeCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessWrite)
	if err != nil {
		return err
	}
	if x.Cancel {
		if err := c.F.CancelAutoMerge(c.Ctx, c.User, r, i); err != nil {
			return err
		}
		fmt.Fprintf(c.Out, "#%d no longer merges automatically\n", i.Number)
		return nil
	}
	o := forge.MergeOptions{Method: x.Method, Head: x.Head, DeleteBranch: x.Delete}
	var sha string
	if x.Auto {
		var waits []string
		if sha, waits, err = c.F.MergeWhenReady(c.Ctx, c.User, r, i, o); err == nil && sha == "" {
			fmt.Fprintf(c.Out, "#%d merges automatically when its checks pass. It waits for:\n", i.Number)
			for _, w := range waits {
				fmt.Fprintf(c.Out, "  %s\n", w)
			}
			return nil
		}
	} else {
		sha, err = c.F.Merge(c.Ctx, c.User, r, i, o)
	}
	if sha != "" {
		fmt.Fprintf(c.Out, "merged #%d as %s\n", i.Number, short(sha, 8))
	}
	return err
}

type prRevertCmd struct {
	PR     bool   `name:"pr" help:"Put the revert on a new branch and open a pull request."`
	Branch string `help:"Branch to revert on (default: the pull request's base)."`
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *prRevertCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessWrite)
	if err != nil {
		return err
	}
	res, err := c.F.RevertPR(c.Ctx, c.User, r, i, forge.RevertOptions{Branch: x.Branch, PullRequest: x.PR})
	if err != nil {
		return err
	}
	printRevert(c, res, "reverted")
	return nil
}

type prPickCmd struct {
	PR     bool   `name:"pr" help:"Put the commit on a new branch and open a pull request."`
	Branch string `required:"" help:"Branch that gets the pull request's changes."`
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *prPickCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessWrite)
	if err != nil {
		return err
	}
	res, err := c.F.CherryPickPR(c.Ctx, c.User, r, i, forge.PickOptions{Branch: x.Branch, PullRequest: x.PR})
	if err != nil {
		return err
	}
	printRevert(c, res, "cherry-picked")
	return nil
}

type prRevisionsCmd struct {
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *prRevisionsCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	revs, err := c.F.PRRevisions(c.Ctx, c.User, r, i)
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "REV\tHEAD\tBASE\tPUSHED BY\tWHEN")
	for _, v := range revs {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", v.N, short(v.HeadSHA, 8), short(v.BaseSHA, 8), v.Pusher, ts(v.CreatedAt))
	}
	return w.Flush()
}

type prConflictsCmd struct {
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
}

func (x *prConflictsCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	cs, err := c.F.PRConflicts(c.Ctx, c.User, r, i, "")
	if err != nil {
		return err
	}
	if len(cs.Files) == 0 {
		fmt.Fprintf(c.Out, "no conflicts with %s\n", cs.BaseName)
		return nil
	}
	fmt.Fprintf(c.Out, "%s at %s\n%s at %s\n", cs.HeadName, cs.HeadSHA, cs.BaseName, cs.BaseSHA)
	if cs.Blocked != "" {
		fmt.Fprintf(c.Out, "can't be resolved here: %s\n", cs.Blocked)
	}
	for n := range cs.Files {
		f := &cs.Files[n]
		if f.Parts == nil {
			fmt.Fprintf(c.Out, "\n%s: %s\n", tui.SanitizeLine(f.Path), f.Note)
			continue
		}
		fmt.Fprintf(c.Out, "\n%s: %d conflict(s)\n", tui.SanitizeLine(f.Path), f.Conflicts())
		for _, p := range f.Parts {
			if p.Conflict {
				fmt.Fprintf(c.Out, "line %d\n<<<<<<< %s\n%s=======\n%s>>>>>>> %s\n", p.Line, cs.HeadName, endNL(p.Ours), endNL(p.Theirs), cs.BaseName)
			}
		}
	}
	return nil
}

func endNL(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

type prResolveCmd struct {
	KeepHead []string `sep:"none" placeholder:"PATH" help:"Use the file of the pull request (repeatable)."`
	KeepBase []string `sep:"none" placeholder:"PATH" help:"Use the file of the base branch (repeatable)."`
	Stdin    string   `placeholder:"PATH" help:"Read the new text of this file from stdin."`
	Head     string   `placeholder:"SHA" help:"Only if this is still the pull request's commit (pr conflicts shows it)."`
	Repo     string   `arg:"" help:"owner/name"`
	Number   string   `arg:""`
}

// maxResolvedText is more than the server accepts for a file.
const maxResolvedText = 8 << 20

func (x *prResolveCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	cs, err := c.F.PRConflicts(c.Ctx, c.User, r, i, "")
	if err != nil {
		return err
	}
	if len(cs.Files) == 0 {
		return fmt.Errorf("there are no conflicts with %s", cs.BaseName)
	}
	if x.Head != "" && !strings.EqualFold(x.Head, cs.HeadSHA) {
		return forge.ErrHeadMoved
	}
	res := forge.Resolution{HeadSHA: cs.HeadSHA, BaseSHA: cs.BaseSHA}
	for _, p := range x.KeepHead {
		res.Files = append(res.Files, forge.FileResolution{Path: p, Use: forge.UseHead})
	}
	for _, p := range x.KeepBase {
		res.Files = append(res.Files, forge.FileResolution{Path: p, Use: forge.UseBase})
	}
	if x.Stdin != "" {
		b, err := io.ReadAll(io.LimitReader(c.In, maxResolvedText+1))
		if err != nil {
			return err
		}
		if len(b) > maxResolvedText {
			return errors.New("the text is too large")
		}
		res.Files = append(res.Files, forge.FileResolution{Path: x.Stdin, Use: forge.UseText, Text: string(b)})
	}
	sha, err := c.F.ResolveConflicts(c.Ctx, c.User, r, i, res)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "merged %s into %s: %s\n", cs.BaseName, cs.HeadName, sha)
	return nil
}

type prInterdiffCmd struct {
	Patch  bool   `short:"p" help:"Print patches."`
	Repo   string `arg:"" help:"owner/name"`
	Number string `arg:""`
	From   int    `arg:"" optional:"" help:"Older revision (default: the one before To)."`
	To     int    `arg:"" optional:"" help:"Newer revision (default: the latest)."`
}

func (x *prInterdiffCmd) Run(c *CLI) error {
	r, i, err := c.issue(x.Repo, x.Number, store.AccessRead)
	if err != nil {
		return err
	}
	d, err := c.F.PRInterdiff(c.Ctx, c.User, r, i, x.From, x.To)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "revision %d → %d", d.From.N, d.To.N)
	if d.Rebased {
		fmt.Fprintf(c.Out, " (rebased: base %s → %s)", short(d.From.BaseSHA, 8), short(d.To.BaseSHA, 8))
	}
	fmt.Fprintln(c.Out)
	for _, ch := range d.Changes {
		cm := ch.New
		if cm == nil {
			cm = ch.Old
		}
		id := cm.Short()
		if ch.ChangeID != "" {
			id = gitx.ShortChangeID(ch.ChangeID)
		}
		fmt.Fprintf(c.Out, "  %s  %-9s  %s\n", id, ch.Status, cm.Subject)
	}
	printFiles := func(title string, files []gitx.FileDiff) {
		fmt.Fprintln(c.Out, "\n"+title)
		if len(files) == 0 {
			fmt.Fprintln(c.Out, "  no differences in content")
		}
		for _, f := range files {
			fmt.Fprintf(c.Out, "  %s %s +%d -%d\n", f.Status, tui.SanitizeLine(f.NewPath), f.Additions, f.Deletions)
			printTruncated(c.Out, f)
		}
		if x.Patch {
			for _, f := range files {
				fmt.Fprint(c.Out, "\n"+f.Patch)
			}
		}
	}
	for _, ch := range d.Changes {
		if ch.Status == forge.ChangeRewritten {
			printFiles(fmt.Sprintf("what changed in %q:", ch.New.Subject), ch.Files)
		}
	}
	printFiles("the whole pull request:", d.Files)
	if d.Note != "" {
		fmt.Fprintln(c.Out, "note: "+d.Note)
	}
	return nil
}

// ---------------------------------------------------------------- releases

type releaseListCmd struct {
	Repo string `arg:"" help:"owner/name"`
}

func (x *releaseListCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	rs, err := c.F.Store.Releases(c.Ctx, r.ID)
	if err != nil {
		return err
	}
	files, err := c.F.ReleaseFiles(c.Ctx, c.User, r, "")
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "TAG\tTITLE\tAUTHOR\tPUBLISHED\tFILES")
	for _, rel := range rs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", rel.Tag, rel.Title, rel.Author, ts(rel.CreatedAt), len(files[rel.ID]))
	}
	return w.Flush()
}

type releaseViewCmd struct {
	Repo string `arg:"" help:"owner/name"`
	Tag  string `arg:""`
}

func (x *releaseViewCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessRead)
	if err != nil {
		return err
	}
	rel, err := c.F.Store.Release(c.Ctx, r.ID, x.Tag)
	if err != nil {
		return err
	}
	files, err := c.F.ReleaseFiles(c.Ctx, c.User, r, rel.Tag)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s (%s)\nby %s on %s\n", rel.Title, rel.Tag, rel.Author, ts(rel.CreatedAt))
	if rel.Notes != "" {
		fmt.Fprintf(c.Out, "\n%s\n", rel.Notes)
	}
	if len(files[rel.ID]) == 0 {
		return nil
	}
	fmt.Fprintln(c.Out)
	w := c.table()
	fmt.Fprintln(w, "SIZE\tSHA256\tURL")
	for _, f := range files[rel.ID] {
		fmt.Fprintf(w, "%d\t%s\t%s\n", f.Size, strings.TrimPrefix(f.Digest, "sha256:"), c.F.GenericURL(f.Package, f.Version, f.Filename))
	}
	return w.Flush()
}

type releaseEditCmd struct {
	Title *string `short:"t" help:"Title."`
	Notes *string `short:"n" help:"Notes (- reads stdin)."`
	Repo  string  `arg:"" help:"owner/name"`
	Tag   string  `arg:""`
}

func (x *releaseEditCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	rel, err := c.F.Store.Release(c.Ctx, r.ID, x.Tag)
	if err != nil {
		return err
	}
	if x.Title == nil && x.Notes == nil {
		return errors.New("nothing to change: give --title or --notes")
	}
	if x.Title != nil {
		rel.Title = *x.Title
	}
	if x.Notes != nil {
		if rel.Notes, err = c.bodyArg(*x.Notes); err != nil {
			return err
		}
	}
	if err := c.F.UpdateRelease(c.Ctx, c.User, r, rel.Tag, rel.Title, rel.Notes); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "saved %s\n", rel.Tag)
	return nil
}

type releaseDeleteCmd struct {
	Files bool   `help:"Delete its files, too. Without it they stay in their packages."`
	Repo  string `arg:"" help:"owner/name"`
	Tag   string `arg:""`
}

func (x *releaseDeleteCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	if _, err := c.F.Store.Release(c.Ctx, r.ID, x.Tag); err != nil {
		return err
	}
	if err := c.F.DeleteRelease(c.Ctx, c.User, r, x.Tag, x.Files); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "deleted release %s\n", x.Tag)
	return nil
}

type releaseCreateCmd struct {
	Target string `help:"Ref to tag, if the tag doesn't exist yet."`
	Title  string `short:"t" help:"Title."`
	Notes  string `short:"n" help:"Notes (- reads stdin)."`
	Repo   string `arg:"" help:"owner/name"`
	Tag    string `arg:""`
}

func (x *releaseCreateCmd) Run(c *CLI) error {
	r, err := c.repo(x.Repo, store.AccessWrite)
	if err != nil {
		return err
	}
	n, err := c.bodyArg(x.Notes)
	if err != nil {
		return err
	}
	rel, err := c.F.CreateRelease(c.Ctx, c.User, r, x.Tag, x.Target, x.Title, n)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "published %s\n", rel.Tag)
	return nil
}
