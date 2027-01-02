package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

// A changed branch or tag has consequences: events, pull requests, pipelines.
// If the server stops before all of them are done, Recover does the rest at the
// next start. For that, a change is written down before the ref moves (moveRef,
// or the files of a Push) and forgotten when all is done. Each step can be
// repeated: events and runs are unique per change, everything else sets a state.

const (
	// maxChangeAttempts bounds how often a change is tried, in case it is what
	// stops the server.
	maxChangeAttempts = 3
	// gitGrace is how long a git process may go on without the server.
	gitGrace = time.Minute
	// maxBaseSyncPRs bounds how many open PRs targeting a branch are
	// automatically re-triggered on a single base branch update.
	maxBaseSyncPRs = 100
)

func (f *Forge) step(name string) {
	if f.CI.Step != nil {
		f.CI.Step(name)
	}
}

// moveRef records c, a change by actor that frg makes itself, and calls move,
// which must change the ref. The caller then calls apply for what follows.
func (f *Forge) moveRef(ctx context.Context, actor *store.User, r *store.Repo, c store.RefChange, move func(context.Context) error) (apply func(), err error) {
	c.RepoID = r.ID
	if actor != nil {
		c.ActorID, c.Repos = actor.ID, actor.OnlyRepos()
	}
	cs := []store.RefChange{c}
	if err := f.Store.AddRefChanges(ctx, cs); err != nil {
		return nil, err
	}
	f.step("change recorded")
	ctx = context.WithoutCancel(ctx) // from here on, all or nothing
	if err := move(ctx); err != nil {
		if ferr := f.Store.FinishRefChange(ctx, cs[0].ID); ferr != nil {
			f.Log.Error().Err(ferr).Str("repo", r.FullName()).Str("ref", c.Ref).Msg("forgetting a change that failed")
		}
		return nil, err
	}
	f.step("ref moved")
	return func() { f.applyChanges(ctx, r, cs) }, nil
}

// applyChanges does what follows from changes of r by one actor.
func (f *Forge) applyChanges(ctx context.Context, r *store.Repo, cs []store.RefChange) {
	if len(cs) == 0 {
		return
	}
	if !cs[0].Wiki {
		f.Store.TouchRepo(ctx, r.ID)
		// First push: point HEAD at what was pushed if the default branch doesn't
		// exist — unless a protection rule already guards the configured default
		// branch (preventing a non-admin writer from hijacking DefaultBranch and
		// scheduled pipelines before the protected default branch is created).
		g := f.Git(r)
		if _, err := g.ResolveRef(ctx, "refs/heads/"+r.DefaultBranch); err != nil {
			allowSwitch := true
			if _, protected, rerr := f.BranchRule(ctx, r, r.DefaultBranch); rerr == nil && protected {
				allowSwitch = false
				if cs[0].ActorID > 0 {
					if actor, aerr := f.Store.UserByID(ctx, cs[0].ActorID); aerr == nil && f.Store.AccessLevel(ctx, actor, r) >= store.AccessAdmin {
						allowSwitch = true
					}
				}
			}
			if allowSwitch {
				for _, c := range cs {
					if strings.HasPrefix(c.Ref, "refs/heads/") && c.New != gitx.ZeroSHA {
						r.DefaultBranch = strings.TrimPrefix(c.Ref, "refs/heads/")
						g.SetHead(ctx, r.DefaultBranch)
						f.Store.SetDefaultBranch(ctx, r.ID, r.DefaultBranch)
						break
					}
				}
			}
		}
		f.queuePushMirrors(ctx, r)
		for _, c := range cs {
			if c.Ref == "refs/heads/"+r.DefaultBranch {
				if err := f.indexSchedules(ctx, r); err != nil {
					f.Log.Error().Err(err).Str("repo", r.FullName()).Msg("reading pipeline schedules")
				}
				break
			}
		}
	}
	who := f.actorName(ctx, cs[0].ActorID, cs[0].Who)
	for _, c := range cs {
		err := f.Store.StartRefChange(ctx, c.ID)
		if err == nil {
			f.step("change started")
			err = f.applyChange(ctx, r, c, who)
		}
		if err == nil {
			f.step("change done")
			err = f.Store.FinishRefChange(ctx, c.ID)
		}
		if err != nil {
			f.Log.Error().Err(err).Str("repo", r.FullName()).Str("ref", c.Ref).Msg("not everything that follows from a push is done; the next start tries again")
		}
	}
	f.Broker.Publish(fmt.Sprintf("repo:%d", r.ID))
}

// actorName is what to call who made a change.
func (f *Forge) actorName(ctx context.Context, id int64, who string) string {
	if u, err := f.Store.UserByID(ctx, id); err == nil {
		return u.Name
	} else if who == "" {
		return "someone"
	}
	return who
}

func (f *Forge) applyChange(ctx context.Context, r *store.Repo, c store.RefChange, who string) error {
	event := func(kind, format string, args ...any) error {
		return f.Store.RecordChangeEvent(ctx, c.ID, r.ID, c.ActorID, kind, who+" "+fmt.Sprintf(format, args...))
	}
	if c.Wiki {
		defer f.Broker.Publish(fmt.Sprintf("wiki:%d", r.ID))
		return event("wiki", "pushed to the wiki")
	}
	if c.MergedPR != 0 {
		if err := f.applyMerge(ctx, r, c, func(issueID int64, kind, format string, args ...any) error {
			return f.Store.RecordIssueEvent(ctx, store.IssueEvent{ChangeID: c.ID, RepoID: r.ID, ActorID: c.ActorID, IssueID: issueID, Kind: kind, Summary: who + " " + fmt.Sprintf(format, args...), Tell: tell(c, issueID)})
		}); err != nil {
			return err
		}
	}
	g := f.Git(r)
	name := strings.TrimPrefix(strings.TrimPrefix(c.Ref, "refs/heads/"), "refs/tags/")
	isTag := strings.HasPrefix(c.Ref, "refs/tags/")
	if c.New == "" { // an annotated tag's ref points at the tag object, not at the commit
		refs, err := g.RefMap(ctx)
		if err != nil {
			return err
		}
		if c.New = refs[c.Ref]; c.New == "" {
			return nil // deleted meanwhile
		}
	}
	var err error
	var commits []gitx.Commit
	switch {
	case c.New == gitx.ZeroSHA:
		if err := event("push", "deleted %s", name); err != nil {
			return err
		}
		return f.pushWebhook(ctx, r, c, who, nil)
	case isTag:
		err = event("tag", "pushed tag %s", name)
	case c.Old == gitx.ZeroSHA:
		err = event("push", "created branch %s", name)
	default:
		commits, _ = g.CommitsBetween(ctx, c.Old, c.New)
		err = event("push", "pushed %d commit(s) to %s", len(commits), name)
	}
	if err != nil {
		return err
	}
	if !isTag && c.ActorID != 0 && c.MergedPR == 0 && name != r.DefaultBranch {
		// only for a suggestion: nothing else has to wait or fail for it
		if err := f.Store.AddRecentPush(ctx, c.ActorID, r.ID, name); err != nil {
			f.Log.Warn().Err(err).Str("repo", r.FullName()).Msg("remembering a push")
		}
	}
	f.step("push event")
	if err := f.pushWebhook(ctx, r, c, who, commits); err != nil {
		return err
	}

	var changed []string
	if c.Old != gitx.ZeroSHA {
		changed, _ = g.ChangedFiles(ctx, c.Old, c.New)
	}
	kind := "push"
	if isTag {
		kind = "tag"
	}
	var cierr error
	if !c.NoCI { // mirrored commits don't run pipelines unless the mirror says so
		_, cierr = f.CI.Dispatch(ctx, r, ci.Trigger{Kind: kind, Ref: c.Ref, SHA: c.New, ActorID: c.ActorID, ActorRepos: c.Repos, ChangedFiles: changed,
			Protected: f.onProtected(ctx, r, c.Ref, c.New), ChangeID: c.ID})
	}
	f.step("push dispatched")
	if isTag {
		return cierr
	}
	return errors.Join(cierr, f.syncPRs(ctx, r, c))
}

// tell is who waits for the merge c of a pull request, if it is issueID.
func tell(c store.RefChange, issueID int64) int64 {
	if c.Auto && issueID == c.MergedPR {
		return c.ActorID
	}
	return 0
}

// applyMerge finishes the pull request that c merged.
func (f *Forge) applyMerge(ctx context.Context, r *store.Repo, c store.RefChange, event func(issueID int64, kind, format string, args ...any) error) error {
	i, err := f.Store.IssueByID(ctx, c.MergedPR)
	if err != nil {
		return err
	}
	if err := f.Store.MarkMerged(ctx, i.ID, c.ActorID, c.New); err != nil {
		return err
	}
	f.step("marked merged")
	f.linkMergedLFS(ctx, r, i.PR.HeadRepoID, c.New, c.Old)
	if err := event(i.ID, "pr", "merged PR #%d into %s", i.Number, i.PR.BaseBranch); err != nil {
		return err
	}
	f.step("merge event")
	i.State, i.PR.MergeSHA = "merged", c.New
	if err := f.prWebhook(ctx, r, i, "merged", f.actorName(ctx, c.ActorID, c.Who), fmt.Sprintf("change:%d:merged", c.ID)); err != nil {
		return err
	}
	if err := f.closeIssues(ctx, r, i, c, event); err != nil {
		return err
	}
	if err := f.retargetStack(ctx, r, i, c); err != nil {
		return err
	}
	f.step("stack retargeted")
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return nil
}

// syncPRs updates the open pull requests whose head is the branch c changed,
// and triggers fresh merge-result pipelines for open PRs targeting that branch
// when merge-result pipelines are enabled.
// If a later push has moved the branch on, that push updates them instead, so
// that one finishing late can't set a pull request back to an older commit.
func (f *Forge) syncPRs(ctx context.Context, r *store.Repo, c store.RefChange) error {
	mu := &f.prSyncMu[uint64(r.ID)%uint64(len(f.prSyncMu))]
	mu.Lock()
	if tip, err := f.Git(r).ResolveRef(ctx, c.Ref); err != nil || tip != c.New {
		mu.Unlock()
		return nil
	}
	branch := strings.TrimPrefix(c.Ref, "refs/heads/")
	prs, err := f.Store.OpenPRsForHead(ctx, r.ID, branch)
	var forkPRs []*store.Issue
	for _, pr := range prs {
		if c.Attempts == 0 && pr.PR.HeadSHA == c.New {
			continue // opened since the push, with its pipelines
		}
		if pr.RepoID == r.ID {
			err = errors.Join(err, f.syncPRLocked(ctx, r, pr, r, c.New, c))
		} else {
			forkPRs = append(forkPRs, pr)
		}
	}
	if !c.NoCI && !r.Mirror {
		err = errors.Join(err, f.syncBasePRsLocked(ctx, r, branch, c))
	}
	mu.Unlock()
	for _, pr := range forkPRs {
		base, berr := f.Store.RepoByID(ctx, pr.RepoID)
		if berr == nil {
			berr = f.syncPR(ctx, base, pr, r, c.New, c)
		}
		err = errors.Join(err, berr)
	}
	return err
}

// syncPR mirrors the head commit into the base repo and runs PR pipelines. c is
// the change it follows from; for a new pull request it has only an actor.
func (f *Forge) syncPR(ctx context.Context, base *store.Repo, pr *store.Issue, head *store.Repo, sha string, c store.RefChange) error {
	mu := &f.prSyncMu[uint64(base.ID)%uint64(len(f.prSyncMu))]
	mu.Lock()
	defer mu.Unlock()
	return f.syncPRLocked(ctx, base, pr, head, sha, c)
}

func (f *Forge) syncPRLocked(ctx context.Context, base *store.Repo, pr *store.Issue, head *store.Repo, sha string, c store.RefChange) error {
	ref := fmt.Sprintf("refs/pull/%d/head", pr.Number)
	bg := f.Git(base)
	if base.ID != head.ID {
		if err := bg.FetchRef(ctx, f.RepoPath(head), "refs/heads/"+pr.PR.HeadBranch, ref); err != nil {
			return fmt.Errorf("fetch pr head: %w", err)
		}
	} else if err := bg.UpdateRef(ctx, ref, sha, ""); err != nil {
		return fmt.Errorf("update pr ref: %w", err)
	}
	f.step("pr ref moved")
	f.recordRevision(ctx, base, pr, sha, c.ActorID)
	// before the head is set: afterwards, nothing tells that it changed
	if pr.PR.HeadSHA != "" && pr.PR.HeadSHA != sha {
		if err := f.Store.RecordIssueEvent(ctx, store.IssueEvent{ChangeID: c.ID, RepoID: base.ID, ActorID: c.ActorID, IssueID: pr.ID, Kind: "pr",
			Summary: fmt.Sprintf("PR #%d updated to %s", pr.Number, sha[:8]), For: store.ForWatchers}); err != nil {
			return err
		}
		if c.ID != 0 {
			now := *pr
			pr := *pr.PR
			pr.HeadSHA, now.PR = sha, &pr
			if err := f.prWebhook(ctx, base, &now, "updated", f.actorName(ctx, c.ActorID, c.Who), fmt.Sprintf("change:%d:pr:%d", c.ID, now.Number)); err != nil {
				return err
			}
		}
	}
	if pr.PR.HeadSHA != sha {
		if err := f.dropAutoMerge(ctx, base, pr, c.ActorID, c.ID, "it has new commits", ""); err != nil {
			return err
		}
	}
	f.step("pr event")
	if err := f.Store.SetPRHead(ctx, pr.ID, sha); err != nil {
		return err
	}
	f.step("pr head set")
	fromFork := base.ID != head.ID
	hold := fromFork && !f.trusted(ctx, c.ActorID, base)
	mr, err := f.mergeResultEnabled(ctx, base, pr.PR.BaseBranch)
	if err != nil {
		return err
	}
	if mr {
		return f.dispatchMergeResultLocked(ctx, base, pr, sha, fromFork, hold, c.ActorID, c.ID)
	}
	// for `paths` filters: everything the pull request changes, not just this push
	var changed []string
	if mb, err := bg.MergeBase(ctx, "refs/heads/"+pr.PR.BaseBranch, sha); err == nil {
		changed, _ = bg.ChangedFiles(ctx, mb, sha)
	}
	_, err = f.CI.Dispatch(ctx, base, ci.Trigger{Kind: "pull_request", Ref: ref, SHA: sha, PRNumber: pr.Number, BaseBranch: pr.PR.BaseBranch,
		ChangedFiles: changed, FromFork: fromFork, Hold: hold, ActorID: c.ActorID, ChangeID: c.ID})
	return err
}

func mergeRef(prNumber int64) string { return fmt.Sprintf("refs/pull/%d/merge", prNumber) }

func (f *Forge) mergeResultEnabled(ctx context.Context, r *store.Repo, branch string) (bool, error) {
	rule, ok, err := f.BranchRule(ctx, r, branch)
	if err != nil {
		return false, err
	}
	return ok && rule.MergeResult, nil
}

// syncBasePRsLocked re-triggers merge-result pipelines for open PRs targeting
// branch when merge-result pipelines are enabled on that branch.
func (f *Forge) syncBasePRsLocked(ctx context.Context, r *store.Repo, branch string, c store.RefChange) error {
	mr, err := f.mergeResultEnabled(ctx, r, branch)
	if err != nil || !mr {
		return err
	}
	prs, err := f.Store.OpenPRsForBaseRecent(ctx, r.ID, branch, maxBaseSyncPRs)
	if err != nil {
		return err
	}
	bg := f.Git(r)
	var allErr error
	for _, pr := range prs {
		headSHA, err := bg.ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/head", pr.Number))
		if err != nil {
			continue
		}
		fromFork := pr.PR.HeadRepoID != r.ID
		hold := fromFork && !f.prHeadTrusted(ctx, r, pr, headSHA)
		// Attribute merge-result runs to the PR head's pusher/author, never the
		// base-branch pusher, to prevent confused-deputy privilege escalation.
		prActorID := f.prHeadActorID(ctx, pr, headSHA)
		allErr = errors.Join(allErr, f.dispatchMergeResultLocked(ctx, r, pr, headSHA, fromFork, hold, prActorID, c.ID))
	}
	return allErr
}

func (f *Forge) prHeadActorID(ctx context.Context, pr *store.Issue, headSHA string) int64 {
	if revs, err := f.Store.PRRevisions(ctx, pr.ID); err == nil && len(revs) > 0 {
		last := revs[len(revs)-1]
		if last.HeadSHA == headSHA && last.PusherID > 0 {
			return last.PusherID
		}
	}
	return pr.AuthorID
}

// prHeadTrusted reports whether the person who pushed the pull request's
// current head commit has write access to base. Base branch pushes by a
// maintainer must never implicitly trust code from an outsider's fork.
func (f *Forge) prHeadTrusted(ctx context.Context, base *store.Repo, pr *store.Issue, headSHA string) bool {
	revs, err := f.Store.PRRevisions(ctx, pr.ID)
	if err != nil {
		return false
	}
	if len(revs) > 0 {
		last := revs[len(revs)-1]
		if last.HeadSHA != headSHA {
			return false
		}
		return f.trusted(ctx, last.PusherID, base)
	}
	return f.trusted(ctx, pr.AuthorID, base)
}

// ensureMergeRef updates refs/pull/<n>/merge to a merge commit combining
// baseSHA and headSHA, reusing the existing ref if its parents already match.
// On conflict, the ref is removed and gitx.ErrConflict is returned.
func (f *Forge) ensureMergeRef(ctx context.Context, base *store.Repo, pr *store.Issue, baseSHA, headSHA string) (mergeSHA string, conflicts []string, err error) {
	bg := f.Git(base)
	ref := mergeRef(pr.Number)
	if existing, err := bg.ResolveRef(ctx, ref); err == nil {
		if cm, err := bg.Commit(ctx, existing); err == nil && len(cm.Parents) == 2 && cm.Parents[0] == baseSHA && cm.Parents[1] == headSHA {
			return existing, nil, nil
		}
	}
	msg := fmt.Sprintf("Merge pull request #%d (%s into %s)", pr.Number, shortSHA(headSHA), pr.PR.BaseBranch)
	sig := gitx.Signature{Name: "frg", Email: "frg@localhost"}
	mergeSHA, conflicts, err = bg.MergeCommit(ctx, baseSHA, headSHA, msg, sig)
	if err != nil {
		if errors.Is(err, gitx.ErrConflict) {
			_ = bg.DeleteRef(ctx, ref)
		}
		return "", conflicts, err
	}
	if err := bg.UpdateRef(ctx, ref, mergeSHA, ""); err != nil {
		return "", nil, fmt.Errorf("update pr merge ref: %w", err)
	}
	return mergeSHA, nil, nil
}

func (f *Forge) cancelStaleMergeRuns(ctx context.Context, repoID, prNumber int64, headSHA, baseSHA string) {
	ids, err := f.Store.StaleMergeRuns(ctx, repoID, prNumber, headSHA, baseSHA)
	if err != nil {
		return
	}
	for _, id := range ids {
		if err := f.CI.Cancel(ctx, id); err != nil {
			f.Log.Warn().Err(err).Int64("run", id).Msg("cancelling stale merge-result run")
		}
	}
}

func (f *Forge) dispatchMergeResultLocked(ctx context.Context, base *store.Repo, pr *store.Issue, headSHA string, fromFork, hold bool, actorID, changeID int64) error {
	bg := f.Git(base)
	baseSHA, err := bg.ResolveRef(ctx, "refs/heads/"+pr.PR.BaseBranch)
	if err != nil {
		return err
	}
	mergeSHA, conflicts, err := f.ensureMergeRef(ctx, base, pr, baseSHA, headSHA)
	if errors.Is(err, gitx.ErrConflict) {
		f.cancelStaleMergeRuns(ctx, base.ID, pr.Number, "", "")
		if len(conflicts) > 0 {
			_ = f.Store.RecordIssueEvent(ctx, store.IssueEvent{ChangeID: changeID, RepoID: base.ID, ActorID: actorID, IssueID: pr.ID, Kind: "pr", For: store.ForWatchers,
				Summary: fmt.Sprintf("PR #%d conflicts with %s (%s); merge-result pipelines skipped", pr.Number, pr.PR.BaseBranch, strings.Join(conflicts, ", "))})
		}
		f.Broker.Publish(fmt.Sprintf("issue:%d", pr.ID))
		return nil
	}
	if err != nil {
		return err
	}
	f.cancelStaleMergeRuns(ctx, base.ID, pr.Number, headSHA, baseSHA)
	changed, err := bg.ChangedFiles(ctx, baseSHA, mergeSHA)
	if err != nil {
		if mb, merr := bg.MergeBase(ctx, baseSHA, headSHA); merr == nil {
			changed, _ = bg.ChangedFiles(ctx, mb, headSHA)
		}
	}
	_, err = f.CI.Dispatch(ctx, base, ci.Trigger{
		Kind:         "pull_request",
		Ref:          mergeRef(pr.Number),
		SHA:          mergeSHA,
		HeadSHA:      headSHA,
		BaseSHA:      baseSHA,
		PRNumber:     pr.Number,
		BaseBranch:   pr.PR.BaseBranch,
		ChangedFiles: changed,
		FromFork:     fromFork,
		Hold:         hold,
		ActorID:      actorID,
		ChangeID:     changeID,
	})
	f.Broker.Publish(fmt.Sprintf("issue:%d", pr.ID))
	return err
}

// refreshPRMergeResult dispatches merge-result pipelines for an open PR if
// none exist yet for its current (headSHA, baseSHA).
func (f *Forge) refreshPRMergeResult(ctx context.Context, base *store.Repo, pr *store.Issue, actorID int64) {
	mu := &f.prSyncMu[uint64(base.ID)%uint64(len(f.prSyncMu))]
	mu.Lock()
	defer mu.Unlock()
	if pr.State != "open" || pr.PR == nil || base.Mirror {
		return
	}
	mr, err := f.mergeResultEnabled(ctx, base, pr.PR.BaseBranch)
	if err != nil || !mr {
		return
	}
	bg := f.Git(base)
	headSHA, err := bg.ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/head", pr.Number))
	if err != nil {
		return
	}
	baseSHA, err := bg.ResolveRef(ctx, "refs/heads/"+pr.PR.BaseBranch)
	if err != nil {
		return
	}
	if existing, err := f.Store.RunsForPRMerge(ctx, base.ID, pr.Number, headSHA, baseSHA); err == nil && len(existing) > 0 {
		return
	}
	fromFork := pr.PR.HeadRepoID != base.ID
	hold := fromFork && !f.prHeadTrusted(ctx, base, pr, headSHA)
	prActorID := f.prHeadActorID(ctx, pr, headSHA)
	if err := f.dispatchMergeResultLocked(ctx, base, pr, headSHA, fromFork, hold, prActorID, 0); err != nil {
		f.Log.Error().Err(err).Str("repo", base.FullName()).Int64("pr", pr.Number).Msg("refresh merge-result pipeline")
	}
}

// ------------------------------------------------------------------ recovery

// Recover finds the changes that an earlier server process didn't finish. Call
// it once, before the server accepts anything new, and only in the server:
// another process would take changes away from it. The returned function
// finishes them; that can take a while.
func (f *Forge) Recover(ctx context.Context) (finish func()) {
	var late []string
	files, err := os.ReadDir(f.Cfg.Path("pushes"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.Log.Error().Err(err).Msg("looking for unfinished pushes")
	}
	for _, e := range files {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if ok {
			if _, wait := f.recoverPush(ctx, id, false); wait {
				late = append(late, id)
			}
		}
	}
	for _, e := range files { // what is left of pushes that are recorded
		id := strings.TrimSuffix(strings.TrimSuffix(e.Name(), ".json"), ".pre")
		if _, err := os.Stat(f.pushFile(id + ".json")); errors.Is(err, os.ErrNotExist) {
			f.removePush(id)
		}
	}

	all, err := f.Store.RefChanges(ctx)
	if err != nil {
		f.Log.Error().Err(err).Msg("looking for unfinished ref changes")
	}
	var todo []store.RefChange
	for _, c := range all {
		log := f.Log.With().Str("ref", c.Ref).Int64("repo_id", c.RepoID).Logger()
		var err error
		switch {
		case c.Attempts >= maxChangeAttempts:
			log.Error().Int("attempts", c.Attempts).Msg("giving up on what follows from a push: pipelines, events or pull requests can be missing")
			err = f.Store.FinishRefChange(ctx, c.ID)
		case !c.Moved && !f.changeHappened(ctx, c):
			err = f.Store.FinishRefChange(ctx, c.ID)
		default:
			todo = append(todo, c)
			if c.MergedPR != 0 { // or somebody could merge it again
				err = f.Store.MarkMerged(ctx, c.MergedPR, c.ActorID, c.New)
			}
		}
		if err != nil {
			log.Error().Err(err).Msg("unfinished ref change")
		}
	}
	return func() {
		f.finishChanges(ctx, todo)
		if len(late) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(gitGrace):
		}
		for _, id := range late {
			cs, _ := f.recoverPush(ctx, id, true)
			f.finishChanges(ctx, cs)
		}
	}
}

func (f *Forge) finishChanges(ctx context.Context, cs []store.RefChange) {
	for _, c := range cs {
		if ctx.Err() != nil {
			return // the next start goes on
		}
		r, err := f.Store.RepoByID(ctx, c.RepoID)
		if err != nil {
			f.Log.Error().Err(err).Int64("repo_id", c.RepoID).Str("ref", c.Ref).Msg("unfinished ref change")
			continue
		}
		f.Log.Info().Str("repo", r.FullName()).Str("ref", c.Ref).Msg("finishing a push from before the restart")
		f.applyChanges(context.WithoutCancel(ctx), r, []store.RefChange{c})
	}
}

// recoverPush records what push id changed before the server stopped. It
// reports wait, and does nothing, if git may still be at work on it: without
// the server it runs on to its end. With last it doesn't wait any longer.
func (f *Forge) recoverPush(ctx context.Context, id string, last bool) (cs []store.RefChange, wait bool) {
	log := f.Log.With().Str("push", id).Logger()
	b, err := os.ReadFile(f.pushFile(id + ".json"))
	if err != nil {
		log.Error().Err(err).Msg("unfinished push")
		return nil, false
	}
	var info pushInfo
	if err := json.Unmarshal(b, &info); err != nil { // stopped before git was started
		f.removePush(id)
		return nil, false
	}
	r, err := f.Store.RepoByID(ctx, info.Repo)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			f.removePush(id)
		} else {
			log.Error().Err(err).Msg("unfinished push")
		}
		return nil, false
	}
	refs, err := info.git(f, r).RefMap(ctx)
	if err != nil {
		log.Error().Err(err).Str("repo", r.FullName()).Msg("unfinished push")
		return nil, false
	}
	var ups []RefUpdate
	if info.Before != nil {
		ups = DiffRefs(info.Before, refs)
	} else {
		done, _ := os.ReadFile(f.pushFile(id))
		if ups = parseUpdates(string(done)); len(ups) == 0 {
			// git didn't get to its end, or there is nothing it could do
			wanted, _ := os.ReadFile(f.pushFile(id + ".pre"))
			all := parseUpdates(string(wanted))
			for _, u := range all {
				if f.happened(ctx, info.git(f, r), refs, u) {
					ups = append(ups, u)
				}
			}
			if st, err := os.Stat(f.pushFile(id + ".pre")); err == nil && !last && len(ups) < len(all) && time.Since(st.ModTime()) < gitGrace {
				return nil, true
			}
		}
	}
	cs = info.changes(id, ups)
	for i := range cs {
		cs[i].Moved = true
	}
	if err := f.Store.AddRefChanges(ctx, cs); err != nil {
		log.Error().Err(err).Str("repo", r.FullName()).Msg("unfinished push")
		return nil, false
	}
	f.removePush(id)
	return cs, false
}

func (f *Forge) changeHappened(ctx context.Context, c store.RefChange) bool {
	r, err := f.Store.RepoByID(ctx, c.RepoID)
	if err != nil {
		return false
	}
	g := f.Git(r)
	refs, err := g.RefMap(ctx)
	return err == nil && f.happened(ctx, g, refs, RefUpdate{Ref: c.Ref, Old: c.Old, New: c.New})
}

// happened reports whether update u took place, going by the refs of g. Another
// one can have followed.
func (f *Forge) happened(ctx context.Context, g *gitx.Repo, refs map[string]string, u RefUpdate) bool {
	now, ok := refs[u.Ref]
	switch {
	case u.New == gitx.ZeroSHA:
		return !ok
	case !ok:
		return false
	case u.New == "" || u.New == now:
		return true
	}
	return now != u.Old && g.IsAncestor(ctx, u.New, now) && !g.IsAncestor(ctx, u.New, u.Old)
}
