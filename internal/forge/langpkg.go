package forge

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/langpkg"
	"github.com/cooperspencer/frg/internal/store"
)

// Language package registries: npm, PyPI (PEP 503 / PEP 691 + twine), and Go
// module proxy (GOPROXY). All three reuse pkg_blobs and pkg_files so storage
// quotas, retention, garbage collection, and backups apply automatically.

// ---------------------------------------------------------------- URL helpers

func (f *Forge) NPMBaseURL(ownerName string) string {
	return fmt.Sprintf("%s/api/packages/%s/npm", f.Cfg.HTTP.PublicURL, ownerName)
}

func (f *Forge) NPMTarballURL(ownerName, pkgName, filename string) string {
	return fmt.Sprintf("%s/%s/-/%s", f.NPMBaseURL(ownerName), pkgName, filename)
}

func (f *Forge) PyPIBaseURL(ownerName string) string {
	return fmt.Sprintf("%s/api/packages/%s/pypi", f.Cfg.HTTP.PublicURL, ownerName)
}

func (f *Forge) PyPISimpleURL(ownerName string) string {
	return f.PyPIBaseURL(ownerName) + "/simple/"
}

func (f *Forge) PyPIFileURL(ownerName, normName, version, filename string) string {
	return fmt.Sprintf("%s/files/%s/%s/%s", f.PyPIBaseURL(ownerName), normName, version, filename)
}

func (f *Forge) GoBaseURL(ownerName string) string {
	return fmt.Sprintf("%s/api/packages/%s/go", f.Cfg.HTTP.PublicURL, ownerName)
}

func (f *Forge) GoZipURL(ownerName, modPath, version string) string {
	escMod, err := langpkg.EscapeGoPath(modPath)
	if err != nil {
		escMod = modPath
	}
	escVer, err := langpkg.EscapeGoPath(version)
	if err != nil {
		escVer = version
	}
	return fmt.Sprintf("%s/%s/@v/%s.zip", f.GoBaseURL(ownerName), escMod, escVer)
}

// ---------------------------------------------------------------- npm

type npmStagedVersion struct {
	version   string
	filename  string
	tmp       string
	digest    string
	size      int64
	metaJSON  string
	shasum    string
	integrity string
}

func hashNPMFile(path string) (sha256Digest, sha1Hex, sha512Integrity string, size int64, err error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", "", "", 0, err
	}
	defer fh.Close()
	h256 := sha256.New()
	h1 := sha1.New()
	h512 := sha512.New()
	size, err = io.Copy(io.MultiWriter(h256, h1, h512), fh)
	if err != nil {
		return "", "", "", 0, err
	}
	sha256Digest = "sha256:" + hex.EncodeToString(h256.Sum(nil))
	sha1Hex = hex.EncodeToString(h1.Sum(nil))
	sha512Integrity = "sha512-" + base64.StdEncoding.EncodeToString(h512.Sum(nil))
	return sha256Digest, sha1Hex, sha512Integrity, size, nil
}

// npmPublishing limits how many npm packages are in memory at the same time.
var npmPublishing = make(chan struct{}, 2)

// PublishNPM validates and stores one or more npm package versions from an
// npm publish JSON document, enforcing write authorization and storage quotas.
func (f *Forge) PublishNPM(ctx context.Context, actor PkgActor, owner *store.User, pkgName string, body io.Reader) (*store.Package, []string, error) {
	if !langpkg.ValidNPMName(pkgName) {
		return nil, nil, fmt.Errorf("invalid npm package name %q", pkgName)
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgNPM, pkgName) < store.AccessWrite {
		return nil, nil, ErrForbidden
	}

	maxJSON := int64(langpkg.DefaultMaxNPMPublishBytes)
	if lim := f.PackageMaxBytes(); lim > 0 {
		maxJSON = lim + lim/3 + (4 << 20)
		if maxJSON > langpkg.HardMaxNPMPublishBytes {
			maxJSON = langpkg.HardMaxNPMPublishBytes
		}
	}
	// The tarballs are inside of the JSON, which has to be in memory to read it.
	// Receive it first: nobody waits for a slow client then.
	docFile, _, err := f.stage(body, maxJSON)
	if err != nil {
		return nil, nil, err
	}
	defer os.Remove(docFile)
	select {
	case npmPublishing <- struct{}{}:
		defer func() { <-npmPublishing }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	rawBody, err := os.ReadFile(docFile)
	if err != nil {
		return nil, nil, err
	}

	var doc langpkg.NPMPublishDoc
	if err := json.Unmarshal(rawBody, &doc); err != nil {
		return nil, nil, fmt.Errorf("invalid npm publish JSON: %w", err)
	}
	rawBody = nil
	if doc.Name != "" && doc.Name != pkgName {
		return nil, nil, fmt.Errorf("package name %q does not match URL %q", doc.Name, pkgName)
	}
	if len(doc.Versions) == 0 {
		return nil, nil, errors.New("npm publish document contains no versions")
	}
	if len(doc.Versions) > 16 {
		return nil, nil, errors.New("too many versions in a single npm publish request")
	}
	for tag, ver := range doc.DistTags {
		if !langpkg.ValidNPMDistTag(tag) {
			return nil, nil, fmt.Errorf("invalid npm dist-tag %q", tag)
		}
		if !langpkg.ValidSemver(ver) {
			return nil, nil, fmt.Errorf("invalid semver version %q for dist-tag %q", ver, tag)
		}
	}

	// Stage and hash all version tarballs before acquiring the commit lock.
	versions := make([]string, 0, len(doc.Versions))
	for v := range doc.Versions {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return langpkg.CompareSemver(versions[i], versions[j]) < 0 })

	staged := make([]*npmStagedVersion, 0, len(versions))
	cleanup := func() {
		for _, sv := range staged {
			if sv.tmp != "" {
				os.Remove(sv.tmp)
			}
		}
	}
	defer cleanup()

	for _, ver := range versions {
		if !langpkg.ValidSemver(ver) {
			return nil, nil, fmt.Errorf("invalid semver version %q", ver)
		}
		manifest, err := langpkg.SanitizeNPMManifest(doc.Versions[ver], pkgName, ver)
		if err != nil {
			return nil, nil, err
		}
		filename := langpkg.NPMTarballName(pkgName, ver)
		att, ok := findNPMAttachment(&doc, pkgName, ver, filename)
		if !ok || att.Data == "" {
			return nil, nil, fmt.Errorf("missing tarball attachment for %s@%s", pkgName, ver)
		}

		// Stream base64 decode directly into a staged file on disk.
		dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(att.Data))
		tmp, _, err := f.StageBlob(dec)
		if err != nil {
			return nil, nil, err
		}
		sv := &npmStagedVersion{version: ver, filename: filename, tmp: tmp}
		staged = append(staged, sv)

		digest, shasum, integrity, size, err := hashNPMFile(tmp)
		if err != nil {
			return nil, nil, err
		}
		if size == 0 {
			return nil, nil, fmt.Errorf("empty tarball attachment for %s@%s", pkgName, ver)
		}
		if att.Length > 0 && att.Length != size {
			return nil, nil, fmt.Errorf("attachment length mismatch for %s@%s: got %d, declared %d", pkgName, ver, size, att.Length)
		}
		metaBytes, err := json.Marshal(langpkg.NPMVersionMeta{
			Manifest:  manifest,
			Shasum:    shasum,
			Integrity: integrity,
		})
		if err != nil {
			return nil, nil, err
		}
		sv.digest, sv.size, sv.shasum, sv.integrity, sv.metaJSON = digest, size, shasum, integrity, string(metaBytes)
	}

	unlock := f.LockPackageCommit()
	defer unlock()

	// Check existing versions and dist-tag targets before modifying anything.
	existingPkg, pkgErr := f.Store.PackageByName(ctx, owner.ID, store.PkgNPM, pkgName)
	if pkgErr == nil {
		for _, sv := range staged {
			if existing, err := f.Store.FilesByVersion(ctx, existingPkg.ID, sv.version); err == nil && len(existing) > 0 {
				return nil, nil, fmt.Errorf("%w: %s@%s already exists", store.ErrExists, pkgName, sv.version)
			}
		}
	}
	for tag, ver := range doc.DistTags {
		if _, ok := doc.Versions[ver]; ok {
			continue
		}
		if pkgErr != nil {
			return nil, nil, fmt.Errorf("dist-tag %q references unknown version %q", tag, ver)
		}
		if existing, err := f.Store.FilesByVersion(ctx, existingPkg.ID, ver); err != nil || len(existing) == 0 {
			return nil, nil, fmt.Errorf("dist-tag %q references unknown version %q", tag, ver)
		}
	}

	// Pre-check cumulative quota when publishing multiple versions in one request.
	if err := f.checkBatchQuotaLocked(ctx, owner.ID, staged); err != nil {
		return nil, nil, err
	}

	p, err := f.EnsurePackage(ctx, actor, owner, store.PkgNPM, pkgName)
	if err != nil {
		return nil, nil, err
	}
	for _, sv := range staged {
		tmp := sv.tmp
		sv.tmp = ""
		if err := f.CommitBlobLocked(ctx, owner.ID, tmp, sv.digest, sv.size, "", 0); err != nil {
			return nil, nil, err
		}
		pf := &store.PkgFile{
			PackageID: p.ID,
			Version:   sv.version,
			Filename:  sv.filename,
			Digest:    sv.digest,
			Size:      sv.size,
			Metadata:  sv.metaJSON,
			Creator:   actor.Name(),
		}
		if err := f.Store.AddFile(ctx, pf); err != nil {
			return nil, nil, err
		}
	}

	if len(doc.DistTags) == 0 {
		if err := f.Store.SetDistTag(ctx, p.ID, "latest", versions[len(versions)-1]); err != nil {
			return nil, nil, err
		}
	} else {
		for tag, ver := range doc.DistTags {
			if err := f.Store.SetDistTag(ctx, p.ID, tag, ver); err != nil {
				return nil, nil, err
			}
		}
	}

	f.PackageEvent(ctx, p, actor, fmt.Sprintf("published npm %s (%s)", p.FullName(), strings.Join(versions, ", ")))
	return p, versions, nil
}

func (f *Forge) checkBatchQuotaLocked(ctx context.Context, ownerID int64, staged []*npmStagedVersion) error {
	if len(staged) <= 1 {
		return nil
	}
	ownerLimit, _, _, _, err := f.effectiveOwnerPackagePolicy(ctx, ownerID)
	if err != nil {
		return err
	}
	totalLimit := f.Cfg.Packages.MaxTotalBytes
	if ownerLimit <= 0 && totalLimit <= 0 {
		return nil
	}
	var addTotal, addOwner int64
	seen := map[string]bool{}
	for _, sv := range staged {
		if seen[sv.digest] {
			continue
		}
		seen[sv.digest] = true
		if totalLimit > 0 {
			if _, err := f.Store.BlobSize(ctx, sv.digest); errors.Is(err, store.ErrNotFound) {
				addTotal += sv.size
			} else if err != nil {
				return err
			}
		}
		if ownerLimit > 0 {
			owned, err := f.Store.OwnerHasBlob(ctx, ownerID, sv.digest)
			if err != nil {
				return err
			}
			if !owned {
				addOwner += sv.size
			}
		}
	}
	if totalLimit > 0 && addTotal > 0 {
		totalUsed, err := f.Store.TotalPackageBytes(ctx)
		if err != nil {
			return err
		}
		if totalUsed+addTotal > totalLimit {
			return fmt.Errorf("%w: server package storage limit (%s) exceeded", ErrPackageQuotaExceeded, formatByteLimit(totalLimit))
		}
	}
	if ownerLimit > 0 && addOwner > 0 {
		ownerUsed, err := f.Store.OwnerPackageBytes(ctx, ownerID)
		if err != nil {
			return err
		}
		if ownerUsed+addOwner > ownerLimit {
			return fmt.Errorf("%w: owner package storage limit (%s) exceeded", ErrPackageQuotaExceeded, formatByteLimit(ownerLimit))
		}
	}
	return nil
}

func findNPMAttachment(doc *langpkg.NPMPublishDoc, pkgName, ver, canonicalFile string) (langpkg.NPMAttachment, bool) {
	if att, ok := doc.Attachments[pkgName+"-"+ver+".tgz"]; ok {
		return att, true
	}
	if att, ok := doc.Attachments[canonicalFile]; ok {
		return att, true
	}
	if len(doc.Versions) == 1 && len(doc.Attachments) == 1 {
		for _, att := range doc.Attachments {
			return att, true
		}
	}
	suffix := "-" + ver + ".tgz"
	for k, att := range doc.Attachments {
		if strings.HasSuffix(k, suffix) {
			return att, true
		}
	}
	return langpkg.NPMAttachment{}, false
}

// NPMPackument builds the npm registry packument document for pkgName.
func (f *Forge) NPMPackument(ctx context.Context, actor PkgActor, owner *store.User, pkgName string) (map[string]any, error) {
	if !langpkg.ValidNPMName(pkgName) {
		return nil, ErrNotFound
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgNPM, pkgName) < store.AccessRead {
		return nil, ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgNPM, pkgName)
	if err != nil {
		return nil, err
	}
	files, err := f.Store.Files(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, ErrNotFound
	}
	tags, err := f.Store.DistTags(ctx, p.ID)
	if err != nil {
		return nil, err
	}

	distTags := make(map[string]string, len(tags))
	for _, t := range tags {
		distTags[t.Tag] = t.Version
	}

	versions := make(map[string]any, len(files))
	times := map[string]string{
		"created":  p.CreatedAt.UTC().Format(time.RFC3339),
		"modified": p.UpdatedAt.UTC().Format(time.RFC3339),
	}
	var latestDesc string
	latestVer := distTags["latest"]

	for _, fl := range files {
		var meta langpkg.NPMVersionMeta
		_ = json.Unmarshal([]byte(fl.Metadata), &meta)

		verObj := map[string]any{}
		if len(meta.Manifest) > 0 {
			_ = json.Unmarshal(meta.Manifest, &verObj)
		}
		verObj["_id"] = p.Name + "@" + fl.Version
		verObj["name"] = p.Name
		verObj["version"] = fl.Version
		dist := map[string]any{
			"tarball": f.NPMTarballURL(owner.Name, p.Name, fl.Filename),
		}
		if meta.Shasum != "" {
			dist["shasum"] = meta.Shasum
		}
		if meta.Integrity != "" {
			dist["integrity"] = meta.Integrity
		}
		verObj["dist"] = dist
		versions[fl.Version] = verObj
		times[fl.Version] = fl.CreatedAt.UTC().Format(time.RFC3339)

		if fl.Version == latestVer || (latestVer == "" && latestDesc == "") {
			if d, ok := verObj["description"].(string); ok && d != "" {
				latestDesc = d
			}
		}
	}

	out := map[string]any{
		"_id":       p.Name,
		"name":      p.Name,
		"dist-tags": distTags,
		"versions":  versions,
		"time":      times,
	}
	if latestDesc != "" {
		out["description"] = latestDesc
	}
	return out, nil
}

// NPMTarball resolves a downloadable npm tarball file with read authorization.
func (f *Forge) NPMTarball(ctx context.Context, actor PkgActor, owner *store.User, pkgName, filename string) (*store.PkgFile, error) {
	if !langpkg.ValidNPMName(pkgName) || filename == "" || strings.Contains(filename, "/") || strings.Contains(filename, "..") {
		return nil, ErrNotFound
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgNPM, pkgName) < store.AccessRead {
		return nil, ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgNPM, pkgName)
	if err != nil {
		return nil, err
	}
	return f.Store.FileByFilename(ctx, p.ID, filename)
}

// NPMDistTags lists dist-tags of an npm package with read authorization.
func (f *Forge) NPMDistTags(ctx context.Context, actor PkgActor, owner *store.User, pkgName string) (map[string]string, error) {
	if !langpkg.ValidNPMName(pkgName) {
		return nil, ErrNotFound
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgNPM, pkgName) < store.AccessRead {
		return nil, ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgNPM, pkgName)
	if err != nil {
		return nil, err
	}
	tags, err := f.Store.DistTags(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		out[t.Tag] = t.Version
	}
	return out, nil
}

// SetNPMDistTag creates or updates a dist-tag pointing to an existing version.
func (f *Forge) SetNPMDistTag(ctx context.Context, actor PkgActor, owner *store.User, pkgName, tag, version string) (map[string]string, error) {
	if !langpkg.ValidNPMName(pkgName) {
		return nil, fmt.Errorf("invalid npm package name %q", pkgName)
	}
	if !langpkg.ValidNPMDistTag(tag) {
		return nil, fmt.Errorf("invalid npm dist-tag %q", tag)
	}
	if !langpkg.ValidSemver(version) {
		return nil, fmt.Errorf("invalid semver version %q", version)
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgNPM, pkgName) < store.AccessWrite {
		return nil, ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgNPM, pkgName)
	if err != nil {
		return nil, err
	}
	files, err := f.Store.FilesByVersion(ctx, p.ID, version)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: version %s not found", ErrNotFound, version)
	}
	if err := f.Store.SetDistTag(ctx, p.ID, tag, version); err != nil {
		return nil, err
	}
	f.PackageEvent(ctx, p, actor, fmt.Sprintf("tagged npm %s %s -> %s", p.FullName(), tag, version))
	return f.NPMDistTags(ctx, actor, owner, pkgName)
}

// DeleteNPMDistTag deletes a dist-tag from an npm package.
func (f *Forge) DeleteNPMDistTag(ctx context.Context, actor PkgActor, owner *store.User, pkgName, tag string) error {
	if !langpkg.ValidNPMName(pkgName) || !langpkg.ValidNPMDistTag(tag) {
		return ErrNotFound
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgNPM, pkgName) < store.AccessWrite {
		return ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgNPM, pkgName)
	if err != nil {
		return err
	}
	if err := f.Store.DeleteDistTag(ctx, p.ID, tag); err != nil {
		return err
	}
	f.PackageEvent(ctx, p, actor, fmt.Sprintf("removed npm dist-tag %s from %s", tag, p.FullName()))
	return nil
}

// ---------------------------------------------------------------- PyPI

// PyPIUploadParams holds metadata fields from a twine multipart upload.
type PyPIUploadParams struct {
	Name            string
	Version         string
	Filename        string
	SHA256          string
	MD5             string
	RequiresPython  string
	Summary         string
	MetadataVersion string
	FileType        string
	PyVersion       string
	Replace         bool
}

func hashPyPIFile(path, expectSHA256, expectMD5 string) (digest string, size int64, err error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer fh.Close()
	h256 := sha256.New()
	var w io.Writer = h256
	var hmd5 = md5.New()
	if expectMD5 != "" {
		w = io.MultiWriter(h256, hmd5)
	}
	size, err = io.Copy(w, fh)
	if err != nil {
		return "", 0, err
	}
	got256 := hex.EncodeToString(h256.Sum(nil))
	if expectSHA256 != "" && !strings.EqualFold(got256, expectSHA256) {
		return "", 0, fmt.Errorf("%w: sha256 is %s, expected %s", ErrDigestMismatch, got256, strings.ToLower(expectSHA256))
	}
	if expectMD5 != "" {
		gotMD5 := hex.EncodeToString(hmd5.Sum(nil))
		if !strings.EqualFold(gotMD5, expectMD5) {
			return "", 0, fmt.Errorf("%w: md5 is %s, expected %s", ErrDigestMismatch, gotMD5, strings.ToLower(expectMD5))
		}
	}
	return "sha256:" + got256, size, nil
}

// UploadPyPI validates and commits a staged PyPI distribution file (wheel/sdist).
// stagedPath is always consumed/removed by this method.
func (f *Forge) UploadPyPI(ctx context.Context, actor PkgActor, owner *store.User, params PyPIUploadParams, stagedPath string) (*store.PkgFile, *store.Package, error) {
	defer func() {
		if stagedPath != "" {
			os.Remove(stagedPath)
		}
	}()
	if !langpkg.ValidPyPIName(params.Name) {
		return nil, nil, fmt.Errorf("invalid PyPI package name %q", params.Name)
	}
	if !langpkg.ValidPyPIVersion(params.Version) {
		return nil, nil, fmt.Errorf("invalid PyPI package version %q", params.Version)
	}
	if !langpkg.ValidPyPIFilename(params.Filename) {
		return nil, nil, fmt.Errorf("invalid PyPI distribution filename %q", params.Filename)
	}
	if params.SHA256 != "" && (len(params.SHA256) != 64 || !isHexString(params.SHA256)) {
		return nil, nil, fmt.Errorf("invalid sha256_digest %q", params.SHA256)
	}
	if params.MD5 != "" && (len(params.MD5) != 32 || !isHexString(params.MD5)) {
		return nil, nil, fmt.Errorf("invalid md5_digest %q", params.MD5)
	}

	normName := langpkg.NormalizePyPIName(params.Name)
	if f.PackageAccess(ctx, actor, owner, store.PkgPyPI, normName) < store.AccessWrite {
		return nil, nil, ErrForbidden
	}

	digest, size, err := hashPyPIFile(stagedPath, params.SHA256, params.MD5)
	if err != nil {
		return nil, nil, err
	}
	if size == 0 {
		return nil, nil, errors.New("empty PyPI distribution file")
	}

	metaJSON, err := json.Marshal(langpkg.PyPIFileMeta{
		OriginalName:    params.Name,
		RequiresPython:  params.RequiresPython,
		Summary:         params.Summary,
		MetadataVersion: params.MetadataVersion,
		FileType:        params.FileType,
		PyVersion:       params.PyVersion,
	})
	if err != nil {
		return nil, nil, err
	}

	unlock := f.LockPackageCommit()
	defer unlock()

	p, err := f.EnsurePackage(ctx, actor, owner, store.PkgPyPI, normName)
	if err != nil {
		return nil, nil, err
	}
	var replacedDigest string
	var replacedSize int64
	var oldDiffVer string
	if old, err := f.Store.FileByFilename(ctx, p.ID, params.Filename); err == nil {
		if !params.Replace {
			return nil, nil, fmt.Errorf("%w: %s %s already exists; delete it first", store.ErrExists, p.FullName(), params.Filename)
		}
		replacedDigest, replacedSize = old.Digest, old.Size
		if old.Version != params.Version {
			oldDiffVer = old.Version
		}
	}

	tmp := stagedPath
	stagedPath = ""
	if err := f.CommitBlobLocked(ctx, owner.ID, tmp, digest, size, replacedDigest, replacedSize); err != nil {
		return nil, nil, err
	}
	if oldDiffVer != "" {
		_ = f.Store.DeleteFiles(ctx, p.ID, oldDiffVer, params.Filename)
	}
	pf := &store.PkgFile{
		PackageID: p.ID,
		Version:   params.Version,
		Filename:  params.Filename,
		Digest:    digest,
		Size:      size,
		Metadata:  string(metaJSON),
		Creator:   actor.Name(),
	}
	addFn := f.Store.AddFile
	if params.Replace {
		addFn = f.Store.UpsertFile
	}
	if err := addFn(ctx, pf); err != nil {
		if errors.Is(err, store.ErrExists) {
			return nil, nil, fmt.Errorf("%w: %s %s already exists; delete it first", store.ErrExists, p.FullName(), params.Filename)
		}
		return nil, nil, err
	}
	f.PackageEvent(ctx, p, actor, fmt.Sprintf("published pypi %s %s/%s", p.FullName(), params.Version, params.Filename))
	return pf, p, nil
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

// PyPISimpleRoot lists the normalized names of all PyPI packages owned by owner
// that actor may read, plus whether any unreadable PyPI packages exist.
func (f *Forge) PyPISimpleRoot(ctx context.Context, actor PkgActor, owner *store.User) (projects []string, hasHidden bool, err error) {
	pkgs, err := f.Store.PackagesByOwnerType(ctx, owner.ID, store.PkgPyPI)
	if err != nil {
		return nil, false, err
	}
	for _, p := range pkgs {
		if f.PackageAccessFor(ctx, actor, owner, p) >= store.AccessRead {
			projects = append(projects, p.Name)
		} else {
			hasHidden = true
		}
	}
	sort.Strings(projects)
	return projects, hasHidden, nil
}

// PyPISimpleProject returns the PEP 503/691 file list for a PyPI project.
func (f *Forge) PyPISimpleProject(ctx context.Context, actor PkgActor, owner *store.User, rawName string) (string, []langpkg.PyPISimpleFile, error) {
	if !langpkg.ValidPyPIName(rawName) {
		return "", nil, ErrNotFound
	}
	normName := langpkg.NormalizePyPIName(rawName)
	if f.PackageAccess(ctx, actor, owner, store.PkgPyPI, normName) < store.AccessRead {
		return "", nil, ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgPyPI, normName)
	if err != nil {
		return "", nil, err
	}
	files, err := f.Store.Files(ctx, p.ID)
	if err != nil {
		return "", nil, err
	}
	if len(files) == 0 {
		return "", nil, ErrNotFound
	}
	// Sort stably by filename so output is deterministic.
	sort.Slice(files, func(i, j int) bool { return files[i].Filename < files[j].Filename })
	out := make([]langpkg.PyPISimpleFile, 0, len(files))
	for _, fl := range files {
		var meta langpkg.PyPIFileMeta
		_ = json.Unmarshal([]byte(fl.Metadata), &meta)
		out = append(out, langpkg.PyPISimpleFile{
			Filename:       fl.Filename,
			URL:            fmt.Sprintf("/api/packages/%s/pypi/files/%s/%s/%s", owner.Name, p.Name, fl.Version, fl.Filename),
			SHA256:         strings.TrimPrefix(fl.Digest, "sha256:"),
			RequiresPython: meta.RequiresPython,
		})
	}
	return p.Name, out, nil
}

// PyPIFile resolves a PyPI distribution file for download with read authorization.
func (f *Forge) PyPIFile(ctx context.Context, actor PkgActor, owner *store.User, rawName, version, filename string) (*store.PkgFile, error) {
	if !langpkg.ValidPyPIName(rawName) || !langpkg.ValidPyPIVersion(version) || !langpkg.ValidPyPIFilename(filename) {
		return nil, ErrNotFound
	}
	normName := langpkg.NormalizePyPIName(rawName)
	if f.PackageAccess(ctx, actor, owner, store.PkgPyPI, normName) < store.AccessRead {
		return nil, ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgPyPI, normName)
	if err != nil {
		return nil, err
	}
	return f.Store.File(ctx, p.ID, version, filename)
}

// ---------------------------------------------------------------- Go module proxy

// UploadGoModule validates and stores a Go module zip, extracting go.mod and
// recording .info metadata, enforcing write auth and storage quotas.
func (f *Forge) UploadGoModule(ctx context.Context, actor PkgActor, owner *store.User, expectMod, expectVer string, body io.Reader, replace bool) (*store.PkgFile, *langpkg.GoVersionMeta, error) {
	if expectMod != "" {
		if !langpkg.ValidGoModulePath(expectMod) {
			return nil, nil, fmt.Errorf("invalid Go module path %q", expectMod)
		}
		if expectVer != "" && !langpkg.ValidGoVersion(expectVer) {
			return nil, nil, fmt.Errorf("invalid Go module version %q", expectVer)
		}
		if f.PackageAccess(ctx, actor, owner, store.PkgGo, expectMod) < store.AccessWrite {
			return nil, nil, ErrForbidden
		}
	} else if actor.User == nil && actor.JobRepo == nil {
		return nil, nil, ErrForbidden
	}

	tmp, _, err := f.StageBlob(body)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if tmp != "" {
			os.Remove(tmp)
		}
	}()

	mod, ver, goMod, err := langpkg.InspectGoZip(tmp, expectMod, expectVer)
	if err != nil {
		return nil, nil, err
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgGo, mod) < store.AccessWrite {
		return nil, nil, ErrForbidden
	}

	digest, size, err := f.HashFile(tmp, "")
	if err != nil {
		return nil, nil, err
	}

	meta := &langpkg.GoVersionMeta{
		Module: mod,
		GoMod:  goMod,
		Time:   time.Now().UTC().Format(time.RFC3339),
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, nil, err
	}

	filename := ver + ".zip"
	unlock := f.LockPackageCommit()
	defer unlock()

	p, err := f.EnsurePackage(ctx, actor, owner, store.PkgGo, mod)
	if err != nil {
		return nil, nil, err
	}
	if p.Name != mod {
		return nil, nil, fmt.Errorf("%w: Go module %q conflicts in case with existing module %q", store.ErrExists, mod, p.Name)
	}

	var replacedDigest string
	var replacedSize int64
	if old, err := f.Store.File(ctx, p.ID, ver, filename); err == nil {
		if !replace {
			return nil, nil, fmt.Errorf("%w: %s@%s already exists; delete it first", store.ErrExists, mod, ver)
		}
		replacedDigest, replacedSize = old.Digest, old.Size
	}

	staged := tmp
	tmp = ""
	if err := f.CommitBlobLocked(ctx, owner.ID, staged, digest, size, replacedDigest, replacedSize); err != nil {
		return nil, nil, err
	}

	pf := &store.PkgFile{
		PackageID: p.ID,
		Version:   ver,
		Filename:  filename,
		Digest:    digest,
		Size:      size,
		Metadata:  string(metaJSON),
		Creator:   actor.Name(),
	}
	addFn := f.Store.AddFile
	if replace {
		addFn = f.Store.UpsertFile
	}
	if err := addFn(ctx, pf); err != nil {
		if errors.Is(err, store.ErrExists) {
			return nil, nil, fmt.Errorf("%w: %s@%s already exists; delete it first", store.ErrExists, mod, ver)
		}
		return nil, nil, err
	}
	f.PackageEvent(ctx, p, actor, fmt.Sprintf("published go module %s@%s", mod, ver))
	return pf, meta, nil
}

// GoModuleList lists available versions of a Go module in ascending semver order.
func (f *Forge) GoModuleList(ctx context.Context, actor PkgActor, owner *store.User, mod string) ([]string, error) {
	if !langpkg.ValidGoModulePath(mod) {
		return nil, ErrNotFound
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgGo, mod) < store.AccessRead {
		return nil, ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgGo, mod)
	if err != nil {
		return nil, err
	}
	if p.Name != mod {
		return nil, ErrNotFound
	}
	files, err := f.Store.Files(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, ErrNotFound
	}
	versions := make([]string, 0, len(files))
	for _, fl := range files {
		versions = append(versions, fl.Version)
	}
	sort.Slice(versions, func(i, j int) bool { return langpkg.CompareSemver(versions[i], versions[j]) < 0 })
	return versions, nil
}

// GoModuleVersion resolves a single Go module version and its stored metadata.
func (f *Forge) GoModuleVersion(ctx context.Context, actor PkgActor, owner *store.User, mod, ver string) (*store.PkgFile, *langpkg.GoVersionMeta, error) {
	if !langpkg.ValidGoModulePath(mod) || !langpkg.ValidGoVersion(ver) {
		return nil, nil, ErrNotFound
	}
	if f.PackageAccess(ctx, actor, owner, store.PkgGo, mod) < store.AccessRead {
		return nil, nil, ErrForbidden
	}
	p, err := f.Store.PackageByName(ctx, owner.ID, store.PkgGo, mod)
	if err != nil {
		return nil, nil, err
	}
	if p.Name != mod {
		return nil, nil, ErrNotFound
	}
	fl, err := f.Store.File(ctx, p.ID, ver, ver+".zip")
	if err != nil {
		return nil, nil, err
	}
	var meta langpkg.GoVersionMeta
	if fl.Metadata != "" {
		_ = json.Unmarshal([]byte(fl.Metadata), &meta)
	}
	if meta.Time == "" {
		meta.Time = fl.CreatedAt.UTC().Format(time.RFC3339)
	}
	return fl, &meta, nil
}

// GoModuleLatest returns the latest version and metadata for a Go module.
func (f *Forge) GoModuleLatest(ctx context.Context, actor PkgActor, owner *store.User, mod string) (string, *langpkg.GoVersionMeta, error) {
	versions, err := f.GoModuleList(ctx, actor, owner, mod)
	if err != nil {
		return "", nil, err
	}
	latest := langpkg.SelectLatestGoVersion(versions)
	if latest == "" {
		return "", nil, ErrNotFound
	}
	_, meta, err := f.GoModuleVersion(ctx, actor, owner, mod, latest)
	if err != nil {
		return "", nil, err
	}
	return latest, meta, nil
}
