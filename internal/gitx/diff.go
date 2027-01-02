package gitx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

type FileDiff struct {
	OldPath, NewPath string
	Status           string // A M D R
	Additions        int    // of the lines in Patch
	Deletions        int
	Binary           bool
	Patch            string
	// Truncated: Patch isn't the whole change of this file, because one of its
	// lines or the whole diff is too large. Whoever shows Patch to a reviewer
	// must say so.
	Truncated bool
}

const (
	// MaxDiffBytes caps how much output of a single `git diff` is read, so
	// that huge diffs cannot exhaust the server's memory.
	MaxDiffBytes = 64 << 20
	// maxDiffLine caps one line of a patch; the rest of the line is dropped.
	maxDiffLine = 1 << 20
)

// ErrDiffTooLarge: not even the list of changed files fits into MaxDiffBytes.
var ErrDiffTooLarge = errors.New("too many changed files to show a diff")

// Diff returns per-file diffs between two revisions. If from is empty, the
// commit `to` is diffed against its first parent (or the empty tree).
//
// Every changed file is in the result: what doesn't fit into the limits is
// marked as Truncated, never left out.
func (r *Repo) Diff(ctx context.Context, from, to string) ([]FileDiff, error) {
	if err := safe(from, to); err != nil {
		return nil, err
	}
	if from == "" {
		c, err := r.Commit(ctx, to)
		if err != nil {
			return nil, err
		}
		if len(c.Parents) > 0 {
			from = c.Parents[0]
		} else {
			from = EmptyTree
		}
	}
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// --raw lists all files, with unambiguous names, before the first patch.
	c := r.cmd(dctx, "-c", "core.quotePath=true", "diff", "--no-color", "--find-renames", "--raw", "--patch",
		"--no-ext-diff", "--no-textconv", "--end-of-options", from, to, "--")
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := c.Start(); err != nil {
		return nil, err
	}
	files, complete, perr := parseDiff(stdout, MaxDiffBytes)
	if !complete {
		cancel() // git would wait forever for somebody to read the rest
	}
	err = c.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && complete {
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "Not a valid object") || strings.Contains(msg, "unknown revision") || strings.Contains(msg, "bad object") || strings.Contains(msg, "bad revision") {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("git diff: %w: %s", err, msg)
	}
	if perr != nil {
		return nil, perr
	}
	return files, nil
}

// parseDiff reads the output of `git diff --raw --patch`, at most limit bytes
// of it. complete is whether it read everything.
func parseDiff(rd io.Reader, limit int64) (files []FileDiff, complete bool, err error) {
	lr := &io.LimitedReader{R: rd, N: limit}
	br := bufio.NewReaderSize(lr, 64<<10)
	var patch strings.Builder
	cur := -1 // index in files of the patch being read
	flush := func() {
		if cur >= 0 {
			files[cur].Patch = patch.String()
		}
		patch.Reset()
	}
	inPatches, inHunk := false, false
	for {
		line, cut, rerr := ReadLine(br, maxDiffLine)
		if rerr != nil && rerr != io.EOF {
			return nil, false, rerr
		}
		if rerr == io.EOF && (len(line) == 0 || lr.N == 0) {
			break // at the limit, line is only a part of one
		}
		switch {
		case !inPatches && bytes.HasPrefix(line, []byte(":")):
			if cut {
				return nil, false, ErrDiffTooLarge
			}
			fs, err := parseRawLine(string(line))
			if err != nil {
				return nil, false, err
			}
			files = append(files, fs...)
		case bytes.HasPrefix(line, []byte("diff --git ")):
			flush()
			inPatches, inHunk = true, false
			if cur++; cur >= len(files) {
				return nil, false, errors.New("git diff: more patches than changed files")
			}
		case cur < 0: // the empty line between the list and the patches
		case !inHunk && bytes.HasPrefix(line, []byte("Binary files")):
			files[cur].Binary = true
		case inHunk || bytes.HasPrefix(line, []byte("@@")):
			inHunk = true
			if bytes.HasPrefix(line, []byte("+")) {
				files[cur].Additions++
			} else if bytes.HasPrefix(line, []byte("-")) {
				files[cur].Deletions++
			}
			patch.Write(line)
			patch.WriteByte('\n')
			files[cur].Truncated = files[cur].Truncated || cut
		}
	}
	flush()
	if lr.N > 0 {
		return files, true, nil
	}
	if !inPatches {
		return nil, false, ErrDiffTooLarge
	}
	for i := max(cur, 0); i < len(files); i++ {
		files[i].Truncated = true
	}
	return files, false, nil
}

// ReadLine returns the next line without its line break, and at most limit
// bytes of it: cut is whether there was more. The line is only valid until the
// next call.
func ReadLine(br *bufio.Reader, limit int) (line []byte, cut bool, err error) {
	line, err = br.ReadSlice('\n')
	if err == nil {
		return line[:len(line)-1], false, nil
	}
	if err != bufio.ErrBufferFull {
		return line, false, err
	}
	long := bytes.Clone(line)
	for err == bufio.ErrBufferFull {
		line, err = br.ReadSlice('\n')
		part := bytes.TrimSuffix(line, []byte("\n"))
		if n := limit - len(long); len(part) > n {
			part, cut = part[:max(n, 0)], true
		}
		long = append(long, part...)
	}
	return long, cut, err
}

// parseRawLine reads ":<mode> <mode> <sha> <sha> <status>\t<path>[\t<path>]".
// A file that became something else, such as a symlink, is a deletion and an
// addition, as it is in the patch.
func parseRawLine(l string) ([]FileDiff, error) {
	bad := fmt.Errorf("git diff: unexpected line %.200q", l)
	parts := strings.Split(l, "\t")
	meta := strings.Fields(strings.TrimPrefix(parts[0], ":"))
	if len(meta) != 5 || len(parts) < 2 || len(parts) > 3 {
		return nil, bad
	}
	for i, p := range parts[1:] {
		if strings.HasPrefix(p, `"`) {
			name, err := strconv.Unquote(p)
			if err != nil {
				return nil, bad
			}
			parts[i+1] = name
		}
	}
	d := FileDiff{OldPath: parts[1], NewPath: parts[len(parts)-1], Status: "M"}
	oldMode, newMode := meta[0], meta[1]
	switch s := meta[4][0]; s {
	case 'A', 'D', 'R':
		d.Status = string(s)
	}
	const none = "000000"
	if len(oldMode) == 6 && len(newMode) == 6 && oldMode != none && newMode != none && oldMode[:2] != newMode[:2] {
		del, add := d, d
		del.Status, del.NewPath = "D", d.OldPath
		add.Status, add.OldPath = "A", d.NewPath
		return []FileDiff{del, add}, nil
	}
	return []FileDiff{d}, nil
}

// MapLine returns where line n of path at from is at to, or ErrNotFound if it
// was changed or removed.
func (r *Repo) MapLine(ctx context.Context, from, to, path string, n int) (int, error) {
	if err := safe(from, to, path); err != nil {
		return 0, err
	}
	if from == to {
		return n, nil
	}
	c := r.cmd(ctx, "--literal-pathspecs", "diff", "--no-color", "--no-renames", "--unified=0", "--no-ext-diff", "--no-textconv",
		"--end-of-options", from, to, "--", path)
	stdout, err := c.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := c.Start(); err != nil {
		return 0, err
	}
	at, gone := n, false
	br := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, _, err := ReadLine(br, 256)
		if h := hunkHeader.FindSubmatch(line); h != nil && !gone {
			start, old, now := atoi(h[1], 0), atoi(h[2], 1), atoi(h[3], 1)
			switch {
			case old > 0 && n >= start && n < start+old:
				gone = true
			case n > start: // with old == 0, it was added after line start
				at += now - old
			}
		}
		if err != nil {
			break
		}
	}
	if err := c.Wait(); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, ErrNotFound // such as a commit that is gone
	}
	if gone {
		return 0, ErrNotFound
	}
	return at, nil
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+\d+(?:,(\d+))? @@`)

func atoi(b []byte, without int) int {
	n, err := strconv.Atoi(string(b))
	if err != nil {
		return without
	}
	return n
}
