package forge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

// Git LFS storage. Object bytes are stored once under <data>/lfs/objects by
// sha256; the database links them to the repositories allowed to serve them.

var (
	ErrLFSDisabled     = errors.New("Git LFS is not enabled for this repository (enable it in the repository settings)")
	ErrLFSTooLarge     = errors.New("object exceeds the server's LFS size limit")
	ErrLFSMismatch     = errors.New("uploaded content does not match the object id or size")
	ErrLFSLockConflict = errors.New("already created lock")
)

func (f *Forge) lfsKey(oid string) string {
	return "lfs/objects/" + oid[:2] + "/" + oid[2:4] + "/" + oid
}

func (f *Forge) lfsPath(oid string) string {
	return f.Cfg.Path("lfs", "objects", oid[:2], oid[2:4], oid)
}

// LFSMaxBytes is the largest accepted object (0 = no limit).
func (f *Forge) LFSMaxBytes() int64 { return int64(f.Cfg.LFS.MaxObjectMB) << 20 }

// LFSHas reports whether r can serve object oid.
func (f *Forge) LFSHas(ctx context.Context, r *store.Repo, oid string) (int64, bool) {
	if !gitx.ValidLFSOID(oid) {
		return 0, false
	}
	n, err := f.Store.LFSObjectSize(ctx, r.ID, oid)
	if err != nil {
		return 0, false
	}
	if _, err := f.Objects.Stat(ctx, f.lfsKey(oid)); err != nil {
		return 0, false // lost from storage: let the client upload it again
	}
	return n, true
}

// PutLFSObject stores an upload for r after checking its hash and size.
// Access checks are the caller's (write access to r).
func (f *Forge) PutLFSObject(ctx context.Context, r *store.Repo, oid string, size int64, body io.Reader) error {
	if !r.LFS {
		return ErrLFSDisabled
	}
	if r.Mirror {
		return f.ReadOnlyError(ctx, r)
	}
	if !gitx.ValidLFSOID(oid) {
		return fmt.Errorf("invalid object id")
	}
	max := f.LFSMaxBytes()
	if max > 0 && size > max {
		return ErrLFSTooLarge
	}
	limit := size // size < 0: unknown (chunked upload), bounded by max
	if size < 0 {
		limit = max
		if limit <= 0 {
			limit = 1 << 62
		}
	}
	tmpDir := f.Cfg.Path("lfs", "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(tmpDir, "upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	// read at most one byte more than announced, to detect oversize bodies
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, limit+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if size < 0 && n > limit {
		return ErrLFSTooLarge
	}
	if (size >= 0 && n != size) || hex.EncodeToString(h.Sum(nil)) != oid {
		return ErrLFSMismatch
	}
	size = n
	f.lfsMu.Lock()
	defer f.lfsMu.Unlock()
	key := f.lfsKey(oid)
	if _, err := f.Objects.Stat(ctx, key); err != nil {
		if f.Objects.Backend() == "local" {
			dst := f.lfsPath(oid)
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			if err := os.Rename(tmp.Name(), dst); err != nil {
				return err
			}
		} else {
			fh, err := os.Open(tmp.Name())
			if err != nil {
				return err
			}
			_, perr := f.Objects.Put(ctx, key, fh, size)
			fh.Close()
			if perr != nil {
				return perr
			}
		}
	}
	return f.Store.LinkLFSObject(ctx, r.ID, oid, size)
}

// OpenLFSObject opens an object r can serve.
func (f *Forge) OpenLFSObject(ctx context.Context, r *store.Repo, oid string) (io.ReadCloser, int64, error) {
	n, ok := f.LFSHas(ctx, r, oid)
	if !ok {
		return nil, 0, store.ErrNotFound
	}
	rc, _, err := f.Objects.Open(ctx, f.lfsKey(oid))
	if storage.IsNotFound(err) {
		return nil, 0, store.ErrNotFound
	}
	return rc, n, err
}

// ReadLFSObject reads up to max bytes of an object r can serve (for display).
func (f *Forge) ReadLFSObject(ctx context.Context, r *store.Repo, oid string, max int64) ([]byte, bool, error) {
	fh, n, err := f.OpenLFSObject(ctx, r, oid)
	if err != nil {
		return nil, false, err
	}
	defer fh.Close()
	b, err := io.ReadAll(io.LimitReader(fh, max))
	return b, n > max, err
}

// gcLFS deletes object files no repository links to any more.
func (f *Forge) gcLFS(ctx context.Context) {
	f.lfsMu.Lock()
	defer f.lfsMu.Unlock()
	oids, err := f.Store.UnreferencedLFSObjects(ctx)
	if err != nil {
		f.Log.Warn().Err(err).Msg("lfs gc")
		return
	}
	for _, oid := range oids {
		_ = f.Objects.Delete(ctx, f.lfsKey(oid))
	}
	if len(oids) > 0 {
		f.Log.Info().Int("objects", len(oids)).Msg("lfs gc: removed unreferenced objects")
	}
}

// linkMergedLFS makes the LFS objects that a merge brings into r servable by
// r, taking them from the pull request's head repository.
func (f *Forge) linkMergedLFS(ctx context.Context, r *store.Repo, headRepoID int64, mergeSHA, oldBase string) {
	if headRepoID == 0 || headRepoID == r.ID {
		return
	}
	ptrs, err := f.Git(r).LFSPointers(ctx, mergeSHA, oldBase)
	if err != nil || len(ptrs) == 0 {
		return
	}
	oids := make([]string, len(ptrs))
	for i, p := range ptrs {
		oids[i] = p.OID
	}
	if n, err := f.Store.CopyLFSLinks(ctx, headRepoID, r.ID, oids); err == nil && n > 0 {
		f.Log.Info().Str("repo", r.FullName()).Int("objects", n).Msg("lfs: linked objects from merged pull request")
	}
}

// ------------------------------------------------------------------ SSH tokens

// LFSToken is what `git-lfs-authenticate` hands out over SSH: a short-lived
// credential for one user and one repository, accepted only by the LFS API.
func (f *Forge) LFSToken(userID, repoID int64, write bool, exp time.Time) string {
	w := 0
	if write {
		w = 1
	}
	payload := fmt.Sprintf("lfs.%d.%d.%d.%d", userID, repoID, w, exp.Unix())
	m := hmac.New(sha256.New, f.secret)
	m.Write([]byte(payload))
	return payload + "." + hex.EncodeToString(m.Sum(nil))
}

// VerifyLFSToken checks an LFS token and returns what it grants.
func (f *Forge) VerifyLFSToken(tok string) (userID, repoID int64, write, ok bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 6 || parts[0] != "lfs" {
		return 0, 0, false, false
	}
	var n [4]int64
	for i := range n {
		v, err := strconv.ParseInt(parts[i+1], 10, 64)
		if err != nil {
			return 0, 0, false, false
		}
		n[i] = v
	}
	if time.Now().Unix() > n[3] {
		return 0, 0, false, false
	}
	want := f.LFSToken(n[0], n[1], n[2] == 1, time.Unix(n[3], 0))
	if !hmac.Equal([]byte(want), []byte(tok)) {
		return 0, 0, false, false
	}
	return n[0], n[1], n[2] == 1, true
}

// ------------------------------------------------------------------ file locks

const (
	DefaultLFSLockLimit = 100
	MaxLFSLockLimit     = 100
	maxLFSLockPathLen   = 4096
)

// normalizeLFSLockPath validates and normalizes a repository-relative file
// path for Git LFS locking.
func normalizeLFSLockPath(p string) (string, error) {
	if p == "" || strings.TrimSpace(p) == "" {
		return "", errors.New("lock path is required")
	}
	if len(p) > maxLFSLockPathLen {
		return "", errors.New("lock path is too long")
	}
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", errors.New("lock path contains invalid characters")
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return "", errors.New("lock path must be relative")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", errors.New("lock path must not contain '..'")
		}
	}
	if strings.HasSuffix(p, "/") {
		return "", errors.New("lock path must name a file, not a directory")
	}
	cleaned := path.Clean(p)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("invalid lock path")
	}
	return cleaned, nil
}

func clampLFSLockLimit(limit int) int {
	if limit <= 0 {
		return DefaultLFSLockLimit
	}
	if limit > MaxLFSLockLimit {
		return MaxLFSLockLimit
	}
	return limit
}

func parseLFSLockCursor(cursor string) (int64, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid cursor %q", cursor)
	}
	return n, nil
}

// CreateLFSLock locks path in r on behalf of actor. Requires write access and
// LFS enabled on r. If the path is already locked, it returns the existing
// lock alongside ErrLFSLockConflict.
func (f *Forge) CreateLFSLock(ctx context.Context, actor *store.User, r *store.Repo, lockPath, ref string) (*store.LFSLock, error) {
	if actor == nil || !actor.Grant.Covers(r.Owner, r.Name) || !actor.Grant.Allows(store.ScopeCode, store.AccessWrite) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, f.refused(ctx, actor, r)
	}
	if !r.LFS {
		return nil, ErrLFSDisabled
	}
	if r.Mirror {
		return nil, f.ReadOnlyError(ctx, r)
	}
	if strings.ContainsAny(ref, "\x00\r\n") {
		return nil, errors.New("invalid ref")
	}
	normPath, err := normalizeLFSLockPath(lockPath)
	if err != nil {
		return nil, err
	}
	lock, created, err := f.Store.CreateLFSLock(ctx, r.ID, actor.ID, normPath)
	if err != nil {
		return nil, err
	}
	if !created {
		return lock, ErrLFSLockConflict
	}
	return lock, nil
}

// ListLFSLocks lists active LFS file locks in r with optional path/id filtering
// and cursor pagination. Requires read access.
func (f *Forge) ListLFSLocks(ctx context.Context, actor *store.User, r *store.Repo, pathFilter, idFilter, cursor string, limit int) ([]*store.LFSLock, string, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, "", ErrForbidden
	}
	if actor != nil && !actor.Grant.Allows(store.ScopeCode, store.AccessRead) && f.AccessLevel(ctx, nil, r) < store.AccessRead {
		return nil, "", ErrForbidden
	}
	afterID, err := parseLFSLockCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	limit = clampLFSLockLimit(limit)
	var parsedID int64
	if idFilter != "" {
		parsedID, err = strconv.ParseInt(idFilter, 10, 64)
		if err != nil || parsedID <= 0 {
			return nil, "", nil
		}
	}
	normPath := ""
	if pathFilter != "" {
		normPath, err = normalizeLFSLockPath(pathFilter)
		if err != nil {
			return nil, "", nil
		}
	}
	locks, nextID, err := f.Store.ListLFSLocks(ctx, r.ID, normPath, parsedID, afterID, limit)
	if err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if nextID > 0 {
		nextCursor = strconv.FormatInt(nextID, 10)
	}
	return locks, nextCursor, nil
}

// VerifyLFSLocks lists locks in r partitioned into locks owned by actor (ours)
// and locks owned by other users (theirs). Requires write access.
func (f *Forge) VerifyLFSLocks(ctx context.Context, actor *store.User, r *store.Repo, cursor string, limit int) (ours, theirs []*store.LFSLock, nextCursor string, err error) {
	if actor == nil || !actor.Grant.Covers(r.Owner, r.Name) || !actor.Grant.Allows(store.ScopeCode, store.AccessWrite) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, nil, "", ErrForbidden
	}
	afterID, err := parseLFSLockCursor(cursor)
	if err != nil {
		return nil, nil, "", err
	}
	limit = clampLFSLockLimit(limit)
	locks, nextID, err := f.Store.ListLFSLocks(ctx, r.ID, "", 0, afterID, limit)
	if err != nil {
		return nil, nil, "", err
	}
	for _, l := range locks {
		if l.OwnerID == actor.ID {
			ours = append(ours, l)
		} else {
			theirs = append(theirs, l)
		}
	}
	if nextID > 0 {
		nextCursor = strconv.FormatInt(nextID, 10)
	}
	return ours, theirs, nextCursor, nil
}

// DeleteLFSLock removes a lock in r. Owners may unlock their own locks; only a
// repository admin may unlock someone else's lock, and only with force=true.
func (f *Forge) DeleteLFSLock(ctx context.Context, actor *store.User, r *store.Repo, lockID int64, force bool) (*store.LFSLock, error) {
	if actor == nil || !actor.Grant.Covers(r.Owner, r.Name) || !actor.Grant.Allows(store.ScopeCode, store.AccessWrite) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return nil, f.refused(ctx, actor, r)
	}
	if r.Mirror {
		return nil, f.ReadOnlyError(ctx, r)
	}
	lock, err := f.Store.LFSLockByID(ctx, r.ID, lockID)
	if err != nil {
		return nil, err
	}
	if lock.OwnerID != actor.ID {
		if f.AccessLevel(ctx, actor, r) < store.AccessAdmin {
			return nil, f.refused(ctx, actor, r)
		}
		if !force {
			return nil, fmt.Errorf("%w: lock is owned by %s (pass force to unlock)", ErrForbidden, lock.Owner)
		}
	}
	if err := f.Store.DeleteLFSLock(ctx, r.ID, lockID); err != nil {
		return nil, err
	}
	return lock, nil
}
