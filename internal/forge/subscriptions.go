package forge

import (
	"context"

	"github.com/cooperspencer/frg/internal/store"
)

func (f *Forge) WatchRepo(ctx context.Context, u *store.User, r *store.Repo, on bool) error {
	if u == nil || !u.Grant.Covers(r.Owner, r.Name) || f.AccessLevel(ctx, u, r) < store.AccessRead {
		return ErrForbidden
	}
	return f.Store.Watch(ctx, u.ID, r.ID, on)
}

func (f *Forge) ReadNotifications(ctx context.Context, u *store.User) error {
	if u == nil || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return ErrForbidden
	}
	return f.Store.MarkNotificationsRead(ctx, u.ID)
}
