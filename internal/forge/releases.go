package forge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/store"
)

// The files of a release are those of generic packages that the pipeline of its
// tag published. The release only says which versions: storage, permissions and
// clean-up are those of the packages.

// UpdateRelease changes the title and the notes of a release.
func (f *Forge) UpdateRelease(ctx context.Context, actor *store.User, r *store.Repo, tag, title, notes string) error {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return f.refused(ctx, actor, r)
	}
	if err := checkSize("the title", title, maxTitleBytes); err != nil {
		return err
	}
	if err := checkSize("the release notes", notes, maxNotesBytes); err != nil {
		return err
	}
	return f.Store.UpdateRelease(ctx, r.ID, tag, title, notes)
}

// DeleteRelease deletes a release; its tag stays. Its files stay in their
// packages, unless files says to delete them too.
func (f *Forge) DeleteRelease(ctx context.Context, actor *store.User, r *store.Repo, tag string, files bool) error {
	if !actor.CanWriteScope(store.ScopeCode) || f.AccessLevel(ctx, actor, r) < store.AccessWrite {
		return f.refused(ctx, actor, r)
	}
	if !files {
		return f.Store.DeleteRelease(ctx, r.ID, tag)
	}
	fs, err := f.Store.ReleaseFiles(ctx, r.ID, tag)
	if err != nil {
		return err
	}
	type version struct {
		pkg   *store.Package
		owner *store.User
		name  string
	}
	a := PkgActor{User: actor}
	var vs []version
	for _, x := range fs {
		if x.Package == nil || slices.ContainsFunc(vs, func(v version) bool { return v.pkg.ID == x.PackageID && v.name == x.Version }) {
			continue
		}
		owner, err := f.Store.UserByID(ctx, x.Package.OwnerID)
		if err != nil {
			return err
		}
		if f.PackageAccessFor(ctx, a, owner, x.Package) < store.AccessWrite {
			return ErrForbidden // before anything is gone
		}
		vs = append(vs, version{x.Package, owner, x.Version})
	}
	for _, v := range vs {
		if err := f.DeletePackageVersion(ctx, a, v.owner, v.pkg, v.name, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return f.Store.DeleteRelease(ctx, r.ID, tag)
}

// ReleaseFiles lists the files of r's releases by the ID of the release, of all
// of them or of that of one tag. Files of a package that actor can't read, as
// it was linked to another repository, are missing.
func (f *Forge) ReleaseFiles(ctx context.Context, actor *store.User, r *store.Repo, tag string) (map[int64][]*store.ReleaseFile, error) {
	fs, err := f.Store.ReleaseFiles(ctx, r.ID, tag)
	if err != nil {
		return nil, err
	}
	out := map[int64][]*store.ReleaseFile{}
	readable := map[int64]bool{}
	for _, x := range fs {
		ok, seen := readable[x.PackageID]
		if !seen && x.Package != nil {
			if owner, err := f.Store.UserByID(ctx, x.Package.OwnerID); err == nil {
				ok = f.PackageAccessFor(ctx, PkgActor{User: actor}, owner, x.Package) >= store.AccessRead
			}
			readable[x.PackageID] = ok
		}
		if ok {
			out[x.ReleaseID] = append(out[x.ReleaseID], x)
		}
	}
	return out, nil
}

// PublishJobRelease publishes the release of the tag that job runs for, as its
// `release: true` asks, with the files of pkgs. If there is a release already,
// it gets the files and keeps its title and notes. Otherwise they are the
// message of the tag.
func (f *Forge) PublishJobRelease(ctx context.Context, job *store.Job, pkgs []ci.ReleasePackage) error {
	var spec ci.JobSpec
	if err := json.Unmarshal([]byte(job.Spec), &spec); err != nil {
		return err
	}
	run, err := f.Store.RunByID(ctx, job.RunID)
	if err != nil {
		return err
	}
	tag, ok := strings.CutPrefix(run.Ref, "refs/tags/")
	if !spec.Release || !ok || spec.Fork || run.IsFork || run.PRNumber != 0 {
		return ErrForbidden
	}
	if len(pkgs) > ci.MaxJobPackages {
		return fmt.Errorf("too many packages (%d, max %d)", len(pkgs), ci.MaxJobPackages)
	}
	r, err := f.Store.RepoByID(ctx, run.RepoID)
	if err != nil {
		return err
	}
	g := f.Git(r)
	// a run of an annotated tag has the hash of the tag, not of its commit
	started, err := g.ResolveRef(ctx, run.SHA)
	if sha, rerr := g.ResolveRef(ctx, run.Ref); err != nil || rerr != nil || sha != started {
		return fmt.Errorf("the tag %s was moved or deleted since the pipeline started", tag)
	}
	var versions []store.PkgVersion
	for _, p := range pkgs {
		pkg, err := f.Store.PackageByName(ctx, r.OwnerID, store.PkgGeneric, p.Name)
		if err != nil || pkg.RepoID != r.ID {
			return fmt.Errorf("%s has no generic package %q", r.FullName(), p.Name)
		}
		versions = append(versions, store.PkgVersion{PackageID: pkg.ID, Version: p.Version})
	}
	title, notes, err := g.TagMessage(ctx, tag)
	if err != nil {
		return err
	}
	if len(title) > maxTitleBytes {
		title, notes = "", title+"\n\n"+notes
	}
	if len(notes) > maxNotesBytes {
		notes = strings.ToValidUTF8(notes[:maxNotesBytes], "")
	}
	created := false
	if err := f.CI.PublishJobFile(ctx, job, func() (err error) {
		created, err = f.Store.PublishRelease(ctx, r.ID, run.ActorID, tag, title, notes, versions)
		return err
	}); err != nil {
		return err
	}
	if created {
		f.Store.RecordEvent(ctx, r.ID, run.ActorID, "release", fmt.Sprintf("%s published release %s", cmp.Or(run.Actor, "ci"), cmp.Or(title, tag)))
	}
	return nil
}
