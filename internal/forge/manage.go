package forge

import (
	"context"

	"fmt"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

// Changes to who may do what, and deletions, with the checks every interface
// needs.

// DeleteTag deletes a tag unless it is protected; a release of it stays.
func (f *Forge) DeleteTag(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	if r.Mirror {
		return f.ReadOnlyError(ctx, r)
	}
	g, ref := f.Git(r), "refs/tags/"+name
	refs, err := g.RefMap(ctx)
	if err != nil {
		return err
	}
	old, ok := refs[ref]
	if !ok {
		return ErrNotFound
	}
	if err := f.checkTag(ctx, actor, r, name, old, gitx.ZeroSHA); err != nil {
		return err
	}
	apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: ref, Old: old, New: gitx.ZeroSHA},
		func(ctx context.Context) error { return g.DeleteRefOld(ctx, ref, old) })
	if err != nil {
		return err
	}
	apply()
	return nil
}

// DeleteRelease deletes a release; its tag stays.
func (f *Forge) DeleteRelease(ctx context.Context, actor *store.User, r *store.Repo, tag string) error {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	return f.Store.DeleteRelease(ctx, r.ID, tag)
}

// person finds a user by name; organizations can't be members of anything.
func (f *Forge) person(ctx context.Context, name string) (*store.User, error) {
	u, err := f.Store.UserByName(ctx, name)
	if err != nil || u.IsOrg {
		return nil, fmt.Errorf("unknown user %q", name)
	}
	return u, nil
}

// SetCollaborator gives a user read, write or admin access to a repository.
func (f *Forge) SetCollaborator(ctx context.Context, actor *store.User, r *store.Repo, name, role string) error {
	if !actor.CanWriteScope(store.ScopeAdmin) || f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	u, err := f.person(ctx, name)
	if err != nil {
		return err
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, u.ID, role); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "repo.collaborator.set", r.FullName(), "ok", "", fmt.Sprintf("user=%s role=%s", u.Name, role))
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "access", fmt.Sprintf("%s granted %s %s access", actor.Name, u.Name, role))
	return nil
}

func (f *Forge) RemoveCollaborator(ctx context.Context, actor *store.User, r *store.Repo, userID int64) error {
	if !actor.CanWriteScope(store.ScopeAdmin) || f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	cs, err := f.Store.Collaborators(ctx, r.ID)
	if err != nil {
		return err
	}
	if err := f.Store.RemoveCollaborator(ctx, r.ID, userID); err != nil {
		return err
	}
	f.CloseUserDebugSessions(userID)
	for _, c := range cs {
		if c.User.ID == userID {
			f.AuditEvent(ctx, actor, "repo.collaborator.remove", r.FullName(), "ok", "", "user="+c.User.Name)
			f.Store.RecordEvent(ctx, r.ID, actor.ID, "access", fmt.Sprintf("%s removed the %s access of %s", actor.Name, c.Role, c.User.Name))
		}
	}
	return nil
}

// SetOrgMember adds a member to an organization or changes their role. The
// last owner stays one, here and in RemoveOrgMember.
func (f *Forge) SetOrgMember(ctx context.Context, actor, org *store.User, name, role string) error {
	if !org.IsOrg || !f.CanManageOrg(ctx, actor, org) {
		return ErrForbidden
	}
	u, err := f.person(ctx, name)
	if err != nil {
		return err
	}
	if err := f.Store.SetOrgMember(ctx, org.ID, u.ID, role); err != nil {
		return err
	}
	f.audited(ctx, actor, "org.member.set", org.Name, "user=%s role=%s", u.Name, role)
	return nil
}

func (f *Forge) RemoveOrgMember(ctx context.Context, actor, org *store.User, userID int64) error {
	if !org.IsOrg || !f.CanManageOrg(ctx, actor, org) {
		return ErrForbidden
	}
	if err := f.Store.RemoveOrgMember(ctx, org.ID, userID); err != nil {
		return err
	}
	f.CloseUserDebugSessions(userID)
	name := fmt.Sprint(userID)
	if u, err := f.Store.UserByID(ctx, userID); err == nil {
		name = u.Name
	}
	f.audited(ctx, actor, "org.member.remove", org.Name, "user=%s", name)
	return nil
}

// SetKeyAccess and DeleteKey change u's own keys. They protect the last login key in the same transaction as the change.
func (f *Forge) SetKeyAccess(ctx context.Context, u *store.User, id int64, access string) error {
	if u == nil || u.Suspended || u.IsOrg || (u.Grant != nil && !u.Grant.Full) {
		return ErrForbidden
	}
	access, err := store.NormalizeKeyAccess(access)
	if err != nil {
		return err
	}
	if err := f.Store.ChangeOwnKey(ctx, u.ID, id, access); err != nil {
		return err
	}
	if access != store.KeyAccessFull {
		f.revokeKeySessions(id)
	}
	f.AuditEvent(ctx, u, "ssh_key.access", u.Name, "ok", "", fmt.Sprintf("key_id=%d access=%s", id, access))
	return nil
}

func (f *Forge) DeleteKey(ctx context.Context, u *store.User, id int64) error {
	if u == nil || u.Suspended || u.IsOrg || (u.Grant != nil && !u.Grant.Full) {
		return ErrForbidden
	}
	if err := f.Store.ChangeOwnKey(ctx, u.ID, id, ""); err != nil {
		return err
	}
	f.revokeKeySessions(id)
	f.AuditEvent(ctx, u, "ssh_key.delete", u.Name, "ok", "", fmt.Sprintf("key_id=%d", id))
	return nil
}
