package forge

import (
	"context"
	"errors"
	"fmt"

	"github.com/cooperspencer/frg/internal/store"
)

// An archived repository is read-only for everyone: AccessLevel is at most read
// access, so whatever needs more refuses. What only takes read access, like
// comments, asks mayDiscuss. Its settings can still be changed (see
// canManageRepo), among others to take somebody's access away.

// ErrArchived refuses changes to an archived repository. It is an ErrForbidden.
var ErrArchived error = archivedError{}

type archivedError struct{}

func (archivedError) Error() string {
	return "this repository is archived and read-only; an admin can unarchive it in its settings"
}

func (archivedError) Is(target error) bool { return target == ErrForbidden }

// refused is why actor may not change r.
func (f *Forge) refused(ctx context.Context, actor *store.User, r *store.Repo) error {
	if r.Archived && f.AccessLevel(ctx, actor, r) >= store.AccessRead { // nobody else learns that it exists
		return ErrArchived
	}
	return ErrForbidden
}

// mayDiscuss is what every change to issues, pull requests and comments needs,
// besides the access that it takes.
func (f *Forge) mayDiscuss(actor *store.User, r *store.Repo) bool {
	return !r.Archived && actor.CanWriteScope(store.ScopeIssues) && actor.Grant.Covers(r.Owner, r.Name)
}

// RoleIn is the access that actor has to r, or would have if it weren't archived.
func (f *Forge) RoleIn(ctx context.Context, actor *store.User, r *store.Repo) store.Access {
	c := *r
	c.Archived = false
	return f.AccessLevel(ctx, actor, &c)
}

// CanManageRepo reports whether actor may change the settings of r, which its
// admins can do even if it is archived.
func (f *Forge) CanManageRepo(ctx context.Context, actor *store.User, r *store.Repo) bool {
	return actor.CanWriteScope(store.ScopeAdmin) && f.RoleIn(ctx, actor, r) >= store.AccessAdmin
}

// SetArchived makes a repository read-only for everyone, or writable again.
// Pipelines that have started finish; no new ones start, mirrors pause, and
// automatic merges are cancelled.
func (f *Forge) SetArchived(ctx context.Context, actor *store.User, r *store.Repo, on bool) error {
	if !f.CanManageRepo(ctx, actor, r) {
		return ErrForbidden
	}
	// with the lock, no merge is under way when this returns
	mu := &f.mergeMu[uint64(r.ID)%uint64(len(f.mergeMu))]
	mu.Lock()
	changed, err := f.Store.SetRepoArchived(ctx, r.ID, on)
	mu.Unlock()
	if err != nil {
		return err
	}
	r.Archived = on
	if !changed {
		return nil
	}
	did, action := "archived", "repo.archive"
	if !on {
		did, action = "unarchived", "repo.unarchive"
	}
	f.audited(ctx, actor, action, r.FullName(), "id=%d", r.ID)
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s %s %s", actor.Name, did, r.FullName()))
	if on {
		ms, err := f.Store.RepoMirrors(ctx, r.ID)
		if err != nil {
			return err
		}
		for _, m := range ms {
			f.cancelMirrorSync(ctx, m.ID)
		}
		f.wakeAutoMerge(ctx, "") // cancels what is to be merged here
		return nil
	}
	f.wakeMirrors()
	return nil
}

var errMirrorArchived = errors.New("the repository is archived: its mirrors are paused")
