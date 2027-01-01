package forge

import (
	"context"
	"errors"
	"fmt"
	stdpath "path"
	"strings"
	"time"
	"unicode"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// MaxWebEditBytes caps single-file edits committed through the forge server.
const MaxWebEditBytes = 2 << 20

// FileEdit describes creating, editing, or renaming a repository file.
type FileEdit struct {
	Branch         string // target branch (defaults to repo's DefaultBranch)
	OldPath        string // existing path when editing/renaming; empty when creating
	Path           string // target relative path in the repository
	Content        []byte // new file content
	Message        string // optional commit message
	Expect         string // expected tip SHA of Branch (optimistic locking)
	NewBranch      string // optional new branch created from Branch to commit onto
	PullRequest    bool   // open a pull request from the new branch into Branch
	AllowOverwrite bool   // allow overwriting Path when OldPath == ""
}

// FileDelete describes deleting a repository file.
type FileDelete struct {
	Branch      string // target branch (defaults to repo's DefaultBranch)
	Path        string // relative path to delete
	Message     string // optional commit message
	Expect      string // expected tip SHA of Branch (optimistic locking)
	NewBranch   string // optional new branch created from Branch to commit onto
	PullRequest bool   // open a pull request from the new branch into Branch
}

// FileEditResult reports where a file commit landed.
type FileEditResult struct {
	SHA    string       `json:"sha"`
	Branch string       `json:"branch"`
	Path   string       `json:"path"`
	PR     *store.Issue `json:"-"`
}

// CleanRepoFilePath validates and normalises a repository-relative file path.
func CleanRepoFilePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("file path is required")
	}
	if len(p) > 512 {
		return "", errors.New("file path is too long")
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return "", fmt.Errorf("invalid file path %q", raw)
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("invalid file path %q", raw)
		}
	}
	segs := strings.Split(p, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			return "", fmt.Errorf("invalid file path %q", raw)
		}
	}
	cleaned := stdpath.Clean(p)
	if cleaned == "." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("invalid file path %q", raw)
	}
	return cleaned, nil
}

func validBranchName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") || strings.Contains(name, "..") || strings.Contains(name, "//") ||
		strings.Contains(name, "@{") || strings.ContainsAny(name, " \t\r\n\x00~^:\\?*[]") {
		return fmt.Errorf("invalid branch name %q", name)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return fmt.Errorf("invalid branch name %q", name)
		}
	}
	return nil
}

func slugForBranch(p string) string {
	base := strings.ToLower(stdpath.Base(p))
	var b strings.Builder
	for _, r := range base {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.':
			b.WriteByte('-')
		}
		if b.Len() >= 32 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "patch"
	}
	return s
}

// EditFile creates, updates, or renames a file in r, enforcing write access,
// mirror read-only checks, optimistic locking, branch protection, and running
// normal post-push hooks (CI pipelines, webhooks, PR updates).
func (f *Forge) EditFile(ctx context.Context, actor *store.User, r *store.Repo, e FileEdit) (*FileEditResult, error) {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	if r.Mirror {
		return nil, f.ReadOnlyError(ctx, r)
	}
	if len(e.Content) > MaxWebEditBytes {
		return nil, fmt.Errorf("file is larger than the %d MiB web editing limit", MaxWebEditBytes>>20)
	}
	newPath, err := CleanRepoFilePath(e.Path)
	if err != nil {
		return nil, err
	}
	oldPath := ""
	if strings.TrimSpace(e.OldPath) != "" {
		if oldPath, err = CleanRepoFilePath(e.OldPath); err != nil {
			return nil, err
		}
	}
	branch := strings.TrimSpace(e.Branch)
	if branch == "" {
		branch = r.DefaultBranch
	}
	if err := validBranchName(branch); err != nil {
		return nil, err
	}

	g := f.Git(r)
	ref := "refs/heads/" + branch
	head, err := g.ResolveRef(ctx, ref)
	if errors.Is(err, gitx.ErrNotFound) {
		head = ""
	} else if err != nil {
		return nil, err
	}
	if head == "" {
		if oldPath != "" {
			return nil, fmt.Errorf("branch %q does not exist", branch)
		}
		if e.PullRequest || strings.TrimSpace(e.NewBranch) != "" {
			return nil, errors.New("cannot open a pull request on an empty repository; commit directly to the default branch first")
		}
		// Only allow creating the initial commit on the default branch when empty.
		if refs, _ := g.RefMap(ctx); len(refs) > 0 {
			return nil, fmt.Errorf("unknown branch %q", branch)
		}
	}
	if e.Expect != "" && head != e.Expect {
		return nil, gitx.ErrStale
	}

	if head != "" {
		if oldPath != "" {
			if _, _, err := g.Blob(ctx, head, oldPath, 1); err != nil {
				return nil, fmt.Errorf("file %q does not exist on %s", oldPath, branch)
			}
			if oldPath != newPath {
				if _, _, err := g.Blob(ctx, head, newPath, 1); err == nil {
					return nil, fmt.Errorf("file %q already exists on %s", newPath, branch)
				}
			}
		} else if !e.AllowOverwrite {
			if _, _, err := g.Blob(ctx, head, newPath, 1); err == nil {
				return nil, fmt.Errorf("file %q already exists on %s", newPath, branch)
			}
		}
	}

	files := map[string][]byte{newPath: e.Content}
	var renameFrom map[string]string
	if oldPath != "" && oldPath != newPath {
		files[oldPath] = nil
		renameFrom = map[string]string{newPath: oldPath}
	}
	tree, err := g.BuildFilesTree(ctx, head, files, renameFrom)
	if err != nil {
		return nil, err
	}
	if head != "" {
		if cur, err := g.TreeOf(ctx, head); err == nil && cur == tree {
			return nil, errors.New("no changes to commit")
		}
	}

	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		switch {
		case oldPath == "":
			msg = "Create " + newPath
		case oldPath != newPath:
			msg = fmt.Sprintf("Rename %s to %s", oldPath, newPath)
		default:
			msg = "Update " + newPath
		}
	}
	return f.commitFileTree(ctx, actor, r, g, branch, head, tree, newPath, msg, strings.TrimSpace(e.NewBranch), e.PullRequest)
}

// DeleteFile removes a file from r, enforcing write access, optimistic locking,
// branch protection, and firing post-push hooks.
func (f *Forge) DeleteFile(ctx context.Context, actor *store.User, r *store.Repo, d FileDelete) (*FileEditResult, error) {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, ErrForbidden
	}
	if r.Mirror {
		return nil, f.ReadOnlyError(ctx, r)
	}
	delPath, err := CleanRepoFilePath(d.Path)
	if err != nil {
		return nil, err
	}
	branch := strings.TrimSpace(d.Branch)
	if branch == "" {
		branch = r.DefaultBranch
	}
	if err := validBranchName(branch); err != nil {
		return nil, err
	}
	g := f.Git(r)
	head, err := g.ResolveRef(ctx, "refs/heads/"+branch)
	if err != nil {
		return nil, fmt.Errorf("unknown branch %q", branch)
	}
	if d.Expect != "" && head != d.Expect {
		return nil, gitx.ErrStale
	}
	if _, _, err := g.Blob(ctx, head, delPath, 1); err != nil {
		return nil, fmt.Errorf("file %q does not exist on %s", delPath, branch)
	}
	tree, err := g.BuildFilesTree(ctx, head, map[string][]byte{delPath: nil}, nil)
	if err != nil {
		return nil, err
	}
	msg := strings.TrimSpace(d.Message)
	if msg == "" {
		msg = "Delete " + delPath
	}
	return f.commitFileTree(ctx, actor, r, g, branch, head, tree, delPath, msg, strings.TrimSpace(d.NewBranch), d.PullRequest)
}

func (f *Forge) commitFileTree(ctx context.Context, actor *store.User, r *store.Repo, g *gitx.Repo, branch, head, tree, filePath, msg, newBranch string, pullRequest bool) (*FileEditResult, error) {
	sig := f.signature(actor)
	var parents []string
	if head != "" {
		parents = []string{head}
	}
	sha, err := g.CommitTreeAs(ctx, tree, parents, msg, sig, sig, time.Now())
	if err != nil {
		return nil, err
	}
	rules, err := f.rules(ctx, r)
	if err != nil {
		return nil, err
	}
	access := f.protectAccess(ctx, actor, r)
	res := &FileEditResult{SHA: sha, Branch: branch, Path: filePath}

	if pullRequest || newBranch != "" {
		if head == "" {
			return nil, errors.New("cannot create a new branch on an empty repository")
		}
		target := newBranch
		if target == "" {
			base := "edit-" + slugForBranch(filePath)
			target = base
			for n := 2; ; n++ {
				if _, err := g.ResolveRef(ctx, "refs/heads/"+target); err != nil {
					break
				}
				target = fmt.Sprintf("%s-%d", base, n)
			}
		} else {
			if err := validBranchName(target); err != nil {
				return nil, err
			}
			if _, err := g.ResolveRef(ctx, "refs/heads/"+target); err == nil {
				return nil, fmt.Errorf("branch %q already exists", target)
			}
		}
		u := protect.Update{Old: protect.ZeroSHA, New: sha, Ref: "refs/heads/" + target}
		if err := protect.CheckPushFold(rules, access, u, nil, f.caseFold(r)); err != nil {
			return nil, err
		}
		if err := f.checkSigned(ctx, r, rules, access, u); err != nil {
			return nil, fmt.Errorf("%w; commit locally and push", err)
		}
		apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: u.Ref, Old: gitx.ZeroSHA, New: sha},
			func(ctx context.Context) error { return g.UpdateRef(ctx, u.Ref, sha, gitx.ZeroSHA) })
		if err != nil {
			return nil, err
		}
		apply()
		res.Branch = target
		if pullRequest {
			title, body, _ := strings.Cut(msg, "\n")
			title = strings.TrimSpace(title)
			body = strings.TrimSpace(body)
			pr, err := f.OpenPR(ctx, actor, r, branch, r, target, title, body)
			if err != nil {
				return nil, err
			}
			res.PR = pr
		}
		return res, nil
	}

	ref := "refs/heads/" + branch
	oldSHA := head
	if oldSHA == "" {
		oldSHA = gitx.ZeroSHA
	}
	isAncestor := func(a, b string) bool { return g.IsAncestor(ctx, a, b) }
	if err := protect.CheckPushFold(rules, access, protect.Update{Old: oldSHA, New: sha, Ref: ref}, isAncestor, f.caseFold(r)); err != nil {
		return nil, fmt.Errorf("%w; commit to a new branch and open a pull request instead", err)
	}
	if rule, ok := protect.EffectiveFold(rules, branch, f.caseFold(r)); ok && rule.RequireSigned && !(access == protect.PushAdmin && rule.AdminBypass) {
		return nil, fmt.Errorf("%s is protected: signed commits are required (commit locally and push)", branch)
	}
	apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: ref, Old: oldSHA, New: sha}, func(ctx context.Context) error {
		if err := g.UpdateRef(ctx, ref, sha, oldSHA); err != nil {
			return gitx.ErrStale
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	apply()
	return res, nil
}
