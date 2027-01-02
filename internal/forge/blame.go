package forge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

const (
	maxBlameBytes = 1 << 20 // the largest file that the web UI shows
	maxBlameTime  = 30 * time.Second
)

// ErrNoBlame: the file is there, but its lines can't be looked at.
var ErrNoBlame = errors.New("no blame for this file")

// Blame is who last changed each line of a file.
type Blame struct {
	*gitx.Blame
	SHA string // the commit that was looked at
}

// Blame looks up who last changed the lines from to to of a file at a branch,
// tag or commit, or all of them (0, 0).
func (f *Forge) Blame(ctx context.Context, actor *store.User, r *store.Repo, ref, path string, from, to int) (*Blame, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, ErrForbidden
	}
	_, sha, err := f.FindRef(ctx, r, ref)
	if err != nil {
		return nil, err
	}
	g := f.Git(r)
	b, more, err := g.Blob(ctx, sha, path, maxBlameBytes)
	if err != nil {
		return nil, err
	}
	_, lfs := gitx.ParseLFSPointer(b)
	switch {
	case more:
		return nil, fmt.Errorf("%w: it is larger than %d MiB", ErrNoBlame, maxBlameBytes>>20)
	case lfs:
		return nil, fmt.Errorf("%w: it is stored with Git LFS", ErrNoBlame)
	case gitx.IsBinary(b):
		return nil, fmt.Errorf("%w: it is binary", ErrNoBlame)
	}
	if from != 0 || to != 0 {
		n := bytes.Count(b, []byte("\n"))
		if len(b) > 0 && b[len(b)-1] != '\n' {
			n++
		}
		if from < 1 || to < from || from > n {
			return nil, fmt.Errorf("lines %d-%d: the file has %d lines", from, to, n)
		}
		to = min(to, n)
	}
	release, err := f.heavySlot(ctx, actor, nil)
	if err != nil {
		return nil, err
	}
	defer release()
	bctx, cancel := context.WithTimeout(ctx, maxBlameTime)
	defer cancel()
	res, err := g.Blame(bctx, sha, strings.Trim(path, "/"), from, to)
	if err != nil {
		if bctx.Err() != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("%w: its history is too long, it took more than %s", ErrNoBlame, maxBlameTime)
		}
		return nil, err
	}
	f.nameAuthors(ctx, res.Commits)
	return &Blame{res, sha}, nil
}

// ParseLines reads "12" or "12-20"; "" is every line (0, 0).
func ParseLines(s string) (from, to int, err error) {
	if s == "" {
		return 0, 0, nil
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		b = a
	}
	from, err = strconv.Atoi(a)
	if err == nil {
		to, err = strconv.Atoi(b)
	}
	if err != nil || from < 1 || to < from {
		return 0, 0, fmt.Errorf("lines %q: expected 12 or 12-20", s)
	}
	return from, to, nil
}
