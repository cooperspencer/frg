// Package storage provides a minimal object storage abstraction for large
// binary objects (CI artifacts, shared dependency caches, Git LFS objects,
// and package/container registry blobs). Local filesystem storage is the
// default; an optional S3-compatible backend supports MinIO, AWS S3, OCI
// Object Storage and other SigV4-compatible providers.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound is returned when an object does not exist in storage.
var ErrNotFound = os.ErrNotExist

// ObjectInfo describes a stored object.
type ObjectInfo struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// ObjectStore is the minimal streaming interface for binary object storage.
// Implementations must ensure Put is atomic: incomplete or failed uploads must
// never become visible as completed objects.
type ObjectStore interface {
	// Put stores r under key atomically. size may be < 0 when unknown.
	// Returns the number of bytes written.
	Put(ctx context.Context, key string, r io.Reader, size int64) (int64, error)
	// Open returns a streaming reader and byte size for key.
	// Returns ErrNotFound (matching os.ErrNotExist) when absent.
	Open(ctx context.Context, key string) (io.ReadCloser, int64, error)
	// Stat returns metadata for key, or ErrNotFound if absent.
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	// Delete removes key. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// DeletePrefix removes all objects whose key starts with prefix.
	DeletePrefix(ctx context.Context, prefix string) error
	// List returns objects whose key starts with prefix.
	List(ctx context.Context, prefix string) ([]ObjectInfo, error)
	// Backend returns the backend identifier ("local" or "s3").
	Backend() string
}

// CleanKey validates and normalizes a forward-slash object storage key.
// It rejects empty keys, absolute paths, backslashes, NUL/control characters,
// and parent directory traversal segments.
func CleanKey(raw string) (string, error) {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.ContainsAny(raw, "\\\x00") {
		return "", fmt.Errorf("invalid storage key %q", raw)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "", fmt.Errorf("invalid storage key %q", raw)
		}
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." || seg == "" || seg == "." {
			return "", fmt.Errorf("invalid storage key %q", raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("invalid storage key %q", raw)
	}
	return cleaned, nil
}

// CleanPrefix validates a key prefix (may end with "/" or be empty).
func CleanPrefix(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	trailing := strings.HasSuffix(raw, "/")
	trimmed := strings.TrimSuffix(raw, "/")
	if trimmed == "" {
		return "", fmt.Errorf("invalid storage prefix %q", raw)
	}
	clean, err := CleanKey(trimmed)
	if err != nil {
		return "", err
	}
	if trailing {
		return clean + "/", nil
	}
	return clean, nil
}

// Serve streams an opened object to an HTTP response. When rc also implements
// io.ReadSeeker (such as an *os.File from LocalStore), http.ServeContent is
// used so byte-range requests and conditional GET work natively. Otherwise the
// stream is copied directly with Content-Length and Last-Modified headers.
func Serve(w http.ResponseWriter, r *http.Request, rc io.ReadCloser, name string, modTime time.Time, size int64) {
	if rs, ok := rc.(io.ReadSeeker); ok {
		http.ServeContent(w, r, name, modTime, rs)
		return
	}
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	if !modTime.IsZero() {
		w.Header().Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

// IsNotFound reports whether err represents a missing object.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist)
}
