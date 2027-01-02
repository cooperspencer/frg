package forge

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// FindRef resolves what people call a branch, a tag or a commit, by default the
// default branch. full is the full name of a branch or tag.
//
// Git alone prefers tags: whoever may create a tag called like a branch would
// decide what others get for the name of the branch.
func (f *Forge) FindRef(ctx context.Context, r *store.Repo, name string) (full, sha string, err error) {
	if name == "" {
		name = r.DefaultBranch
	}
	cands := []string{"refs/heads/" + name, "refs/tags/" + name, name}
	if strings.HasPrefix(name, "refs/") {
		cands = []string{name}
	}
	for _, full := range cands {
		if sha, err := f.Git(r).ResolveRef(ctx, full); err == nil {
			return full, sha, nil
		}
	}
	return "", "", fmt.Errorf("unknown branch, tag or commit %q: %w", name, gitx.ErrNotFound)
}

// refTarget resolves where a new branch or tag points, see FindRef.
func (f *Forge) refTarget(ctx context.Context, r *store.Repo, from string) (string, error) {
	_, sha, err := f.FindRef(ctx, r, from)
	return sha, err
}

func (f *Forge) newRef(ctx context.Context, actor *store.User, r *store.Repo, full string) error {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return f.refused(ctx, actor, r)
	}
	if r.Mirror {
		return f.ReadOnlyError(ctx, r)
	}
	name := strings.TrimPrefix(strings.TrimPrefix(full, "refs/heads/"), "refs/tags/")
	if name == "" || strings.HasPrefix(name, "-") || gitx.CheckRefName(ctx, full) != nil {
		return fmt.Errorf("%q is not a valid name (no spaces, ~ ^ : ? * [ \\, .., or leading -)", name)
	}
	if _, err := f.Git(r).ResolveRef(ctx, full); err == nil {
		return fmt.Errorf("%s already exists", name)
	}
	return nil
}

// CreateBranch creates branch name at from (a branch, tag or commit; default
// the default branch). Branch protection applies as for a push.
func (f *Forge) CreateBranch(ctx context.Context, actor *store.User, r *store.Repo, name, from string) error {
	full := "refs/heads/" + name
	if err := f.newRef(ctx, actor, r, full); err != nil {
		return err
	}
	sha, err := f.refTarget(ctx, r, from)
	if err != nil {
		return err
	}
	rules, err := f.rules(ctx, r)
	if err != nil {
		return err
	}
	access, u := f.protectAccess(ctx, actor, r), protect.Update{Old: protect.ZeroSHA, New: sha, Ref: full}
	if err := protect.CheckPushFold(rules, access, u, nil, f.caseFold(r)); err != nil {
		return err
	}
	if err := f.checkSigned(ctx, r, rules, access, u); err != nil {
		return err
	}
	g := f.Git(r)
	apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: full, Old: gitx.ZeroSHA, New: sha}, func(ctx context.Context) error {
		if err := g.UpdateRef(ctx, full, sha, gitx.ZeroSHA); err != nil {
			return errors.New(name + " already exists")
		}
		return nil
	})
	if err != nil {
		return err
	}
	apply()
	return nil
}

// CreateTag creates tag name at target (default: the default branch); with
// a message it is an annotated tag. Protection applies as for a push.
func (f *Forge) CreateTag(ctx context.Context, actor *store.User, r *store.Repo, name, target, message string) error {
	full := "refs/tags/" + name
	if err := f.newRef(ctx, actor, r, full); err != nil {
		return err
	}
	sha, err := f.refTarget(ctx, r, target)
	if err != nil {
		return err
	}
	if err := f.checkTag(ctx, actor, r, name, protect.ZeroSHA, sha); err != nil {
		return err
	}
	apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: full, Old: gitx.ZeroSHA}, func(ctx context.Context) error {
		return f.Git(r).CreateTag(ctx, name, sha, strings.TrimSpace(message), actor.Name)
	})
	if err != nil {
		return err
	}
	apply()
	return nil
}
