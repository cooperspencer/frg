package forge

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	stdpath "path"
	"strings"

	"github.com/cooperspencer/frg/internal/store"
	"github.com/klauspost/compress/zstd"
)

const (
	maxBrowseEntries = 5000
	maxBrowseBytes   = 512 << 20 // 512 MiB cap while scanning archives
	maxEntryReadSize = 256 << 20 // 256 MiB cap for single extracted file
)

// ArtifactEntry describes one file or directory inside a packed artifact archive.
type ArtifactEntry struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	Mode  string `json:"mode"`
	IsDir bool   `json:"is_dir"`
}

func openArchiveStream(rc io.ReadCloser, compression, name string) (*tar.Reader, func() error, error) {
	comp := strings.ToLower(strings.TrimSpace(compression))
	if comp == "" {
		if strings.HasSuffix(strings.ToLower(name), ".tar.zst") || strings.HasSuffix(strings.ToLower(name), ".zst") {
			comp = "zstd"
		} else {
			comp = "gzip"
		}
	}
	switch comp {
	case "zstd":
		zr, err := zstd.NewReader(rc,
			zstd.WithDecoderMaxMemory(32<<20),
			zstd.WithDecoderMaxWindow(8<<20),
		)
		if err != nil {
			rc.Close()
			return nil, nil, err
		}
		// Bound total decompressed bytes so skipped or crafted entries cannot
		// trigger a decompression bomb inside tar.Reader.Next().
		return tar.NewReader(io.LimitReader(zr, maxBrowseBytes+1)), func() error {
			zr.Close()
			return rc.Close()
		}, nil
	default:
		gz, err := gzip.NewReader(rc)
		if err != nil {
			rc.Close()
			return nil, nil, err
		}
		return tar.NewReader(io.LimitReader(gz, maxBrowseBytes+1)), func() error {
			return errors.Join(gz.Close(), rc.Close())
		}, nil
	}
}

func cleanArchiveEntryPath(raw string) (string, bool) {
	raw = strings.TrimPrefix(strings.TrimSuffix(raw, "/"), "./")
	if raw == "" || raw == "." || strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "\\\x00") {
		return "", false
	}
	c := stdpath.Clean(raw)
	if !fs.ValidPath(c) || c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", false
	}
	return c, true
}

// BrowseArtifact lists files inside an archive artifact (or returns a single
// entry for a non-archive file artifact). Requires read access to repo r.
func (f *Forge) BrowseArtifact(ctx context.Context, actor *store.User, r *store.Repo, id int64) (*store.Artifact, []ArtifactEntry, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, nil, ErrForbidden
	}
	a, _, _, err := f.artifactOfRepo(ctx, r, id)
	if err != nil {
		return nil, nil, err
	}
	if !a.Archive {
		return a, []ArtifactEntry{{Path: a.Name, Size: a.Size, Mode: "-rw-r--r--", IsDir: false}}, nil
	}
	release, err := f.heavySlot(ctx, actor, nil)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	rc, _, err := f.OpenArtifact(ctx, a)
	if err != nil {
		return nil, nil, err
	}
	tr, closeFn, err := openArchiveStream(rc, a.Compression, a.Name)
	if err != nil {
		return nil, nil, err
	}
	defer closeFn()

	var entries []ArtifactEntry
	var scanned int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("reading archive: %w", err)
		}
		if len(entries) >= maxBrowseEntries {
			break
		}
		if hdr.Size < 0 || hdr.Size > maxBrowseBytes-scanned {
			return nil, nil, errors.New("archive exceeds browse expansion limit")
		}
		scanned += hdr.Size
		name, ok := cleanArchiveEntryPath(hdr.Name)
		if !ok {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			entries = append(entries, ArtifactEntry{
				Path:  name,
				Size:  0,
				Mode:  fs.FileMode(hdr.Mode).Perm().String(),
				IsDir: true,
			})
		case tar.TypeReg:
			entries = append(entries, ArtifactEntry{
				Path:  name,
				Size:  hdr.Size,
				Mode:  fs.FileMode(hdr.Mode).Perm().String(),
				IsDir: false,
			})
		}
	}
	return a, entries, nil
}

type artifactEntryReader struct {
	r       io.Reader
	closeFn func() error
}

func (a *artifactEntryReader) Read(p []byte) (int, error) { return a.r.Read(p) }
func (a *artifactEntryReader) Close() error               { return a.closeFn() }

// OpenArtifactEntry streams a single regular file from inside an archive
// artifact (or the whole artifact if !a.Archive and entryPath == a.Name).
// Requires read access to repo r and enforces path safety and size bounds.
func (f *Forge) OpenArtifactEntry(ctx context.Context, actor *store.User, r *store.Repo, id int64, entryPath string) (*store.Artifact, io.ReadCloser, int64, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, nil, 0, ErrForbidden
	}
	cleanTarget, ok := cleanArchiveEntryPath(entryPath)
	if !ok {
		return nil, nil, 0, store.ErrNotFound
	}
	a, _, _, err := f.artifactOfRepo(ctx, r, id)
	if err != nil {
		return nil, nil, 0, err
	}
	if !a.Archive {
		if cleanTarget != a.Name {
			return nil, nil, 0, store.ErrNotFound
		}
		rc, sz, err := f.OpenArtifact(ctx, a)
		return a, rc, sz, err
	}
	release, err := f.heavySlot(ctx, actor, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	defer release() // when the file is found: its reader sets the pace then
	rc, _, err := f.OpenArtifact(ctx, a)
	if err != nil {
		return nil, nil, 0, err
	}
	tr, closeFn, err := openArchiveStream(rc, a.Compression, a.Name)
	if err != nil {
		return nil, nil, 0, err
	}
	entries := 0
	var scanned int64
	for {
		if err := ctx.Err(); err != nil {
			_ = closeFn()
			return nil, nil, 0, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			_ = closeFn()
			return nil, nil, 0, store.ErrNotFound
		}
		if err != nil {
			_ = closeFn()
			return nil, nil, 0, err
		}
		entries++
		if entries > maxBrowseEntries {
			_ = closeFn()
			return nil, nil, 0, store.ErrNotFound
		}
		if hdr.Size < 0 || hdr.Size > maxBrowseBytes-scanned {
			_ = closeFn()
			return nil, nil, 0, errors.New("archive exceeds browse expansion limit")
		}
		scanned += hdr.Size
		name, valid := cleanArchiveEntryPath(hdr.Name)
		if !valid || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if name == cleanTarget {
			if hdr.Size > maxEntryReadSize {
				_ = closeFn()
				return nil, nil, 0, errors.New("file exceeds single-entry download limit")
			}
			return a, &artifactEntryReader{r: io.LimitReader(tr, hdr.Size), closeFn: closeFn}, hdr.Size, nil
		}
	}
}
