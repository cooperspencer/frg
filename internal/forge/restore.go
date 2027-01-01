package forge

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// restoring is a file in the data directory during a restore. The server
// doesn't start while it is there.
const restoring = "restoring"

// ErrBackupDamaged means that a backup isn't what was written.
var ErrBackupDamaged = errors.New("the backup is damaged or incomplete")

// ErrKeyMissing means that nobody could read the secrets after a restore.
var ErrKeyMissing = errors.New("the backup has encrypted secrets, but not the key")

// readBackup calls info with the description of a backup and file for each of
// its files, and compares the checksum. file need not read everything.
func readBackup(ctx context.Context, r io.Reader, info func(BackupInfo) error, file func(h *tar.Header, r io.Reader) error) (files int, bytes int64, err error) {
	damaged := func(err error) error { return fmt.Errorf("%w: %w", ErrBackupDamaged, err) }
	tr := tar.NewReader(r)
	sum := sha256.New()
	for {
		if err := ctx.Err(); err != nil {
			return files, bytes, err
		}
		h, err := tr.Next()
		switch {
		case files == 0 && (err != nil || h.Name != backupInfoName || h.Size > 1<<20):
			return 0, 0, errors.New("this isn't a backup made by frg admin backup")
		case err == io.EOF:
			return files, bytes, damaged(errors.New("its end is missing"))
		case err != nil:
			return files, bytes, damaged(err)
		case h.Name == backupSumName:
			want, err := io.ReadAll(io.LimitReader(tr, 100))
			if err != nil {
				return files, bytes, damaged(err)
			}
			if strings.TrimSpace(string(want)) != hex.EncodeToString(sum.Sum(nil)) {
				return files, bytes, damaged(errors.New("wrong checksum"))
			}
			return files, bytes, nil
		case h.Typeflag != tar.TypeReg:
			return files, bytes, damaged(fmt.Errorf("%s isn't a file", h.Name))
		}
		sumHeader(sum, h.Name, h.Size)
		in := &readErr{r: tr}
		content := io.TeeReader(in, sum)
		if files == 0 {
			var i BackupInfo
			b, err := io.ReadAll(content)
			if err == nil {
				err = json.Unmarshal(b, &i)
			}
			if err != nil {
				return files, bytes, damaged(err)
			}
			if i.Format > backupFormat {
				return files, bytes, fmt.Errorf("the backup was made by a newer frg (%s)", i.Version)
			}
			if err := info(i); err != nil {
				return files, bytes, err
			}
		} else {
			err := file(h, content)
			if err == nil {
				_, err = io.Copy(io.Discard, content)
			}
			if in.err != nil {
				return files, bytes, damaged(in.err)
			}
			if err != nil {
				return files, bytes, err
			}
		}
		files++
		bytes += h.Size
	}
}

// readErr remembers that reading failed, and not writing.
type readErr struct {
	r   io.Reader
	err error
}

func (r *readErr) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// CheckBackup reads a backup and compares its checksum.
func CheckBackup(ctx context.Context, r io.Reader) (*BackupResult, error) {
	res := &BackupResult{}
	var err error
	res.Files, res.Bytes, err = readBackup(ctx, r, func(i BackupInfo) error { res.Info = i; return nil },
		func(h *tar.Header, _ io.Reader) error {
			if strings.HasPrefix(h.Name, "repos/") && strings.HasSuffix(h.Name, ".git/HEAD") {
				res.Repos++
			}
			return nil
		})
	return res, err
}

type RestoreOptions struct {
	Key        []byte // the secret key, if it isn't in the backup
	WithoutKey bool   // do without
}

// restorableRepoFile are the files of a repository that a backup has. Others
// could be hooks, or lead git to other files (objects/info/alternates,
// commondir, or CONFIG where the file system ignores case).
var restorableRepoFile = regexp.MustCompile(`^repos/[^/]+/[^/]+\.git/(HEAD|config|packed-refs|` +
	`objects/[0-9a-f]{2}/[0-9a-f]{38,62}|objects/pack/pack-[0-9a-f]+\.(pack|rev|mtimes|idx))$`)

// allowedRestoreEntry enforces a strict allowlist of normalized paths permitted
// in a backup archive, preventing internal ".." traversal bypasses (e.g.
// repos/../secret.key), injection of pushes/*.json, hooks/*, bare-repo
// hooks/alternates, or secret keys when BackupInfo.Keys is false.
func allowedRestoreEntry(name string, allowKeys bool) bool {
	cleaned, err := storage.CleanKey(name)
	if err != nil || cleaned != name {
		return false
	}
	if name == "frg.db" || name == "mirrors_known_hosts" {
		return true
	}
	if allowKeys && (name == "secret.key" || name == "ssh_host_ed25519" || name == "ssh_host_ed25519.pub") {
		return true
	}
	if strings.HasPrefix(name, "repos/") {
		return restorableRepoFile.MatchString(name)
	}
	for _, prefix := range []string{"packages/", "lfs/", "artifacts/", "caches/", "attachments/", "logs/", "avatars/"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// restorableGitConfig are the settings of a bare repository that a backup may
// have: what git writes itself, and tuning. Many others run commands.
var restorableGitConfig = regexp.MustCompile(`^(` + strings.Join([]string{
	`core\.(repositoryformatversion|filemode|bare|ignorecase|precomposeunicode|symlinks|logallrefupdates|sharedrepository|` +
		`compression|loosecompression|bigfilethreshold|packedgit[a-z]+|deltabasecachelimit|commitgraph|multipackindex|fsync[a-z]*|abbrev)`,
	`extensions\.objectformat`,
	`remote\..+\.(url|fetch|mirror|tagopt)`,
	`(gc|pack|repack|receive|transfer|uploadpack|fetch|maintenance|feature|index|user|i18n)\..+`,
}, "|") + `)$`)

// validateRestoredGitConfig refuses the config of a bare repository if it has
// settings that aren't known to be harmless. Git reads it, as nothing else
// understands the format like git does ("[core] fsmonitor = x" is one line).
func validateRestoredGitConfig(ctx context.Context, b []byte) error {
	if len(b) > 256<<10 {
		return errors.New("restored git config exceeds 256 KiB")
	}
	settings, err := gitx.ParseConfig(ctx, b)
	if err != nil {
		return err
	}
	for _, kv := range settings {
		key := strings.ToLower(kv[0])
		if !restorableGitConfig.MatchString(key) || strings.Contains(key, "hook") || strings.Contains(key, "command") ||
			strings.HasSuffix(key, ".url") && strings.Contains(kv[1], "::") {
			return fmt.Errorf("disallowed git config setting %q in backup archive", kv[0])
		}
	}
	return nil
}

func isObjectStoreEntry(name string) bool {
	for _, prefix := range []string{"packages/", "lfs/", "artifacts/", "caches/", "attachments/"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// checks that nothing is missing.
func Restore(ctx context.Context, cfg *config.Config, log zerolog.Logger, r io.Reader, opt RestoreOptions) (*BackupResult, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	es, err := os.ReadDir(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if e.Name() != "lost+found" {
			return nil, fmt.Errorf("%s isn't empty (it has %s): a restore doesn't overwrite anything", cfg.DataDir, e.Name())
		}
	}
	var s3Objs storage.ObjectStore
	if strings.EqualFold(cfg.Storage.Backend, "s3") {
		s3Objs, err = newObjectStore(cfg)
		if err != nil {
			return nil, fmt.Errorf("object storage: %w", err)
		}
	}
	root, err := os.OpenRoot(cfg.DataDir) // no name can lead out of it
	if err != nil {
		return nil, err
	}
	defer root.Close()

	res := &BackupResult{}
	dirs := map[string]bool{}
	sawDB := false
	res.Files, res.Bytes, err = readBackup(ctx, r, func(i BackupInfo) error {
		res.Info = i
		if i.Schema > store.SchemaVersion() {
			return fmt.Errorf("the backup is from a newer frg (%s): restore it with that version", i.Version)
		}
		if err := keyForRestore(cfg, log, i, opt); err != nil {
			return err
		}
		if err := root.WriteFile(restoring, []byte("The restore isn't finished.\n"), 0o600); err != nil {
			return err
		}
		if len(opt.Key) > 0 {
			return root.WriteFile("secret.key", opt.Key, 0o600)
		}
		return nil
	}, func(h *tar.Header, r io.Reader) error {
		if !allowedRestoreEntry(h.Name, res.Info.Keys) {
			return fmt.Errorf("disallowed entry %q in backup archive", h.Name)
		}
		if h.Name == "frg.db" {
			sawDB = true
		}
		if s3Objs != nil && isObjectStoreEntry(h.Name) {
			_, err := s3Objs.Put(ctx, h.Name, r, h.Size)
			return err
		}
		name := filepath.FromSlash(h.Name)
		if dir := filepath.Dir(name); !dirs[dir] {
			if err := root.MkdirAll(dir, 0o750); err != nil {
				return err
			}
			dirs[dir] = len(dirs) < 1000 // enough to not ask again for each file
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if strings.HasPrefix(h.Name, "repos/") && strings.HasSuffix(h.Name, ".git/config") {
			cfgBytes, rerr := io.ReadAll(io.LimitReader(r, (256<<10)+1))
			if rerr != nil {
				f.Close()
				return rerr
			}
			if verr := validateRestoredGitConfig(ctx, cfgBytes); verr != nil {
				f.Close()
				return verr
			}
			_, err = f.Write(cfgBytes)
		} else {
			_, err = io.Copy(f, r)
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if repo, ok := strings.CutSuffix(h.Name, ".git/HEAD"); ok && strings.HasPrefix(repo, "repos/") {
			for _, d := range []string{"refs/heads", "refs/tags", "objects/info", "objects/pack"} { // git needs them
				if err := root.MkdirAll(filepath.FromSlash(repo+".git/"+d), 0o750); err != nil {
					return err
				}
			}
		}
		return root.Chtimes(name, h.ModTime, h.ModTime)
	})
	if err == nil && !sawDB {
		err = errors.New("the backup does not contain frg.db")
	}
	if err != nil {
		if fileExists(cfg.Path(restoring)) {
			err = fmt.Errorf("%w\nWhat could be read is in %s. Empty it to try again; to use what is there, delete %s", err, cfg.DataDir, cfg.Path(restoring))
		}
		return nil, err
	}

	f, err := openData(cfg, log, store.Open) // upgrades it if necessary
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if opt.WithoutKey && f.box != nil && !slices.Contains(res.Info.SecretKeys, f.box.ID()) {
		f.box = nil
	}
	v, err := f.verify(ctx, false, !opt.WithoutKey || f.box != nil)
	if err != nil {
		return nil, err
	}
	res.Repos, res.Problems = v.Repos, v.Problems
	return res, root.Remove(restoring)
}

// keyForRestore reports early that the secrets couldn't be read.
func keyForRestore(cfg *config.Config, log zerolog.Logger, i BackupInfo, opt RestoreOptions) error {
	if len(opt.Key) > 0 && i.Keys {
		return errors.New("the backup has its own secret key: don't give another one")
	}
	if len(opt.Key) > 0 && len(opt.Key) < 32 {
		return errors.New("that isn't a secret.key: it is too short")
	}
	external := cfg.SecretKey != "" || cfg.SecretKeyFile != ""
	switch {
	case len(i.SecretKeys) == 0 || opt.WithoutKey:
		return nil
	case !external && len(opt.Key) == 0:
		if i.Keys {
			return nil // checked when it is there
		}
		return ErrKeyMissing
	}
	box, err := loadSecretBox(cfg, opt.Key, log)
	if err != nil {
		return err
	}
	if !slices.Contains(i.SecretKeys, box.ID()) {
		return fmt.Errorf("the secrets in the backup were encrypted with key %s, but the given one is %s", strings.Join(i.SecretKeys, ", "), box.ID())
	}
	return nil
}

// openData opens a data directory without what New does for a server.
func openData(cfg *config.Config, log zerolog.Logger, open func(string) (*store.Store, error)) (*Forge, error) {
	st, err := open(dbPath(cfg))
	if err != nil {
		return nil, err
	}
	objs, err := newObjectStore(cfg)
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("object storage: %w", err)
	}
	f := &Forge{Cfg: cfg, Store: st, Objects: objs, Log: log}
	b, err := os.ReadFile(cfg.Path("secret.key"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		st.Close()
		return nil, err
	}
	if len(b) > 0 || cfg.SecretKey != "" || cfg.SecretKeyFile != "" {
		if f.box, err = loadSecretBox(cfg, b, log); err != nil {
			st.Close()
			return nil, err
		}
	}
	return f, nil
}

// VerifyResult is what VerifyData found.
type VerifyResult struct {
	Repos, Files, Secrets int
	Problems              []string
}

// VerifyData checks the data directory of a server, which may be running: the
// database, that nothing is missing, all contents that have a checksum, and
// that the secret key fits.
func VerifyData(ctx context.Context, cfg *config.Config, log zerolog.Logger) (*VerifyResult, error) {
	f, err := openData(cfg, log, store.OpenCurrent)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.verify(ctx, true, true)
}

func (f *Forge) verify(ctx context.Context, contents, secrets bool) (*VerifyResult, error) {
	res := &VerifyResult{}
	if err := f.Store.Check(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		res.Problems = append(res.Problems, "the database: "+err.Error())
	}
	repos, err := allRepos(ctx, f.Store)
	if err != nil {
		return nil, err
	}
	files, err := f.storedFiles(ctx, f.Store)
	if err != nil {
		return nil, err
	}

	type check struct {
		what string
		run  func() error
		gone func() bool // deleted, also if there is a problem
	}
	var checks []check
	for _, r := range repos {
		res.Repos++
		gone := func() bool {
			_, err := f.Store.RepoByID(ctx, r.ID)
			return errors.Is(err, store.ErrNotFound)
		}
		checks = append(checks, check{"repository " + r.FullName(), func() error { return f.verifyRepo(ctx, r.ID, false, contents) }, gone})
		if f.wikiExists(r) {
			res.Repos++
			checks = append(checks, check{"the wiki of " + r.FullName(), func() error { return f.verifyRepo(ctx, r.ID, true, contents) }, gone})
		}
	}
	for _, s := range files {
		res.Files++
		checks = append(checks, check{s.what, func() error { return verifyFile(ctx, f.Objects, s, contents) }, func() bool { return s.gone(ctx, f.Store) }})
	}
	// run returns those with a problem
	run := func(checks []check) (bad []check, problems []string) {
		var mu sync.Mutex
		var wg sync.WaitGroup
		next := make(chan check)
		for range min(4, runtime.NumCPU()) {
			wg.Go(func() {
				for c := range next {
					if ctx.Err() != nil {
						continue
					}
					if err := c.run(); err != nil {
						mu.Lock()
						bad, problems = append(bad, c), append(problems, c.what+": "+err.Error())
						mu.Unlock()
					}
				}
			})
		}
		for _, c := range checks {
			next <- c
		}
		close(next)
		wg.Wait()
		return bad, problems
	}
	if bad, _ := run(checks); len(bad) > 0 {
		// Something can be deleted or renamed just now. The files and the
		// database don't change at the same moment.
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
		}
		_, problems := run(slices.DeleteFunc(bad, func(c check) bool { return c.gone() }))
		res.Problems = append(res.Problems, problems...)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if secrets {
		vs, err := sealedValues(ctx, f.Store)
		if err != nil {
			return nil, err
		}
		for _, v := range vs {
			res.Secrets++
			err := errors.New("there is no secret key")
			if f.box != nil {
				_, err = f.box.Open(v.value, v.ad)
			}
			if err != nil {
				res.Problems = append(res.Problems, v.what+": "+err.Error())
			}
		}
	}
	slices.Sort(res.Problems)
	return res, nil
}

func (f *Forge) verifyRepo(ctx context.Context, id int64, wiki, contents bool) error {
	r, err := f.Store.RepoByID(ctx, id)
	if err != nil {
		return err
	}
	path := f.RepoPath(r)
	if wiki {
		path = f.WikiPath(r)
	}
	if !fileExists(filepath.Join(path, "HEAD")) {
		return errors.New("it isn't there")
	}
	return gitx.Open(path).CheckObjects(ctx, contents)
}

func verifyFile(ctx context.Context, objs storage.ObjectStore, s storedFile, contents bool) error {
	var (
		rc   io.ReadCloser
		size int64
		err  error
	)
	if objs != nil && s.key != "" {
		rc, size, err = objs.Open(ctx, s.key)
	} else {
		var f *os.File
		f, err = os.Open(s.path)
		if err == nil {
			fi, serr := f.Stat()
			if serr != nil {
				f.Close()
				return serr
			}
			rc, size = f, fi.Size()
		}
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrNotFound) {
		return errors.New("the file is missing")
	} else if err != nil {
		return err
	}
	defer rc.Close()
	if size >= 0 && size != s.size {
		return fmt.Errorf("the file has %d bytes instead of %d", size, s.size)
	}
	if !contents || s.sha256 == "" {
		return nil
	}
	h := sha256.New()
	n, err := io.Copy(h, rc)
	if err != nil {
		return err
	}
	if n != s.size {
		return fmt.Errorf("the file has %d bytes instead of %d", n, s.size)
	}
	if hex.EncodeToString(h.Sum(nil)) != s.sha256 {
		return errors.New("the content is damaged")
	}
	return nil
}
