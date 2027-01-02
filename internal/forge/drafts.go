package forge

import (
	"context"
	"errors"
	"fmt"

	"github.com/cooperspencer/frg/internal/store"
)

// ErrDraft: drafts aren't merged, not even by admins who may bypass the
// protection of the branch.
var ErrDraft = errors.New("the pull request is a draft: mark it as ready for review first")

// SetDraft turns an open pull request into a draft, or marks it as ready for
// review. Its author and everyone with write access can.
func (f *Forge) SetDraft(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, draft bool) error {
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) {
		return ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	acc := f.AccessLevel(ctx, actor, r)
	if acc < store.AccessRead || (actor.ID != i.AuthorID && acc < store.AccessWrite) {
		return ErrForbidden
	}
	if !i.IsPR {
		return errors.New("only pull requests can be drafts")
	}
	// with the lock, no merge is under way when this returns
	mu := &f.mergeMu[uint64(r.ID)%uint64(len(f.mergeMu))]
	mu.Lock()
	ok, err := f.Store.SetDraft(ctx, i.ID, draft)
	if err == nil && ok && draft {
		err = f.dropAutoMerge(ctx, r, i, actor.ID, 0, "it is a draft again", "")
	}
	mu.Unlock()
	if err != nil {
		return err
	}
	now, err := f.Store.IssueByID(ctx, i.ID)
	if err != nil {
		return err
	}
	if !ok {
		switch {
		case now.State != "open":
			return fmt.Errorf("the pull request is %s", now.State)
		case draft:
			return errors.New("the pull request is a draft already")
		}
		return errors.New("the pull request isn't a draft")
	}
	ev := store.IssueEvent{RepoID: r.ID, ActorID: actor.ID, IssueID: i.ID, Kind: "pr", Summary: fmt.Sprintf("%s marked PR #%d as ready for review", actor.Name, i.Number)}
	action := "ready_for_review"
	if draft {
		ev.Summary, ev.For = fmt.Sprintf("%s turned PR #%d into a draft", actor.Name, i.Number), store.ForWatchers
		action = "converted_to_draft"
	}
	if err := f.Store.RecordIssueEvent(ctx, ev); err != nil {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Int64("pr", i.Number).Msg("event of a draft lost")
	}
	f.issueWebhook(ctx, r, now, action, actor.Name)
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	f.Broker.Publish(fmt.Sprintf("issues:%d", r.ID))
	return nil
}
