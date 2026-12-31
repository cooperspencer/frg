package sshd

import (
	"fmt"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type packageCmds struct {
	List   packageListCmd   `cmd:"" help:"List packages you can see."`
	Show   packageShowCmd   `cmd:"" help:"Show tags (images) or versions and files."`
	Link   packageLinkCmd   `cmd:"" help:"Link a package to a repository of the same owner (or --unlink)."`
	Usage  packageUsageCmd  `cmd:"" help:"Show package storage usage, quota and retention policy."`
	Quota  packageQuotaCmd  `cmd:"" help:"Set per-owner package storage quota and retention overrides (admin)."`
	Rm     packageRmCmd     `cmd:"" help:"Delete a tag, version or file, or the whole package."`
	Key    packageKeyCmd    `cmd:"" help:"Print or rotate an owner's Linux repository signing key (pgp or rsa)."`
	Expire packageExpireCmd `cmd:"" help:"Delete expired package versions now (admin)."`
	GC     packageGCCmd     `cmd:"" name:"gc" help:"Remove unreferenced package data now (admin)."`
}

func (c *CLI) pkgActor() forge.PkgActor { return forge.PkgActor{User: c.User} }

type packageListCmd struct {
	Owner string `arg:"" optional:"" help:"Only this user's or organization's packages."`
}

func (x *packageListCmd) Run(c *CLI) error {
	if err := c.needRead(); err != nil {
		return err
	}
	var owner *store.User
	if x.Owner != "" {
		var err error
		if owner, err = c.F.Store.UserByName(c.Ctx, x.Owner); err != nil {
			return fmt.Errorf("no user or organization %q", x.Owner)
		}
	}
	pkgs, err := c.F.VisiblePackages(c.Ctx, c.pkgActor(), owner)
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		fmt.Fprintf(c.Out, "%-10s %-40s updated %s\n", p.Type, p.FullName(), ts(p.UpdatedAt))
	}
	return nil
}

type packageShowCmd struct {
	Type    string `enum:"container,generic,debian,rpm,alpine,npm,pypi,go," default:"" help:"Package type (container, generic, debian, rpm, alpine, npm, pypi, go) when multiple exist."`
	Package string `arg:"" placeholder:"owner/name"`
}

func (x *packageShowCmd) Run(c *CLI) error {
	p, _, _, err := c.F.ResolvePackage(c.Ctx, c.pkgActor(), x.Package, x.Type)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s (%s)\n", p.FullName(), p.Type)
	if r := c.F.PackageRepo(c.Ctx, p); r != nil {
		fmt.Fprintf(c.Out, "linked: %s\n", r.FullName())
	}
	switch p.Type {
	case store.PkgContainer:
		ref := c.F.ImageRef(p)
		tags, err := c.F.Store.Tags(c.Ctx, p.ID)
		if err != nil {
			return err
		}
		fmt.Fprintf(c.Out, "pull: docker pull %s:<tag>\n\n", ref)
		for _, t := range tags {
			fmt.Fprintf(c.Out, "%-24s %s  %8s  %-22s %s\n", t.Name, short(t.Digest, 19), human(c.F.ImageSize(c.Ctx, p, t.Digest)),
				c.F.ImageKind(c.Ctx, p, t.Digest), ts(t.UpdatedAt))
			if refs, err := c.F.Referrers(c.Ctx, p.ID, t.Digest, ""); err == nil {
				for _, r := range refs {
					kind := r.ArtifactType
					if kind == "" {
						kind = r.MediaType
					}
					fmt.Fprintf(c.Out, "  ↳ %-36s %s  %8s  %s\n", kind, short(r.Digest, 19), human(r.Size), ts(r.CreatedAt))
				}
			}
		}
	case store.PkgDebian, store.PkgRPM, store.PkgAlpine:
		files, err := c.F.Store.LinuxFiles(c.Ctx, p.ID)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.Out)
		for _, f := range files {
			ch := linuxChannel(p.Type, f)
			fmt.Fprintf(c.Out, "%-16s %-10s %-18s %-36s %8s  %s\n", f.Version, f.Arch, ch, f.Filename, human(f.Size), ts(f.CreatedAt))
		}
		if len(files) > 0 {
			f0 := files[0]
			fmt.Fprintln(c.Out)
			switch p.Type {
			case store.PkgDebian:
				fmt.Fprintf(c.Out, "key:  curl -fsSL %s/repository.key -o /etc/apt/keyrings/frg-%s.asc\n", c.F.DebianBaseURL(p.Owner), strings.ToLower(p.Owner))
				fmt.Fprintf(c.Out, "apt:  deb [signed-by=/etc/apt/keyrings/frg-%s.asc] %s %s %s\n", strings.ToLower(p.Owner), c.F.DebianBaseURL(p.Owner), f0.Distribution, f0.Component)
			case store.PkgRPM:
				repoURL := c.F.RPMBaseURL(p.Owner, f0.Distribution) + ".repo"
				fmt.Fprintf(c.Out, "dnf:  dnf config-manager addrepo --from-repofile=%s\n", repoURL)
				fmt.Fprintf(c.Out, "key:  %s/repository.key\n", c.F.RPMBaseURL(p.Owner, ""))
			case store.PkgAlpine:
				fmt.Fprintf(c.Out, "key:  curl -fsSL %s/api/packages/%s/alpine/key -o /etc/apk/keys/%s\n", c.F.Cfg.HTTP.PublicURL, p.Owner, c.F.AlpineKeyName(p.Owner))
				fmt.Fprintf(c.Out, "apk:  %s\n", c.F.AlpineBaseURL(p.Owner, f0.Distribution, f0.Component))
			}
		}
	default:
		files, err := c.F.Store.Files(c.Ctx, p.ID)
		if err != nil {
			return err
		}
		if p.Type == store.PkgNPM {
			if tags, err := c.F.Store.DistTags(c.Ctx, p.ID); err == nil && len(tags) > 0 {
				var parts []string
				for _, t := range tags {
					parts = append(parts, t.Tag+"="+t.Version)
				}
				fmt.Fprintf(c.Out, "dist-tags: %s\n", strings.Join(parts, ", "))
			}
		}
		fmt.Fprintln(c.Out)
		for _, f := range files {
			fmt.Fprintf(c.Out, "%-12s %-32s %8s  sha256:%s  %s\n", f.Version, f.Filename, human(f.Size), shortDigest(f.Digest), ts(f.CreatedAt))
		}
		if len(files) > 0 {
			fmt.Fprintln(c.Out)
			switch p.Type {
			case store.PkgNPM:
				fmt.Fprintf(c.Out, "registry: %s/\n", c.F.NPMBaseURL(p.Owner))
				fmt.Fprintf(c.Out, "install:  npm install %s\n", p.Name)
			case store.PkgPyPI:
				fmt.Fprintf(c.Out, "pip:   pip install --extra-index-url %s %s\n", c.F.PyPISimpleURL(p.Owner), p.Name)
				fmt.Fprintf(c.Out, "twine: twine upload --repository-url %s/ dist/*\n", c.F.PyPIBaseURL(p.Owner))
			case store.PkgGo:
				fmt.Fprintf(c.Out, "proxy: GOPROXY=%s,direct\n", c.F.GoBaseURL(p.Owner))
				fmt.Fprintf(c.Out, "get:   go get %s@%s\n", p.Name, files[0].Version)
			default:
				fmt.Fprintf(c.Out, "download: curl -LO %s\n", c.F.GenericURL(p, files[0].Version, files[0].Filename))
			}
		}
	}
	return nil
}

func linuxChannel(typ string, f *store.LinuxPkgFile) string {
	switch typ {
	case store.PkgDebian, store.PkgAlpine:
		return f.Distribution + "/" + f.Component
	case store.PkgRPM:
		if f.Distribution == "" {
			return "(default)"
		}
		return f.Distribution
	}
	return ""
}

type packageLinkCmd struct {
	Type    string `enum:"container,generic,debian,rpm,alpine,npm,pypi,go," default:"" help:"Package type when multiple exist."`
	Unlink  bool   `help:"Remove the repository link (makes the package private to its owner)."`
	Package string `arg:"" placeholder:"owner/name"`
	Repo    string `arg:"" optional:"" placeholder:"repo" help:"Repository name (or owner/repo) to link to."`
}

func (x *packageLinkCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	if !x.Unlink && strings.TrimSpace(x.Repo) == "" {
		return fmt.Errorf("specify a repository name to link to, or pass --unlink")
	}
	p, owner, _, err := c.F.ResolvePackage(c.Ctx, c.pkgActor(), x.Package, x.Type)
	if err != nil {
		return err
	}
	target := x.Repo
	if x.Unlink {
		target = ""
	}
	r, err := c.F.LinkPackageRepo(c.Ctx, c.User, owner, p, target)
	if err != nil {
		return err
	}
	if r == nil {
		fmt.Fprintf(c.Out, "unlinked %s (%s)\n", p.FullName(), p.Type)
	} else {
		fmt.Fprintf(c.Out, "linked %s (%s) -> %s\n", p.FullName(), p.Type, r.FullName())
	}
	return nil
}

type packageRmCmd struct {
	Type    string `enum:"container,generic,debian,rpm,alpine,npm,pypi,go," default:"" help:"Package type when multiple exist."`
	Package string `arg:"" placeholder:"owner/name"`
	Version string `arg:"" optional:"" placeholder:"tag|digest|version" help:"Only this tag, digest or version."`
	File    string `arg:"" optional:"" help:"Only this file of a version."`
}

func (x *packageRmCmd) Run(c *CLI) error {
	p, owner, _, err := c.F.ResolvePackage(c.Ctx, c.pkgActor(), x.Package, x.Type)
	if err != nil {
		return err
	}
	if x.Version == "" {
		if err := c.F.DeletePackage(c.Ctx, c.pkgActor(), owner, p); err != nil {
			return err
		}
		fmt.Fprintf(c.Out, "deleted package %s (%s); space is reclaimed by the next gc\n", p.FullName(), p.Type)
		return nil
	}
	if err := c.F.DeletePackageVersion(c.Ctx, c.pkgActor(), owner, p, x.Version, x.File); err != nil {
		return err
	}
	fmt.Fprintln(c.Out, "deleted", strings.TrimSuffix(x.Version+"/"+x.File, "/"))
	return nil
}

type packageKeyCmd struct {
	Kind   string `enum:"pgp,rsa" default:"pgp" help:"Signing key kind: pgp (Debian/RPM) or rsa (Alpine)."`
	Rotate bool   `help:"Generate a new signing keypair (owner, org owner, or admin)."`
	Owner  string `arg:"" optional:"" help:"User or organization (defaults to you)."`
}

func (x *packageKeyCmd) Run(c *CLI) error {
	var owner *store.User
	var err error
	if x.Owner == "" {
		if err := c.needUser(); err != nil {
			return err
		}
		owner = c.User
	} else {
		if err := c.needRead(); err != nil {
			return err
		}
		if owner, err = c.F.Store.UserByName(c.Ctx, x.Owner); err != nil {
			return fmt.Errorf("no user or organization %q", x.Owner)
		}
	}
	var k *store.PkgSigningKey
	if x.Rotate {
		if err := c.needUser(); err != nil {
			return err
		}
		k, err = c.F.RotateSigningKey(c.Ctx, c.User, owner, x.Kind)
	} else if c.User != nil && c.F.CanManageOwnerSecrets(c.Ctx, c.User, owner) {
		k, err = c.F.SigningPublicKey(c.Ctx, owner, x.Kind)
	} else {
		k, err = c.F.ExistingSigningPublicKey(c.Ctx, owner, x.Kind)
	}
	if err != nil {
		return err
	}
	fmt.Fprint(c.Out, k.PublicKey)
	return nil
}

type packageUsageCmd struct {
	Owner string `arg:"" optional:"" help:"User or organization (defaults to you)."`
}

func (x *packageUsageCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	owner := c.User
	if x.Owner != "" {
		var err error
		if owner, err = c.F.Store.UserByName(c.Ctx, x.Owner); err != nil {
			return fmt.Errorf("no user or organization %q", x.Owner)
		}
	}
	u, err := c.F.PackageUsage(c.Ctx, c.User, owner)
	if err != nil {
		return err
	}
	limit := "unlimited"
	if u.LimitBytes > 0 {
		limit = human(u.LimitBytes)
	}
	ret := "keep forever"
	if u.KeepDays > 0 {
		ret = fmt.Sprintf("%d days", u.KeepDays)
		if u.KeepVersions > 0 {
			ret += fmt.Sprintf(" (keep latest %d)", u.KeepVersions)
		}
	}
	fmt.Fprintf(c.Out, "%s: %s / %s  retention: %s\n", u.Owner, human(u.UsedBytes), limit, ret)
	if c.User.SiteAdmin() {
		srvLimit := "unlimited"
		if u.ServerLimitBytes > 0 {
			srvLimit = human(u.ServerLimitBytes)
		}
		fmt.Fprintf(c.Out, "server total: %s / %s\n", human(u.ServerUsedBytes), srvLimit)
	}
	return nil
}

type packageQuotaCmd struct {
	Owner        string `arg:"" help:"User or organization."`
	MaxBytes     *int64 `help:"Storage quota in bytes (-1 = server default, 0 = unlimited)."`
	KeepDays     *int   `help:"Retention in days (-1 = server default, 0 = keep forever)."`
	KeepVersions *int   `help:"Minimum newest versions to keep (-1 = server default, 0 = none)."`
	Reset        bool   `help:"Reset all overrides back to server defaults."`
}

func (x *packageQuotaCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	owner, err := c.F.Store.UserByName(c.Ctx, x.Owner)
	if err != nil {
		return fmt.Errorf("no user or organization %q", x.Owner)
	}
	st := store.DefaultOwnerPackageSettings()
	if !x.Reset {
		st, err = c.F.Store.OwnerPackageSettings(c.Ctx, owner.ID)
		if err != nil {
			return err
		}
		if x.MaxBytes != nil {
			st.MaxBytes = *x.MaxBytes
		}
		if x.KeepDays != nil {
			st.KeepDays = *x.KeepDays
		}
		if x.KeepVersions != nil {
			st.KeepVersions = *x.KeepVersions
		}
	}
	if err := c.F.SetOwnerPackageSettings(c.Ctx, c.User, owner, st); err != nil {
		return err
	}
	return (&packageUsageCmd{Owner: owner.Name}).Run(c)
}

type packageExpireCmd struct{}

func (packageExpireCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	n, err := c.F.AdminExpirePackages(c.Ctx, c.User)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "expired %d package version(s)\n", n)
	return nil
}

type packageGCCmd struct{}

func (packageGCCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	st, err := c.F.AdminGCPackages(c.Ctx, c.User)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "removed %d blob(s) (%s), %d stale link(s), %d abandoned upload(s), %d empty package(s), %d orphaned referrer(s)\n",
		st.Blobs, human(st.Bytes), st.Links, st.Uploads, st.Packages, st.Referrers)
	return nil
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
