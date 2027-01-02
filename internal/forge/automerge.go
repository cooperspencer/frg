package forge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// A pull request can be set to merge once its checks pass. The request is for
// one commit and one target branch, and is carried out as whoever made it, with
// the rights they have then. What can make it possible wakes AutoMergeLoop: a
// pipeline that succeeded, an approval, other protection rules, a start of the
// server. The loop has nothing to do in between.

// MergeOptions say how to merge a pull request.
type MergeOptions struct {
	Method       string // merge (default), squash or ff
	Head         string // merge only this commit ("": whatever is there now)
	DeleteBranch bool   // delete the pull request's branch afterwards
}

// autoMergeTries is how often a merge is tried at once, as the target branch
// can move meanwhile.
const autoMergeTries = 3

var errMergeConflict = errors.New("merge conflict — resolve it on the page of the pull request, or locally and push")

// waitingError lists what a merge still waits for.
type waitingError []string

func (w waitingError) Error() string { return "waiting: " + strings.Join(w, "; ") }

func (f *Forge) mayMerge(ctx context.Context, actor *store.User, r *store.Repo) bool {
	return actor.CanWriteScope(store.ScopeIssues) && actor.CanWriteScope(store.ScopeCode) && f.AccessLevel(ctx, actor, r) >= store.AccessWrite
}

func (o *MergeOptions) check(r *store.Repo, i *store.Issue) error {
	o.Method, o.Head = cmp.Or(o.Method, "merge"), strings.ToLower(o.Head)
	if o.Method != "merge" && o.Method != "squash" && o.Method != "ff" {
		return errors.New("unknown merge method (merge, squash or ff)")
	}
	if o.DeleteBranch && i != nil && i.PR != nil && i.PR.HeadRepoID != r.ID {
		return errors.New("the branch is in another repository and can't be deleted with the merge")
	}
	return nil
}

// Merge merges a pull request now. If only deleting its branch fails, it returns
// the merge commit with the error.
func (f *Forge) Merge(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, o MergeOptions) (string, error) {
	if err := o.check(r, i); err != nil {
		return "", err
	}
	sha, err := f.MergePRHead(ctx, actor, r, i, o.Method, o.Head)
	if err != nil || !o.DeleteBranch {
		return sha, err
	}
	if err := f.DeleteBranch(ctx, actor, r, i.PR.HeadBranch); err != nil {
		return sha, fmt.Errorf("the pull request is merged, but its branch could not be deleted: %w", err)
	}
	return sha, nil
}

// autoMergeRefused is why waiting can't help actor to merge.
func (f *Forge) autoMergeRefused(ctx context.Context, actor *store.User, r *store.Repo, base, method string) error {
	rule, ok, err := f.BranchRule(ctx, r, base)
	if err != nil || !ok {
		return err
	}
	admin := f.protectAccess(ctx, actor, r) == protect.PushAdmin
	if rule.Push == protect.PushAdmin && !admin {
		return fmt.Errorf("only repository admins may merge into %s", base)
	}
	if rule.RequireSigned && method != "ff" && !(admin && rule.AdminBypass) {
		return fmt.Errorf("%s requires signed commits; only fast-forward merges are allowed on the server", base)
	}
	return nil
}

// autoMergeWaits lists what an automatic merge by actor waits for: all that the
// branch protection asks for, even if they could bypass it, and in any case the
// checks and reviewers who want changes, as nobody looks at them again.
func (f *Forge) autoMergeWaits(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, st *PRStatus) []string {
	out := f.mergeBlockers(ctx, actor, r, i, st, false)
	if changes := "changes requested by " + strings.Join(st.Changes, ", "); len(st.Changes) > 0 && !slices.Contains(out, changes) {
		out = append(out, changes)
	}
	if len(out) > 0 {
		return out
	}
	for _, run := range st.Checks {
		if run.Status != store.StatusSuccess {
			out = append(out, fmt.Sprintf("pipeline %q is %s", run.Pipeline, run.Status))
		}
	}
	return out
}

// AutoMergeState is what there is to say about merging a pull request later.
type AutoMergeState struct {
	Set   *store.AutoMerge // the request, nil if there is none
	Waits []string         // what it waits, or would wait, for
	Offer bool             // the viewer can make one, and it would have to wait
}

// AutoMergeState returns the state for a viewer who can read r. st is the pull
// request's status.
func (f *Forge) AutoMergeState(ctx context.Context, viewer *store.User, r *store.Repo, i *store.Issue, st *PRStatus) (*AutoMergeState, error) {
	s := &AutoMergeState{}
	if !i.IsPR || i.State != "open" || st == nil {
		return s, nil
	}
	a, err := f.Store.AutoMerge(ctx, i.ID)
	if err != nil {
		return nil, err
	}
	if a != nil && a.HeadSHA == st.HeadSHA && a.BaseBranch == i.PR.BaseBranch {
		u, err := f.autoMergeActor(ctx, a)
		if err != nil {
			return nil, err
		}
		s.Set, s.Waits = a, f.autoMergeWaits(ctx, u, r, i, st)
		return s, nil
	}
	if st.Mergeable && !i.PR.Draft && !r.Mirror && f.mayMerge(ctx, viewer, r) && f.autoMergeRefused(ctx, viewer, r, i.PR.BaseBranch, "ff") == nil {
		s.Waits = f.autoMergeWaits(ctx, viewer, r, i, st)
		s.Offer = len(s.Waits) > 0
	}
	return s, nil
}

// autoMergeActor is who made a request, with no more rights than they used.
func (f *Forge) autoMergeActor(ctx context.Context, a *store.AutoMerge) (*store.User, error) {
	u, err := f.Store.UserByID(ctx, a.UserID)
	if err != nil {
		return nil, err
	}
	if u.Grant, err = store.ParseScopes(a.Scopes); err != nil {
		return nil, err
	}
	u.Grant.Repos = a.Repos
	return u, nil
}

// MergeWhenReady merges a pull request as soon as its checks pass and nothing
// else is in the way. That can be right now: then it returns the merge commit,
// and otherwise what it waits for. New commits cancel it.
func (f *Forge) MergeWhenReady(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, o MergeOptions) (sha string, waits []string, err error) {
	if !f.mayMerge(ctx, actor, r) {
		return "", nil, f.refused(ctx, actor, r)
	}
	if i == nil || i.RepoID != r.ID {
		return "", nil, store.ErrNotFound
	}
	if r.Mirror {
		return "", nil, f.ReadOnlyError(ctx, r)
	}
	if i, err = f.Store.IssueByID(ctx, i.ID); err != nil {
		return "", nil, err
	}
	if !i.IsPR || i.State != "open" {
		return "", nil, errors.New("pull request is not open")
	}
	if i.PR.Draft {
		return "", nil, ErrDraft
	}
	if err := o.check(r, i); err != nil {
		return "", nil, err
	}
	if err := f.autoMergeRefused(ctx, actor, r, i.PR.BaseBranch, o.Method); err != nil {
		return "", nil, err
	}
	head, err := f.Git(r).ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/head", i.Number))
	if err != nil {
		return "", nil, err
	}
	if o.Head != "" && o.Head != head {
		return "", nil, ErrHeadMoved
	}
	a := &store.AutoMerge{IssueID: i.ID, UserID: actor.ID, Scopes: actor.Grant.String(), Repos: actor.OnlyRepos(), Method: o.Method,
		HeadSHA: head, BaseBranch: i.PR.BaseBranch, DeleteBranch: o.DeleteBranch}
	if err := f.Store.SetAutoMerge(ctx, a); err != nil {
		return "", nil, err
	}
	sha, err = f.autoMerge(ctx, i.ID)
	var w waitingError
	switch {
	case errors.As(err, &w):
	case err != nil && sha == "":
		_, derr := f.Store.DeleteAutoMerge(context.WithoutCancel(ctx), i.ID)
		return "", nil, errors.Join(err, derr)
	case sha == "": // the loop was faster
		if i, err = f.Store.IssueByID(ctx, i.ID); err == nil && i.State != "merged" {
			err = errors.New("the request to merge was cancelled meanwhile")
		}
		if err != nil {
			return "", nil, err
		}
		return i.PR.MergeSHA, nil, nil
	default:
		return sha, nil, err
	}
	err = f.Store.RecordIssueEvent(ctx, store.IssueEvent{RepoID: r.ID, ActorID: actor.ID, IssueID: i.ID, Kind: "pr", For: store.ForWatchers,
		Summary: fmt.Sprintf("%s set PR #%d to merge into %s when its checks pass", actor.Name, i.Number, i.PR.BaseBranch)})
	if err != nil {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Int64("pr", i.Number).Msg("event of an automatic merge lost")
	}
	f.audited(ctx, actor, "pr.auto_merge", r.FullName(), "pr=%d head=%s base=%s method=%s", i.Number, head, i.PR.BaseBranch, o.Method)
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return "", w, nil
}

// CancelAutoMerge takes back a request to merge: one's own, or with write access
// anybody's.
func (f *Forge) CancelAutoMerge(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) error {
	if !actor.CanWriteScope(store.ScopeIssues) || f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return f.refused(ctx, actor, r)
	}
	if i == nil || i.RepoID != r.ID {
		return store.ErrNotFound
	}
	// with the lock, no merge is under way when this returns
	mu := &f.mergeMu[uint64(r.ID)%uint64(len(f.mergeMu))]
	mu.Lock()
	defer mu.Unlock()
	a, err := f.Store.AutoMerge(ctx, i.ID)
	if err != nil {
		return err
	}
	if a == nil {
		return errors.New("the pull request isn't set to merge automatically")
	}
	if a.UserID != actor.ID && f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return f.refused(ctx, actor, r)
	}
	return f.dropAutoMerge(ctx, r, i, actor.ID, 0, "", fmt.Sprintf("%s cancelled the automatic merge of PR #%d", actor.Name, i.Number))
}

// dropAutoMerge forgets the request to merge i, if there is one, and tells who
// made it why. changeID is the ref change it follows from, or 0.
func (f *Forge) dropAutoMerge(ctx context.Context, r *store.Repo, i *store.Issue, actorID, changeID int64, why, summary string) error {
	a, err := f.Store.AutoMerge(ctx, i.ID)
	if err != nil || a == nil {
		return err
	}
	if summary == "" {
		summary = fmt.Sprintf("PR #%d no longer merges automatically: %s", i.Number, why)
	}
	ev := store.IssueEvent{ChangeID: changeID, RepoID: r.ID, ActorID: actorID, IssueID: i.ID, Kind: "pr", Summary: summary, For: store.ForMentioned}
	if why != "" || actorID != a.UserID { // not if they cancelled it themselves
		ev.Tell = a.UserID
	}
	if err := f.Store.RecordIssueEvent(ctx, ev); err != nil {
		return err
	}
	_, err = f.Store.DeleteAutoMerge(ctx, i.ID)
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return err
}

// autoMerge carries out the request to merge a pull request, if it can be. It
// fails with a waitingError if it can't yet, and returns "" if there is none.
func (f *Forge) autoMerge(ctx context.Context, issueID int64) (sha string, err error) {
	a, err := f.Store.AutoMerge(ctx, issueID)
	if err != nil || a == nil {
		return "", err
	}
	i, err := f.Store.IssueByID(ctx, issueID)
	if err != nil {
		return "", err
	}
	r, err := f.Store.RepoByID(ctx, i.RepoID)
	if err != nil {
		return "", err
	}
	u, err := f.autoMergeActor(ctx, a)
	if err != nil {
		return "", err
	}
	for n := 1; ; n++ {
		sha, err = f.mergePR(ctx, u, r, i, a.Method, a.HeadSHA, a)
		var w waitingError
		if err == nil || n == autoMergeTries || ctx.Err() != nil || errors.As(err, &w) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrHeadMoved) || errors.Is(err, errMergeConflict) {
			break
		}
	}
	if err == nil && sha != "" && a.DeleteBranch {
		if derr := f.DeleteBranch(ctx, u, r, i.PR.HeadBranch); derr != nil {
			err = fmt.Errorf("the pull request is merged, but its branch could not be deleted: %w", derr)
		}
	}
	return sha, err
}

// autoMergeWork is what AutoMergeLoop has to look at.
type autoMergeWork struct {
	mu   sync.Mutex
	ids  map[int64]bool // pull requests
	wake chan struct{}
}

// wakeAutoMerge has the loop look at the pull requests that are to be merged at
// commit head, or at all if it is "".
func (f *Forge) wakeAutoMerge(ctx context.Context, head string) {
	ids, err := f.Store.AutoMerges(ctx, head)
	if err != nil {
		f.Log.Error().Err(err).Msg("looking for automatic merges")
	}
	if len(ids) == 0 {
		return
	}
	w := &f.autoMerges
	w.mu.Lock()
	for _, id := range ids {
		w.ids[id] = true
	}
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// AutoMergeLoop merges the pull requests that are set to, one after another.
func (f *Forge) AutoMergeLoop(ctx context.Context) {
	f.wakeAutoMerge(ctx, "") // what happened while the server was down
	w := &f.autoMerges
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		}
		w.mu.Lock()
		ids := w.ids
		w.ids = map[int64]bool{}
		w.mu.Unlock()
		for id := range ids {
			if ctx.Err() != nil {
				return // the next start looks at all
			}
			f.runAutoMerge(ctx, id)
		}
	}
}

func (f *Forge) runAutoMerge(ctx context.Context, id int64) {
	sha, err := f.autoMerge(ctx, id)
	var w waitingError
	if err == nil || ctx.Err() != nil || errors.As(err, &w) {
		return
	}
	f.Log.Warn().Err(err).Int64("issue_id", id).Msg("automatic merge")
	if sha != "" {
		return
	}
	i, ierr := f.Store.IssueByID(ctx, id)
	if ierr != nil || i.State != "open" {
		return
	}
	r, rerr := f.Store.RepoByID(ctx, i.RepoID)
	if rerr != nil {
		return
	}
	why := "merging it failed. Try it by hand to see why"
	switch {
	case errors.Is(err, ErrArchived):
		why = "the repository is archived"
	case errors.Is(err, ErrForbidden):
		why = "who asked for it may not merge any more"
	case errors.Is(err, ErrHeadMoved):
		why = "it has new commits"
	case errors.Is(err, errMergeConflict):
		why = "it conflicts with " + i.PR.BaseBranch
	}
	if err := f.dropAutoMerge(ctx, r, i, 0, 0, why, ""); err != nil {
		f.Log.Error().Err(err).Int64("issue_id", id).Msg("cancelling an automatic merge")
	}
}

// runFinished does what follows from the end of a pipeline run.
func (f *Forge) runFinished(ctx context.Context, run *store.Run) {
	f.runWebhook(ctx, run)
	if run.Status == store.StatusSuccess {
		f.wakeAutoMerge(ctx, cmp.Or(run.HeadSHA, run.SHA))
	}
}
