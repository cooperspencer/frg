package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/linuxpkg"
	"github.com/cooperspencer/frg/internal/store"
)

// Linux package repositories (Debian/APT, RPM/YUM/DNF, Alpine/APK).
//
// Each user or organization owns a per-format feed under /api/packages/<owner>/.
// Individual packages follow the same permission model as container and generic
// packages: a package named after one of the owner's repositories inherits that
// repository's permissions; others are private to the owner. Metadata indices
// (Release/Packages, repomd.xml/primary.xml, APKINDEX.tar.gz) are filtered to
// only the packages the requester can read and signed with an auto-generated
// per-owner key encrypted at rest via secretbox.

// LinuxHost returns the hostname portion of HTTP.PublicURL (for key IDs/emails).
func (f *Forge) LinuxHost() string {
	if u, err := url.Parse(f.Cfg.HTTP.PublicURL); err == nil && u.Hostname() != "" {
		return strings.ToLower(u.Hostname())
	}
	return "localhost"
}

// AlpineKeyName returns the filename used for an owner's Alpine RSA public key.
func (f *Forge) AlpineKeyName(ownerName string) string {
	return strings.ToLower(ownerName) + "@" + f.LinuxHost() + ".rsa.pub"
}

func (f *Forge) DebianBaseURL(ownerName string) string {
	return fmt.Sprintf("%s/api/packages/%s/debian", f.Cfg.HTTP.PublicURL, ownerName)
}

func (f *Forge) RPMBaseURL(ownerName, group string) string {
	base := fmt.Sprintf("%s/api/packages/%s/rpm", f.Cfg.HTTP.PublicURL, ownerName)
	if group != "" {
		return base + "/" + group
	}
	return base
}

func (f *Forge) AlpineBaseURL(ownerName, branch, repo string) string {
	return fmt.Sprintf("%s/api/packages/%s/alpine/%s/%s", f.Cfg.HTTP.PublicURL, ownerName, branch, repo)
}

// LinuxFileURL returns the direct download URL for a Linux package file.
func (f *Forge) LinuxFileURL(p *store.Package, fl *store.LinuxPkgFile) string {
	switch p.Type {
	case store.PkgDebian:
		return fmt.Sprintf("%s/pool/%s/%s/%s/%s", f.DebianBaseURL(p.Owner), fl.Distribution, fl.Component, p.Name, fl.Filename)
	case store.PkgRPM:
		return fmt.Sprintf("%s/packages/%s/%s", f.RPMBaseURL(p.Owner, fl.Distribution), fl.Arch, fl.Filename)
	case store.PkgAlpine:
		return fmt.Sprintf("%s/%s/%s", f.AlpineBaseURL(p.Owner, fl.Distribution, fl.Component), fl.Arch, fl.Filename)
	default:
		return f.GenericURL(p, fl.Version, fl.Filename)
	}
}

// ---------------------------------------------------------------- signing keys

// EnsureSigningKey returns (creating on first use) owner's signing keypair for
// kind (store.SigningKeyPGP or store.SigningKeyRSA) along with the decrypted
// private key material.
func (f *Forge) EnsureSigningKey(ctx context.Context, owner *store.User, kind string) (*store.PkgSigningKey, string, error) {
	if kind != store.SigningKeyPGP && kind != store.SigningKeyRSA {
		return nil, "", fmt.Errorf("unknown signing key kind %q (want pgp or rsa)", kind)
	}
	if k, err := f.Store.SigningKey(ctx, owner.ID, kind); err == nil {
		priv, err := f.box.Open(k.PrivateKey, store.SigningKeyBinding(owner.ID, kind))
		if err != nil {
			return nil, "", fmt.Errorf("decrypt %s signing key for %s: %w", kind, owner.Name, err)
		}
		return k, priv, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, "", err
	}

	f.signingKeyMu.Lock()
	defer f.signingKeyMu.Unlock()

	// Re-check after acquiring lock in case a concurrent caller created it.
	if k, err := f.Store.SigningKey(ctx, owner.ID, kind); err == nil {
		priv, err := f.box.Open(k.PrivateKey, store.SigningKeyBinding(owner.ID, kind))
		if err != nil {
			return nil, "", fmt.Errorf("decrypt %s signing key for %s: %w", kind, owner.Name, err)
		}
		return k, priv, nil
	}
	return f.generateAndStoreSigningKey(ctx, owner, kind)
}

func (f *Forge) generateAndStoreSigningKey(ctx context.Context, owner *store.User, kind string) (*store.PkgSigningKey, string, error) {
	var pub, priv, fp string
	var err error
	switch kind {
	case store.SigningKeyPGP:
		email := owner.Email
		if email == "" {
			email = fmt.Sprintf("%s@%s", strings.ToLower(owner.Name), f.LinuxHost())
		}
		comment := f.Cfg.Name + " package repository signing key"
		pub, priv, fp, err = linuxpkg.GeneratePGPKey(owner.Name, comment, email)
	case store.SigningKeyRSA:
		pub, priv, fp, err = linuxpkg.GenerateRSAKey()
	default:
		return nil, "", fmt.Errorf("unknown signing key kind %q", kind)
	}
	if err != nil {
		return nil, "", err
	}
	k := &store.PkgSigningKey{
		OwnerID:     owner.ID,
		Kind:        kind,
		PublicKey:   pub,
		PrivateKey:  f.box.Seal(priv, store.SigningKeyBinding(owner.ID, kind)),
		Fingerprint: fp,
	}
	if err := f.Store.PutSigningKey(ctx, k); err != nil {
		return nil, "", err
	}
	return k, priv, nil
}

// ExistingSigningPublicKey returns owner's signing public key of kind if one
// has already been created (without triggering RSA/OpenPGP key generation).
func (f *Forge) ExistingSigningPublicKey(ctx context.Context, owner *store.User, kind string) (*store.PkgSigningKey, error) {
	if kind != store.SigningKeyPGP && kind != store.SigningKeyRSA {
		return nil, fmt.Errorf("unknown signing key kind %q (want pgp or rsa)", kind)
	}
	k, err := f.Store.SigningKey(ctx, owner.ID, kind)
	if err != nil {
		return nil, err
	}
	cp := *k
	cp.PrivateKey = ""
	return &cp, nil
}

// SigningPublicKey ensures owner has a signing key of kind and returns it
// with the PrivateKey field cleared.
func (f *Forge) SigningPublicKey(ctx context.Context, owner *store.User, kind string) (*store.PkgSigningKey, error) {
	k, _, err := f.EnsureSigningKey(ctx, owner, kind)
	if err != nil {
		return nil, err
	}
	cp := *k
	cp.PrivateKey = ""
	return &cp, nil
}

// RotateSigningKey replaces owner's signing key of kind with a freshly generated
// keypair. Only the user themselves, org owners, or site admins may rotate it.
func (f *Forge) RotateSigningKey(ctx context.Context, actor, owner *store.User, kind string) (*store.PkgSigningKey, error) {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return nil, ErrForbidden
	}
	if kind != store.SigningKeyPGP && kind != store.SigningKeyRSA {
		return nil, fmt.Errorf("unknown signing key kind %q (want pgp or rsa)", kind)
	}
	f.signingKeyMu.Lock()
	defer f.signingKeyMu.Unlock()
	k, _, err := f.generateAndStoreSigningKey(ctx, owner, kind)
	if err != nil {
		return nil, err
	}
	f.audited(ctx, actor, "package.signing_key.rotate", owner.Name, "kind=%s", kind)
	cp := *k
	cp.PrivateKey = ""
	return &cp, nil
}

func (f *Forge) rekeySigningKeys(ctx context.Context, open func(ct, aad string) (string, error), match func(ct string) bool) (int, error) {
	keys, err := f.Store.AllSigningKeys(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, k := range keys {
		if !match(k.PrivateKey) {
			continue
		}
		aad := store.SigningKeyBinding(k.OwnerID, k.Kind)
		pt, err := open(k.PrivateKey, aad)
		if err != nil {
			return n, fmt.Errorf("signing key %d/%s: %w", k.OwnerID, k.Kind, err)
		}
		if err := f.Store.UpdateSigningKeyPrivate(ctx, k.OwnerID, k.Kind, f.box.Seal(pt, aad)); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// ---------------------------------------------------------------- uploads

// UploadDebian ingests a .deb file into owner's Debian repository under dist/comp.
func (f *Forge) UploadDebian(ctx context.Context, actor PkgActor, owner *store.User, dist, comp string, body io.Reader, replace bool) (*store.LinuxPkgFile, *linuxpkg.DebMeta, error) {
	if !linuxpkg.ValidDebDistOrComp(dist) || !linuxpkg.ValidDebDistOrComp(comp) {
		return nil, nil, fmt.Errorf("invalid debian distribution or component (letters, digits, . _ -)")
	}
	tmp, _, err := f.StageBlob(body)
	if err != nil {
		return nil, nil, err
	}
	meta, err := linuxpkg.ParseDeb(tmp)
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgDebian, meta.Package) < store.AccessWrite {
		os.Remove(tmp)
		return nil, nil, ErrForbidden
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}
	digest, size, err := f.HashFile(tmp, "")
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}

	unlock := f.LockPackageCommit()
	defer unlock()
	var replacedDigest string
	var replacedSize int64
	if old, err := f.Store.LinuxFileDeb(ctx, owner.ID, dist, comp, meta.Package, meta.Filename()); err == nil {
		if !replace {
			os.Remove(tmp)
			return nil, nil, fmt.Errorf("%w: %s/%s %s (%s/%s/%s); delete it first", store.ErrExists, owner.Name, meta.Package, meta.Version, dist, comp, meta.Architecture)
		}
		replacedDigest, replacedSize = old.Digest, old.Size
	}
	if err := f.CommitBlobLocked(ctx, owner.ID, tmp, digest, size, replacedDigest, replacedSize); err != nil {
		return nil, nil, err
	}
	p, err := f.EnsurePackage(ctx, actor, owner, store.PkgDebian, meta.Package)
	if err != nil {
		return nil, nil, err
	}
	fl := &store.LinuxPkgFile{
		PackageID:    p.ID,
		PackageName:  p.Name,
		Type:         store.PkgDebian,
		Distribution: dist,
		Component:    comp,
		Arch:         meta.Architecture,
		Version:      meta.Version,
		Filename:     meta.Filename(),
		Digest:       digest,
		Size:         size,
		Metadata:     string(metaJSON),
		Creator:      actor.Name(),
	}
	addFn := f.Store.AddLinuxFile
	if replace {
		addFn = f.Store.UpsertLinuxFile
	}
	if err := addFn(ctx, fl); err != nil {
		if errors.Is(err, store.ErrExists) {
			return nil, nil, fmt.Errorf("%w: %s %s (%s/%s/%s); delete it first", store.ErrExists, p.FullName(), meta.Version, dist, comp, meta.Architecture)
		}
		return nil, nil, err
	}
	_, _, _ = f.EnsureSigningKey(ctx, owner, store.SigningKeyPGP)
	f.PackageEvent(ctx, p, actor, fmt.Sprintf("published deb %s %s (%s/%s/%s)", p.FullName(), meta.Version, dist, comp, meta.Architecture))
	return fl, meta, nil
}

// UploadRPM ingests an .rpm file into owner's RPM repository (optional group).
func (f *Forge) UploadRPM(ctx context.Context, actor PkgActor, owner *store.User, group string, body io.Reader, replace bool) (*store.LinuxPkgFile, *linuxpkg.RPMMeta, error) {
	group = strings.Trim(group, "/")
	if !linuxpkg.ValidRPMGroup(group) {
		return nil, nil, fmt.Errorf("invalid rpm group %q", group)
	}
	tmp, _, err := f.StageBlob(body)
	if err != nil {
		return nil, nil, err
	}
	meta, err := linuxpkg.ParseRPM(tmp)
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgRPM, meta.Name) < store.AccessWrite {
		os.Remove(tmp)
		return nil, nil, ErrForbidden
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}
	if len(metaJSON) > 4<<20 {
		os.Remove(tmp)
		return nil, nil, fmt.Errorf("rpm metadata exceeds maximum size (4 MB)")
	}
	digest, size, err := f.HashFile(tmp, "")
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}

	unlock := f.LockPackageCommit()
	defer unlock()
	var replacedDigest string
	var replacedSize int64
	if old, err := f.Store.LinuxFileRPM(ctx, owner.ID, group, meta.Arch, meta.Filename()); err == nil {
		if old.PackageName != meta.Name {
			os.Remove(tmp)
			return nil, nil, fmt.Errorf("%w: filename %s collides with existing package %s", store.ErrExists, meta.Filename(), old.PackageName)
		}
		if !replace {
			os.Remove(tmp)
			return nil, nil, fmt.Errorf("%w: %s/%s %s (%s); delete it first", store.ErrExists, owner.Name, meta.Name, meta.FullVersion(), meta.Arch)
		}
		replacedDigest, replacedSize = old.Digest, old.Size
	}
	if err := f.CommitBlobLocked(ctx, owner.ID, tmp, digest, size, replacedDigest, replacedSize); err != nil {
		return nil, nil, err
	}
	p, err := f.EnsurePackage(ctx, actor, owner, store.PkgRPM, meta.Name)
	if err != nil {
		return nil, nil, err
	}
	fl := &store.LinuxPkgFile{
		PackageID:    p.ID,
		PackageName:  p.Name,
		Type:         store.PkgRPM,
		Distribution: group,
		Component:    "",
		Arch:         meta.Arch,
		Version:      meta.FullVersion(),
		Filename:     meta.Filename(),
		Digest:       digest,
		Size:         size,
		Metadata:     string(metaJSON),
		Creator:      actor.Name(),
	}
	addFn := f.Store.AddLinuxFile
	if replace {
		addFn = f.Store.UpsertLinuxFile
	}
	if err := addFn(ctx, fl); err != nil {
		if errors.Is(err, store.ErrExists) {
			return nil, nil, fmt.Errorf("%w: %s %s (%s); delete it first", store.ErrExists, p.FullName(), fl.Version, fl.Arch)
		}
		return nil, nil, err
	}
	where := fl.Arch
	if group != "" {
		where = group + "/" + fl.Arch
	}
	_, _, _ = f.EnsureSigningKey(ctx, owner, store.SigningKeyPGP)
	f.PackageEvent(ctx, p, actor, fmt.Sprintf("published rpm %s %s (%s)", p.FullName(), fl.Version, where))
	return fl, meta, nil
}

// UploadAlpine ingests an .apk file into owner's Alpine repository under branch/repo.
func (f *Forge) UploadAlpine(ctx context.Context, actor PkgActor, owner *store.User, branch, repo string, body io.Reader, replace bool) (*store.LinuxPkgFile, *linuxpkg.APKMeta, error) {
	if !linuxpkg.ValidAPKBranchOrRepo(branch) || !linuxpkg.ValidAPKBranchOrRepo(repo) {
		return nil, nil, fmt.Errorf("invalid alpine branch or repository (letters, digits, . _ -)")
	}
	tmp, _, err := f.StageBlob(body)
	if err != nil {
		return nil, nil, err
	}
	meta, err := linuxpkg.ParseAPK(tmp)
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgAlpine, meta.Name) < store.AccessWrite {
		os.Remove(tmp)
		return nil, nil, ErrForbidden
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}
	digest, size, err := f.HashFile(tmp, "")
	if err != nil {
		os.Remove(tmp)
		return nil, nil, err
	}

	unlock := f.LockPackageCommit()
	defer unlock()
	var replacedDigest string
	var replacedSize int64
	if old, err := f.Store.LinuxFileAlpine(ctx, owner.ID, branch, repo, meta.Arch, meta.Filename()); err == nil {
		if old.PackageName != meta.Name {
			os.Remove(tmp)
			return nil, nil, fmt.Errorf("%w: filename %s collides with existing package %s", store.ErrExists, meta.Filename(), old.PackageName)
		}
		if !replace {
			os.Remove(tmp)
			return nil, nil, fmt.Errorf("%w: %s/%s %s (%s/%s/%s); delete it first", store.ErrExists, owner.Name, meta.Name, meta.Version, branch, repo, meta.Arch)
		}
		replacedDigest, replacedSize = old.Digest, old.Size
	}
	if err := f.CommitBlobLocked(ctx, owner.ID, tmp, digest, size, replacedDigest, replacedSize); err != nil {
		return nil, nil, err
	}
	p, err := f.EnsurePackage(ctx, actor, owner, store.PkgAlpine, meta.Name)
	if err != nil {
		return nil, nil, err
	}
	fl := &store.LinuxPkgFile{
		PackageID:    p.ID,
		PackageName:  p.Name,
		Type:         store.PkgAlpine,
		Distribution: branch,
		Component:    repo,
		Arch:         meta.Arch,
		Version:      meta.Version,
		Filename:     meta.Filename(),
		Digest:       digest,
		Size:         size,
		Metadata:     string(metaJSON),
		Creator:      actor.Name(),
	}
	addFn := f.Store.AddLinuxFile
	if replace {
		addFn = f.Store.UpsertLinuxFile
	}
	if err := addFn(ctx, fl); err != nil {
		if errors.Is(err, store.ErrExists) {
			return nil, nil, fmt.Errorf("%w: %s %s (%s/%s/%s); delete it first", store.ErrExists, p.FullName(), meta.Version, branch, repo, meta.Arch)
		}
		return nil, nil, err
	}
	_, _, _ = f.EnsureSigningKey(ctx, owner, store.SigningKeyRSA)
	f.PackageEvent(ctx, p, actor, fmt.Sprintf("published apk %s %s (%s/%s/%s)", p.FullName(), meta.Version, branch, repo, meta.Arch))
	return fl, meta, nil
}

// DeleteLinuxFile removes a single Linux package file if actor has write access.
func (f *Forge) DeleteLinuxFile(ctx context.Context, actor PkgActor, owner *store.User, fl *store.LinuxPkgFile) error {
	if f.PackageAccess(ctx, actor, owner, fl.Type, fl.PackageName) < store.AccessWrite {
		return ErrForbidden
	}
	if err := f.Store.DeleteLinuxFileByID(ctx, fl.ID); err != nil {
		return err
	}
	if p, err := f.Store.PackageByID(ctx, fl.PackageID); err == nil {
		f.PackageEvent(ctx, p, actor, fmt.Sprintf("deleted %s %s/%s", p.FullName(), fl.Version, fl.Filename))
	}
	return nil
}

// ---------------------------------------------------------------- metadata

func (f *Forge) filterReadableLinuxFiles(ctx context.Context, actor PkgActor, owner *store.User, files []*store.LinuxPkgFile) (visible []*store.LinuxPkgFile, hasHidden bool) {
	type key struct{ typ, name string }
	cache := map[key]bool{}
	for _, fl := range files {
		k := key{fl.Type, fl.PackageName}
		ok, seen := cache[k]
		if !seen {
			ok = f.PackageAccess(ctx, actor, owner, fl.Type, fl.PackageName) >= store.AccessRead
			cache[k] = ok
		}
		if ok {
			visible = append(visible, fl)
		} else {
			hasHidden = true
		}
	}
	return visible, hasHidden
}

// DebPackagesIndex holds plain and gzipped Packages files for one component/arch.
type DebPackagesIndex struct {
	Plain []byte
	Gzip  []byte
}

// DebianDistData holds all APT metadata files for a single distribution.
type DebianDistData struct {
	Release    []byte
	InRelease  []byte
	ReleaseGPG []byte
	// Indexes is keyed by "<component>/<arch>".
	Indexes map[string]DebPackagesIndex
}

// DebianDistMetadata builds APT repository metadata for owner/dist, filtered
// to packages readable by actor. When sign is true, InRelease and Release.gpg
// are signed with owner's PGP signing key.
func (f *Forge) DebianDistMetadata(ctx context.Context, actor PkgActor, owner *store.User, dist string, sign bool) (*DebianDistData, bool, error) {
	release, err := f.heavySlot(ctx, actor.User, actor.JobRepo)
	if err != nil {
		return nil, false, err
	}
	defer release()
	all, err := f.Store.LinuxFilesByOwnerDist(ctx, owner.ID, store.PkgDebian, dist)
	if err != nil {
		return nil, false, err
	}
	files, hasHidden := f.filterReadableLinuxFiles(ctx, actor, owner, all)
	if len(files) == 0 {
		return nil, hasHidden, ErrNotFound
	}

	compSet := map[string]bool{}
	archSet := map[string]bool{}
	byCompArch := map[string][]linuxpkg.DebIndexEntry{}
	var latest time.Time

	for _, fl := range files {
		var meta linuxpkg.DebMeta
		if err := json.Unmarshal([]byte(fl.Metadata), &meta); err != nil {
			continue
		}
		if fl.CreatedAt.After(latest) {
			latest = fl.CreatedAt
		}
		compSet[fl.Component] = true
		archSet[fl.Arch] = true
		key := fl.Component + "/" + fl.Arch
		byCompArch[key] = append(byCompArch[key], linuxpkg.DebIndexEntry{
			Meta:     &meta,
			Filename: fmt.Sprintf("pool/%s/%s/%s/%s", fl.Distribution, fl.Component, fl.PackageName, fl.Filename),
		})
	}
	if len(compSet) == 0 {
		return nil, hasHidden, ErrNotFound
	}

	var comps, archs []string
	for c := range compSet {
		comps = append(comps, c)
	}
	for a := range archSet {
		archs = append(archs, a)
	}
	sort.Strings(comps)
	sort.Strings(archs)

	data := &DebianDistData{Indexes: map[string]DebPackagesIndex{}}
	var relFiles []linuxpkg.DebReleaseFile

	for _, c := range comps {
		allEntries := byCompArch[c+"/all"]
		for _, a := range archs {
			entries := append([]linuxpkg.DebIndexEntry(nil), byCompArch[c+"/"+a]...)
			// Include Architecture: all packages in every concrete binary-<arch> index
			// as well, so clients using [arch=amd64] still see arch-independent packages.
			if a != "all" && len(allEntries) > 0 {
				entries = append(entries, allEntries...)
			}
			plain := linuxpkg.BuildDebPackages(entries)
			gz, err := linuxpkg.GzipBytes(plain)
			if err != nil {
				return nil, hasHidden, err
			}
			data.Indexes[c+"/"+a] = DebPackagesIndex{Plain: plain, Gzip: gz}
			relFiles = append(relFiles,
				linuxpkg.DebReleaseFile{Path: fmt.Sprintf("%s/binary-%s/Packages", c, a), Data: plain},
				linuxpkg.DebReleaseFile{Path: fmt.Sprintf("%s/binary-%s/Packages.gz", c, a), Data: gz},
			)
		}
	}

	if latest.IsZero() {
		latest = time.Now()
	}
	data.Release = linuxpkg.BuildDebRelease(f.Cfg.Name, owner.Name, dist, comps, archs, latest, relFiles)

	if sign {
		_, privPGP, err := f.EnsureSigningKey(ctx, owner, store.SigningKeyPGP)
		if err != nil {
			return nil, hasHidden, err
		}
		if data.InRelease, err = linuxpkg.ClearSignPGP(privPGP, data.Release); err != nil {
			return nil, hasHidden, err
		}
		if data.ReleaseGPG, err = linuxpkg.DetachSignPGP(privPGP, data.Release); err != nil {
			return nil, hasHidden, err
		}
	}
	return data, hasHidden, nil
}

// RPMGroupData holds generated repodata and its detached PGP signature.
type RPMGroupData struct {
	Repodata  *linuxpkg.RPMRepodata
	RepomdASC []byte
}

// RPMGroupMetadata builds YUM/DNF repodata for owner's RPM group, filtered to
// packages readable by actor. When sign is true, repomd.xml.asc is generated.
func (f *Forge) RPMGroupMetadata(ctx context.Context, actor PkgActor, owner *store.User, group string, sign bool) (*RPMGroupData, bool, error) {
	release, err := f.heavySlot(ctx, actor.User, actor.JobRepo)
	if err != nil {
		return nil, false, err
	}
	defer release()
	all, err := f.Store.LinuxFilesByOwnerDist(ctx, owner.ID, store.PkgRPM, group)
	if err != nil {
		return nil, false, err
	}
	files, hasHidden := f.filterReadableLinuxFiles(ctx, actor, owner, all)
	if len(files) == 0 {
		return nil, hasHidden, ErrNotFound
	}

	var entries []linuxpkg.RPMIndexEntry
	var latest time.Time
	for _, fl := range files {
		var meta linuxpkg.RPMMeta
		if err := json.Unmarshal([]byte(fl.Metadata), &meta); err != nil {
			continue
		}
		if fl.CreatedAt.After(latest) {
			latest = fl.CreatedAt
		}
		entries = append(entries, linuxpkg.RPMIndexEntry{
			Meta:     &meta,
			Location: fmt.Sprintf("packages/%s/%s", fl.Arch, fl.Filename),
			FileTime: fl.CreatedAt.Unix(),
		})
	}
	if len(entries) == 0 {
		return nil, hasHidden, ErrNotFound
	}
	if latest.IsZero() {
		latest = time.Now()
	}

	rd, err := linuxpkg.BuildRPMMetadata(entries, latest)
	if err != nil {
		return nil, hasHidden, err
	}
	out := &RPMGroupData{Repodata: rd}
	if sign {
		_, privPGP, err := f.EnsureSigningKey(ctx, owner, store.SigningKeyPGP)
		if err != nil {
			return nil, hasHidden, err
		}
		out.RepomdASC, err = linuxpkg.DetachSignPGP(privPGP, rd.RepomdXML)
		if err != nil {
			return nil, hasHidden, err
		}
	}
	return out, hasHidden, nil
}

// AlpineRepoIndex builds a signed APKINDEX.tar.gz for owner/branch/repo/arch,
// filtered to packages readable by actor.
func (f *Forge) AlpineRepoIndex(ctx context.Context, actor PkgActor, owner *store.User, branch, repo, arch string) ([]byte, bool, error) {
	release, err := f.heavySlot(ctx, actor.User, actor.JobRepo)
	if err != nil {
		return nil, false, err
	}
	defer release()
	all, err := f.Store.LinuxFilesByOwnerAlpine(ctx, owner.ID, branch, repo, arch)
	if err != nil {
		return nil, false, err
	}
	files, hasHidden := f.filterReadableLinuxFiles(ctx, actor, owner, all)
	if len(files) == 0 {
		return nil, hasHidden, ErrNotFound
	}

	var entries []*linuxpkg.APKMeta
	var latest time.Time
	for _, fl := range files {
		var meta linuxpkg.APKMeta
		if err := json.Unmarshal([]byte(fl.Metadata), &meta); err != nil {
			continue
		}
		if fl.CreatedAt.After(latest) {
			latest = fl.CreatedAt
		}
		entries = append(entries, &meta)
	}
	if len(entries) == 0 {
		return nil, hasHidden, ErrNotFound
	}
	if latest.IsZero() {
		latest = time.Now()
	}

	_, privRSA, err := f.EnsureSigningKey(ctx, owner, store.SigningKeyRSA)
	if err != nil {
		return nil, hasHidden, err
	}
	desc := fmt.Sprintf("%s/%s/%s (%s)", owner.Name, branch, repo, f.Cfg.Name)
	idx, err := linuxpkg.BuildAPKIndex(desc, entries, f.AlpineKeyName(owner.Name), privRSA, latest)
	if err != nil {
		return nil, hasHidden, err
	}
	return idx, hasHidden, nil
}
