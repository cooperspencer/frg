package forge

import (
	"context"
	"errors"
	"fmt"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

// Changes to who may do what, and deletions, with the checks every interface
// needs.

// DeleteTag deletes a tag; a release of it stays.
func (f *Forge) DeleteTag(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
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
	if err := g.DeleteRef(ctx, ref); err != nil {
		return err
	}
	f.RefChanged(ctx, actor, r, ref, old, gitx.ZeroSHA)
	return nil
}

// DeleteRelease deletes a release; its tag stays.
func (f *Forge) DeleteRelease(ctx context.Context, actor *store.User, r *store.Repo, tag string) error {
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessWrite {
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
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	u, err := f.person(ctx, name)
	if err != nil {
		return err
	}
	if err := f.Store.SetCollaborator(ctx, r.ID, u.ID, role); err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "access", fmt.Sprintf("%s granted %s %s access", actor.Name, u.Name, role))
	return nil
}

func (f *Forge) RemoveCollaborator(ctx context.Context, actor *store.User, r *store.Repo, userID int64) error {
	if actor == nil || f.Store.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	return f.Store.RemoveCollaborator(ctx, r.ID, userID)
}

// SetOrgMember adds a member to an organization or changes their role.
func (f *Forge) SetOrgMember(ctx context.Context, actor, org *store.User, name, role string) error {
	if !org.IsOrg || !f.CanManageOrg(ctx, actor, org) {
		return ErrForbidden
	}
	u, err := f.person(ctx, name)
	if err != nil {
		return err
	}
	return f.Store.SetOrgMember(ctx, org.ID, u.ID, role)
}

func (f *Forge) RemoveOrgMember(ctx context.Context, actor, org *store.User, userID int64) error {
	if !org.IsOrg || !f.CanManageOrg(ctx, actor, org) {
		return ErrForbidden
	}
	return f.Store.RemoveOrgMember(ctx, org.ID, userID)
}

// lastFullKey reports whether id is u's only key that can sign in.
func (f *Forge) lastFullKey(ctx context.Context, u *store.User, id int64) (bool, error) {
	ks, err := f.Store.SSHKeys(ctx, u.ID)
	if err != nil {
		return false, err
	}
	is, others := false, 0
	for _, k := range ks {
		switch {
		case !k.AllowsTUI():
		case k.ID == id:
			is = true
		default:
			others++
		}
	}
	return is && others == 0, nil
}

// SetKeyAccess changes what one of u's SSH keys may be used for. The last key
// with full access can't be restricted: it would lock u out.
func (f *Forge) SetKeyAccess(ctx context.Context, u *store.User, id int64, access string) error {
	access, err := store.NormalizeKeyAccess(access)
	if err != nil {
		return err
	}
	if access != store.KeyAccessFull {
		if last, err := f.lastFullKey(ctx, u, id); err != nil {
			return err
		} else if last {
			return errors.New("refusing to restrict your last full-access key")
		}
	}
	return f.Store.SetSSHKeyAccess(ctx, u.ID, id, access)
}

// DeleteKey removes one of u's SSH keys, but not the last one, nor the last
// one with full access.
func (f *Forge) DeleteKey(ctx context.Context, u *store.User, id int64) error {
	ks, err := f.Store.SSHKeys(ctx, u.ID)
	if err != nil {
		return err
	}
	if len(ks) == 1 && ks[0].ID == id {
		return errors.New("refusing to remove your last key")
	}
	if last, err := f.lastFullKey(ctx, u, id); err != nil {
		return err
	} else if last {
		return errors.New("refusing to remove your last full-access key")
	}
	return f.Store.DeleteSSHKey(ctx, u.ID, id)
}
