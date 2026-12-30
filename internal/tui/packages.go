package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func (ctx *Ctx) pkgActor() forge.PkgActor { return forge.PkgActor{User: ctx.User} }

// packagesTab lists packages from load (all visible ones on Home, the linked
// ones on a repository page).
func packagesTab(ctx *Ctx, empty string, load func() []*store.Package) *Tab {
	st := ctx.St
	t := &Tab{Name: "Packages", List: NewList(st, Column{Title: "TYPE", Width: 10}, Column{Title: "PACKAGE", Flex: 1},
		Column{Title: "LATEST", Flex: 1}, Column{Title: "UPDATED", Width: 10, Right: true})}
	t.List.Empty = empty
	if ctx.User != nil {
		t.Header = func() string {
			u, err := ctx.F.PackageUsage(ctx.Ctx, ctx.User, ctx.User)
			if err != nil {
				return ""
			}
			lim := "unlimited"
			if u.LimitBytes > 0 {
				lim = humanSize(u.LimitBytes)
			}
			line := fmt.Sprintf(" %s %s / %s", st.Subtle.Render("storage ("+u.Owner+")"), st.Bold.Render(humanSize(u.UsedBytes)), st.Subtle.Render(lim))
			if u.KeepDays > 0 {
				ret := fmt.Sprintf("%dd", u.KeepDays)
				if u.KeepVersions > 0 {
					ret += fmt.Sprintf(" (keep latest %d)", u.KeepVersions)
				}
				line += st.Subtle.Render(" · retention ") + ret
			}
			if ctx.User.SiteAdmin() && u.ServerLimitBytes > 0 {
				line += st.Subtle.Render(" · server ") + humanSize(u.ServerUsedBytes) + "/" + humanSize(u.ServerLimitBytes)
			}
			return line
		}
	}
	t.Load = func() []Row {
		var rows []Row
		for _, p := range load() {
			rows = append(rows, Row{Cols: []string{st.Label.Render(p.Type), st.Bold.Render(p.FullName()), st.Subtle.Render(latestVersion(ctx, p)),
				st.Faint.Render(ago(p.UpdatedAt))}, Data: p})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "open"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if k == "enter" && row != nil {
			return push(newPackagePage(ctx, row.Data.(*store.Package))), true
		}
		return nil, false
	}
	return t
}

func latestVersion(ctx *Ctx, p *store.Package) string {
	switch p.Type {
	case store.PkgContainer:
		tags, _ := ctx.F.Store.Tags(ctx.Ctx, p.ID)
		if len(tags) == 0 {
			return "no tags"
		}
		more := ""
		if len(tags) > 1 {
			more = fmt.Sprintf(" +%d", len(tags)-1)
		}
		return tags[0].Name + more
	case store.PkgDebian, store.PkgRPM, store.PkgAlpine:
		files, _ := ctx.F.Store.LinuxFiles(ctx.Ctx, p.ID)
		if len(files) == 0 {
			return "no files"
		}
		more := ""
		if len(files) > 1 {
			more = fmt.Sprintf(" +%d", len(files)-1)
		}
		return files[0].Version + " (" + files[0].Arch + ")" + more
	default:
		files, _ := ctx.F.Store.Files(ctx.Ctx, p.ID)
		if len(files) == 0 {
			return "no files"
		}
		return files[0].Version
	}
}

type pkgItem struct {
	version, file string
}

func linuxPkgChannel(typ string, fl *store.LinuxPkgFile) string {
	switch typ {
	case store.PkgDebian, store.PkgAlpine:
		return fl.Distribution + "/" + fl.Component
	case store.PkgRPM:
		if fl.Distribution == "" {
			return "default"
		}
		return fl.Distribution
	}
	return ""
}

func newPackagePage(ctx *Ctx, p *store.Package) Page {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	owner, _ := f.Store.UserByID(c, p.OwnerID)
	access := func() store.Access {
		if owner == nil {
			return store.AccessNone
		}
		return f.PackageAccessFor(c, ctx.pkgActor(), owner, p)
	}
	var t *Tab
	var tabs []*Tab
	switch p.Type {
	case store.PkgContainer:
		t = &Tab{Name: "Tags", List: NewList(st, Column{Title: "TAG", Flex: 1}, Column{Title: "DIGEST", Width: 14},
			Column{Title: "PLATFORMS", Width: 26}, Column{Title: "SIZE", Width: 9, Right: true}, Column{Title: "PUSHED", Width: 10, Right: true})}
		t.List.Empty = "No tags. Push one with: docker push " + f.ImageRef(p) + ":<tag>"
		t.Load = func() []Row {
			tags, _ := f.Store.Tags(c, p.ID)
			var rows []Row
			for _, tg := range tags {
				kind := f.ImageKind(c, p, tg.Digest)
				if refs, err := f.Referrers(c, p.ID, tg.Digest, ""); err == nil && len(refs) > 0 {
					kind += fmt.Sprintf(" (+%d ref)", len(refs))
				}
				rows = append(rows, Row{Cols: []string{st.Bold.Render(tg.Name), st.Faint.Render(shortDigest(tg.Digest)), st.Subtle.Render(kind),
					humanSize(f.ImageSize(c, p, tg.Digest)), st.Faint.Render(ago(tg.UpdatedAt))}, Data: pkgItem{version: tg.Name}})
			}
			return rows
		}
	case store.PkgDebian, store.PkgRPM, store.PkgAlpine:
		t = &Tab{Name: "Files", List: NewList(st, Column{Title: "VERSION", Width: 16}, Column{Title: "ARCH", Width: 10},
			Column{Title: "CHANNEL", Width: 18}, Column{Title: "FILE", Flex: 1}, Column{Title: "SIZE", Width: 9, Right: true}, Column{Title: "UPLOADED", Width: 10, Right: true})}
		t.List.Empty = "No files."
		t.Load = func() []Row {
			files, _ := f.Store.LinuxFiles(c, p.ID)
			var rows []Row
			for _, fl := range files {
				rows = append(rows, Row{Cols: []string{st.Bold.Render(fl.Version), st.Subtle.Render(fl.Arch), st.Faint.Render(linuxPkgChannel(p.Type, fl)),
					fl.Filename, humanSize(fl.Size), st.Faint.Render(ago(fl.CreatedAt))}, Data: pkgItem{fl.Version, fl.Filename}})
			}
			return rows
		}
	default:
		t = &Tab{Name: "Files", List: NewList(st, Column{Title: "VERSION", Width: 14}, Column{Title: "FILE", Flex: 1},
			Column{Title: "SHA256", Width: 14}, Column{Title: "SIZE", Width: 9, Right: true}, Column{Title: "BY", Width: 14}, Column{Title: "UPLOADED", Width: 10, Right: true})}
		t.List.Empty = "No files."
		t.Load = func() []Row {
			files, _ := f.Store.Files(c, p.ID)
			var rows []Row
			for _, fl := range files {
				rows = append(rows, Row{Cols: []string{st.Bold.Render(fl.Version), fl.Filename, st.Faint.Render(strings.TrimPrefix(fl.Digest, "sha256:")[:12]),
					humanSize(fl.Size), st.Faint.Render(fl.Creator), st.Faint.Render(ago(fl.CreatedAt))}, Data: pkgItem{fl.Version, fl.Filename}})
			}
			return rows
		}
	}
	t.Header = func() string {
		var how string
		switch p.Type {
		case store.PkgContainer:
			how = st.Subtle.Render("pull ") + st.Accent.Render("docker pull "+f.ImageRef(p)+":<tag>")
		case store.PkgDebian:
			how = st.Subtle.Render("apt ") + st.Accent.Render(f.DebianBaseURL(p.Owner)) + st.Subtle.Render(" (key: …/repository.key)")
		case store.PkgRPM:
			how = st.Subtle.Render("dnf ") + st.Accent.Render(f.RPMBaseURL(p.Owner, "")+".repo") + st.Subtle.Render(" (key: …/repository.key)")
		case store.PkgAlpine:
			how = st.Subtle.Render("apk ") + st.Accent.Render(f.Cfg.HTTP.PublicURL+"/api/packages/"+p.Owner+"/alpine/<branch>/<repo>") + st.Subtle.Render(" (key: …/key)")
		case store.PkgNPM:
			how = st.Subtle.Render("npm ") + st.Accent.Render(f.NPMBaseURL(p.Owner)+"/") + st.Subtle.Render(" · npm install "+p.Name)
		case store.PkgPyPI:
			how = st.Subtle.Render("pip ") + st.Accent.Render("pip install --extra-index-url "+f.PyPISimpleURL(p.Owner)+" "+p.Name)
		case store.PkgGo:
			how = st.Subtle.Render("go ") + st.Accent.Render("GOPROXY="+f.GoBaseURL(p.Owner)+",direct")
		default:
			how = st.Subtle.Render("download ") + st.Accent.Render("curl -LO "+f.GenericURL(p, "<version>", "<file>"))
		}
		link := st.Subtle.Render("not linked to a repository (private to " + p.Owner + ")")
		if r := f.PackageRepo(c, p); r != nil {
			link = st.Subtle.Render("linked to ") + st.Bold.Render(r.FullName()) + st.Subtle.Render(" (uses its permissions)")
		}
		return " " + how + "\n " + link
	}
	t.Keys = []Key{{"l", "link repo"}, {"d", "delete tag/file"}, {"D", "delete version"}, {"X", "delete package"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "l":
			if access() < store.AccessAdmin || ctx.User == nil {
				return toastErr(fmt.Errorf("only admins of %s can change the repository link", p.Owner)), true
			}
			cur := ""
			if r := f.PackageRepo(c, p); r != nil {
				cur = r.Name
			}
			return push(NewForm(ctx, "Link "+p.FullName()+" to a repository",
				[]*Field{{Label: "Repository of " + p.Owner + " (blank to unlink)", Value: cur, Placeholder: "repo"}},
				func(v map[string]string) (tea.Cmd, error) {
					r, err := f.LinkPackageRepo(c, ctx.User, owner, p, v["Repository of "+p.Owner+" (blank to unlink)"])
					if err != nil {
						return nil, err
					}
					msg := "unlinked from repository"
					if r != nil {
						msg = "linked to " + r.FullName()
					}
					return tea.Sequence(pop, refreshCmd, toast(msg)), nil
				})), true
		case "d", "D":
			if row == nil {
				return nil, true
			}
			if access() < store.AccessWrite {
				return toastErr(fmt.Errorf("you need write access to delete")), true
			}
			it := row.Data.(pkgItem)
			file, what := it.file, it.version+"/"+it.file
			if p.Type == store.PkgContainer {
				file, what = "", "tag "+it.version
			} else if k == "D" {
				file, what = "", "version "+it.version+" (all files)"
			}
			return push(NewConfirm(ctx, "Delete "+what+" of "+p.FullName()+"?", func() tea.Cmd {
				return do(func() error { return f.DeletePackageVersion(c, ctx.pkgActor(), owner, p, it.version, file) }, "deleted", refreshCmd)
			})), true
		case "X":
			if access() < store.AccessAdmin {
				return toastErr(fmt.Errorf("only admins of %s can delete the package", p.Owner)), true
			}
			return push(NewForm(ctx, "Delete package "+p.FullName(), []*Field{{Label: "Type the package name to confirm", Placeholder: p.Name}},
				func(v map[string]string) (tea.Cmd, error) {
					if !confirmName(v["Type the package name to confirm"], p.Name, p.FullName()) {
						return nil, fmt.Errorf("name does not match")
					}
					if err := f.DeletePackage(c, ctx.pkgActor(), owner, p); err != nil {
						return nil, err
					}
					return tea.Sequence(pop, pop, toast("package deleted")), nil
				})), true
		}
		return nil, false
	}
	tabs = append(tabs, t)
	if p.Type == store.PkgContainer {
		rt := &Tab{Name: "Referrers", List: NewList(st, Column{Title: "ARTIFACT TYPE", Flex: 2}, Column{Title: "SUBJECT", Width: 14},
			Column{Title: "DIGEST", Width: 14}, Column{Title: "SIZE", Width: 9, Right: true}, Column{Title: "PUSHED", Width: 10, Right: true})}
		rt.List.Empty = "No attached referrers (SBOMs, signatures, attestations)."
		rt.Load = func() []Row {
			refs, _ := f.PackageReferrers(c, p.ID)
			var rows []Row
			for _, rf := range refs {
				kind := rf.ArtifactType
				if kind == "" {
					kind = rf.MediaType
				}
				rows = append(rows, Row{Cols: []string{st.Bold.Render(SanitizeLine(kind)), st.Faint.Render(shortDigest(rf.SubjectDigest)),
					st.Faint.Render(shortDigest(rf.Digest)), humanSize(rf.Size), st.Faint.Render(ago(rf.CreatedAt))},
					Data: pkgItem{version: rf.Digest}})
			}
			return rows
		}
		rt.Keys = []Key{{"d", "delete referrer"}}
		rt.Handle = func(k string, row *Row) (tea.Cmd, bool) {
			if k == "d" && row != nil {
				if access() < store.AccessWrite {
					return toastErr(fmt.Errorf("you need write access to delete")), true
				}
				it := row.Data.(pkgItem)
				return push(NewConfirm(ctx, "Delete referrer "+shortDigest(it.version)+" of "+p.FullName()+"?", func() tea.Cmd {
					return do(func() error { return f.DeletePackageVersion(c, ctx.pkgActor(), owner, p, it.version, "") }, "deleted", refreshCmd)
				})), true
			}
			return nil, false
		}
		tabs = append(tabs, rt)
	}
	return NewTabPage(ctx, p.FullName()+" ("+p.Type+")", tabs)
}

func shortDigest(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return d
}
