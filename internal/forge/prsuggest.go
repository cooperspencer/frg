package forge

import (
	"context"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// PRSuggestion is a branch that may want a pull request.
type PRSuggestion struct {
	Branch string
	At     time.Time // of the push
	Into   string    // the repository for the pull request: the parent of a fork
	Head   string    // the branch as seen from there: BRANCH or OWNER/FORK:BRANCH
}

const maxPRSuggestions = 3

// PRSuggestions lists the branches of r that actor pushed to in the last day
// and could open a pull request for: those with commits that the default branch
// doesn't have, and that weren't in a pull request already.
func (f *Forge) PRSuggestions(ctx context.Context, actor *store.User, r *store.Repo) ([]PRSuggestion, error) {
	if actor == nil || r.Mirror || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, nil
	}
	pushes, err := f.Store.RecentPushes(ctx, actor.ID, r.ID, 10)
	if err != nil || len(pushes) == 0 {
		return nil, err
	}
	into := r
	if f.VisibleForkOf(ctx, actor, r) != "" {
		if into, err = f.Store.RepoByID(ctx, r.ForkOf); err != nil {
			return nil, err
		}
		if into.Mirror || into.Archived { // it doesn't take any: this fork may
			into = r
		}
	}
	g := f.Git(r)
	refs, err := g.RefMap(ctx)
	if err != nil {
		return nil, err
	}
	base := refs["refs/heads/"+r.DefaultBranch]
	var out []PRSuggestion
	for _, p := range pushes {
		tip := refs["refs/heads/"+p.Branch]
		if tip == "" || base == "" || p.Branch == r.DefaultBranch || g.IsAncestor(ctx, tip, base) {
			continue
		}
		if had, err := f.Store.HadPR(ctx, r.ID, p.Branch, tip); err != nil {
			return nil, err
		} else if had {
			continue
		}
		s := PRSuggestion{Branch: p.Branch, At: p.At, Into: into.FullName(), Head: p.Branch}
		if into.ID != r.ID {
			s.Head = r.FullName() + ":" + p.Branch
		}
		if out = append(out, s); len(out) == maxPRSuggestions {
			break
		}
	}
	return out, nil
}
