package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cooperspencer/frg/internal/refs"
	"github.com/cooperspencer/frg/internal/store"
)

// What one page may look up: everybody who can comment decides what is in it.
const (
	maxPageRefs  = 200 // references
	maxPageRepos = 10  // other repositories they are in
)

// RefTarget is what a reference leads to.
type RefTarget struct {
	Path  string // in the web UI
	Title string // of the issue or pull request
	Text  string // how to write it in short, in a text of the repository that it was resolved for
}

// ResolveRefs finds what references in a text of r lead to. What doesn't exist
// is missing from the result, and so is what is in a repository that actor
// can't read: nothing tells the two apart. Actor must be able to read r.
func (f *Forge) ResolveRefs(ctx context.Context, actor *store.User, r *store.Repo, rs []refs.Ref) (map[refs.Ref]RefTarget, error) {
	byRepo := map[string][]refs.Ref{}
	seen := map[refs.Ref]bool{}
	for _, ref := range rs {
		if seen[ref] || len(seen) == maxPageRefs || byRepo[ref.Repo] == nil && len(byRepo) > maxPageRepos {
			continue
		}
		seen[ref] = true
		byRepo[ref.Repo] = append(byRepo[ref.Repo], ref)
	}
	out := map[refs.Ref]RefTarget{}
	for name, rs := range byRepo {
		in := r
		if name != "" {
			var err error
			in, _, err = f.ResolveRepo(ctx, actor, name, store.AccessRead)
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) {
				continue
			} else if err != nil {
				return out, err
			}
		}
		if err := f.resolveIn(ctx, in, in.ID != r.ID, rs, out); err != nil {
			return out, err
		}
	}
	return out, nil
}

// resolveIn is for references to r, which is other than that of the text or not.
func (f *Forge) resolveIn(ctx context.Context, r *store.Repo, other bool, rs []refs.Ref, out map[refs.Ref]RefTarget) error {
	var numbers, runs []int64
	var commits, users []string
	for _, ref := range rs {
		switch {
		case ref.Number != 0:
			numbers = append(numbers, ref.Number)
		case ref.Run != 0:
			runs = append(runs, ref.Run)
		case ref.Commit != "":
			commits = append(commits, ref.Commit)
		case ref.User != "":
			users = append(users, ref.User)
		}
	}
	issues, err := f.Store.IssueTitles(ctx, r.ID, numbers)
	if err != nil {
		return err
	}
	exists, err := f.Store.RunsExist(ctx, r.ID, runs)
	if err != nil {
		return err
	}
	shas, err := f.Git(r).FindCommits(ctx, commits)
	if err != nil {
		return err
	}
	names, err := f.Store.UserNames(ctx, users)
	if err != nil {
		return err
	}
	at, repo := "/"+r.FullName(), ""
	if other {
		repo = r.FullName()
	}
	for _, ref := range rs {
		if i, ok := issues[ref.Number]; ok && ref.Number != 0 {
			kind := "issues"
			if i.IsPR {
				kind = "pulls"
			}
			out[ref] = RefTarget{Path: fmt.Sprintf("%s/%s/%d", at, kind, ref.Number), Title: i.Title, Text: fmt.Sprintf("%s#%d", repo, ref.Number)}
		} else if exists[ref.Run] {
			out[ref] = RefTarget{Path: fmt.Sprintf("%s/runs/%d", at, ref.Run), Text: strings.TrimSpace(fmt.Sprintf("%s run #%d", repo, ref.Run))}
		} else if sha := shas[ref.Commit]; sha != "" {
			out[ref] = RefTarget{Path: at + "/commit/" + sha, Text: strings.TrimPrefix(repo+"@"+shortSHA(sha), "@")}
		} else if n := slices.IndexFunc(names, func(n string) bool { return strings.EqualFold(n, ref.User) }); n >= 0 {
			out[ref] = RefTarget{Path: "/" + names[n], Text: "@" + names[n]}
		} else if ref == (refs.Ref{Repo: ref.Repo}) {
			out[ref] = RefTarget{Path: at, Text: r.FullName()}
		}
	}
	return nil
}
