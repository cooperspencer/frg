package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	stdpath "path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/klauspost/compress/zstd"
)

const (
	maxParallelArtifactUploads = 3
	maxBundleFiles             = 50000
	postStepUploadTimeout      = 2 * time.Minute
)

type artifactUploadOpts struct {
	Name        string
	Archive     bool
	Compression string
	ExpireIn    string
	SHA256      string
	MetaJSON    string
	Size        int64 // -1 if unknown
}

type artifactUploadResp struct {
	ID     int64  `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func (r *Runner) uploadArtifactWithOpts(ctx context.Context, p *ci.JobPayload, opts artifactUploadOpts, body io.Reader) (*artifactUploadResp, error) {
	path := fmt.Sprintf("/api/v1/runner/jobs/%d/artifacts?attempt=%d&name=%s", p.JobID, p.Attempt, urlQueryEscape(opts.Name))
	if opts.Archive {
		path += "&archive=1"
	}
	if opts.Compression != "" {
		path += "&compression=" + urlQueryEscape(opts.Compression)
	}
	if opts.ExpireIn != "" {
		path += "&expire_in=" + urlQueryEscape(opts.ExpireIn)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.Server+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	req.Header.Set("Content-Type", "application/octet-stream")
	if opts.SHA256 != "" {
		req.Header.Set("X-FRG-SHA256", opts.SHA256)
	}
	if opts.MetaJSON != "" {
		req.Header.Set("X-FRG-Artifact-Meta", opts.MetaJSON)
	}
	if opts.Size >= 0 {
		req.ContentLength = opts.Size
	}
	resp, err := (&http.Client{Transport: r.http.Transport}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("POST %s: %s: %s", path, resp.Status, strings.TrimSpace(string(b)))
	}
	var out artifactUploadResp
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out)
	return &out, nil
}

// shouldUploadAnyArtifact reports whether any legacy or structured artifact
// should run for the given job status.
func shouldUploadAnyArtifact(spec *ci.JobSpec, status string) bool {
	if len(spec.Artifacts) > 0 {
		return true
	}
	for _, as := range spec.ArtifactSpecs {
		if as.ShouldUpload(status) {
			return true
		}
	}
	return false
}

// uploadAllArtifacts uploads both legacy `artifacts: [...]` and structured
// `ArtifactSpecs` using bounded concurrency (max 3 parallel uploads), streaming
// archives with end-to-end SHA-256 verification.
func (r *Runner) uploadAllArtifacts(ctx context.Context, p *ci.JobPayload, status, ws string, out io.Writer) bool {
	ok := true
	if len(p.Spec.Artifacts) > 0 {
		if !r.uploadArtifacts(ctx, p, ws, out) {
			ok = false
		}
	}
	if len(p.Spec.ArtifactSpecs) > 0 {
		if !r.uploadStructuredArtifacts(ctx, p, status, ws, out) {
			ok = false
		}
	}
	return ok
}

func (r *Runner) uploadStructuredArtifacts(ctx context.Context, p *ci.JobPayload, status, ws string, out io.Writer) bool {
	var active []ci.ArtifactSpec
	for _, as := range p.Spec.ArtifactSpecs {
		if as.ShouldUpload(status) {
			active = append(active, as)
		}
	}
	if len(active) == 0 {
		return true
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		fmt.Fprintf(out, "%scannot open workspace: %v%s\n", cRed, err, cReset)
		return false
	}
	defer root.Close()

	var okFlag atomic.Bool
	okFlag.Store(true)
	sem := make(chan struct{}, maxParallelArtifactUploads)
	var wg sync.WaitGroup
	var outMu sync.Mutex
	logf := func(format string, args ...any) {
		outMu.Lock()
		defer outMu.Unlock()
		fmt.Fprintf(out, format, args...)
	}

	for idx, spec := range active {
		if ctx.Err() != nil {
			okFlag.Store(false)
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, sp ci.ArtifactSpec) {
			defer wg.Done()
			defer func() { <-sem }()
			if !r.uploadOneArtifactSpec(ctx, p, root, ws, i, sp, logf) {
				okFlag.Store(false)
			}
		}(idx, spec)
	}
	wg.Wait()
	return okFlag.Load()
}

func (r *Runner) uploadOneArtifactSpec(ctx context.Context, p *ci.JobPayload, root *os.Root, ws string, idx int, sp ci.ArtifactSpec, logf func(string, ...any)) bool {
	files, err := collectArtifactFiles(ctx, root, ws, sp)
	if err != nil {
		logf("%scollecting artifact %q failed: %v%s\n", cRed, sp.Name, err, cReset)
		return false
	}
	if len(files) == 0 {
		label := sp.Name
		if label == "" {
			label = strings.Join(sp.Paths, ", ")
		}
		logf("%sno files match artifact %q%s\n", cDim, label, cReset)
		return true
	}

	comp := sp.EffectiveCompression()
	ext := ".tar.gz"
	if comp == "zstd" {
		ext = ".tar.zst"
	}
	baseName := sp.Name
	if baseName == "" {
		if idx == 0 {
			baseName = "artifacts"
		} else {
			baseName = fmt.Sprintf("artifacts-%d", idx+1)
		}
	}
	archiveName := baseName
	if !strings.HasSuffix(archiveName, ext) {
		archiveName += ext
	}

	var unpackedBytes int64
	for _, rel := range files {
		if fi, err := root.Lstat(rel); err == nil && fi.Mode().IsRegular() {
			unpackedBytes += fi.Size()
		}
	}
	metaBytes, _ := json.Marshal(map[string]any{
		"name":           baseName,
		"files":          len(files),
		"unpacked_bytes": unpackedBytes,
		"when":           sp.EffectiveWhen(),
		"compression":    comp,
	})

	pr, pw := io.Pipe()
	h := sha256.New()
	var packErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		mw := io.MultiWriter(pw, h)
		packErr = packArtifactFiles(ctx, mw, root, files, comp)
		pw.CloseWithError(packErr)
	}()

	resp, uploadErr := r.uploadArtifactWithOpts(ctx, p, artifactUploadOpts{
		Name:        archiveName,
		Archive:     true,
		Compression: comp,
		ExpireIn:    sp.ExpireIn,
		MetaJSON:    string(metaBytes),
		Size:        -1,
	}, pr)
	pr.Close()
	wg.Wait()

	if uploadErr != nil {
		logf("%supload of %s failed: %v%s\n", cRed, archiveName, uploadErr, cReset)
		return false
	}
	if packErr != nil {
		logf("%spacking %s failed: %v%s\n", cRed, archiveName, packErr, cReset)
		return false
	}
	localSHA := hex.EncodeToString(h.Sum(nil))
	if resp != nil && resp.SHA256 != "" && resp.SHA256 != localSHA {
		logf("%supload of %s failed: checksum mismatch (local %s != server %s)%s\n", cRed, archiveName, localSHA[:12], resp.SHA256[:12], cReset)
		return false
	}
	logf("uploaded %s %s(%d files, sha256:%s)%s\n", archiveName, cDim, len(files), localSHA[:12], cReset)
	return true
}

// collectArtifactFiles walks root (never following symlinks, skipping .git) and
// returns sorted workspace-relative regular file paths matching sp.Paths (with
// ** recursive globs) or git-untracked files when sp.Untracked is true, minus
// any files matching sp.Exclude.
func collectArtifactFiles(ctx context.Context, root *os.Root, ws string, sp ci.ArtifactSpec) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	addFile := func(rel string) {
		rel = stdpath.Clean(filepath.ToSlash(rel))
		if rel == "" || rel == "." || rel == ".git" || strings.HasPrefix(rel, ".git/") || strings.HasPrefix(rel, ".frg-") {
			return
		}
		if seen[rel] {
			return
		}
		if len(sp.Exclude) > 0 && ci.MatchAnyGlob(sp.Exclude, rel) {
			return
		}
		if sym, err := hasSymlinkComponent(root, rel); err != nil || sym {
			return
		}
		fi, err := root.Lstat(rel)
		if err != nil || !fi.Mode().IsRegular() {
			return
		}
		seen[rel] = true
		out = append(out, rel)
	}

	if len(sp.Paths) > 0 {
		// Clean patterns; treat directory patterns like "dist" as matching both
		// "dist" itself and "dist/**".
		patterns := make([]string, 0, len(sp.Paths)*2)
		for _, raw := range sp.Paths {
			c := stdpath.Clean(filepath.ToSlash(raw))
			if c == "" || c == "." {
				continue
			}
			patterns = append(patterns, c)
			if !strings.ContainsAny(c, "*?[]") {
				patterns = append(patterns, c+"/**")
			}
		}
		err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if p == "." {
				return nil
			}
			if p == ".git" || strings.HasPrefix(p, ".frg-") {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			if ci.MatchAnyGlob(patterns, p) {
				if len(out) >= maxBundleFiles {
					return fmt.Errorf("artifact exceeds %d files", maxBundleFiles)
				}
				addFile(p)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	if sp.Untracked {
		if untracked, uerr := listUntrackedFilesSafe(ctx, ws, root); uerr == nil {
			for _, rel := range untracked {
				if len(out) >= maxBundleFiles {
					return nil, fmt.Errorf("artifact exceeds %d files", maxBundleFiles)
				}
				addFile(rel)
			}
		}
	}

	sort.Strings(out)
	return out, nil
}

// listUntrackedFilesSafe runs `git ls-files --others --exclude-standard -z`
// against a host-created minimal GIT_DIR containing an empty, trusted config
// file and only a copy of .git/index. This guarantees that a container step
// modifying /workspace/.git/config (e.g. core.fsmonitor, include.path) or
// /workspace/.git/hooks can never execute commands on the runner host.
func listUntrackedFilesSafe(ctx context.Context, ws string, wsRoot *os.Root) ([]string, error) {
	safeGit, err := os.MkdirTemp("", "frg-untracked-git-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(safeGit)

	for _, sub := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(safeGit, sub), 0o700); err != nil {
			return nil, err
		}
	}
	const minimalConfig = "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tfsmonitor = false\n\thooksPath = " + os.DevNull + "\n"
	if err := os.WriteFile(filepath.Join(safeGit, "config"), []byte(minimalConfig), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(safeGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		return nil, err
	}
	// Copy .git/index if present as a regular file inside wsRoot (bounded to 64 MiB).
	if idxFi, err := wsRoot.Lstat(".git/index"); err == nil && idxFi.Mode().IsRegular() && idxFi.Size() <= 64<<20 {
		if src, err := wsRoot.Open(".git/index"); err == nil {
			dst, derr := os.OpenFile(filepath.Join(safeGit, "index"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if derr == nil {
				_, _ = io.Copy(dst, io.LimitReader(src, 64<<20))
				_ = dst.Close()
			}
			_ = src.Close()
		}
	}

	cmd := exec.CommandContext(ctx, "git",
		"--git-dir="+safeGit,
		"--work-tree="+ws,
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath="+os.DevNull,
		"-c", "core.pager=cat",
		"-c", "diff.external=false",
		"-c", "safe.directory=*",
		"ls-files", "--others", "--exclude-standard", "-z",
	)
	cmd.Dir = ws
	cmd.Env = append(shellHostEnv(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	)
	raw, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, part := range bytes.Split(raw, []byte{0}) {
		if len(part) == 0 {
			continue
		}
		out = append(out, string(part))
	}
	return out, nil
}

func packArtifactFiles(ctx context.Context, w io.Writer, root *os.Root, files []string, compression string) error {
	var cw io.WriteCloser
	switch compression {
	case "zstd":
		zw, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			return err
		}
		cw = zw
	default:
		cw = gzip.NewWriter(w)
	}
	tw := tar.NewWriter(cw)

	for _, rel := range files {
		if err := ctx.Err(); err != nil {
			_ = tw.Close()
			_ = cw.Close()
			return err
		}
		if sym, err := hasSymlinkComponent(root, rel); err != nil || sym {
			continue
		}
		f, err := root.Open(rel)
		if err != nil {
			_ = tw.Close()
			_ = cw.Close()
			return err
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			f.Close()
			continue
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			f.Close()
			_ = tw.Close()
			_ = cw.Close()
			return err
		}
		hdr.Name = rel
		hdr.Mode = int64(fi.Mode().Perm())
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
		if err := tw.WriteHeader(hdr); err != nil {
			f.Close()
			_ = tw.Close()
			_ = cw.Close()
			return err
		}
		_, err = io.CopyN(tw, f, fi.Size())
		f.Close()
		if err != nil {
			_ = tw.Close()
			_ = cw.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		_ = cw.Close()
		return err
	}
	return cw.Close()
}
