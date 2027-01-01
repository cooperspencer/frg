package gitx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Version is a file in one of the commits of a merge; no SHA = it isn't there.
type Version struct{ Mode, SHA string }

// Conflict is a path that git can't merge. Base is the common ancestor.
type Conflict struct {
	Path               string
	Base, Ours, Theirs Version
}

// MergeConflicts merges theirs into ours without touching refs. The tree has
// what git could merge; the paths in conflicts are for somebody to decide.
func (r *Repo) MergeConflicts(ctx context.Context, ours, theirs string) (tree string, conflicts []Conflict, err error) {
	if err := safe(ours, theirs); err != nil {
		return "", nil, err
	}
	out, err := Output(r.cmd(ctx, "merge-tree", "--write-tree", "-z", "--no-messages", ours, theirs))
	var ee *exec.ExitError
	if err != nil && (!errors.As(err, &ee) || ee.ExitCode() != 1) {
		return "", nil, fmt.Errorf("git merge-tree: %w", err)
	}
	// the tree, then "mode sha stage\tpath" for each version
	fields := strings.Split(string(out), "\x00")
	at := map[string]int{}
	for _, f := range fields[1:] {
		meta, path, ok := strings.Cut(f, "\t")
		m := strings.Fields(meta)
		if !ok || len(m) != 3 {
			continue
		}
		n, seen := at[path]
		if !seen {
			n = len(conflicts)
			at[path] = n
			conflicts = append(conflicts, Conflict{Path: path})
		}
		v := Version{m[0], m[1]}
		switch m[2] {
		case "1":
			conflicts[n].Base = v
		case "2":
			conflicts[n].Ours = v
		case "3":
			conflicts[n].Theirs = v
		}
	}
	if err != nil && len(conflicts) == 0 {
		return "", nil, errors.New("git merge-tree: a conflict without files")
	}
	return fields[0], conflicts, nil
}

// Objects returns the size of each object, and the content of those with up to
// max bytes, as long as all of them together have up to total bytes.
func (r *Repo) Objects(ctx context.Context, shas []string, max, total int64) (sizes map[string]int64, contents map[string][]byte, err error) {
	sizes, contents = map[string]int64{}, map[string][]byte{}
	if len(shas) == 0 {
		return sizes, contents, nil
	}
	out, err := r.run(ctx, []byte(strings.Join(shas, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype) %(objectsize)")
	if err != nil {
		return nil, nil, err
	}
	var want []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(l)
		if len(f) != 3 || f[1] != "blob" {
			continue // a commit of a submodule, which isn't here
		}
		n, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, nil, err
		}
		if _, seen := sizes[f[0]]; seen {
			continue
		}
		sizes[f[0]] = n
		if n <= max && n <= total {
			total -= n
			want = append(want, f[0])
		}
	}
	if len(want) == 0 {
		return sizes, contents, nil
	}
	if out, err = r.run(ctx, []byte(strings.Join(want, "\n")+"\n"), "cat-file", "--batch"); err != nil {
		return nil, nil, err
	}
	rd := bufio.NewReader(bytes.NewReader(out))
	for _, sha := range want {
		if _, err := rd.ReadString('\n'); err != nil {
			return nil, nil, err
		}
		b := make([]byte, sizes[sha])
		if _, err := io.ReadFull(rd, b); err != nil {
			return nil, nil, err
		}
		if _, err := rd.Discard(1); err != nil {
			return nil, nil, err
		}
		contents[sha] = b
	}
	return sizes, contents, nil
}

// MergePart is a piece of a merged text: what both sides agree on, or a
// conflict with what each of them has.
type MergePart struct {
	Text         string
	Conflict     bool
	Ours, Theirs string
	Line         int // where the conflict starts in our version
}

// MergeTexts merges two versions of a text. Without conflicts, all parts are
// common ones.
func (r *Repo) MergeTexts(ctx context.Context, base, ours, theirs []byte) ([]MergePart, error) {
	// markers that are longer than anything that looks like one in the texts
	size := 32
	for _, t := range [][]byte{ours, theirs} {
		run, last := 0, byte(0)
		for _, c := range t {
			if c != last {
				run, last = 0, c
			}
			if run++; (c == '<' || c == '=' || c == '>') && run >= size {
				size = run + 1
			}
		}
	}
	if size > 4096 {
		return nil, errors.New("the text can't be merged")
	}
	dir, err := os.MkdirTemp("", "frg-merge-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	args := []string{"-c", "merge.conflictStyle=merge", "merge-file", "-p", "-q", "--marker-size=" + strconv.Itoa(size)}
	for _, f := range []struct {
		name string
		b    []byte
	}{{"ours", ours}, {"base", base}, {"theirs", theirs}} {
		p := filepath.Join(dir, f.name)
		if err := os.WriteFile(p, f.b, 0o600); err != nil {
			return nil, err
		}
		args = append(args, p)
	}
	out, err := Output(r.cmd(ctx, args...))
	var ee *exec.ExitError
	if err != nil && (!errors.As(err, &ee) || ee.ExitCode() < 1 || ee.ExitCode() > 127) { // up to 127: so many conflicts
		return nil, fmt.Errorf("git merge-file: %w", err)
	}
	return parseMerge(string(out), size, ours, theirs), nil
}

func parseMerge(out string, size int, ours, theirs []byte) []MergePart {
	start, mid, end := strings.Repeat("<", size), strings.Repeat("=", size), strings.Repeat(">", size)
	parts := []MergePart{}
	var common, a, b strings.Builder
	to, line := &common, 1
	flush := func() {
		if common.Len() > 0 {
			parts = append(parts, MergePart{Text: common.String()})
			line += strings.Count(common.String(), "\n")
			common.Reset()
		}
	}
	for l := range strings.SplitAfterSeq(out, "\n") {
		switch {
		case strings.HasPrefix(l, start):
			flush()
			to = &a
		case strings.HasPrefix(l, mid):
			to = &b
		case strings.HasPrefix(l, end):
			parts = append(parts, MergePart{Conflict: true, Ours: a.String(), Theirs: b.String(), Line: line})
			line += strings.Count(a.String(), "\n")
			a.Reset()
			b.Reset()
			to = &common
		default:
			to.WriteString(l)
		}
	}
	flush()
	// git ends the last line of a conflict also where the file doesn't
	if n := len(parts); n > 0 && parts[n-1].Conflict {
		p := &parts[n-1]
		p.Ours, p.Theirs = endLike(p.Ours, ours), endLike(p.Theirs, theirs)
	}
	return parts
}

// endLike removes the last newline of text if file has none at its end.
func endLike(text string, file []byte) string {
	if len(file) == 0 || bytes.HasSuffix(file, []byte("\n")) {
		return text
	}
	return strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
}

// PathVersion is what a path becomes: a version of it, or nothing.
type PathVersion struct {
	Path string
	Version
}

// ChangeTree returns tree with other versions of some paths.
func (r *Repo) ChangeTree(ctx context.Context, tree string, changes []PathVersion) (string, error) {
	if err := safe(tree); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "frg-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	var in bytes.Buffer
	for _, c := range changes {
		if c.Path == "" || strings.Contains(c.Path, "\x00") {
			return "", ErrBadArg
		}
		if c.SHA == "" {
			fmt.Fprintf(&in, "0 %s\t%s\x00", ZeroSHA, c.Path)
		} else {
			fmt.Fprintf(&in, "%s %s\t%s\x00", c.Mode, c.SHA, c.Path)
		}
	}
	var out []byte
	for _, step := range []struct {
		stdin io.Reader
		args  []string
	}{{nil, []string{"read-tree", tree}}, {&in, []string{"update-index", "-z", "--index-info"}}, {nil, []string{"write-tree"}}} {
		c := r.cmd(ctx, step.args...)
		c.Env = append(c.Env, "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
		c.Stdin = step.stdin
		var stderr bytes.Buffer
		c.Stderr = &stderr
		if out, err = Output(c); err != nil {
			return "", fmt.Errorf("git %s: %w: %s", step.args[0], err, strings.TrimSpace(stderr.String()))
		}
	}
	return strings.TrimSpace(string(out)), nil
}

// WriteBlob stores content and returns its SHA.
func (r *Repo) WriteBlob(ctx context.Context, content []byte) (string, error) {
	c := r.cmd(ctx, "hash-object", "-w", "--stdin")
	c.Stdin = bytes.NewReader(content)
	out, err := Output(c)
	if err != nil {
		return "", fmt.Errorf("git hash-object: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// FetchObjects copies what a ref of another local repository has, without a ref
// for it here. Git deletes it after some days if nothing refers to it then.
func (r *Repo) FetchObjects(ctx context.Context, srcPath, srcRef string) error {
	if err := safe(srcPath, srcRef); err != nil {
		return err
	}
	_, err := r.run(ctx, nil, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", srcPath, srcRef)
	return err
}
