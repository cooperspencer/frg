package forge

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// ArchiveFormats are those that a repository's files can be downloaded in.
var ArchiveFormats = []string{"zip", "tar.gz"}

// CutArchiveFormat splits "v1.2.zip" into "v1.2" and "zip".
func CutArchiveFormat(name string) (ref, format string, ok bool) {
	for _, x := range ArchiveFormats {
		if ref, ok := strings.CutSuffix(name, "."+x); ok && ref != "" {
			return ref, x, true
		}
	}
	return "", "", false
}

// SourceArchive writes the files of a branch, tag or commit as an archive, without
// keeping it anywhere. start is called with the name of the file once it is
// sure that there is one, and says where it goes.
func (f *Forge) SourceArchive(ctx context.Context, actor *store.User, r *store.Repo, ref, format string, start func(name string) io.Writer) error {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return ErrForbidden
	}
	if _, _, ok := CutArchiveFormat("x." + format); !ok {
		return fmt.Errorf("unknown format %q: use %s", format, strings.Join(ArchiveFormats, " or "))
	}
	full, sha, err := f.FindRef(ctx, r, ref)
	if err != nil {
		return err
	}
	if n := f.Cfg.Git.TimeoutSeconds; n > 0 { // as for a clone
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(n)*time.Second)
		defer cancel()
	}
	release, err := f.heavySlot(ctx, actor, nil)
	if err != nil {
		return err
	}
	defer release()
	dir := archiveName(r.Name, full)
	return f.Git(r).Archive(ctx, sha, format, dir, start(dir+"."+format))
}

// archiveName is for a file and a directory on any system.
func archiveName(repo, ref string) string {
	ref = strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
	if len(ref) == 40 && strings.Trim(ref, "0123456789abcdef") == "" {
		ref = ref[:12]
	}
	return strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-+", c) {
			return c
		}
		return '-'
	}, cutText(repo+"-"+ref, 150))
}
