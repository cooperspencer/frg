package runner

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	stdpath "path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
)

// publishPackages uploads workspace files declared in p.Spec.Packages directly
// to frg's package registries using the job's short-lived token. All file reads
// are confined to ws via os.Root so symlinks cannot escape the workspace.
// It returns the versions of generic packages that it published.
func (r *Runner) publishPackages(ctx context.Context, p *ci.JobPayload, ws string, env map[string]string, out io.Writer) (generic []ci.ReleasePackage, err error) {
	owner, repoName, ok := strings.Cut(p.Repo, "/")
	if !ok || owner == "" || repoName == "" {
		return nil, fmt.Errorf("invalid repository %q", p.Repo)
	}

	root, err := os.OpenRoot(ws)
	if err != nil {
		return nil, fmt.Errorf("cannot open workspace: %w", err)
	}
	defer root.Close()
	fsys := root.FS()

	expand := func(s string) string {
		if s == "" || !strings.Contains(s, "$") {
			return s
		}
		return os.Expand(s, func(k string) string {
			if v, ok := env[k]; ok {
				return v
			}
			return ""
		})
	}

	defaultVersion := short(p.SHA)
	if tag, ok := strings.CutPrefix(p.Ref, "refs/tags/"); ok && tag != "" {
		defaultVersion = strings.TrimPrefix(tag, "v")
	}

	for _, raw := range p.Spec.Packages {
		pk := ci.PackagePublish{
			Type:       expand(raw.Type),
			Dist:       expand(raw.Dist),
			Component:  expand(raw.Component),
			Group:      expand(raw.Group),
			Branch:     expand(raw.Branch),
			Repository: expand(raw.Repository),
			Name:       expand(raw.Name),
			Version:    expand(raw.Version),
			Replace:    raw.Replace,
		}
		normType, err := ci.NormalizePackageType(pk.Type)
		if err != nil {
			return nil, err
		}
		pk.Type = normType

		seen := map[string]bool{}
		var matched []string
		for _, pat := range raw.Files {
			pat = expand(pat)
			cleanPat := stdpath.Clean("/" + filepath.ToSlash(pat))[1:]
			if cleanPat == "" {
				return nil, fmt.Errorf("invalid package file pattern %q", pat)
			}
			matches, err := fs.Glob(fsys, cleanPat)
			if err != nil {
				return nil, fmt.Errorf("invalid package file pattern %q: %w", pat, err)
			}
			for _, rel := range matches {
				if seen[rel] {
					continue
				}
				seen[rel] = true
				fi, err := root.Lstat(rel)
				if err != nil {
					return nil, fmt.Errorf("stat %s: %w", rel, err)
				}
				if !fi.Mode().IsRegular() {
					continue
				}
				matched = append(matched, rel)
			}
		}
		if len(matched) == 0 {
			return nil, fmt.Errorf("no files match package pattern(s): %s", strings.Join(raw.Files, ", "))
		}

		for _, rel := range matched {
			typ := pk.Type
			if typ == "" {
				typ = inferPackageType(rel)
			}
			reqPath, targetDesc, err := buildPackageUploadPath(owner, repoName, defaultVersion, typ, pk, stdpath.Base(rel))
			if err != nil {
				return nil, err
			}
			if pk.Replace {
				reqPath += "?replace=1"
			}
			if err := r.uploadOnePackage(ctx, p, root, rel, reqPath); err != nil {
				return nil, fmt.Errorf("%s (%s): %w", rel, typ, err)
			}
			fmt.Fprintf(out, "%s✓%s published %s %s %s→ %s%s\n", cGreen, cReset, typ, stdpath.Base(rel), cDim, targetDesc, cReset)
			if typ == "generic" {
				v := ci.ReleasePackage{Name: cmp.Or(pk.Name, repoName), Version: cmp.Or(pk.Version, defaultVersion)}
				if !slices.Contains(generic, v) {
					generic = append(generic, v)
				}
			}
		}
	}
	return generic, nil
}

func inferPackageType(rel string) string {
	switch strings.ToLower(stdpath.Ext(rel)) {
	case ".deb":
		return "debian"
	case ".rpm":
		return "rpm"
	case ".apk":
		return "alpine"
	default:
		return "generic"
	}
}

func escapePathSegments(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func buildPackageUploadPath(owner, repoName, defaultVersion, typ string, pk ci.PackagePublish, filename string) (reqPath, desc string, err error) {
	ownerEsc := url.PathEscape(owner)
	switch typ {
	case "debian":
		dist := pk.Dist
		if dist == "" {
			dist = "stable"
		}
		comp := pk.Component
		if comp == "" {
			comp = "main"
		}
		return fmt.Sprintf("/api/packages/%s/debian/pool/%s/%s/upload",
			ownerEsc, url.PathEscape(dist), url.PathEscape(comp)), fmt.Sprintf("%s/debian %s/%s", owner, dist, comp), nil

	case "rpm":
		group := strings.Trim(pk.Group, "/")
		if group != "" {
			return fmt.Sprintf("/api/packages/%s/rpm/%s/upload",
				ownerEsc, escapePathSegments(group)), fmt.Sprintf("%s/rpm (%s)", owner, group), nil
		}
		return fmt.Sprintf("/api/packages/%s/rpm/upload", ownerEsc), fmt.Sprintf("%s/rpm", owner), nil

	case "alpine":
		branch := pk.Branch
		if branch == "" {
			branch = "edge"
		}
		repo := pk.Repository
		if repo == "" {
			repo = "main"
		}
		return fmt.Sprintf("/api/packages/%s/alpine/%s/%s",
			ownerEsc, url.PathEscape(branch), url.PathEscape(repo)), fmt.Sprintf("%s/alpine %s/%s", owner, branch, repo), nil

	case "generic":
		name := pk.Name
		if name == "" {
			name = repoName
		}
		ver := pk.Version
		if ver == "" {
			ver = defaultVersion
		}
		return fmt.Sprintf("/api/packages/%s/generic/%s/%s/%s",
			ownerEsc, url.PathEscape(name), url.PathEscape(ver), url.PathEscape(filename)), fmt.Sprintf("%s/generic/%s/%s", owner, name, ver), nil

	default:
		return "", "", fmt.Errorf("unsupported package type %q", typ)
	}
}

func (r *Runner) uploadOnePackage(ctx context.Context, p *ci.JobPayload, root *os.Root, rel, reqPath string) error {
	f, fi, err := openRegular(root, rel)
	if err != nil {
		return err
	}
	defer f.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, r.cfg.Server+reqPath, f)
	if err != nil {
		return err
	}
	req.SetBasicAuth(p.CloneUser, p.CloneToken)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = fi.Size()

	// Package uploads may be large; let the job context govern the deadline
	// rather than the short 60s control-plane HTTP timeout.
	client := &http.Client{Transport: r.http.Transport}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("PUT %s: %s: %s", reqPath, resp.Status, strings.TrimSpace(string(b)))
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

// publishRelease tells the server to publish the release of the job's tag,
// with the files of these packages.
func (r *Runner) publishRelease(ctx context.Context, p *ci.JobPayload, pkgs []ci.ReleasePackage) error {
	ctx, cancel := context.WithTimeout(ctx, postStepUploadTimeout)
	defer cancel()
	return retry(ctx, func() (int, error) {
		return r.postJSON(ctx, fmt.Sprintf("/api/v1/runner/jobs/%d/release?attempt=%d", p.JobID, p.Attempt), map[string]any{"packages": pkgs}, nil)
	})
}
