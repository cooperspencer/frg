package forge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// Resolving the conflicts of a pull request without a local clone: the base
// branch is merged into the branch of the pull request, as `git merge` there
// would do, with a decision for each conflict.

const (
	maxConflictFiles = 50
	maxConflictBytes = 2 << 20 // texts of all files together, in all versions
)

// What becomes of a conflict, or of a whole file.
const (
	UseHead     = "head"      // what the branch of the pull request has
	UseBase     = "base"      // what the branch it is merged into has
	UseHeadBase = "head+base" // both, that of the pull request first
	UseBaseHead = "base+head"
	UseText     = "text" // something else
)

// ErrUnresolved: there is a conflict without a decision.
var ErrUnresolved = errors.New("not all conflicts are resolved")

// ConflictVersion is what one of the branches has.
type ConflictVersion struct {
	Exists bool   `json:"exists"`
	Size   int64  `json:"size"`
	SHA    string `json:"sha,omitempty"`
}

// ConflictFile is a file that both branches changed.
type ConflictFile struct {
	Path string          `json:"path"`
	Head ConflictVersion `json:"head"`
	Base ConflictVersion `json:"base"`
	// Parts is the merged text with its conflicts. Without, one of the two
	// versions has to be chosen; Note says why.
	Parts []gitx.MergePart `json:"-"`
	Note  string           `json:"note,omitempty"`
	CRLF  bool             `json:"-"` // lines end as on Windows

	c gitx.Conflict
}

// Conflicts is how many there are in the text.
func (c *ConflictFile) Conflicts() int {
	n := 0
	for _, p := range c.Parts {
		if p.Conflict {
			n++
		}
	}
	return n
}

// Marked is the text with the usual markers around the conflicts.
func (c *ConflictFile) Marked(head, base string) string {
	nl := "\n"
	if c.CRLF {
		nl = "\r\n"
	}
	var b strings.Builder
	for _, p := range c.Parts {
		if !p.Conflict {
			b.WriteString(p.Text)
			continue
		}
		b.WriteString("<<<<<<< " + head + nl + endLine(p.Ours, nl) + "=======" + nl + endLine(p.Theirs, nl) + ">>>>>>> " + base + nl)
	}
	return b.String()
}

func endLine(s, nl string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + nl
}

// PRConflicts is what has to be decided to merge a pull request.
type PRConflicts struct {
	HeadSHA    string         `json:"head_sha"`
	BaseSHA    string         `json:"base_sha"`
	HeadRepo   string         `json:"head_repo"`
	HeadBranch string         `json:"head_branch"`
	BaseBranch string         `json:"base_branch"`
	Files      []ConflictFile `json:"files"`
	// What to call the two: their names, with the repositories if those are equal.
	HeadName string `json:"-"`
	BaseName string `json:"-"`
	// Blocked says why the one who asks can't resolve them here ("" = can).
	Blocked string `json:"blocked,omitempty"`
}

// HunkResolution decides about one conflict in a text.
type HunkResolution struct {
	Use  string `json:"use"`  // one of the Use constants
	Text string `json:"text"` // with UseText
}

// FileResolution decides about a file: one version of it (UseHead, UseBase;
// if that branch deleted the file, it is deleted), its whole new text
// (UseText), or else a decision for each conflict in the text.
type FileResolution struct {
	Path  string           `json:"path"`
	Use   string           `json:"use"`
	Text  string           `json:"text"`
	Hunks []HunkResolution `json:"conflicts"`
}

// Resolution is a decision for each file of PRConflicts, and which versions of
// the branches it is for.
type Resolution struct {
	HeadSHA string           `json:"head_sha"`
	BaseSHA string           `json:"base_sha"`
	Files   []FileResolution `json:"files"`
}

// MayResolve reports whether actor may commit to the branch of a pull request.
func (f *Forge) MayResolve(ctx context.Context, actor *store.User, i *store.Issue) bool {
	if !actor.CanWriteScope(store.ScopeCode) || !i.IsPR || i.State != "open" {
		return false
	}
	r, err := f.Store.RepoByID(ctx, i.PR.HeadRepoID)
	return err == nil && !r.Mirror && f.AccessLevel(ctx, actor, r) >= store.AccessWrite
}

// PRConflicts lists the conflicts of an open pull request with the latest
// commit of its base branch, or with an earlier one.
func (f *Forge) PRConflicts(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, earlier string) (*PRConflicts, error) {
	if actor == nil || f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, f.refused(ctx, actor, r)
	}
	if i == nil || i.RepoID != r.ID || !i.IsPR {
		return nil, store.ErrNotFound
	}
	if i.State != "open" {
		return nil, errors.New("the pull request isn't open")
	}
	g := f.Git(r) // has both branches, also if the pull request is from a fork
	head, err := g.ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/head", i.Number))
	if err != nil {
		return nil, err
	}
	base, err := g.ResolveRef(ctx, "refs/heads/"+i.PR.BaseBranch)
	if err != nil {
		return nil, err
	}
	if fullSHA(earlier) && g.IsAncestor(ctx, earlier, base) {
		base = earlier
	}
	out := &PRConflicts{HeadSHA: head, BaseSHA: base, HeadRepo: i.PR.HeadRepo, HeadBranch: i.PR.HeadBranch, BaseBranch: i.PR.BaseBranch}
	out.HeadName, out.BaseName = out.HeadBranch, out.BaseBranch
	if out.HeadName == out.BaseName {
		out.HeadName, out.BaseName = i.PR.HeadRepo+":"+out.HeadBranch, r.FullName()+":"+out.BaseBranch
	}
	if _, out.Files, err = f.conflicts(ctx, g, head, base); err != nil {
		return nil, err
	}
	hr, err := f.conflictBranch(ctx, actor, i, head)
	switch {
	case errors.Is(err, ErrForbidden):
		out.Blocked = fmt.Sprintf("You need write access to %s, where %s is.", i.PR.HeadRepo, i.PR.HeadBranch)
	case errors.Is(err, store.ErrNotFound):
		out.Blocked = fmt.Sprintf("The branch %s is gone.", i.PR.HeadBranch)
	case err != nil:
		out.Blocked = err.Error()
	default:
		err = f.checkCommitTo(ctx, actor, hr, i.PR.HeadBranch, head, head, "")
		if err == nil {
			err = resolvable(out.Files)
		}
		if err != nil {
			out.Blocked = err.Error()
		}
	}
	return out, nil
}

// conflictBranch returns the repository with the branch of a pull request, if
// actor may commit to it and it is still at head.
func (f *Forge) conflictBranch(ctx context.Context, actor *store.User, i *store.Issue, head string) (*store.Repo, error) {
	r, err := f.Store.RepoByID(ctx, i.PR.HeadRepoID)
	if err != nil {
		return nil, err
	}
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, f.refused(ctx, actor, r)
	}
	if r.Mirror {
		return nil, f.ReadOnlyError(ctx, r)
	}
	tip, err := f.Git(r).ResolveRef(ctx, "refs/heads/"+i.PR.HeadBranch)
	if errors.Is(err, gitx.ErrNotFound) {
		return nil, store.ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if tip != head {
		return nil, ErrHeadMoved
	}
	return r, nil
}

// resolvable refuses what can't be decided file by file.
func resolvable(files []ConflictFile) error {
	if len(files) > maxConflictFiles {
		return fmt.Errorf("%d files have conflicts, and at most %d can be resolved here. Merge locally and push", len(files), maxConflictFiles)
	}
	for _, c := range files {
		// One version alone: the other branch renamed the file, or has a
		// directory with its name.
		if n := b2i(c.c.Base.SHA != "") + b2i(c.Head.Exists) + b2i(c.Base.Exists); n < 2 || !utf8.ValidString(c.Path) || strings.ContainsFunc(c.Path, unicode.IsControl) {
			return fmt.Errorf("%q was renamed or replaced in a way that can't be resolved here. Merge locally and push", c.Path)
		}
	}
	return nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// conflicts merges base into head, and returns the tree with everything that
// has no conflict.
func (f *Forge) conflicts(ctx context.Context, g *gitx.Repo, head, base string) (string, []ConflictFile, error) {
	tree, cs, err := g.MergeConflicts(ctx, head, base)
	if err != nil {
		return "", nil, err
	}
	files := make([]ConflictFile, len(cs))
	var shas []string
	for n, c := range cs {
		files[n] = ConflictFile{Path: c.Path, c: c,
			Head: ConflictVersion{Exists: c.Ours.SHA != "", SHA: c.Ours.SHA}, Base: ConflictVersion{Exists: c.Theirs.SHA != "", SHA: c.Theirs.SHA}}
		if n >= maxConflictFiles {
			continue
		}
		for _, v := range []gitx.Version{c.Base, c.Ours, c.Theirs} {
			if v.SHA != "" {
				shas = append(shas, v.SHA)
			}
		}
	}
	sizes, texts, err := g.Objects(ctx, shas, maxConflictBytes/2, maxConflictBytes)
	if err != nil {
		return "", nil, err
	}
	for n := range files {
		c := &files[n]
		c.Head.Size, c.Base.Size = sizes[c.Head.SHA], sizes[c.Base.SHA]
		if n >= maxConflictFiles {
			c.Note = "too many files have conflicts"
			continue
		}
		if c.Note = whole(c.c, texts); c.Note != "" {
			continue
		}
		ours, theirs := texts[c.Head.SHA], texts[c.Base.SHA]
		if c.Parts, err = g.MergeTexts(ctx, texts[c.c.Base.SHA], ours, theirs); err != nil {
			return "", nil, err
		}
		c.CRLF = bytes.Contains(ours, []byte("\r\n")) || bytes.Contains(theirs, []byte("\r\n"))
	}
	return tree, files, nil
}

// whole says why only one of the two versions of a file can be chosen ("" =
// its text can be merged).
func whole(c gitx.Conflict, texts map[string][]byte) string {
	switch {
	case c.Ours.SHA == "" && c.Theirs.SHA == "":
		return "both branches renamed or deleted it"
	case c.Ours.SHA == "":
		return "deleted in the pull request, and changed in the other branch"
	case c.Theirs.SHA == "":
		return "changed in the pull request, and deleted in the other branch"
	}
	for _, v := range []gitx.Version{c.Base, c.Ours, c.Theirs} {
		if v.SHA == "" {
			continue // both added it
		}
		switch v.Mode {
		case "100644", "100755":
		case "160000":
			return "a submodule"
		default:
			return "a symbolic link"
		}
		b, ok := texts[v.SHA]
		if !ok {
			return "too large to edit here"
		}
		if _, lfs := gitx.ParseLFSPointer(b); lfs {
			return "a Git LFS file"
		}
		if gitx.IsBinary(b) || !utf8.Valid(b) {
			return "not a text file"
		}
	}
	return ""
}

// ResolveConflicts merges the base branch of a pull request into its branch,
// with res deciding about the conflicts, and returns the merge commit. Actor
// needs write access to the branch, and its protection rules apply.
func (f *Forge) ResolveConflicts(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, res Resolution) (string, error) {
	if actor == nil || f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return "", f.refused(ctx, actor, r)
	}
	if i == nil || i.RepoID != r.ID || !i.IsPR {
		return "", store.ErrNotFound
	}
	if i.State != "open" {
		return "", errors.New("the pull request isn't open")
	}
	if !fullSHA(res.HeadSHA) || !fullSHA(res.BaseSHA) {
		return "", errors.New("say which commits of the two branches this is for")
	}
	hr, err := f.conflictBranch(ctx, actor, i, res.HeadSHA)
	if err != nil {
		return "", err
	}
	branch := i.PR.HeadBranch
	if err := f.checkCommitTo(ctx, actor, hr, branch, res.HeadSHA, res.HeadSHA, ""); err != nil {
		return "", err
	}
	// The base branch may have moved on. What was decided is still right for
	// the commit that it was decided for.
	baseRef := "refs/heads/" + i.PR.BaseBranch
	if !f.Git(r).IsAncestor(ctx, res.BaseSHA, baseRef) {
		return "", fmt.Errorf("%s was rewritten in the meantime: reload, and resolve the conflicts again", i.PR.BaseBranch)
	}
	g := f.Git(hr)
	if hr.ID != r.ID {
		if err := g.FetchObjects(ctx, f.RepoPath(r), baseRef); err != nil {
			return "", err
		}
	}
	tree, files, err := f.conflicts(ctx, g, res.HeadSHA, res.BaseSHA)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", errors.New("there are no conflicts")
	}
	if err := resolvable(files); err != nil {
		return "", err
	}
	changes, err := f.decide(ctx, g, files, res.Files)
	if err != nil {
		return "", err
	}
	if tree, err = g.ChangeTree(ctx, tree, changes); err != nil {
		return "", err
	}
	sig := f.signature(actor)
	msg := fmt.Sprintf("Merge branch '%s' into %s", i.PR.BaseBranch, branch)
	sha, err := g.CommitTreeAs(ctx, tree, []string{res.HeadSHA, res.BaseSHA}, msg, sig, sig, time.Now())
	if err != nil {
		return "", err
	}
	if err := f.checkCommitTo(ctx, actor, hr, branch, res.HeadSHA, sha, ""); err != nil {
		return "", err
	}
	f.linkMergedLFS(ctx, hr, r.ID, sha, res.HeadSHA)
	if err := f.commitTo(ctx, actor, hr, g, branch, res.HeadSHA, sha); err != nil {
		if errors.Is(err, gitx.ErrStale) {
			return "", ErrHeadMoved
		}
		return "", err
	}
	return sha, nil
}

func fullSHA(s string) bool {
	return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
}

// decide returns what becomes of each file.
func (f *Forge) decide(ctx context.Context, g *gitx.Repo, files []ConflictFile, rs []FileResolution) ([]gitx.PathVersion, error) {
	by := map[string]*FileResolution{}
	for n := range rs {
		if by[rs[n].Path] != nil {
			return nil, fmt.Errorf("%s is there twice", rs[n].Path)
		}
		by[rs[n].Path] = &rs[n]
	}
	var out []gitx.PathVersion
	total := 0
	for n := range files {
		c := &files[n]
		x := by[c.Path]
		if x == nil {
			return nil, fmt.Errorf("%w: %s", ErrUnresolved, c.Path)
		}
		delete(by, c.Path)
		var text string
		switch x.Use {
		case UseHead:
			out = append(out, gitx.PathVersion{Path: c.Path, Version: c.c.Ours})
			continue
		case UseBase:
			out = append(out, gitx.PathVersion{Path: c.Path, Version: c.c.Theirs})
			continue
		case UseText:
			if c.Parts == nil {
				return nil, fmt.Errorf("%s: choose the version of one branch (%s)", c.Path, c.Note)
			}
			text = x.Text
		case "":
			if c.Parts == nil {
				return nil, fmt.Errorf("%w: %s", ErrUnresolved, c.Path)
			}
			var err error
			if text, err = c.join(x.Hunks); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%s: unknown decision %q", c.Path, x.Use)
		}
		if err := c.checkMarkers(text); err != nil {
			return nil, err
		}
		if total += len(text); total > 2*maxConflictBytes {
			return nil, errors.New("the resolved files are too large to be edited here")
		}
		sha, err := g.WriteBlob(ctx, []byte(text))
		if err != nil {
			return nil, err
		}
		// if only the other branch made it executable, or not, so it is
		mode := c.c.Ours.Mode
		if mode == c.c.Base.Mode {
			mode = c.c.Theirs.Mode
		}
		out = append(out, gitx.PathVersion{Path: c.Path, Version: gitx.Version{Mode: mode, SHA: sha}})
	}
	for p := range by {
		return nil, fmt.Errorf("%s has no conflict", p)
	}
	return out, nil
}

// join puts the text together, with a decision for each conflict.
func (c *ConflictFile) join(hs []HunkResolution) (string, error) {
	if n := c.Conflicts(); len(hs) > n {
		return "", fmt.Errorf("%s has only %d conflicts", c.Path, n)
	}
	nl := "\n"
	if c.CRLF {
		nl = "\r\n"
	}
	var b strings.Builder
	n := 0
	for i, p := range c.Parts {
		if !p.Conflict {
			b.WriteString(p.Text)
			continue
		}
		n++
		if n > len(hs) || hs[n-1].Use == "" {
			return "", fmt.Errorf("%w: %s, conflict %d", ErrUnresolved, c.Path, n)
		}
		var s string
		switch h := hs[n-1]; h.Use {
		case UseHead:
			s = p.Ours
		case UseBase:
			s = p.Theirs
		case UseHeadBase:
			s = endLine(p.Ours, nl) + p.Theirs
		case UseBaseHead:
			s = endLine(p.Theirs, nl) + p.Ours
		case UseText:
			s = h.Text
		default:
			return "", fmt.Errorf("%s, conflict %d: unknown decision %q", c.Path, n, h.Use)
		}
		if i < len(c.Parts)-1 {
			s = endLine(s, nl)
		}
		b.WriteString(s)
	}
	return b.String(), nil
}

// checkMarkers refuses a text in which a conflict was left, unless the file is
// about such markers.
func (c *ConflictFile) checkMarkers(text string) error {
	for _, m := range []string{"<<<<<<< ", ">>>>>>> "} {
		had := 0
		for _, p := range c.Parts {
			had += countLines(p.Text, m) + countLines(p.Ours, m) + countLines(p.Theirs, m)
		}
		if countLines(text, m) > had {
			return fmt.Errorf("%w: %s still has a line that starts with %s", ErrUnresolved, c.Path, strings.TrimSpace(m))
		}
	}
	return nil
}

func countLines(text, prefix string) int {
	n := strings.Count(text, "\n"+prefix)
	if strings.HasPrefix(text, prefix) {
		n++
	}
	return n
}

// checkCommitTo applies the protection rules of a branch to a commit that frg
// makes for actor. instead is a hint for what to do if they refuse it.
func (f *Forge) checkCommitTo(ctx context.Context, actor *store.User, r *store.Repo, branch, old, sha, instead string) error {
	rules, err := f.rules(ctx, r)
	if err != nil {
		return err
	}
	access := f.protectAccess(ctx, actor, r)
	isAncestor := func(a, b string) bool { return f.Git(r).IsAncestor(ctx, a, b) }
	if err := protect.CheckPushFold(rules, access, protect.Update{Old: old, New: sha, Ref: "refs/heads/" + branch}, isAncestor, f.caseFold(r)); err != nil {
		return fmt.Errorf("%w%s", err, instead)
	}
	if rule, ok := protect.EffectiveFold(rules, branch, f.caseFold(r)); ok && rule.RequireSigned && !(access == protect.PushAdmin && rule.AdminBypass) {
		return fmt.Errorf("%s is protected: signed commits are required (commit locally and push)", branch)
	}
	return nil
}

// commitTo moves a branch from old to the commit sha, with what follows from a
// push.
func (f *Forge) commitTo(ctx context.Context, actor *store.User, r *store.Repo, g *gitx.Repo, branch, old, sha string) error {
	ref := "refs/heads/" + branch
	apply, err := f.moveRef(ctx, actor, r, store.RefChange{Ref: ref, Old: old, New: sha}, func(ctx context.Context) error {
		if err := g.UpdateRef(ctx, ref, sha, old); err != nil {
			return gitx.ErrStale
		}
		return nil
	})
	if err != nil {
		return err
	}
	apply()
	return nil
}
