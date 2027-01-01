package webui

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

func pkgPath(p *store.Package) string {
	return escapePath("/-/packages/" + p.Owner + "/" + p.Type + "/" + p.Name)
}

// pkgReferrer is an OCI referrer manifest attached to a tag's digest.
type pkgReferrer struct {
	Digest       string
	ArtifactType string
	MediaType    string
	Size         int64
	When         time.Time
}

// pkgRow is a tag of an image, or a file.
type pkgRow struct {
	Version   string
	File      string
	Digest    string
	Kind      string // platforms, architecture
	Channel   string // of a Linux repository
	Size      int64
	By        string
	When      time.Time
	Referrers []pkgReferrer
}

// pkgRows lists what is in a package, newest first.
func (u *UI) pkgRows(ctx context.Context, p *store.Package) ([]pkgRow, error) {
	var out []pkgRow
	switch p.Type {
	case store.PkgContainer:
		tags, err := u.F.Store.Tags(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range tags {
			out = append(out, pkgRow{Version: t.Name, Digest: t.Digest, When: t.UpdatedAt})
		}
	case store.PkgDebian, store.PkgRPM, store.PkgAlpine:
		files, err := u.F.Store.LinuxFiles(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			ch := cmp.Or(f.Distribution, "default")
			if p.Type != store.PkgRPM {
				ch = f.Distribution + "/" + f.Component
			}
			out = append(out, pkgRow{Version: f.Version, File: f.Filename, Digest: f.Digest, Kind: f.Arch, Channel: ch, Size: f.Size, By: f.Creator, When: f.CreatedAt})
		}
	default:
		files, err := u.F.Store.Files(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		var tagsByVer map[string][]string
		if p.Type == store.PkgNPM {
			if tags, err := u.F.Store.DistTags(ctx, p.ID); err == nil && len(tags) > 0 {
				tagsByVer = make(map[string][]string, len(tags))
				for _, t := range tags {
					tagsByVer[t.Version] = append(tagsByVer[t.Version], t.Tag)
				}
			}
		}
		for _, f := range files {
			kind := strings.Join(tagsByVer[f.Version], ", ")
			out = append(out, pkgRow{Version: f.Version, File: f.Filename, Digest: f.Digest, Kind: kind, Size: f.Size, By: f.Creator, When: f.CreatedAt})
		}
	}
	return out, nil
}

type pkgItem struct {
	*store.Package
	Href   string
	Latest string
	More   int
}

func (u *UI) pkgItems(ctx context.Context, ps []*store.Package) ([]pkgItem, error) {
	out := make([]pkgItem, 0, len(ps))
	for _, p := range ps {
		rows, err := u.pkgRows(ctx, p)
		if err != nil {
			return nil, err
		}
		it := pkgItem{Package: p, Href: pkgPath(p)}
		if len(rows) > 0 {
			it.Latest, it.More = rows[0].Version, len(rows)-1
		}
		out = append(out, it)
	}
	return out, nil
}

func (u *UI) renderPackages(w http.ResponseWriter, r *http.Request, p page, owner string, ps []*store.Package, pkgUsage *forge.PackageUsage) error {
	items, err := u.pkgItems(r.Context(), ps)
	if err != nil {
		return err
	}
	host := r.Host
	if base, err := url.Parse(u.F.Cfg.HTTP.PublicURL); err == nil && base.Host != "" {
		host = base.Host
	}
	return u.render(w, 200, "packages", struct {
		page
		Owner    string // only theirs
		Packages []pkgItem
		Host     string // of the registry
		Usage    *forge.PackageUsage
	}{p, owner, items, host, pkgUsage})
}

func (u *UI) packages(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	me := viewer(r)
	var owner *store.User
	name := r.URL.Query().Get("owner")
	if name != "" {
		var err error
		if owner, err = u.F.Store.UserByName(ctx, name); err != nil {
			return err
		}
		name = owner.Name
	}
	ps, err := u.F.VisiblePackages(ctx, forge.PkgActor{User: me}, owner)
	if err != nil {
		return err
	}
	var pkgUsage *forge.PackageUsage
	if me != nil {
		target := owner
		if target == nil {
			target = me
		}
		if usg, err := u.F.PackageUsage(ctx, me, target); err == nil {
			pkgUsage = usg
		}
	}
	return u.renderPackages(w, r, u.page(r, "Packages"), name, ps, pkgUsage)
}

func (u *UI) repoPackages(w http.ResponseWriter, r *http.Request) error {
	p, _, err := u.repo(r, "packages", "Packages")
	if err != nil {
		return err
	}
	ps, err := u.F.RepoPackages(r.Context(), p.Repo.Repo)
	if err != nil {
		return err
	}
	return u.renderPackages(w, r, p, "", ps, nil)
}

func (u *UI) packageOf(r *http.Request) (*store.Package, *store.User, store.Access, error) {
	return u.F.ResolvePackage(r.Context(), forge.PkgActor{User: viewer(r)}, r.PathValue("owner")+"/"+r.PathValue("name"), r.PathValue("type"))
}

type usage struct{ Label, Text string }

// pkgUsage says how to install a package.
func (u *UI) pkgUsage(p *store.Package, rows []pkgRow) []usage {
	f, low := u.F, strings.ToLower(p.Owner)
	last := pkgRow{Version: "<version>", File: "<file>"}
	if len(rows) > 0 {
		last = rows[0]
	}
	dist, comp, _ := strings.Cut(last.Channel, "/")
	switch p.Type {
	case store.PkgContainer:
		tag := "<tag>"
		if len(rows) > 0 {
			tag = last.Version
		}
		return []usage{{"Pull it", "docker pull " + f.ImageRef(p) + ":" + tag}}
	case store.PkgDebian:
		return []usage{{"Trust the signing key", fmt.Sprintf("curl -fsSL %s/repository.key -o /etc/apt/keyrings/frg-%s.asc", f.DebianBaseURL(p.Owner), low)},
			{"Add this line to /etc/apt/sources.list.d/frg.list", fmt.Sprintf("deb [signed-by=/etc/apt/keyrings/frg-%s.asc] %s %s %s", low, f.DebianBaseURL(p.Owner), dist, comp)},
			{"Install it", "apt update && apt install " + p.Name}}
	case store.PkgRPM:
		if last.Channel == "default" {
			dist = ""
		}
		return []usage{{"Add the repository", "dnf config-manager addrepo --from-repofile=" + f.RPMBaseURL(p.Owner, dist) + ".repo"},
			{"Install it", "dnf install " + p.Name}}
	case store.PkgAlpine:
		return []usage{{"Trust the signing key", fmt.Sprintf("curl -fsSL %s/api/packages/%s/alpine/key -o /etc/apk/keys/%s", f.Cfg.HTTP.PublicURL, p.Owner, f.AlpineKeyName(p.Owner))},
			{"Add this line to /etc/apk/repositories", f.AlpineBaseURL(p.Owner, dist, comp)},
			{"Install it", "apk add " + p.Name}}
	case store.PkgNPM:
		cfg := fmt.Sprintf("npm config set registry %s/", f.NPMBaseURL(p.Owner))
		if strings.HasPrefix(p.Name, "@") {
			if scope, _, ok := strings.Cut(p.Name, "/"); ok {
				cfg = fmt.Sprintf("npm config set %s:registry %s/", scope, f.NPMBaseURL(p.Owner))
			}
		}
		return []usage{{"Configure registry", cfg}, {"Install it", "npm install " + p.Name}}
	case store.PkgPyPI:
		return []usage{
			{"Install with pip", fmt.Sprintf("pip install --extra-index-url %s %s", f.PyPISimpleURL(p.Owner), p.Name)},
			{"Upload with twine", fmt.Sprintf("twine upload --repository-url %s/ dist/*", f.PyPIBaseURL(p.Owner))},
		}
	case store.PkgGo:
		ver := "latest"
		if len(rows) > 0 {
			ver = last.Version
		}
		return []usage{
			{"Configure GOPROXY", fmt.Sprintf("export GOPROXY=%s,direct", f.GoBaseURL(p.Owner))},
			{"Fetch module", fmt.Sprintf("go get %s@%s", p.Name, ver)},
		}
	}
	return []usage{{"Download it", "curl -LO " + f.GenericURL(p, last.Version, last.File)}}
}

func (u *UI) pkg(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	p, owner, acc, err := u.packageOf(r)
	if err != nil {
		return err
	}
	rows, err := u.pkgRows(ctx, p)
	if err != nil {
		return err
	}
	if d := r.URL.Query().Get("file"); d != "" {
		return u.pkgFile(w, r, rows, d, r.URL.Query().Get("name"))
	}
	if p.Type == store.PkgContainer {
		for i := range rows {
			rows[i].Kind, rows[i].Size = u.F.ImageKind(ctx, p, rows[i].Digest), u.F.ImageSize(ctx, p, rows[i].Digest)
			if refs, err := u.F.Referrers(ctx, p.ID, rows[i].Digest, ""); err == nil {
				for _, rf := range refs {
					rows[i].Referrers = append(rows[i].Referrers, pkgReferrer{
						Digest:       rf.Digest,
						ArtifactType: rf.ArtifactType,
						MediaType:    rf.MediaType,
						Size:         rf.Size,
						When:         rf.CreatedAt,
					})
				}
			}
		}
	}
	me := viewer(r)
	own := me != nil && acc >= store.AccessAdmin
	var repos []*store.Repo
	if own {
		repos, _ = u.F.LinkableRepos(ctx, me, owner)
	}
	return u.render(w, 200, "package", struct {
		page
		Pkg        *store.Package
		Href       string
		Rows       []pkgRow
		Usage      []usage
		Linked     *store.Repo
		Repos      []*store.Repo
		Write, Own bool // may delete versions, the package
	}{u.page(r, p.FullName()), p, pkgPath(p), rows, u.pkgUsage(p, rows), u.F.PackageRepo(ctx, p), repos,
		me != nil && acc >= store.AccessWrite, own})
}

// pkgFile downloads one of a package's files. Name tells files with the same
// content apart ("" = any of them).
func (u *UI) pkgFile(w http.ResponseWriter, r *http.Request, rows []pkgRow, digest, name string) error {
	for _, x := range rows {
		if x.File == "" || name != "" && x.File != name || x.Digest != digest || !forge.ValidDigest(digest) {
			continue
		}
		rc, size, _, err := u.F.OpenBlob(r.Context(), digest)
		if err != nil {
			if storage.IsNotFound(err) {
				return store.ErrNotFound
			}
			return err
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(x.File))
		storage.Serve(w, r, rc, "", x.When, size)
		return nil
	}
	return store.ErrNotFound
}

func (u *UI) savePkg(w http.ResponseWriter, r *http.Request) error {
	ctx, a := r.Context(), forge.PkgActor{User: viewer(r)}
	p, owner, _, err := u.packageOf(r)
	if err != nil {
		return err
	}
	switch r.PostFormValue("do") {
	case "link":
		if _, err := u.F.LinkPackageRepo(ctx, viewer(r), owner, p, line(r, "repo")); err != nil {
			return err
		}
		return see(w, r, pkgPath(p)+"?saved")
	case "delete-version":
		v := line(r, "id")
		if v == "" {
			return store.ErrNotFound
		}
		if err := u.F.DeletePackageVersion(ctx, a, owner, p, v, r.PostFormValue("file")); err != nil {
			return err
		}
		return see(w, r, pkgPath(p)+"?saved")
	case "delete":
		if err := confirmed(r, p.Name, p.FullName()); err != nil {
			return err
		}
		if err := u.F.DeletePackage(ctx, a, owner, p); err != nil {
			return err
		}
		return see(w, r, "/-/packages?saved")
	}
	return store.ErrNotFound
}
