package storage

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// LocalStore stores objects as files under a local root directory.
// Writes stream into a temporary file and atomically rename into place.
type LocalStore struct {
	root string
}

// NewLocal creates a LocalStore rooted at dir.
func NewLocal(dir string) (*LocalStore, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	return &LocalStore{root: abs}, nil
}

func (l *LocalStore) Backend() string { return "local" }

// Path resolves a validated key to an absolute path under l.root.
func (l *LocalStore) Path(key string) (string, error) {
	clean, err := CleanKey(key)
	if err != nil {
		return "", err
	}
	full := filepath.Join(l.root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(l.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", os.ErrInvalid
	}
	return full, nil
}

func (l *LocalStore) Put(ctx context.Context, key string, r io.Reader, size int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	dst, err := l.Path(key)
	if err != nil {
		return 0, err
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-obj-*")
	if err != nil {
		return 0, err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	n, copyErr := copyContext(ctx, tmp, r)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		return n, err
	}
	if size >= 0 && n != size {
		return n, io.ErrUnexpectedEOF
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return n, err
	}
	keep = true
	return n, nil
}

func (l *LocalStore) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	clean, err := CleanKey(key)
	if err != nil {
		return nil, 0, err
	}
	// Use os.OpenRoot so symlinks anywhere under l.root can never escape l.root.
	root, err := os.OpenRoot(l.root)
	if err != nil {
		return nil, 0, err
	}
	defer root.Close()
	fi, err := root.Lstat(clean)
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, ErrNotFound
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, 0, err
	}
	return f, fi.Size(), nil
}

func (l *LocalStore) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	clean, err := CleanKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	root, err := os.OpenRoot(l.root)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer root.Close()
	fi, err := root.Lstat(clean)
	if err != nil {
		return ObjectInfo{}, err
	}
	if !fi.Mode().IsRegular() {
		return ObjectInfo{}, ErrNotFound
	}
	return ObjectInfo{Key: clean, Size: fi.Size(), ModTime: fi.ModTime()}, nil
}

func (l *LocalStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := l.Path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (l *LocalStore) DeletePrefix(ctx context.Context, prefix string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clean, err := CleanPrefix(prefix)
	if err != nil {
		return err
	}
	if clean == "" {
		return errors.New("refusing to delete empty storage prefix")
	}
	// If prefix maps cleanly to a real (non-symlink) directory inside l.root,
	// RemoveAll handles it directly without following symlinks.
	trimmed := strings.TrimSuffix(clean, "/")
	if root, rerr := os.OpenRoot(l.root); rerr == nil {
		fi, statErr := root.Lstat(trimmed)
		root.Close()
		if statErr == nil && fi.IsDir() {
			if dirPath, perr := l.Path(trimmed); perr == nil {
				return os.RemoveAll(dirPath)
			}
		}
	}
	objs, err := l.List(ctx, clean)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range objs {
		if err := l.Delete(ctx, o.Key); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (l *LocalStore) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clean, err := CleanPrefix(prefix)
	if err != nil {
		return nil, err
	}
	startDir := l.root
	if clean != "" {
		// Narrow directory walk to the deepest directory segment of prefix.
		dirSeg := strings.TrimSuffix(clean, "/")
		if !strings.HasSuffix(clean, "/") {
			if idx := strings.LastIndex(clean, "/"); idx > 0 {
				dirSeg = clean[:idx]
			} else {
				dirSeg = ""
			}
		}
		if dirSeg != "" {
			p, err := l.Path(dirSeg)
			if err != nil {
				return nil, err
			}
			if _, statErr := os.Stat(p); errors.Is(statErr, os.ErrNotExist) {
				return nil, nil
			}
			startDir = p
		}
	}
	var out []ObjectInfo
	err = filepath.WalkDir(startDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".tmp-obj-") || strings.HasPrefix(name, ".upload-") {
			return nil
		}
		rel, err := filepath.Rel(l.root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if clean != "" && !strings.HasPrefix(key, clean) {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		out = append(out, ObjectInfo{Key: key, Size: fi.Size(), ModTime: fi.ModTime()})
		return nil
	})
	return out, err
}

func copyContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			nw, werr := dst.Write(buf[:nr])
			total += int64(nw)
			if werr != nil {
				return total, werr
			}
			if nr != nw {
				return total, io.ErrShortWrite
			}
		}
		if errors.Is(rerr, io.EOF) {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}
