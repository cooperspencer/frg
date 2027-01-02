package forge

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// CI variables are settings that aren't secret. Like secrets they belong to a
// repository, or to a user or organization whose repositories inherit them,
// and the same people manage them. Unlike secrets
//
//   - they can be read again, by everyone who can write to the repository:
//     they can push a pipeline that prints them anyway;
//   - every job gets them, without listing them, and `if:` sees them;
//   - logs don't mask them.
//
// They are defaults: what a pipeline sets under env: wins. Jobs of pull
// requests from forks don't get them, because anyone could read them there.
// Values stay out of the stored job, which everyone with read access can see.

// VariableInfo is a variable as a repository sees it.
type VariableInfo struct {
	store.Variable
	// Owner is set for a variable inherited from the repository's owner.
	Owner string
	// Overridden: an inherited variable shadowed by one of the repository.
	Overridden bool
}

func (f *Forge) setVariable(ctx context.Context, sc store.VariableScope, name, value string) (string, error) {
	n, err := ci.NormalizeVariableName(name)
	if err != nil {
		return "", err
	}
	if err := validVariableValue(value); err != nil {
		return "", err
	}
	ok, err := f.Store.SetVariable(ctx, sc, n, value, MaxVariables)
	if err == nil && !ok {
		err = fmt.Errorf("there are %d variables already, which is the most", MaxVariables)
	}
	return n, err
}

func validVariableValue(value string) error {
	if len(value) > MaxVariableValue || strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("variable value must be at most %d bytes without NUL bytes", MaxVariableValue)
	}
	return nil
}

func (f *Forge) deleteVariable(ctx context.Context, sc store.VariableScope, name string) (string, error) {
	n := secretName(name)
	err := f.Store.DeleteVariable(ctx, sc, n)
	if errors.Is(err, store.ErrNotFound) {
		err = fmt.Errorf("%w: no variable named %q", ErrNotFound, name)
	}
	return n, err
}

// SetRepoVariable creates or changes a variable of a repository.
func (f *Forge) SetRepoVariable(ctx context.Context, actor *store.User, r *store.Repo, name, value string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	n, err := f.setVariable(ctx, store.VariableScope{RepoID: r.ID}, name, value)
	if err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s set variable %s", actor.Name, n))
	f.audited(ctx, actor, "variable.repo.set", r.FullName(), "name=%s", n)
	return nil
}

func (f *Forge) DeleteRepoVariable(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	n, err := f.deleteVariable(ctx, store.VariableScope{RepoID: r.ID}, name)
	if err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s removed variable %s", actor.Name, n))
	f.audited(ctx, actor, "variable.repo.delete", r.FullName(), "name=%s", n)
	return nil
}

// RepoVariables lists the repository's own variables followed by those it
// inherits from its owner, for everyone who can write to it.
func (f *Forge) RepoVariables(ctx context.Context, actor *store.User, r *store.Repo) ([]VariableInfo, error) {
	if f.RoleIn(ctx, actor, r) < store.AccessWrite {
		return nil, f.refused(ctx, actor, r)
	}
	own, err := f.Store.Variables(ctx, store.VariableScope{RepoID: r.ID})
	if err != nil {
		return nil, err
	}
	inherited, err := f.Store.Variables(ctx, store.VariableScope{OwnerID: r.OwnerID})
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	out := make([]VariableInfo, 0, len(own)+len(inherited))
	for _, v := range own {
		have[v.Name] = true
		out = append(out, VariableInfo{Variable: v})
	}
	for _, v := range inherited {
		out = append(out, VariableInfo{Variable: v, Owner: r.Owner, Overridden: have[v.Name]})
	}
	return out, nil
}

// SetOwnerVariable is SetRepoVariable for a user or organization.
func (f *Forge) SetOwnerVariable(ctx context.Context, actor, owner *store.User, name, value string) error {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return ErrForbidden
	}
	n, err := f.setVariable(ctx, store.VariableScope{OwnerID: owner.ID}, name, value)
	if err != nil {
		return err
	}
	f.audited(ctx, actor, "variable.owner.set", owner.Name, "name=%s", n)
	return nil
}

func (f *Forge) DeleteOwnerVariable(ctx context.Context, actor, owner *store.User, name string) error {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return ErrForbidden
	}
	n, err := f.deleteVariable(ctx, store.VariableScope{OwnerID: owner.ID}, name)
	if err != nil {
		return err
	}
	f.audited(ctx, actor, "variable.owner.delete", owner.Name, "name=%s", n)
	return nil
}

func (f *Forge) OwnerVariables(ctx context.Context, actor, owner *store.User) ([]VariableInfo, error) {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return nil, ErrForbidden
	}
	vs, err := f.Store.Variables(ctx, store.VariableScope{OwnerID: owner.ID})
	if err != nil {
		return nil, err
	}
	out := make([]VariableInfo, len(vs))
	for i, v := range vs {
		out[i].Variable = v
	}
	return out, nil
}

// RunVariables are the variables that the jobs of run get: the owner's, and
// the repository's over them. Runs of forks get none.
func (f *Forge) RunVariables(ctx context.Context, run *store.Run) (map[string]string, error) {
	if run.IsFork {
		return nil, nil
	}
	r, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return nil, err
	}
	return f.repoVariables(ctx, r)
}

func (f *Forge) repoVariables(ctx context.Context, r *store.Repo) (map[string]string, error) {
	out := map[string]string{}
	for _, sc := range []store.VariableScope{{OwnerID: r.OwnerID}, {RepoID: r.ID}} {
		vs, err := f.Store.Variables(ctx, sc)
		if err != nil {
			return nil, err
		}
		for _, v := range vs {
			out[v.Name] = v.Value
		}
	}
	return out, nil
}

// AddVariables puts the variables of run into the environment of a job that a
// runner is about to get, where the pipeline doesn't set them. One that is
// called like a secret the job lists stays away: the job would take it for the
// secret if that is missing or withheld.
func (f *Forge) AddVariables(ctx context.Context, run *store.Run, spec *ci.JobSpec) error {
	if spec.Fork {
		return nil
	}
	vars, err := f.RunVariables(ctx, run)
	if err != nil || len(vars) == 0 {
		return err
	}
	for _, name := range spec.Secrets {
		delete(vars, secretName(name))
	}
	for k, v := range spec.Env {
		vars[k] = v
	}
	spec.Env = vars
	return nil
}
