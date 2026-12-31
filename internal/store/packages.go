package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Package types.
const (
	PkgContainer = "container"
	PkgGeneric   = "generic"
	PkgDebian    = "debian"
	PkgRPM       = "rpm"
	PkgAlpine    = "alpine"
	PkgNPM       = "npm"
	PkgPyPI      = "pypi"
	PkgGo        = "go"
)

// IsLinuxPkg reports whether typ is one of the Linux repository package types.
func IsLinuxPkg(typ string) bool {
	return typ == PkgDebian || typ == PkgRPM || typ == PkgAlpine
}

// IsLangPkg reports whether typ is one of the language package registry types.
func IsLangPkg(typ string) bool {
	return typ == PkgNPM || typ == PkgPyPI || typ == PkgGo
}

// ErrExists: the thing being created already exists.
var ErrExists = errors.New("already exists")

type Package struct {
	ID        int64
	OwnerID   int64
	Owner     string
	RepoID    int64 // 0 when not linked to a repository
	Type      string
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (p *Package) FullName() string { return p.Owner + "/" + p.Name }

const pkgSelect = `SELECT p.id, p.owner_id, u.name, COALESCE(p.repo_id, 0), p.type, p.name, p.created_at, p.updated_at FROM packages p JOIN users u ON u.id=p.owner_id`

func scanPackage(sc interface{ Scan(...any) error }) (*Package, error) {
	var p Package
	var c, u int64
	if err := sc.Scan(&p.ID, &p.OwnerID, &p.Owner, &p.RepoID, &p.Type, &p.Name, &c, &u); err != nil {
		return nil, notFound(err)
	}
	p.CreatedAt, p.UpdatedAt = time.Unix(c, 0), time.Unix(u, 0)
	return &p, nil
}

func (s *Store) queryPackages(ctx context.Context, q string, args ...any) ([]*Package, error) {
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Package
	for rows.Next() {
		p, err := scanPackage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) PackageByName(ctx context.Context, ownerID int64, typ, name string) (*Package, error) {
	return scanPackage(s.read.QueryRowContext(ctx, pkgSelect+` WHERE p.owner_id=? AND p.type=? AND p.name=?`, ownerID, typ, name))
}

func (s *Store) PackageByID(ctx context.Context, id int64) (*Package, error) {
	return scanPackage(s.read.QueryRowContext(ctx, pkgSelect+` WHERE p.id=?`, id))
}

// EnsurePackage returns the package, creating it on first use (unlinked).
func (s *Store) EnsurePackage(ctx context.Context, ownerID int64, typ, name string) (*Package, error) {
	return s.EnsurePackageWithRepo(ctx, ownerID, typ, name, 0)
}

// EnsurePackageWithRepo returns the package, creating it on first use with
// repoID as its initial linked repository (0 for unlinked). If the package
// already exists, its existing repo_id is left unchanged.
func (s *Store) EnsurePackageWithRepo(ctx context.Context, ownerID int64, typ, name string, repoID int64) (*Package, error) {
	var rid any
	if repoID > 0 {
		rid = repoID
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO packages(owner_id,repo_id,type,name,created_at,updated_at) VALUES (?,?,?,?,?,?)
		ON CONFLICT(owner_id,type,name) DO NOTHING`, ownerID, rid, typ, name, now(), now())
	if err != nil {
		return nil, err
	}
	return s.PackageByName(ctx, ownerID, typ, name)
}

// SetPackageRepo links a package to repoID, or unlinks it when repoID <= 0.
func (s *Store) SetPackageRepo(ctx context.Context, pkgID, repoID int64) error {
	var rid any
	if repoID > 0 {
		rid = repoID
	}
	res, err := s.db.ExecContext(ctx, `UPDATE packages SET repo_id=? WHERE id=?`, rid, pkgID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// PackagesByRepo lists packages linked to repository repoID.
func (s *Store) PackagesByRepo(ctx context.Context, repoID int64) ([]*Package, error) {
	return s.queryPackages(ctx, pkgSelect+` WHERE p.repo_id=? ORDER BY p.name, p.type`, repoID)
}

// Packages lists packages, all of them for ownerID 0.
func (s *Store) Packages(ctx context.Context, ownerID int64) ([]*Package, error) {
	if ownerID == 0 {
		return s.queryPackages(ctx, pkgSelect+` ORDER BY u.name, p.name, p.type`)
	}
	return s.queryPackages(ctx, pkgSelect+` WHERE p.owner_id=? ORDER BY p.name, p.type`, ownerID)
}

// PackagesByOwnerType lists all packages of a specific type belonging to ownerID.
func (s *Store) PackagesByOwnerType(ctx context.Context, ownerID int64, typ string) ([]*Package, error) {
	return s.queryPackages(ctx, pkgSelect+` WHERE p.owner_id=? AND p.type=? ORDER BY p.name`, ownerID, typ)
}

func (s *Store) TouchPackage(ctx context.Context, id int64) {
	s.db.ExecContext(ctx, `UPDATE packages SET updated_at=? WHERE id=?`, now(), id)
}

func (s *Store) DeletePackage(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM packages WHERE id=?`, id)
	return err
}

// ------------------------------------------------------------------ blobs

func (s *Store) PutBlob(ctx context.Context, digest string, size int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pkg_blobs(digest,size,created_at) VALUES (?,?,?) ON CONFLICT(digest) DO NOTHING`, digest, size, now())
	return err
}

func (s *Store) BlobSize(ctx context.Context, digest string) (int64, error) {
	var n int64
	err := s.read.QueryRowContext(ctx, `SELECT size FROM pkg_blobs WHERE digest=?`, digest).Scan(&n)
	return n, notFound(err)
}

// ------------------------------------------------------------------ OCI

func (s *Store) LinkBlob(ctx context.Context, pkgID int64, digest string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO oci_blob_links(package_id,digest,created_at) VALUES (?,?,?)
		ON CONFLICT(package_id,digest) DO UPDATE SET created_at=excluded.created_at`, pkgID, digest, now())
	return err
}

func (s *Store) BlobLinked(ctx context.Context, pkgID int64, digest string) bool {
	var one int
	return s.read.QueryRowContext(ctx, `SELECT 1 FROM oci_blob_links WHERE package_id=? AND digest=?`, pkgID, digest).Scan(&one) == nil
}

type Upload struct {
	ID        string
	PackageID int64
	Size      int64
	CreatedAt time.Time
}

func (s *Store) CreateUpload(ctx context.Context, id string, pkgID int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO oci_uploads(id,package_id,created_at) VALUES (?,?,?)`, id, pkgID, now())
	return err
}

func (s *Store) UploadByID(ctx context.Context, id string) (*Upload, error) {
	var u Upload
	var c int64
	err := s.read.QueryRowContext(ctx, `SELECT id, package_id, size, created_at FROM oci_uploads WHERE id=?`, id).Scan(&u.ID, &u.PackageID, &u.Size, &c)
	if err != nil {
		return nil, notFound(err)
	}
	u.CreatedAt = time.Unix(c, 0)
	return &u, nil
}

func (s *Store) SetUploadSize(ctx context.Context, id string, size int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE oci_uploads SET size=? WHERE id=?`, size, id)
	return err
}

func (s *Store) DeleteUpload(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM oci_uploads WHERE id=?`, id)
	return err
}

// OwnerPendingUploadStats returns the number of active OCI upload sessions and
// their combined size in bytes for ownerID.
func (s *Store) OwnerPendingUploadStats(ctx context.Context, ownerID int64) (count int, totalBytes int64, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(u.size), 0)
		FROM oci_uploads u JOIN packages p ON p.id=u.package_id
		WHERE p.owner_id=?`, ownerID).Scan(&count, &totalBytes)
	return count, totalBytes, err
}

// TotalPendingUploadBytes returns the combined size in bytes of all active OCI
// upload sessions across the server.
func (s *Store) TotalPendingUploadBytes(ctx context.Context) (int64, error) {
	var total int64
	err := s.read.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM oci_uploads`).Scan(&total)
	return total, err
}

type Manifest struct {
	PackageID     int64
	Digest        string
	MediaType     string
	Size          int64
	Refs          []string
	SubjectDigest string
	ArtifactType  string
	Annotations   map[string]string
	CreatedAt     time.Time
}

const manifestCols = `package_id, digest, media_type, size, refs, subject_digest, artifact_type, annotations, created_at`

func scanManifest(sc interface{ Scan(...any) error }) (*Manifest, error) {
	var m Manifest
	var refs, annJSON string
	var c int64
	if err := sc.Scan(&m.PackageID, &m.Digest, &m.MediaType, &m.Size, &refs, &m.SubjectDigest, &m.ArtifactType, &annJSON, &c); err != nil {
		return nil, notFound(err)
	}
	m.Refs, m.CreatedAt = strings.Fields(refs), time.Unix(c, 0)
	if annJSON != "" {
		_ = json.Unmarshal([]byte(annJSON), &m.Annotations)
	}
	return &m, nil
}

func (s *Store) queryManifests(ctx context.Context, q string, args ...any) ([]*Manifest, error) {
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Manifest
	for rows.Next() {
		m, err := scanManifest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) PutManifest(ctx context.Context, m *Manifest) error {
	var annJSON string
	if len(m.Annotations) > 0 {
		if b, err := json.Marshal(m.Annotations); err == nil {
			annJSON = string(b)
		}
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO oci_manifests(package_id,digest,media_type,size,refs,subject_digest,artifact_type,annotations,created_at) VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(package_id,digest) DO UPDATE SET
			media_type=excluded.media_type, size=excluded.size, refs=excluded.refs,
			subject_digest=excluded.subject_digest, artifact_type=excluded.artifact_type, annotations=excluded.annotations`,
		m.PackageID, m.Digest, m.MediaType, m.Size, strings.Join(m.Refs, " "), m.SubjectDigest, m.ArtifactType, annJSON, now())
	if err == nil {
		s.TouchPackage(ctx, m.PackageID)
	}
	return err
}

func (s *Store) ManifestByDigest(ctx context.Context, pkgID int64, digest string) (*Manifest, error) {
	return scanManifest(s.read.QueryRowContext(ctx, `SELECT `+manifestCols+` FROM oci_manifests WHERE package_id=? AND digest=?`, pkgID, digest))
}

func (s *Store) Manifests(ctx context.Context, pkgID int64) ([]*Manifest, error) {
	return s.queryManifests(ctx, `SELECT `+manifestCols+` FROM oci_manifests WHERE package_id=? ORDER BY created_at DESC, digest DESC`, pkgID)
}

// Referrers lists manifests in pkgID whose subject is subjectDigest,
// optionally filtered to an exact artifactType.
func (s *Store) Referrers(ctx context.Context, pkgID int64, subjectDigest, artifactType string) ([]*Manifest, error) {
	if artifactType != "" {
		return s.queryManifests(ctx, `SELECT `+manifestCols+` FROM oci_manifests WHERE package_id=? AND subject_digest=? AND artifact_type=? ORDER BY created_at ASC, digest ASC`,
			pkgID, subjectDigest, artifactType)
	}
	return s.queryManifests(ctx, `SELECT `+manifestCols+` FROM oci_manifests WHERE package_id=? AND subject_digest=? ORDER BY created_at ASC, digest ASC`,
		pkgID, subjectDigest)
}

// PackageReferrers lists all referrer manifests in pkgID (those with a non-empty subject_digest).
func (s *Store) PackageReferrers(ctx context.Context, pkgID int64) ([]*Manifest, error) {
	return s.queryManifests(ctx, `SELECT `+manifestCols+` FROM oci_manifests WHERE package_id=? AND subject_digest > '' ORDER BY created_at DESC, digest DESC`, pkgID)
}

// DeleteOrphanReferrers removes untagged referrer manifests older than cutoff
// whose subject manifest no longer exists in the same package.
func (s *Store) DeleteOrphanReferrers(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	// Bounded passes handle chained referrers (referrer of a referrer) without infinite loops.
	for range 5 {
		res, err := s.db.ExecContext(ctx, `DELETE FROM oci_manifests
			WHERE subject_digest <> ''
			  AND created_at < ?
			  AND NOT EXISTS (
				SELECT 1 FROM oci_manifests s
				WHERE s.package_id = oci_manifests.package_id AND s.digest = oci_manifests.subject_digest
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM oci_tags t
				WHERE t.package_id = oci_manifests.package_id AND t.digest = oci_manifests.digest
			  )`, cutoff.Unix())
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n == 0 {
			break
		}
	}
	return total, nil
}

// DeleteManifest removes a manifest and every tag pointing at it.
func (s *Store) DeleteManifest(ctx context.Context, pkgID int64, digest string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM oci_manifests WHERE package_id=? AND digest=?`, pkgID, digest)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oci_tags WHERE package_id=? AND digest=?`, pkgID, digest); err != nil {
		return err
	}
	return tx.Commit()
}

type Tag struct {
	Name      string
	Digest    string
	UpdatedAt time.Time
}

func (s *Store) SetTag(ctx context.Context, pkgID int64, tag, digest string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO oci_tags(package_id,tag,digest,updated_at) VALUES (?,?,?,?)
		ON CONFLICT(package_id,tag) DO UPDATE SET digest=excluded.digest, updated_at=excluded.updated_at`, pkgID, tag, digest, now())
	if err == nil {
		s.TouchPackage(ctx, pkgID)
	}
	return err
}

func (s *Store) TagDigest(ctx context.Context, pkgID int64, tag string) (string, error) {
	var d string
	err := s.read.QueryRowContext(ctx, `SELECT digest FROM oci_tags WHERE package_id=? AND tag=?`, pkgID, tag).Scan(&d)
	return d, notFound(err)
}

// Tags lists tags, most recently updated first.
func (s *Store) Tags(ctx context.Context, pkgID int64) ([]Tag, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT tag, digest, updated_at FROM oci_tags WHERE package_id=? ORDER BY updated_at DESC, tag`, pkgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tag
	for rows.Next() {
		var t Tag
		var u int64
		if err := rows.Scan(&t.Name, &t.Digest, &u); err != nil {
			return nil, err
		}
		t.UpdatedAt = time.Unix(u, 0)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) DeleteTag(ctx context.Context, pkgID int64, tag string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM oci_tags WHERE package_id=? AND tag=?`, pkgID, tag)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ------------------------------------------------------------------ generic & language files

type PkgFile struct {
	PackageID int64
	Version   string
	Filename  string
	Digest    string
	Size      int64
	Metadata  string
	Creator   string
	CreatedAt time.Time
}

func (s *Store) AddFile(ctx context.Context, f *PkgFile) error {
	ts := now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO pkg_files(package_id,version,filename,digest,size,metadata,creator,created_at) VALUES (?,?,?,?,?,?,?,?)`,
		f.PackageID, f.Version, f.Filename, f.Digest, f.Size, f.Metadata, f.Creator, ts)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrExists
	}
	if err == nil {
		f.CreatedAt = time.Unix(ts, 0)
		s.TouchPackage(ctx, f.PackageID)
	}
	return err
}

func (s *Store) UpsertFile(ctx context.Context, f *PkgFile) error {
	ts := now()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO pkg_files(package_id,version,filename,digest,size,metadata,creator,created_at) VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(package_id,version,filename) DO UPDATE SET
			digest=excluded.digest, size=excluded.size, metadata=excluded.metadata, creator=excluded.creator, created_at=excluded.created_at`,
		f.PackageID, f.Version, f.Filename, f.Digest, f.Size, f.Metadata, f.Creator, ts)
	if err == nil {
		f.CreatedAt = time.Unix(ts, 0)
		s.TouchPackage(ctx, f.PackageID)
	}
	return err
}

const fileCols = `package_id, version, filename, digest, size, metadata, creator, created_at`

func scanFile(sc interface{ Scan(...any) error }) (*PkgFile, error) {
	var f PkgFile
	var c int64
	if err := sc.Scan(&f.PackageID, &f.Version, &f.Filename, &f.Digest, &f.Size, &f.Metadata, &f.Creator, &c); err != nil {
		return nil, notFound(err)
	}
	f.CreatedAt = time.Unix(c, 0)
	return &f, nil
}

func (s *Store) File(ctx context.Context, pkgID int64, version, filename string) (*PkgFile, error) {
	return scanFile(s.read.QueryRowContext(ctx, `SELECT `+fileCols+` FROM pkg_files WHERE package_id=? AND version=? AND filename=?`, pkgID, version, filename))
}

// FileByFilename finds a file within pkgID by filename regardless of version.
func (s *Store) FileByFilename(ctx context.Context, pkgID int64, filename string) (*PkgFile, error) {
	return scanFile(s.read.QueryRowContext(ctx, `SELECT `+fileCols+` FROM pkg_files WHERE package_id=? AND filename=?`, pkgID, filename))
}

// FilesByVersion lists all files of one version of a package.
func (s *Store) FilesByVersion(ctx context.Context, pkgID int64, version string) ([]*PkgFile, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+fileCols+` FROM pkg_files WHERE package_id=? AND version=? ORDER BY filename`, pkgID, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PkgFile
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Files lists a package's files, newest version first.
func (s *Store) Files(ctx context.Context, pkgID int64) ([]*PkgFile, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+fileCols+` FROM pkg_files WHERE package_id=? ORDER BY created_at DESC, version, filename`, pkgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PkgFile
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeleteFiles deletes one file, or every file of the version if filename is "".
func (s *Store) DeleteFiles(ctx context.Context, pkgID int64, version, filename string) error {
	var res sql.Result
	var err error
	if filename == "" {
		res, err = s.db.ExecContext(ctx, `DELETE FROM pkg_files WHERE package_id=? AND version=?`, pkgID, version)
	} else {
		res, err = s.db.ExecContext(ctx, `DELETE FROM pkg_files WHERE package_id=? AND version=? AND filename=?`, pkgID, version, filename)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ------------------------------------------------------------------ dist-tags (npm)

type DistTag struct {
	Tag       string
	Version   string
	UpdatedAt time.Time
}

func (s *Store) DistTags(ctx context.Context, pkgID int64) ([]DistTag, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT tag, version, updated_at FROM pkg_dist_tags WHERE package_id=? ORDER BY tag`, pkgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DistTag
	for rows.Next() {
		var t DistTag
		var u int64
		if err := rows.Scan(&t.Tag, &t.Version, &u); err != nil {
			return nil, err
		}
		t.UpdatedAt = time.Unix(u, 0)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) SetDistTag(ctx context.Context, pkgID int64, tag, version string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pkg_dist_tags(package_id,tag,version,updated_at) VALUES (?,?,?,?)
		ON CONFLICT(package_id,tag) DO UPDATE SET version=excluded.version, updated_at=excluded.updated_at`, pkgID, tag, version, now())
	if err == nil {
		s.TouchPackage(ctx, pkgID)
	}
	return err
}

func (s *Store) DeleteDistTag(ctx context.Context, pkgID int64, tag string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pkg_dist_tags WHERE package_id=? AND tag=?`, pkgID, tag)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.TouchPackage(ctx, pkgID)
	return nil
}

func (s *Store) DeleteDistTagsForVersion(ctx context.Context, pkgID int64, version string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pkg_dist_tags WHERE package_id=? AND version=?`, pkgID, version)
	return err
}

// ------------------------------------------------------------------ GC

// GCState is what garbage collection needs to decide which blobs are live.
type GCState struct {
	Referenced map[string]bool // by files, manifests or manifest references
	Links      []struct {
		PackageID int64
		Digest    string
		CreatedAt time.Time
	}
	Blobs []struct {
		Digest    string
		CreatedAt time.Time
	}
}

func (s *Store) LoadGCState(ctx context.Context) (*GCState, error) {
	st := &GCState{Referenced: map[string]bool{}}
	rows, err := s.read.QueryContext(ctx, `SELECT digest, '' FROM pkg_files UNION ALL SELECT digest, '' FROM pkg_linux_files UNION ALL SELECT digest, refs FROM oci_manifests`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var d, refs string
		if err := rows.Scan(&d, &refs); err != nil {
			rows.Close()
			return nil, err
		}
		st.Referenced[d] = true
		for _, r := range strings.Fields(refs) {
			st.Referenced[r] = true
		}
	}
	rows.Close()
	rows, err = s.read.QueryContext(ctx, `SELECT package_id, digest, created_at FROM oci_blob_links`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var l struct {
			PackageID int64
			Digest    string
			CreatedAt time.Time
		}
		var c int64
		if err := rows.Scan(&l.PackageID, &l.Digest, &c); err != nil {
			rows.Close()
			return nil, err
		}
		l.CreatedAt = time.Unix(c, 0)
		st.Links = append(st.Links, l)
	}
	rows.Close()
	rows, err = s.read.QueryContext(ctx, `SELECT digest, created_at FROM pkg_blobs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b struct {
			Digest    string
			CreatedAt time.Time
		}
		var c int64
		if err := rows.Scan(&b.Digest, &c); err != nil {
			return nil, err
		}
		b.CreatedAt = time.Unix(c, 0)
		st.Blobs = append(st.Blobs, b)
	}
	return st, rows.Err()
}

func (s *Store) UnlinkBlob(ctx context.Context, pkgID int64, digest string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM oci_blob_links WHERE package_id=? AND digest=?`, pkgID, digest)
	return err
}

func (s *Store) DeleteBlobRow(ctx context.Context, digest string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pkg_blobs WHERE digest=?`, digest)
	return err
}

// StaleUploads returns ids of uploads started before t.
func (s *Store) StaleUploads(ctx context.Context, t time.Time) ([]string, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id FROM oci_uploads WHERE created_at < ?`, t.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// UploadExists reports whether an upload session row exists (for orphan file cleanup).
func (s *Store) UploadExists(ctx context.Context, id string) bool {
	var one int
	return s.read.QueryRowContext(ctx, `SELECT 1 FROM oci_uploads WHERE id=?`, id).Scan(&one) == nil
}

// DeleteEmptyPackages removes packages with no content left that were last
// touched before t.
func (s *Store) DeleteEmptyPackages(ctx context.Context, t time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM packages WHERE updated_at < ?
		AND NOT EXISTS (SELECT 1 FROM pkg_files f WHERE f.package_id=packages.id)
		AND NOT EXISTS (SELECT 1 FROM pkg_linux_files lf WHERE lf.package_id=packages.id)
		AND NOT EXISTS (SELECT 1 FROM oci_manifests m WHERE m.package_id=packages.id)
		AND NOT EXISTS (SELECT 1 FROM oci_blob_links l WHERE l.package_id=packages.id)
		AND NOT EXISTS (SELECT 1 FROM oci_uploads u WHERE u.package_id=packages.id)`, t.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ------------------------------------------------------------------ quotas & settings

// OwnerPackageSettings holds per-owner overrides for package storage quota
// and retention. -1 means inherit the server default; 0 means unlimited / keep forever.
type OwnerPackageSettings struct {
	MaxBytes     int64
	KeepDays     int
	KeepVersions int
}

// DefaultOwnerPackageSettings returns settings that inherit all server defaults.
func DefaultOwnerPackageSettings() OwnerPackageSettings {
	return OwnerPackageSettings{MaxBytes: -1, KeepDays: -1, KeepVersions: -1}
}

func (s *Store) OwnerPackageSettings(ctx context.Context, ownerID int64) (OwnerPackageSettings, error) {
	out := DefaultOwnerPackageSettings()
	err := s.read.QueryRowContext(ctx, `SELECT max_bytes, keep_days, keep_versions FROM owner_package_settings WHERE owner_id=?`, ownerID).
		Scan(&out.MaxBytes, &out.KeepDays, &out.KeepVersions)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	return out, err
}

func (s *Store) SetOwnerPackageSettings(ctx context.Context, ownerID int64, st OwnerPackageSettings) error {
	if st.MaxBytes == -1 && st.KeepDays == -1 && st.KeepVersions == -1 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM owner_package_settings WHERE owner_id=?`, ownerID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO owner_package_settings(owner_id,max_bytes,keep_days,keep_versions) VALUES (?,?,?,?)
		ON CONFLICT(owner_id) DO UPDATE SET max_bytes=excluded.max_bytes, keep_days=excluded.keep_days, keep_versions=excluded.keep_versions`,
		ownerID, st.MaxBytes, st.KeepDays, st.KeepVersions)
	return err
}

func (s *Store) AllOwnerPackageSettings(ctx context.Context) (map[int64]OwnerPackageSettings, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT owner_id, max_bytes, keep_days, keep_versions FROM owner_package_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]OwnerPackageSettings{}
	for rows.Next() {
		var ownerID int64
		var st OwnerPackageSettings
		if err := rows.Scan(&ownerID, &st.MaxBytes, &st.KeepDays, &st.KeepVersions); err != nil {
			return nil, err
		}
		out[ownerID] = st
	}
	return out, rows.Err()
}

// TotalPackageBytes returns the total size of all blobs stored in pkg_blobs
// using the trigger-maintained O(1) counter in settings.
func (s *Store) TotalPackageBytes(ctx context.Context) (int64, error) {
	var n int64
	err := s.read.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM settings WHERE name='pkg_total_bytes'), 0)`).Scan(&n)
	return n, err
}

// OwnerPackageBytes returns the total deduplicated blob bytes referenced by
// an owner's packages (generic, Linux, and OCI).
func (s *Store) OwnerPackageBytes(ctx context.Context, ownerID int64) (int64, error) {
	var n int64
	err := s.read.QueryRowContext(ctx, `SELECT COALESCE(SUM(b.size), 0) FROM pkg_blobs b WHERE b.digest IN (
		SELECT f.digest FROM packages p JOIN pkg_files f ON f.package_id=p.id WHERE p.owner_id=?1
		UNION
		SELECT lf.digest FROM packages p JOIN pkg_linux_files lf ON lf.package_id=p.id WHERE p.owner_id=?1
		UNION
		SELECT l.digest FROM packages p JOIN oci_blob_links l ON l.package_id=p.id WHERE p.owner_id=?1
		UNION
		SELECT m.digest FROM packages p JOIN oci_manifests m ON m.package_id=p.id WHERE p.owner_id=?1
	)`, ownerID).Scan(&n)
	return n, err
}

// OwnerHasBlob reports whether ownerID already references digest in any package.
func (s *Store) OwnerHasBlob(ctx context.Context, ownerID int64, digest string) (bool, error) {
	var exists bool
	err := s.read.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM packages p JOIN pkg_files f ON f.package_id=p.id WHERE p.owner_id=?1 AND f.digest=?2
		UNION ALL
		SELECT 1 FROM packages p JOIN pkg_linux_files lf ON lf.package_id=p.id WHERE p.owner_id=?1 AND lf.digest=?2
		UNION ALL
		SELECT 1 FROM packages p JOIN oci_blob_links l ON l.package_id=p.id WHERE p.owner_id=?1 AND l.digest=?2
		UNION ALL
		SELECT 1 FROM packages p JOIN oci_manifests m ON m.package_id=p.id WHERE p.owner_id=?1 AND m.digest=?2
	)`, ownerID, digest).Scan(&exists)
	return exists, err
}

// OwnerBlobRefCount returns how many package entries under ownerID reference digest.
func (s *Store) OwnerBlobRefCount(ctx context.Context, ownerID int64, digest string) (int, error) {
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM packages p JOIN pkg_files f ON f.package_id=p.id WHERE p.owner_id=?1 AND f.digest=?2) +
		(SELECT COUNT(*) FROM packages p JOIN pkg_linux_files lf ON lf.package_id=p.id WHERE p.owner_id=?1 AND lf.digest=?2) +
		(SELECT COUNT(*) FROM packages p JOIN oci_blob_links l ON l.package_id=p.id WHERE p.owner_id=?1 AND l.digest=?2) +
		(SELECT COUNT(*) FROM packages p JOIN oci_manifests m ON m.package_id=p.id WHERE p.owner_id=?1 AND m.digest=?2)`,
		ownerID, digest).Scan(&n)
	return n, err
}
