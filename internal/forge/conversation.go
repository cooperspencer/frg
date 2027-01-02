package forge

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/cooperspencer/frg/internal/refs"
	"github.com/cooperspencer/frg/internal/store"
)

// issueEvent records what actor did in an issue or pull request, and notifies
// who takes part in it and who text mentions.
func (f *Forge) issueEvent(ctx context.Context, actor *store.User, i *store.Issue, kind, summary, text string) {
	err := f.Store.RecordIssueEvent(ctx, store.IssueEvent{RepoID: i.RepoID, ActorID: actor.ID, IssueID: i.ID, Kind: kind, Summary: summary, Mentioned: refs.Mentions(text)})
	if err != nil {
		f.Log.Error().Err(err).Int64("repo", i.RepoID).Int64("issue", i.Number).Msg("event and its notifications lost")
	}
}

// editedMentions tells people that an edit mentions them, if none did before.
func (f *Forge) editedMentions(ctx context.Context, actor *store.User, i *store.Issue, old, text string) {
	before := refs.Mentions(old)
	names := slices.DeleteFunc(refs.Mentions(text), func(n string) bool {
		return slices.ContainsFunc(before, func(b string) bool { return strings.EqualFold(b, n) })
	})
	names, err := f.Store.NewlyMentioned(ctx, i.RepoID, i.ID, actor.ID, names)
	if err == nil && len(names) > 0 {
		what := "issue"
		if i.IsPR {
			what = "PR"
		}
		err = f.Store.RecordIssueEvent(ctx, store.IssueEvent{RepoID: i.RepoID, ActorID: actor.ID, IssueID: i.ID, Kind: "mention", For: store.ForMentioned,
			Summary: fmt.Sprintf("%s mentioned %s in %s #%d", actor.Name, strings.Join(names, ", "), what, i.Number), Mentioned: names})
	}
	if err != nil {
		f.Log.Error().Err(err).Int64("repo", i.RepoID).Int64("issue", i.Number).Msg("notifications of an edit lost")
	}
}

// WatchIssue sets whether u is notified of what happens in an issue or pull
// request. Who is mentioned in it is told in any case.
func (f *Forge) WatchIssue(ctx context.Context, u *store.User, r *store.Repo, i *store.Issue, on bool) error {
	if !u.CanWriteScope(store.ScopeIssues) || !u.Grant.Covers(r.Owner, r.Name) || f.AccessLevel(ctx, u, r) < store.AccessRead {
		return ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	return f.Store.WatchIssue(ctx, u.ID, i.ID, on)
}

// WatchesIssue reports whether u is notified of what happens in i.
func (f *Forge) WatchesIssue(ctx context.Context, u *store.User, i *store.Issue) (bool, error) {
	if u == nil {
		return false, nil
	}
	return f.Store.WatchesIssue(ctx, u.ID, i)
}
