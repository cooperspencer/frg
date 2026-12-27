package runner

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	stdpath "path"
	"path/filepath"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
)

// Defaults for what the artifacts that one job downloads may unpack to.
const (
	defaultMaxDownloadMB    = 10240
	defaultMaxDownloadFiles = 100000
)

// unpacker writes downloaded artifacts into a workspace. All paths go through
// an os.Root, so neither "..", absolute names nor symlinks in the checkout
// can lead outside it. It never replaces a file: two artifacts with the same
// file, or one with a file of the checkout, are an error.
type unpacker struct {
	root  *os.Root
	bytes int64 // left
	files int   // left
}

var errDownloadLimit = errors.New("limit reached")

// dir creates a directory and its parents.
func (u *unpacker) dir(rel string) error {
	if rel == "." {
		return nil
	}
	if u.files <= 0 {
		return fmt.Errorf("%w: too many files", errDownloadLimit)
	}
	u.files--
	return u.root.MkdirAll(rel, 0o755)
}

// file writes r to a new file rel; executable bits of mode are kept.
func (u *unpacker) file(rel string, mode fs.FileMode, r io.Reader) error {
	if u.files <= 0 {
		return fmt.Errorf("%w: too many files", errDownloadLimit)
	}
	u.files--
	if d := stdpath.Dir(rel); d != "." {
		if err := u.root.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	f, err := u.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644|mode&0o111)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s exists already: select fewer artifacts or give them a path", rel)
	}
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, u.bytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	u.bytes -= n
	if err == nil && u.bytes < 0 {
		err = fmt.Errorf("%w: too large", errDownloadLimit)
	}
	return err
}

// localPath joins dir and a name from an artifact, or fails if the name
// leads outside dir.
func localPath(dir, name string) (string, error) {
	if !filepath.IsLocal(filepath.FromSlash(name)) || strings.ContainsAny(name, "\\\x00") {
		return "", fmt.Errorf("refusing to unpack %q: not a relative path inside the workspace", name)
	}
	return stdpath.Join(dir, stdpath.Clean(name)), nil
}

// unpack extracts a .tar.gz with directories and regular files only.
func (u *unpacker) unpack(dir string, r io.Reader) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		rel, err := localPath(dir, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = u.dir(rel)
		case tar.TypeReg:
			err = u.file(rel, hdr.FileInfo().Mode(), tr)
		default:
			err = fmt.Errorf("refusing to unpack %q: only files and directories are unpacked", hdr.Name)
		}
		if err != nil {
			return err
		}
	}
}

// downloadArtifacts fetches the job's downloads into ws before the first
// step.
func (r *Runner) downloadArtifacts(ctx context.Context, p *ci.JobPayload, ws string, out io.Writer) error {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return err
	}
	defer root.Close()
	u := &unpacker{root: root, bytes: int64(r.cfg.MaxDownloadMB) << 20, files: r.cfg.MaxDownloadFiles}
	for _, d := range p.Downloads {
		dir := "."
		if d.Path != "" {
			if !ci.ValidWorkspacePath(d.Path) {
				return fmt.Errorf("download path %q is outside the workspace", d.Path)
			}
			dir = stdpath.Clean(d.Path)
		}
		if err := r.downloadOne(ctx, p, d, u, dir); err != nil {
			if errors.Is(err, errDownloadLimit) {
				err = fmt.Errorf("%w: this runner unpacks at most %d MB in %d files for a job (--max-download-mb, --max-download-files)", err, r.cfg.MaxDownloadMB, r.cfg.MaxDownloadFiles)
			}
			return fmt.Errorf("artifact %s of %s: %w", d.Name, d.Job, err)
		}
		what := "downloaded"
		if d.Archive {
			what = "unpacked"
		}
		fmt.Fprintf(out, "%s %s of %s into %s %s(%s)%s\n", what, d.Name, d.Job, dir, cDim, size(d.Size), cReset)
	}
	return nil
}

func (r *Runner) downloadOne(ctx context.Context, p *ci.JobPayload, d ci.ArtifactDownload, u *unpacker, dir string) error {
	path := fmt.Sprintf("/api/v1/runner/jobs/%d/artifacts/%d?attempt=%d", p.JobID, d.ID, p.Attempt)
	var body io.ReadCloser
	// a server that is restarting gets a while; then the job fails
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err := retry(rctx, func() (int, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", r.cfg.Server+path, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
		// large downloads: the job's timeout limits them
		resp, err := (&http.Client{Transport: r.http.Transport}).Do(req)
		if err != nil {
			return 0, err
		}
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return resp.StatusCode, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
		}
		body = resp.Body
		return resp.StatusCode, nil
	})
	if err != nil {
		return err
	}
	defer body.Close()
	if d.Archive {
		return u.unpack(dir, body)
	}
	rel, err := localPath(dir, d.Name)
	if err != nil {
		return err
	}
	return u.file(rel, 0, body)
}

func size(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}
