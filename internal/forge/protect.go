package forge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/sigverify"
	"github.com/cooperspencer/frg/internal/store"
)

// Protection of branches and tags. Rules are enforced in three places:
//   - pushes (SSH and HTTP): git runs a pre-receive hook, the forge binary
//     itself (`frg hook pre-receive`), with the rules in its environment
//     (see BeginPush);
//   - pull request merges (MergePR);
//   - branches the server creates or deletes itself (CreateBranch, reverts
//     and cherry-picks, DeleteBranch), and tags (CreateTag, CreateRelease,
//     DeleteTag).

// Protections lists a repository's rules (readers may see them).
func (f *Forge) Protections(ctx context.Context, actor *store.User, r *store.Repo) ([]protect.Rule, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrNotFound
	}
	return f.Store.Protections(ctx, r.ID)
}

// SetProtection creates or replaces a rule (repository admins).
func (f *Forge) SetProtection(ctx context.Context, actor *store.User, r *store.Repo, rule protect.Rule) error {
	if !actor.CanWriteScope(store.ScopeAdmin) || f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	if err := rule.Validate(); err != nil {
		return err
	}
	mu := &f.mergeMu[uint64(r.ID)%uint64(len(f.mergeMu))]
	mu.Lock()
	err := f.Store.SaveProtection(ctx, r.ID, rule)
	mu.Unlock()
	if err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s protected %s (%s)", actor.Name, rule.Title(), rule.Summary()))
	f.wakeAutoMerge(ctx, "") // it can ask for less now
	f.audited(ctx, actor, "protection.set", r.FullName(), "%s: %s", rule.Title(), rule.Summary())
	if !rule.IsTag() && rule.MergeResult {
		if prs, err := f.Store.ListIssues(ctx, r.ID, store.IssueFilter{PRs: true, State: "open", Limit: maxBaseSyncPRs}); err == nil {
			for _, pr := range prs {
				if pr.PR != nil && rule.Matches(pr.PR.BaseBranch) {
					f.refreshPRMergeResult(ctx, r, pr, actor.ID)
				}
			}
		}
	}
	return nil
}

func (f *Forge) RemoveProtection(ctx context.Context, actor *store.User, r *store.Repo, pattern string) error {
	if !actor.CanWriteScope(store.ScopeAdmin) || f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
		return ErrForbidden
	}
	mu := &f.mergeMu[uint64(r.ID)%uint64(len(f.mergeMu))]
	mu.Lock()
	err := f.Store.DeleteProtection(ctx, r.ID, pattern)
	mu.Unlock()
	if err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s removed the protection of %s", actor.Name, protect.Rule{Pattern: pattern}.Title()))
	f.wakeAutoMerge(ctx, "")
	f.audited(ctx, actor, "protection.remove", r.FullName(), "%s", protect.Rule{Pattern: pattern}.Title())
	return nil
}

// rules are r's protection rules, for enforcing them: whatever they protect
// must be refused if they can't be read.
func (f *Forge) rules(ctx context.Context, r *store.Repo) ([]protect.Rule, error) {
	rules, err := f.Store.Protections(ctx, r.ID)
	if err != nil {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Msg("reading protection rules")
		return nil, errors.New("the protection rules can't be read; try again later")
	}
	return rules, nil
}

// caseFold: r is on a filesystem, as macOS and Windows have it, where MAIN is
// another name of the branch main, so that rules must match without regard to
// case. Everything that enforces rules needs this, not only the hook.
func (f *Forge) caseFold(r *store.Repo) bool { return protect.IsCaseInsensitiveDir(f.RepoPath(r)) }

// BranchRule is the effective protection of a branch, if any.
func (f *Forge) BranchRule(ctx context.Context, r *store.Repo, branch string) (rule protect.Rule, ok bool, err error) {
	rules, err := f.rules(ctx, r)
	if err != nil {
		return rule, false, err
	}
	rule, ok = protect.EffectiveFold(rules, branch, f.caseFold(r))
	return rule, ok, nil
}

func (f *Forge) protectAccess(ctx context.Context, actor *store.User, r *store.Repo) string {
	if f.Store.AccessLevel(ctx, actor, r) >= store.AccessAdmin {
		return protect.PushAdmin
	}
	return protect.PushWrite
}

// PushHook returns the git config and environment that make a push to r
// enforce disallowed refs (refs/replace/*, refs/pull/*, HEAD), live user
// suspension/access checks, and branch/tag protection rules inside pre-receive.
func (f *Forge) PushHook(ctx context.Context, actor *store.User, r *store.Repo) (config, env []string, err error) {
	return f.pushHook(ctx, actor, r, false)
}

func (f *Forge) pushHook(ctx context.Context, actor *store.User, r *store.Repo, wiki bool) (config, env []string, err error) {
	if actor == nil || !actor.Grant.Allows(store.ScopeCode, store.AccessWrite) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, nil, ErrForbidden
	}
	if !f.HooksReady() {
		return nil, nil, errors.New("push refused: git hooks unavailable")
	}
	var rules []protect.Rule
	if !wiki {
		if rules, err = f.rules(ctx, r); err != nil {
			return nil, nil, err
		}
	}
	hint := fmt.Sprintf("%s pr create %s <branch>", f.Cfg.SSHCommand(), r.FullName())
	access := f.protectAccess(ctx, actor, r)
	env = protect.HookEnv(rules, access, hint)
	env = append(env,
		protect.EnvDB+"="+dbPath(f.Cfg),
		fmt.Sprintf("%s=%d", protect.EnvRepoID, r.ID),
	)
	hash, key := actor.PushCredential()
	env = append(env, fmt.Sprintf("%s=%d", protect.EnvActorID, actor.ID),
		protect.EnvTokenHash+"="+hash, protect.EnvKeyFingerprint+"="+key,
		fmt.Sprintf("%s=%t", protect.EnvGrantSite, actor.SiteAdmin()),
		fmt.Sprintf("%s=%t", protect.EnvWiki, wiki))
	grantAdmin := "0"
	if access == protect.PushAdmin {
		grantAdmin = "1"
	}
	env = append(env, protect.EnvGrantAdmin+"="+grantAdmin)
	return []string{"core.hooksPath=" + f.Cfg.Path("hooks")}, env, nil
}

// checkSigned applies the signed commits rule to a change the server makes
// itself, which no pre-receive hook sees.
func (f *Forge) checkSigned(ctx context.Context, r *store.Repo, rules []protect.Rule, access string, u protect.Update) error {
	git := func(stdin []byte, args ...string) ([]byte, error) {
		c := exec.CommandContext(ctx, "git", append([]string{"--git-dir", f.RepoPath(r)}, args...)...)
		c.Env = append(gitx.CleanEnv(), "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1")
		c.Stdin = bytes.NewReader(stdin)
		return gitx.Output(c)
	}
	return protect.CheckSignedFold(rules, access, u, git, func() (*sigverify.Keyring, error) { return f.LoadKeyring(ctx) }, f.caseFold(r))
}

// checkTag applies the rules to a tag the server creates (old is ZeroSHA) or
// deletes (new is ZeroSHA) itself.
func (f *Forge) checkTag(ctx context.Context, actor *store.User, r *store.Repo, name, old, new string) error {
	rules, err := f.rules(ctx, r)
	if err != nil {
		return err
	}
	return protect.CheckPushFold(rules, f.protectAccess(ctx, actor, r), protect.Update{Old: old, New: new, Ref: protect.TagPrefix + name}, nil, f.caseFold(r))
}

// protectNew gives a new repository the default rules even during hook outages.
func (f *Forge) protectNew(ctx context.Context, r *store.Repo) error {
	for _, rule := range protect.DefaultRules() {
		if err := f.Store.SaveProtection(ctx, r.ID, rule); err != nil {
			return err
		}
	}
	return nil
}

// DeleteBranch deletes a branch unless it is the default or protected.
func (f *Forge) DeleteBranch(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return ErrForbidden
	}
	caseFold := f.caseFold(r)
	if name == r.DefaultBranch || (caseFold && strings.EqualFold(name, r.DefaultBranch)) {
		return fmt.Errorf("cannot delete the default branch")
	}
	if r.Mirror {
		return f.ReadOnlyError(ctx, r)
	}
	rules, err := f.rules(ctx, r)
	if err != nil {
		return err
	}
	ref := "refs/heads/" + name
	g := f.Git(r)
	old, err := g.ResolveRef(ctx, ref)
	if err != nil {
		return err
	}
	if err := protect.CheckPushFold(rules, f.protectAccess(ctx, actor, r), protect.Update{Old: old, New: protect.ZeroSHA, Ref: ref}, nil, caseFold); err != nil {
		return err
	}
	apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: ref, Old: old, New: gitx.ZeroSHA},
		func(ctx context.Context) error { return g.DeleteRefOld(ctx, ref, old) })
	if err != nil {
		return err
	}
	apply()
	f.stopReviewEnvironmentsForRef(ctx, actor, r, ref, "branch deleted")
	return nil
}

// MergeBlockers lists what keeps actor from merging pull request i under the
// base branch's protection (nothing if the branch isn't protected, or the
// actor is an admin and the rule lets admins bypass it), and because it is a draft.
func (f *Forge) MergeBlockers(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, st *PRStatus) []string {
	out := f.mergeBlockers(ctx, actor, r, i, st, true)
	if i.PR != nil && i.PR.Draft {
		out = append([]string{"it is a draft"}, out...)
	}
	return out
}

// mergeBlockers is MergeBlockers, where admins can only bypass the rule with bypass.
func (f *Forge) mergeBlockers(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, st *PRStatus, bypass bool) []string {
	if i.PR == nil {
		return nil
	}
	rule, ok, err := f.BranchRule(ctx, r, i.PR.BaseBranch)
	if err != nil {
		return []string{err.Error()}
	}
	if !ok {
		return nil
	}
	admin := f.protectAccess(ctx, actor, r) == protect.PushAdmin
	if admin && rule.AdminBypass && bypass {
		return nil
	}
	var out []string
	if rule.Push == protect.PushAdmin && !admin {
		out = append(out, fmt.Sprintf("only repository admins may merge into %s", i.PR.BaseBranch))
	}
	if rule.Approvals > 0 {
		// Nobody approves their own changes: not the author, and not anyone who
		// pushed commits to this pull request.
		n, why := 0, ""
		for _, u := range st.Approvals {
			switch {
			case u == i.Author:
			case u == st.Pusher:
				why = fmt.Sprintf(" (%s pushed the latest commits, so their approval doesn't count)", u)
			case st.AllPushers[u]:
				why = fmt.Sprintf(" (%s pushed commits to this pull request, so their approval doesn't count)", u)
			default:
				n++
			}
		}
		switch {
		case st.PusherLost:
			out = append(out, "it isn't recorded who pushed the latest commits; push to the pull request again")
		case n < rule.Approvals:
			out = append(out, fmt.Sprintf("needs %d approval(s), has %d%s", rule.Approvals, n, why))
		}
	}
	if rule.BlockOnChanges && len(st.Changes) > 0 {
		out = append(out, "changes requested by "+strings.Join(st.Changes, ", "))
	}
	if rule.BlockOnThreads && st.Unresolved > 0 {
		out = append(out, fmt.Sprintf("%d review thread(s) not resolved", st.Unresolved))
	}
	if len(rule.Checks) > 0 {
		if rule.MergeResult && !st.Mergeable {
			if len(st.Conflicts) > 0 {
				out = append(out, fmt.Sprintf("merge conflict with %s (%s): resolve conflicts so merge-result checks can run", i.PR.BaseBranch, strings.Join(st.Conflicts, ", ")))
			} else {
				out = append(out, fmt.Sprintf("cannot merge with %s: resolve conflicts so merge-result checks can run", i.PR.BaseBranch))
			}
		} else {
			status := map[string]string{}
			for _, run := range st.Checks {
				status[run.Pipeline] = run.Status
			}
			if rule.Checks[0] == "*" {
				switch {
				case len(st.Checks) == 0:
					if rule.MergeResult {
						if st.MergeResultStale {
							out = append(out, "required merge-result checks are outdated for the current "+i.PR.BaseBranch)
						} else {
							out = append(out, "required merge-result checks haven't run for the current "+i.PR.BaseBranch)
						}
					} else {
						out = append(out, "required checks haven't run for the latest commit")
					}
				case !st.ChecksDone:
					if rule.MergeResult {
						out = append(out, "required merge-result checks are still running")
					} else {
						out = append(out, "required checks are still running")
					}
				case !st.ChecksOK:
					if rule.MergeResult {
						out = append(out, "required merge-result checks failed")
					} else {
						out = append(out, "required checks failed")
					}
				}
			} else {
				for _, name := range rule.Checks {
					switch s := status[name]; s {
					case store.StatusSuccess:
					case "":
						if rule.MergeResult {
							if st.MergeResultStale {
								out = append(out, fmt.Sprintf("required merge-result check %q is outdated for the current %s", name, i.PR.BaseBranch))
							} else {
								out = append(out, fmt.Sprintf("required merge-result check %q hasn't run for the current %s", name, i.PR.BaseBranch))
							}
						} else {
							out = append(out, fmt.Sprintf("required check %q hasn't run for the latest commit", name))
						}
					default:
						if rule.MergeResult {
							out = append(out, fmt.Sprintf("required merge-result check %q is %s", name, s))
						} else {
							out = append(out, fmt.Sprintf("required check %q is %s", name, s))
						}
					}
				}
			}
		}
	}
	if rule.RequireSigned {
		unsigned := 0
		for _, c := range st.Commits {
			if c.Verification == nil || !c.Verification.Verified {
				unsigned++
			}
		}
		if unsigned > 0 {
			out = append(out, fmt.Sprintf("%d commit(s) lack a verified signature", unsigned))
		}
	}
	out = append(out, reportPolicyBlockers(rule, st.Reports)...)
	return out
}

func reportPolicyBlockers(rule protect.Rule, reports []*JobReport) []string {
	if rule.MaxCriticalVulns == nil && rule.MaxHighVulns == nil && !rule.BlockOnSecrets &&
		!rule.BlockOnTestFailures && rule.MaxCoverageDrop == nil && rule.MinCoverage == nil {
		return nil
	}
	sum := SummarizeReports(reports)
	var out []string
	if rule.BlockOnTestFailures && sum.Failed > 0 {
		out = append(out, fmt.Sprintf("report policy: %d failing test(s) must be resolved before merging", sum.Failed))
	}
	if rule.MaxCriticalVulns != nil && sum.VulnCritical > *rule.MaxCriticalVulns {
		out = append(out, fmt.Sprintf("report policy: %d critical security finding(s) exceed maximum allowed (%d)", sum.VulnCritical, *rule.MaxCriticalVulns))
	}
	if rule.MaxHighVulns != nil && sum.VulnHigh > *rule.MaxHighVulns {
		out = append(out, fmt.Sprintf("report policy: %d high security finding(s) exceed maximum allowed (%d)", sum.VulnHigh, *rule.MaxHighVulns))
	}
	if rule.BlockOnSecrets && sum.Secrets > 0 {
		out = append(out, fmt.Sprintf("report policy: %d potential secret(s) detected in diff/scan", sum.Secrets))
	}
	if rule.MinCoverage != nil && sum.Lines > 0 {
		cov, _ := sum.Coverage()
		if cov+1e-9 < *rule.MinCoverage {
			out = append(out, fmt.Sprintf("report policy: coverage %.1f%% is below required minimum %.1f%%", cov, *rule.MinCoverage))
		}
	}
	if rule.MaxCoverageDrop != nil && sum.Lines > 0 && sum.BaseLines > 0 {
		if delta, ok := sum.CoverageChange(); ok && delta < -(*rule.MaxCoverageDrop)-1e-9 {
			out = append(out, fmt.Sprintf("report policy: coverage dropped by %.1f pp (max allowed %.1f pp)", -delta, *rule.MaxCoverageDrop))
		}
	}
	return out
}
