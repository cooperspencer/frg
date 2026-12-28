package forge

import (
	"context"
	"fmt"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// JobCacheScope determines the isolated cache namespaces a job may read from
// and write to on the runner.
//
// Each repository has a non-reusable opaque scope token so deleting and
// recreating a repository never reuses an older repository's caches.
//
// Scope isolation:
//   - Protected branches and tags (by the rules of protected secrets) read and
//     write only "<repo>:protected".
//   - Unprotected branches, tags and same-repository pull requests read and
//     write only "<repo>:unprotected".
//   - Pull requests from forks read and write only "<repo>:fork-<pr>" so they
//     can neither read nor poison caches belonging to the target repository.
//   - A rerun of a run that started under protection after that protection was
//     removed skips caching so protection scopes are never mixed.
func (f *Forge) JobCacheScope(ctx context.Context, r *store.Repo, run *store.Run, spec *ci.JobSpec) (*ci.CacheScope, error) {
	if spec.Cache == nil {
		return nil, nil
	}
	repoScope, err := f.Store.CacheScope(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if spec.Fork {
		own := fmt.Sprintf("%s:fork-%d", repoScope, run.PRNumber)
		return &ci.CacheScope{Write: own, Read: []string{own}}, nil
	}
	why, err := f.notProtected(ctx, r, run)
	if err != nil {
		return nil, err
	}
	if why == "" {
		prot := repoScope + ":protected"
		return &ci.CacheScope{Write: prot, Read: []string{prot}}, nil
	}
	if run.Protected {
		return nil, nil
	}
	unprot := repoScope + ":unprotected"
	return &ci.CacheScope{Write: unprot, Read: []string{unprot}}, nil
}
