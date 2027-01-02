package forge

import (
	"context"
	"fmt"

	"github.com/cooperspencer/frg/internal/store"
)

// A pull request whose description says "Closes #12" closes that issue when it
// is merged into the default branch, as on GitHub and GitLab. Whoever merges
// has write access, and so may close every issue of the repository.

// ClosingLink connects a pull request with an issue it closes. It is the issue
// if it was asked for a pull request, and the other way round.
type ClosingLink struct {
	store.IssueLink
	Note string // what merging does or did to the issue, "" for nothing
}

// ClosingLinks returns the issues that pull request i closes, or the pull
// requests that close issue i.
func (f *Forge) ClosingLinks(ctx context.Context, r *store.Repo, i *store.Issue) ([]ClosingLink, error) {
	var ls []store.IssueLink
	var err error
	if i.IsPR {
		ls, err = f.Store.ClosedByPR(ctx, i.ID)
	} else {
		ls, err = f.Store.PRsClosing(ctx, r.ID, i.Number)
	}
	if err != nil {
		return nil, err
	}
	out := make([]ClosingLink, 0, len(ls))
	for _, l := range ls {
		issue, pr, base := i.State, l.State, l.BaseBranch
		if i.IsPR {
			issue, pr, base = l.State, i.State, i.PR.BaseBranch
		}
		c := ClosingLink{IssueLink: l}
		switch {
		case l.Closed && i.IsPR:
			c.Note = "closed by merging this"
		case l.Closed:
			c.Note = "closed this issue"
		case pr != "open" || issue != "open":
		case base != r.DefaultBranch:
			c.Note = fmt.Sprintf("stays open: only merging into %s closes issues", r.DefaultBranch)
			if !i.IsPR {
				c.Note = fmt.Sprintf("won't close this issue: it targets %s, not %s", base, r.DefaultBranch)
			}
		case i.IsPR:
			c.Note = "will be closed by merging this"
		default:
			c.Note = "will close this issue when merged"
		}
		out = append(out, c)
	}
	return out, nil
}

// closeIssues closes the issues of pull request pr, which c merged.
func (f *Forge) closeIssues(ctx context.Context, r *store.Repo, pr *store.Issue, c store.RefChange, event func(issueID int64, kind, format string, args ...any) error) error {
	if c.Ref != "refs/heads/"+r.DefaultBranch {
		return nil
	}
	ls, err := f.Store.ClosedByPR(ctx, pr.ID)
	if err != nil {
		return err
	}
	for _, l := range ls {
		if l.State != "open" || l.Closed { // closed before, or reopened since
			continue
		}
		i, err := f.Store.IssueByID(ctx, l.ID)
		if err != nil {
			return err
		}
		// The state last: once it is closed, this doesn't come here again.
		if err := event(l.ID, "issue", "closed #%d by merging PR #%d", l.Number, pr.Number); err != nil {
			return err
		}
		f.step("issue event")
		i.State = "closed"
		if f.hasWebhooks(ctx, r, "issue") {
			if err := f.emitWebhook(ctx, r, fmt.Sprintf("change:%d:closed:%d", c.ID, l.Number),
				webhookPayload{Event: "issue", Action: "closed", Sender: f.actorName(ctx, c.ActorID, c.Who), Issue: f.webhookIssue(r, i)}); err != nil {
				return err
			}
		}
		if err := f.Store.CloseByPR(ctx, pr.ID, l); err != nil {
			return err
		}
		f.step("issue closed")
		f.Broker.Publish(fmt.Sprintf("issue:%d", l.ID))
	}
	return nil
}
