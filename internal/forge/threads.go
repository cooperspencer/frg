package forge

import (
	"context"
	"errors"
	"fmt"

	"github.com/cooperspencer/frg/internal/store"
)

// Thread is a comment with the replies to it. Only comments on a file or line
// of a pull request can have replies, and be resolved.
type Thread struct {
	store.Comment
	Replies []store.Comment
}

// Threads puts replies with what they reply to, and keeps the order otherwise.
func Threads(cs []store.Comment) []Thread {
	out := make([]Thread, 0, len(cs))
	at := map[int64]int{}
	for _, c := range cs {
		if n, ok := at[c.ReplyTo]; ok && c.ReplyTo != 0 {
			out[n].Replies = append(out[n].Replies, c)
			continue
		}
		at[c.ID] = len(out)
		out = append(out, Thread{Comment: c})
	}
	return out
}

// unresolved counts the threads in cs that nobody resolved.
func unresolved(cs []store.Comment) (n int) {
	for _, c := range cs {
		if c.StartsThread() && c.ResolvedBy == "" {
			n++
		}
	}
	return n
}

// thread returns the comment that starts the thread of comment id of i.
func (f *Forge) thread(ctx context.Context, i *store.Issue, id int64) (*store.Comment, error) {
	c, err := f.Store.Comment(ctx, i.ID, id)
	if err == nil && c.ReplyTo != 0 {
		c, err = f.Store.Comment(ctx, i.ID, c.ReplyTo)
	}
	if err != nil {
		return nil, err
	}
	if !i.IsPR || !c.StartsThread() {
		return nil, errors.New("only comments on a file or line of a pull request have a thread")
	}
	return c, nil
}

// MayResolveThread reports whether a user with access acc may resolve the
// thread that c starts: who started it, the author of the pull request, and
// everyone with write access.
func (f *Forge) MayResolveThread(u *store.User, acc store.Access, i *store.Issue, c *store.Comment) bool {
	return u.CanWriteScope(store.ScopeIssues) && (acc >= store.AccessWrite || acc >= store.AccessRead && (u.ID == c.AuthorID || u.ID == i.AuthorID))
}

// ResolveThread marks the thread of comment id as resolved, or as open again.
func (f *Forge) ResolveThread(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, id int64, resolved bool) error {
	acc := f.AccessLevel(ctx, actor, r)
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) || acc < store.AccessRead {
		return ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	c, err := f.thread(ctx, i, id)
	if err != nil {
		return err
	}
	if !f.MayResolveThread(actor, acc, i, c) {
		return ErrForbidden
	}
	if err := f.Store.ResolveThread(ctx, c.ID, actor.ID, resolved); err != nil {
		return err
	}
	if resolved {
		f.wakeAutoMerge(ctx, i.PR.HeadSHA)
	}
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}
