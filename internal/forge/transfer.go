package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cooperspencer/frg/internal/store"
)

// moveRepo moves the directories of a repository and its wiki, and returns how
// to move them back. Caller holds renameMu.
func (f *Forge) moveRepo(from, to *store.Repo) (undo func(), err error) {
	old, dst := f.RepoPath(from), f.RepoPath(to)
	oldWiki, dstWiki := f.WikiPath(from), f.WikiPath(to)
	if old == dst { // a change of case only keeps the directory
		return func() {}, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, err
	}
	if err := os.Rename(old, dst); err != nil {
		return nil, err
	}
	undo = func() {
		if err := os.Rename(dst, old); err != nil {
			f.Log.Error().Err(err).Str("repo", from.FullName()).Str("path", dst).Msg("repository could not be moved back")
		}
	}
	if _, err := os.Stat(oldWiki); err == nil {
		if err := os.Rename(oldWiki, dstWiki); err != nil {
			undo()
			return nil, err
		}
		repo := undo
		undo = func() {
			if err := os.Rename(dstWiki, oldWiki); err != nil {
				f.Log.Error().Err(err).Str("repo", from.FullName()).Str("path", dstWiki).Msg("wiki could not be moved back")
			}
			repo()
		}
	}
	return undo, nil
}

// TransferTargets names who actor can transfer r to: themselves and the
// organizations they own. Site admins can choose anybody else, too.
func (f *Forge) TransferTargets(ctx context.Context, actor *store.User, r *store.Repo) ([]string, error) {
	from, err := f.Store.UserByID(ctx, r.OwnerID)
	if err != nil || !f.CanManageOwnerSecrets(ctx, actor, from) {
		return nil, err
	}
	orgs, err := f.Store.UserOrgs(ctx, actor.ID)
	if err != nil {
		return nil, err
	}
	var out []string
	if actor.ID != r.OwnerID && f.CanManageOwnerSecrets(ctx, actor, actor) {
		out = append(out, actor.Name)
	}
	for _, o := range orgs {
		if o.Org.ID != r.OwnerID && f.CanManageOwnerSecrets(ctx, actor, o.Org) {
			out = append(out, o.Org.Name)
		}
	}
	return out, nil
}

// TransferRepo gives a repository to another user or organization. Everything in
// it moves along, also who was added to it. What belongs to the old owner stays
// there: their secrets, variables and runners, and packages, whose link to the
// repository ends. Old clone addresses stop working.
//
// Actor has to manage both owners. Admins of a repository get to the protected
// secrets of its owner, so it isn't enough to be a member of the organization
// that receives it, or an admin of only the repository.
func (f *Forge) TransferRepo(ctx context.Context, actor *store.User, r *store.Repo, to string) error {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return ErrNotFound
	}
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	cur, err := f.Store.RepoByID(ctx, r.ID)
	if err != nil {
		return err
	}
	if cur.FullName() != r.FullName() || cur.OwnerID != r.OwnerID {
		return store.ErrNotFound
	}
	from, err := f.Store.UserByID(ctx, cur.OwnerID)
	if err != nil {
		return err
	}
	if !f.CanManageOwnerSecrets(ctx, actor, from) {
		return fmt.Errorf("%w: only the owner of a repository can transfer it", ErrForbidden)
	}
	owner, err := f.Store.UserByName(ctx, to)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("there is no user or organization %q", to)
	}
	if err != nil {
		return err
	}
	if owner.ID == from.ID {
		return fmt.Errorf("%s already belongs to %s", cur.FullName(), owner.Name)
	}
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return fmt.Errorf("%w: you can transfer repositories to yourself and to organizations you own", ErrForbidden)
	}
	if owner.Suspended {
		return fmt.Errorf("%s is suspended", owner.Name)
	}
	if f.forking[cur.ID] != 0 {
		return errForkInProgress
	}
	if err := f.unusedRepoPaths(owner.Name, cur.Name); err != nil {
		return err
	}
	dst := *cur
	dst.OwnerID, dst.Owner, dst.OwnerIsOrg = owner.ID, owner.Name, owner.IsOrg
	if err := f.Store.TransferRepo(ctx, cur, owner.ID, func() (func(), error) { return f.moveRepo(cur, &dst) }); err != nil {
		return err
	}
	*r = dst
	f.audited(ctx, actor, "repo.transfer", r.FullName(), "old=%s", cur.FullName())
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "repo", fmt.Sprintf("%s transferred %s to %s", actor.Name, cur.FullName(), owner.Name))
	return nil
}
