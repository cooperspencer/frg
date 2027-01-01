package forge

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/filelock"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/secretbox"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// A backup is a tar file with the contents of the data directory. It is made
// by another process than the server, which goes on working:
//
//   - First comes a snapshot of the database, and at the same time the refs of
//     all repositories. Everything else is copied afterwards. What the snapshot
//     and the refs need is there by then, and files don't change any more, so
//     only something that is deleted meanwhile can be missing.
//   - A push in the first moments can be in the refs but not in the snapshot.
//     It then lacks its activity entry and pipeline after a restore.
//
// The first entry describes the backup, the last one has a checksum of all.

const (
	backupInfoName = "frg-backup.json"
	backupSumName  = "frg-backup.sha256"
	backupFormat   = 1
)

// keyFiles are only in a backup if asked for.
var keyFiles = []string{"secret.key", "ssh_host_ed25519", "ssh_host_ed25519.pub"}

// BackupInfo describes a backup.
type BackupInfo struct {
	Format  int       `json:"format"`
	Version string    `json:"version"` // of frg
	Schema  int       `json:"schema"`  // of the database
	Created time.Time `json:"created"`
	Keys    bool      `json:"keys"` // with keyFiles
	// SecretKeys are the ids of the keys that encrypt values in the database.
	SecretKeys []string `json:"secret_keys"`
}

type BackupOptions struct {
	Version   string
	Keys      bool  // include the secret key and the SSH host key
	RateLimit int64 // bytes per second, 0 = no limit
}

// BackupResult is what a backup or restore did.
type BackupResult struct {
	Info         BackupInfo
	Repos, Files int
	Bytes        int64
	// Deleted lists what was deleted while the backup ran. The database still
	// has it, but its files are missing.
	Deleted []string
	// Problems were there before.
	Problems []string
}

type repoKey struct {
	id   int64
	wiki bool
}

type backup struct {
	*Forge  // only with Cfg, Store and Log
	ctx     context.Context
	snap    *store.Store
	tmp     string // for the snapshot and the refs
	out     *archiveWriter
	res     *BackupResult
	noRefs  map[int64]error         // why saveRefs failed, by repository
	repoCfg map[repoKey]os.FileInfo // config stat at saveRefs time, to detect reused repo IDs
}

// Backup writes a backup of cfg's data directory to w.
func Backup(ctx context.Context, cfg *config.Config, log zerolog.Logger, w io.Writer, opt BackupOptions) (*BackupResult, error) {
	live, err := store.OpenCurrent(dbPath(cfg))
	if err != nil {
		return nil, err
	}
	defer live.Close()
	lock, err := lockBackup(cfg)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	objs, err := newObjectStore(cfg)
	if err != nil {
		return nil, fmt.Errorf("object storage: %w", err)
	}
	b := &backup{Forge: &Forge{Cfg: cfg, Store: live, Objects: objs, Log: log}, ctx: ctx, tmp: cfg.Path(".backup"), res: &BackupResult{}, noRefs: map[int64]error{}, repoCfg: map[repoKey]os.FileInfo{}}
	if err := os.RemoveAll(b.tmp); err != nil { // of one that was killed
		return nil, err
	}
	if err := os.Mkdir(b.tmp, 0o700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(b.tmp)
	if err := b.snapshot(); err != nil {
		return nil, err
	}
	defer b.snap.Close()

	b.res.Info = BackupInfo{Format: backupFormat, Version: opt.Version, Schema: store.SchemaVersion(), Created: time.Now().UTC().Truncate(time.Second), Keys: opt.Keys}
	if b.res.Info.SecretKeys, err = secretKeyIDs(ctx, b.snap); err != nil {
		return nil, err
	}
	b.out = newArchiveWriter(ctx, w, opt.RateLimit)
	if err := b.write(); err != nil {
		return nil, err
	}
	b.res.Files, b.res.Bytes = b.out.files, b.out.bytes
	b.res.Problems = append(b.res.Problems, b.out.unreadable...)
	return b.res, b.out.finish()
}

func lockBackup(cfg *config.Config) (*os.File, error) {
	path := cfg.Path(".backup.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	lock, err := filelock.Lock(path)
	if errors.Is(err, filelock.ErrLocked) {
		return nil, errors.New("another backup is running")
	}
	return lock, err
}

// snapshot copies the database and all refs.
func (b *backup) snapshot() error {
	path := filepath.Join(b.tmp, "frg.db")
	repos, err := allRepos(b.ctx, b.Store)
	if err != nil {
		return err
	}
	copied := make(chan error, 1)
	go func() { copied <- b.Store.Snapshot(b.ctx, path) }()
	saved := map[int64]bool{}
	save := func(r *store.Repo) {
		if saved[r.ID] {
			return
		}
		saved[r.ID] = true
		if err := b.saveRefs(r); err != nil {
			b.noRefs[r.ID] = err
		}
	}
	for _, r := range repos {
		save(r)
	}
	if err := <-copied; err != nil {
		return fmt.Errorf("copying the database: %w", err)
	}
	if b.snap, err = store.OpenCurrent(path); err != nil {
		return err
	}
	if repos, err = allRepos(b.ctx, b.snap); err != nil {
		b.snap.Close()
		return err
	}
	for _, r := range repos { // created in between, or repo ID reused after delete
		if saved[r.ID] {
			if cfg, ok := b.repoCfg[repoKey{r.ID, false}]; ok {
				if cur, err := os.Stat(filepath.Join(b.RepoPath(r), "config")); err == nil && sameConfig(cfg, cur) {
					continue
				}
			}
			delete(saved, r.ID)
			delete(b.noRefs, r.ID)
		}
		save(r)
	}
	return nil
}

func allRepos(ctx context.Context, st *store.Store) ([]*store.Repo, error) {
	return st.VisibleRepos(ctx, &store.User{IsAdmin: true})
}

func (b *backup) refsDir(r *store.Repo, wiki bool) string {
	return filepath.Join(b.tmp, fmt.Sprintf("%d-%t", r.ID, wiki))
}

// saveRefs copies the refs of r and of its wiki.
func (b *backup) saveRefs(r *store.Repo) error {
	for _, wiki := range []bool{false, true} {
		dir := b.refsDir(r, wiki)
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		err := b.inRepo(r, wiki, func(path string) error {
			cfgInfo, err := os.Stat(filepath.Join(path, "config"))
			if err != nil {
				return err
			}
			for _, name := range []string{"config", "HEAD"} {
				c, err := os.ReadFile(filepath.Join(path, name))
				if err != nil {
					return err
				}
				if name == "config" && strings.Contains(strings.ToLower(string(c)), "refstorage") {
					return errors.New("its refs aren't stored in files, which backups don't support yet")
				}
				if err := os.WriteFile(filepath.Join(dir, name), c, 0o600); err != nil {
					return err
				}
			}
			f, err := os.OpenFile(filepath.Join(dir, "packed-refs"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			if err := errors.Join(gitx.Open(path).WriteRefs(b.ctx, f), f.Close()); err != nil {
				return err
			}
			b.repoCfg[repoKey{r.ID, wiki}] = cfgInfo
			return nil
		})
		if err != nil {
			os.RemoveAll(dir)
			if !errors.Is(err, errNoWiki) {
				return err
			}
		}
	}
	return nil
}

var errNoWiki = errors.New("no wiki")

// inRepo calls fn with the path of r or its wiki, again if it was renamed in
// the meantime. store.ErrNotFound: it was deleted.
func (b *backup) inRepo(r *store.Repo, wiki bool, fn func(path string) error) error {
	name := r.FullName()
	for try := 0; ; try++ {
		now, err := b.Store.RepoByID(b.ctx, r.ID)
		if err != nil {
			return err
		}
		path := b.RepoPath(now)
		if wiki {
			path = b.WikiPath(now)
		}
		if err = fn(path); err == nil || b.ctx.Err() != nil || errors.Is(err, store.ErrNotFound) {
			return err
		}
		if cur, cerr := b.Store.RepoByID(b.ctx, r.ID); cerr == nil && cur.FullName() == now.FullName() && fileExists(filepath.Join(path, "HEAD")) {
			return err // not because of a rename or deletion
		}
		if wiki && now.FullName() == name && fileExists(b.RepoPath(now)) {
			return errNoWiki
		}
		if try == 5 {
			return fmt.Errorf("%s isn't there", path)
		}
		name = now.FullName()
		select { // the directory is moved right after the change in the database
		case <-time.After(200 * time.Millisecond):
		case <-b.ctx.Done():
		}
	}
}

func (b *backup) write() error {
	info, err := json.MarshalIndent(b.res.Info, "", "  ")
	if err != nil {
		return err
	}
	if err := b.out.data(backupInfoName, append(info, '\n')); err != nil {
		return err
	}
	if err := b.out.file("frg.db", filepath.Join(b.tmp, "frg.db")); err != nil {
		return err
	}
	repos, err := allRepos(b.ctx, b.snap)
	if err != nil {
		return err
	}
	for _, r := range repos {
		if err := b.writeRepo(r); err != nil {
			return err
		}
	}
	if err := b.writeFiles(); err != nil {
		return err
	}
	names := []string{"mirrors_known_hosts"}
	if b.res.Info.Keys {
		names = append(names, keyFiles...)
	}
	for _, name := range names {
		if err := b.out.file(name, b.Cfg.Path(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (b *backup) writeRepo(r *store.Repo) error {
	for _, wiki := range []bool{false, true} {
		what, path, refs := "repository "+r.FullName(), b.RepoPath(r), b.refsDir(r, wiki)
		if wiki {
			what, path = "the wiki of "+r.FullName(), b.WikiPath(r)
		}
		if wiki && !fileExists(filepath.Join(refs, "HEAD")) {
			return nil // it had none
		}
		done := map[string]bool{}
		copyObjects := func(from string) error {
			savedCfg, hasCfg := b.repoCfg[repoKey{r.ID, wiki}]
			if curCfg, err := os.Stat(filepath.Join(from, "config")); err != nil {
				return err
			} else if hasCfg && !sameConfig(savedCfg, curCfg) {
				return store.ErrNotFound // deleted and rowid reused by another repo
			}
			if !fileExists(filepath.Join(from, "HEAD")) {
				return os.ErrNotExist
			}
			if fileExists(filepath.Join(from, "objects/info/alternates")) {
				return errors.New("it uses objects of another repository (objects/info/alternates), which backups don't support")
			}
			err := gitx.Open(from).CopyObjects(b.ctx, done, func(name string) error {
				return b.out.file(b.rel(path, name), filepath.Join(from, name))
			})
			if err == nil {
				cur, dberr := b.Store.RepoByID(b.ctx, r.ID)
				if dberr != nil {
					return dberr // deleted while copying objects
				}
				curPath := b.RepoPath(cur)
				if wiki {
					curPath = b.WikiPath(cur)
				}
				if curCfg, cerr := os.Stat(filepath.Join(from, "config")); cerr == nil && hasCfg && !sameConfig(savedCfg, curCfg) {
					return store.ErrNotFound // deleted and rowid reused while copying objects
				}
				if curPath != from || !fileExists(filepath.Join(from, "HEAD")) {
					err = os.ErrNotExist // renamed or moved away in between
				}
			}
			return err
		}
		err := b.noRefs[r.ID]
		if err == nil {
			err = b.inRepo(r, wiki, copyObjects)
		}
		switch {
		case err == nil:
		case b.ctx.Err() != nil || b.out.err != nil:
			return errors.Join(b.ctx.Err(), b.out.err)
		case errors.Is(err, store.ErrNotFound):
			b.res.Deleted = append(b.res.Deleted, what)
			return nil
		default:
			b.res.Problems = append(b.res.Problems, fmt.Sprintf("%s: %v", what, err))
			return nil
		}
		for _, name := range []string{"config", "packed-refs", "HEAD"} {
			if err := b.out.file(b.rel(path, name), filepath.Join(refs, name)); err != nil {
				return err
			}
		}
		b.res.Repos++
	}
	return nil
}

func sameConfig(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime())
}

// rel is the name in the archive of a file in the data directory.
func (b *backup) rel(path string, more ...string) string {
	p, _ := filepath.Rel(b.Cfg.DataDir, filepath.Join(append([]string{path}, more...)...))
	return filepath.ToSlash(p)
}

// writeFiles writes packages, LFS objects, attachments, artifacts, caches and logs.
func (b *backup) writeFiles() error {
	files, err := b.storedFiles(b.ctx, b.snap)
	if err != nil {
		return err
	}
	for _, s := range files {
		var err error
		if b.Objects != nil && s.key != "" {
			rc, sz, oerr := b.Objects.Open(b.ctx, s.key)
			if oerr != nil {
				err = oerr
			} else {
				modTime := time.Now()
				if info, serr := b.Objects.Stat(b.ctx, s.key); serr == nil && !info.ModTime.IsZero() {
					modTime = info.ModTime
				}
				err = b.out.add(s.key, rc, sz, modTime)
				_ = rc.Close()
			}
		} else {
			err = b.out.file(b.rel(s.path), s.path)
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrNotFound) {
			if s.gone(b.ctx, b.Store) {
				b.res.Deleted = append(b.res.Deleted, s.what)
			} else {
				b.res.Problems = append(b.res.Problems, s.what+": the file is missing")
			}
		} else if err != nil {
			if err := errors.Join(b.ctx.Err(), b.out.err); err != nil {
				return err
			}
			b.res.Problems = append(b.res.Problems, fmt.Sprintf("%s: %v", s.what, err))
		}
	}
	var ids []int64
	if err := b.jobFiles("logs", func(id int64, _ os.DirEntry) { ids = append(ids, id) }); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, id := range ids {
		if _, err := b.snap.JobFiles(b.ctx, id); errors.Is(err, store.ErrNotFound) {
			continue // newer than the snapshot
		} else if err != nil {
			return err
		}
		p := b.Cfg.Path("logs", fmt.Sprintf("%d.log", id))
		if err := b.out.file(b.rel(p), p); err != nil && !errors.Is(err, os.ErrNotExist) {
			if err := errors.Join(b.ctx.Err(), b.out.err); err != nil {
				return err
			}
			b.res.Problems = append(b.res.Problems, fmt.Sprintf("the log of job %d: %v", id, err))
		}
	}
	return nil
}

// storedFile is a file that the database knows about.
type storedFile struct {
	what, path, key string
	size            int64
	sha256          string // "" if unknown
	gone            func(context.Context, *store.Store) bool
}

func (f *Forge) storedFiles(ctx context.Context, st *store.Store) ([]storedFile, error) {
	blobs, err1 := st.AllPackageBlobs(ctx)
	objects, err2 := st.AllLFSObjects(ctx)
	artifacts, err3 := st.AllArtifacts(ctx)
	caches, err4 := st.AllCaches(ctx)
	attachments, err5 := st.AllAttachments(ctx)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return nil, err
	}
	var out []storedFile
	for _, o := range blobs {
		out = append(out, storedFile{"package data " + o.ID, f.BlobPath(o.ID), f.BlobKey(o.ID), o.Size, strings.TrimPrefix(o.ID, "sha256:"),
			func(ctx context.Context, st *store.Store) bool {
				_, err := st.BlobSize(ctx, o.ID)
				return errors.Is(err, store.ErrNotFound)
			}})
	}
	for _, o := range objects {
		out = append(out, storedFile{"LFS object " + o.ID, f.lfsPath(o.ID), f.lfsKey(o.ID), o.Size, o.ID,
			func(ctx context.Context, st *store.Store) bool { return !st.LFSObjectKnown(ctx, o.ID) }})
	}
	for _, a := range artifacts {
		out = append(out, storedFile{fmt.Sprintf("artifact %s of job %d", a.Name, a.JobID), f.ArtifactPath(&a), f.ArtifactKey(&a), a.Size, a.SHA256,
			func(ctx context.Context, st *store.Store) bool {
				_, err := st.ArtifactByID(ctx, a.ID)
				return errors.Is(err, store.ErrNotFound)
			}})
	}
	for _, a := range attachments {
		out = append(out, storedFile{fmt.Sprintf("attachment %s (%s)", a.UID, a.Name), f.attachmentPath(a.UID), attachmentKey(a.UID), a.Size, a.SHA256,
			func(ctx context.Context, st *store.Store) bool {
				_, err := st.Attachment(ctx, a.UID)
				return errors.Is(err, store.ErrNotFound)
			}})
	}
	for _, c := range caches {
		if c.StorageKey == "" {
			continue
		}
		cid := c.ID
		out = append(out, storedFile{fmt.Sprintf("CI cache %s", c.CacheKey), f.Cfg.Path(filepath.FromSlash(c.StorageKey)), c.StorageKey, c.Size, c.SHA256,
			func(ctx context.Context, st *store.Store) bool {
				_, err := st.CacheByID(ctx, cid)
				return errors.Is(err, store.ErrNotFound)
			}})
	}
	return out, nil
}

// sealed is an encrypted value in the database.
type sealed struct{ what, value, ad string }

func sealedValues(ctx context.Context, st *store.Store) ([]sealed, error) {
	secrets, err1 := st.AllSecrets(ctx)
	mirrors, err2 := st.AllMirrors(ctx)
	keys, err3 := st.AllSigningKeys(ctx)
	totp, err4 := st.AllTOTP(ctx)
	hooks, err5 := st.AllWebhooks(ctx)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return nil, err
	}
	var out []sealed
	for _, s := range secrets {
		if s.Encrypted {
			out = append(out, sealed{"CI secret " + s.Name, s.Value, s.Scope.Binding(s.Name)})
		}
	}
	for _, m := range mirrors {
		what := fmt.Sprintf("the credentials of mirror %d", m.ID)
		if m.Secret != "" {
			out = append(out, sealed{what, m.Secret, secretAD(m, "secret")})
		}
		if m.SSHKey != "" {
			out = append(out, sealed{what, m.SSHKey, secretAD(m, "ssh")})
		}
	}
	for _, k := range keys {
		out = append(out, sealed{fmt.Sprintf("the %s signing key of owner %d", k.Kind, k.OwnerID), k.PrivateKey, store.SigningKeyBinding(k.OwnerID, k.Kind)})
	}
	for _, h := range hooks {
		out = append(out, sealed{fmt.Sprintf("the secret of webhook %d", h.ID), h.Secret, webhookAD(h)})
	}
	for id, v := range totp {
		out = append(out, sealed{fmt.Sprintf("the authenticator secret of user %d", id), v, totpAD(id)})
	}
	return out, nil
}

func secretKeyIDs(ctx context.Context, st *store.Store) ([]string, error) {
	vs, err := sealedValues(ctx, st)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, v := range vs {
		if id, err := secretbox.KeyID(v.value); err == nil && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// ------------------------------------------------------------------ archive

type archiveWriter struct {
	tw    *tar.Writer
	sum   hash.Hash
	files int
	bytes int64
	err   error // writing failed: the archive can't go on
	buf   []byte
	// unreadable are the files that couldn't be read to their end. On a broken
	// disk, a backup of the rest is better than none.
	unreadable []string
}

func newArchiveWriter(ctx context.Context, w io.Writer, rate int64) *archiveWriter {
	return &archiveWriter{tw: tar.NewWriter(&limitedWriter{ctx: ctx, w: w, rate: rate}), sum: sha256.New(), buf: make([]byte, 256<<10)}
}

func (a *archiveWriter) data(name string, b []byte) error {
	return a.add(name, strings.NewReader(string(b)), int64(len(b)), time.Now())
}

// file adds a file. After an error the archive can go on, unless a.err is set.
func (a *archiveWriter) file(name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a regular file", path)
	}
	return a.add(name, f, fi.Size(), fi.ModTime())
}

func (a *archiveWriter) add(name string, r io.Reader, size int64, t time.Time) error {
	if a.err != nil {
		return a.err
	}
	a.err = func() error {
		if err := a.tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: size, ModTime: t.Truncate(time.Second)}); err != nil {
			return err
		}
		sumHeader(a.sum, name, size)
		out := io.MultiWriter(a.tw, a.sum)
		// a log can grow meanwhile: only what the header says
		in := &readErr{r: io.LimitReader(r, size)}
		n, err := io.CopyBuffer(out, in, a.buf)
		if err != nil && in.err == nil {
			return err
		}
		if n < size {
			if in.err == nil {
				in.err = errors.New("it got shorter while it was read")
			}
			a.unreadable = append(a.unreadable, fmt.Sprintf("%s: %v", name, in.err))
			clear(a.buf)
			for n < size { // the header promised that much
				m, err := out.Write(a.buf[:min(size-n, int64(len(a.buf)))])
				if err != nil {
					return err
				}
				n += int64(m)
			}
		}
		return nil
	}()
	a.files++
	a.bytes += size
	return a.err
}

func sumHeader(h hash.Hash, name string, size int64) { fmt.Fprintf(h, "%s\x00%d\x00", name, size) }

func (a *archiveWriter) finish() error {
	b := []byte(hex.EncodeToString(a.sum.Sum(nil)) + "\n")
	if err := a.tw.WriteHeader(&tar.Header{Name: backupSumName, Mode: 0o600, Size: int64(len(b)), ModTime: time.Now().Truncate(time.Second)}); err != nil {
		return err
	}
	if _, err := a.tw.Write(b); err != nil {
		return err
	}
	return a.tw.Close()
}

// limitedWriter writes at most rate bytes per second, and stops with ctx.
type limitedWriter struct {
	ctx  context.Context
	w    io.Writer
	rate int64
	next time.Time // when what was written so far is due
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if err := l.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := l.w.Write(p)
	if l.rate <= 0 || err != nil {
		return n, err
	}
	if now := time.Now(); l.next.Before(now) {
		l.next = now
	}
	l.next = l.next.Add(time.Duration(float64(n) / float64(l.rate) * float64(time.Second)))
	if d := time.Until(l.next); d > 10*time.Millisecond {
		select {
		case <-time.After(d):
		case <-l.ctx.Done():
			return n, l.ctx.Err()
		}
	}
	return n, nil
}
