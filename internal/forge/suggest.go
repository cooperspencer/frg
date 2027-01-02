package forge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

// ErrOutdated: the line that a suggestion is for isn't what it was.
var ErrOutdated = errors.New("the line was changed since this was suggested")

// Suggestion is what a review comment wants in place of the line it is on:
//
//	```suggestion
//	the new line, or several, or none to remove it
//	```
type Suggestion struct {
	Rest  string   // the comment without it
	Lines []string // without line ends
	Seen  string   // identifies the text of the comment, for ApplySuggestion
}

var fenceRe = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})[ \t]*([^`]*)$")

// ParseSuggestion returns the suggestion in the text of a comment, or nil
// without one. It is also nil if there are several, as only one can be meant.
func ParseSuggestion(body string) *Suggestion {
	if !strings.Contains(body, "suggestion") {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	var out *Suggestion
	for n := 0; n < len(lines); n++ {
		m := fenceRe.FindStringSubmatch(lines[n])
		if m == nil {
			continue
		}
		end := n + 1
		for ; end < len(lines); end++ {
			c := fenceRe.FindStringSubmatch(lines[end])
			if c != nil && c[1][0] == m[1][0] && len(c[1]) >= len(m[1]) && strings.TrimSpace(c[2]) == "" {
				break
			}
		}
		if strings.TrimSpace(m[2]) == "suggestion" {
			if out != nil || end == len(lines) {
				return nil
			}
			rest := append(append([]string{}, lines[:n]...), lines[end+1:]...)
			sum := sha256.Sum256([]byte(body))
			out = &Suggestion{Rest: strings.TrimSpace(strings.Join(rest, "\n")), Lines: lines[n+1 : end], Seen: hex.EncodeToString(sum[:])}
		}
		n = end
	}
	return out
}

// ApplySuggestion commits what comment id suggests to the branch of the pull
// request, resolves the thread, and returns the commit. Actor needs write
// access to the branch, and its protection rules apply. It fails with
// ErrOutdated if the line was changed since.
//
// seen is the Suggestion.Seen that actor looked at: if the comment was edited
// meanwhile, nothing happens. Empty means whatever is there now.
func (f *Forge) ApplySuggestion(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, id int64, seen string) (string, error) {
	acc := f.AccessLevel(ctx, actor, r)
	if actor == nil || !actor.CanWriteScope(store.ScopeIssues) || acc < store.AccessRead {
		return "", ErrForbidden
	}
	if i == nil || i.RepoID != r.ID || !i.IsPR {
		return "", store.ErrNotFound
	}
	if i.State != "open" {
		return "", errors.New("the pull request isn't open")
	}
	c, err := f.Store.Comment(ctx, i.ID, id)
	if err != nil {
		return "", err
	}
	root, err := f.thread(ctx, i, id)
	if err != nil {
		return "", err
	}
	s := ParseSuggestion(c.Body)
	if s == nil || root.Line <= 0 {
		return "", errors.New("the comment doesn't suggest a change of a line")
	}
	if seen != "" && seen != s.Seen {
		return "", errors.New("the comment was edited in the meantime: look at it again")
	}
	if root.ResolvedBy != "" {
		return "", errors.New("the thread is resolved: open it again first")
	}
	if root.CommitSHA == "" {
		return "", ErrOutdated // from before frg kept the commit
	}
	head, err := f.Git(r).ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/head", i.Number))
	if err != nil {
		return "", err
	}
	hr, err := f.conflictBranch(ctx, actor, i, head)
	if err != nil {
		return "", err
	}
	line, err := f.Git(r).MapLine(ctx, root.CommitSHA, head, root.Path, root.Line)
	if errors.Is(err, gitx.ErrNotFound) {
		return "", ErrOutdated
	} else if err != nil {
		return "", err
	}
	text, more, err := f.Git(r).Blob(ctx, head, root.Path, MaxWebEditBytes)
	if errors.Is(err, gitx.ErrNotFound) {
		return "", ErrOutdated
	} else if err != nil {
		return "", err
	}
	if more || bytes.IndexByte(text, 0) >= 0 {
		return "", errors.New("the file is too large, or isn't text")
	}
	text, err = replaceLine(text, line, s.Lines)
	if err != nil {
		return "", err
	}
	res, err := f.EditFile(ctx, actor, hr, FileEdit{Branch: i.PR.HeadBranch, OldPath: root.Path, Path: root.Path, Content: text, Expect: head,
		Message: fmt.Sprintf("Apply a suggestion by %s\n\nFor line %d of %s, in the review of pull request #%d.", c.Author, line, root.Path, i.Number)})
	if errors.Is(err, gitx.ErrStale) {
		return "", ErrHeadMoved
	} else if err != nil {
		return "", err
	}
	if f.MayResolveThread(actor, acc, i, root) {
		if err := f.ResolveThread(ctx, actor, r, i, root.ID, true); err != nil {
			f.Log.Warn().Err(err).Str("repo", r.FullName()).Int64("pr", i.Number).Msg("could not resolve the thread of an applied suggestion")
		}
	}
	return res.SHA, nil
}

// replaceLine puts lines in place of line n of text, with its line end.
func replaceLine(text []byte, n int, lines []string) ([]byte, error) {
	all := bytes.SplitAfter(text, []byte("\n"))
	if n < 1 || n > len(all) || len(all[n-1]) == 0 {
		return nil, ErrOutdated
	}
	old, end := all[n-1], ""
	switch {
	case bytes.HasSuffix(old, []byte("\r\n")):
		end = "\r\n"
	case bytes.HasSuffix(old, []byte("\n")):
		end = "\n"
	}
	sep := end
	if sep == "" { // the last line of a file without one at its end
		sep = "\n"
		if n > 1 && bytes.HasSuffix(all[n-2], []byte("\r\n")) {
			sep = "\r\n"
		}
	}
	all[n-1] = nil
	if len(lines) > 0 {
		all[n-1] = []byte(strings.Join(lines, sep) + end)
	}
	return bytes.Join(all, nil), nil
}
