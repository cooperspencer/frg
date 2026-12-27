package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Signing key kinds for Linux package repositories.
const (
	SigningKeyPGP = "pgp" // OpenPGP key for Debian (APT) and RPM (YUM/DNF)
	SigningKeyRSA = "rsa" // RSA PEM key for Alpine (APK)
)

// PkgSigningKey is a per-owner repository signing keypair.
type PkgSigningKey struct {
	OwnerID     int64
	Kind        string
	PublicKey   string
	PrivateKey  string // encrypted with secretbox
	Fingerprint string
	CreatedAt   time.Time
}

// Binding returns the authenticated-encryption AAD for a signing key row.
func SigningKeyBinding(ownerID int64, kind string) string {
	return fmt.Sprintf("pkg-signing-key:%d:%s", ownerID, kind)
}

func (s *Store) SigningKey(ctx context.Context, ownerID int64, kind string) (*PkgSigningKey, error) {
	var k PkgSigningKey
	var c int64
	err := s.read.QueryRowContext(ctx,
		`SELECT owner_id, kind, public_key, private_key, fingerprint, created_at FROM pkg_signing_keys WHERE owner_id=? AND kind=?`,
		ownerID, kind).Scan(&k.OwnerID, &k.Kind, &k.PublicKey, &k.PrivateKey, &k.Fingerprint, &c)
	if err != nil {
		return nil, notFound(err)
	}
	k.CreatedAt = time.Unix(c, 0)
	return &k, nil
}

func (s *Store) PutSigningKey(ctx context.Context, k *PkgSigningKey) error {
	ts := now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO pkg_signing_keys(owner_id,kind,public_key,private_key,fingerprint,created_at) VALUES (?,?,?,?,?,?)
		ON CONFLICT(owner_id,kind) DO UPDATE SET public_key=excluded.public_key, private_key=excluded.private_key, fingerprint=excluded.fingerprint, created_at=excluded.created_at`,
		k.OwnerID, k.Kind, k.PublicKey, k.PrivateKey, k.Fingerprint, ts)
	if err == nil {
		k.CreatedAt = time.Unix(ts, 0)
	}
	return err
}

func (s *Store) AllSigningKeys(ctx context.Context) ([]*PkgSigningKey, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT owner_id, kind, public_key, private_key, fingerprint, created_at FROM pkg_signing_keys`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PkgSigningKey
	for rows.Next() {
		var k PkgSigningKey
		var c int64
		if err := rows.Scan(&k.OwnerID, &k.Kind, &k.PublicKey, &k.PrivateKey, &k.Fingerprint, &c); err != nil {
			return nil, err
		}
		k.CreatedAt = time.Unix(c, 0)
		out = append(out, &k)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSigningKeyPrivate(ctx context.Context, ownerID int64, kind, priv string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pkg_signing_keys SET private_key=? WHERE owner_id=? AND kind=?`, priv, ownerID, kind)
	return err
}

// ------------------------------------------------------------------ linux files

// LinuxPkgFile is one uploaded .deb, .rpm, or .apk file belonging to a package.
type LinuxPkgFile struct {
	ID           int64
	PackageID    int64
	PackageName  string // joined from packages.name
	Type         string // joined from packages.type
	Distribution string // debian: dist; rpm: group ("" for default); alpine: branch
	Component    string // debian: component; rpm: ""; alpine: repository
	Arch         string
	Version      string
	Filename     string
	Digest       string
	Size         int64
	Metadata     string // JSON-encoded DebMeta / RPMMeta / APKMeta
	Creator      string
	CreatedAt    time.Time
}

const linuxFileSelect = `SELECT f.id, f.package_id, p.name, p.type, f.distribution, f.component, f.arch, f.version, f.filename, f.digest, f.size, f.metadata, f.creator, f.created_at
	FROM pkg_linux_files f JOIN packages p ON p.id=f.package_id`

func scanLinuxFile(sc interface{ Scan(...any) error }) (*LinuxPkgFile, error) {
	var f LinuxPkgFile
	var c int64
	if err := sc.Scan(&f.ID, &f.PackageID, &f.PackageName, &f.Type, &f.Distribution, &f.Component, &f.Arch, &f.Version, &f.Filename, &f.Digest, &f.Size, &f.Metadata, &f.Creator, &c); err != nil {
		return nil, notFound(err)
	}
	f.CreatedAt = time.Unix(c, 0)
	return &f, nil
}

func (s *Store) queryLinuxFiles(ctx context.Context, q string, args ...any) ([]*LinuxPkgFile, error) {
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*LinuxPkgFile
	for rows.Next() {
		f, err := scanLinuxFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) AddLinuxFile(ctx context.Context, f *LinuxPkgFile) error {
	ts := now()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO pkg_linux_files(package_id,distribution,component,arch,version,filename,digest,size,metadata,creator,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		f.PackageID, f.Distribution, f.Component, f.Arch, f.Version, f.Filename, f.Digest, f.Size, f.Metadata, f.Creator, ts)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ErrExists
		}
		return err
	}
	f.ID, _ = res.LastInsertId()
	f.CreatedAt = time.Unix(ts, 0)
	s.TouchPackage(ctx, f.PackageID)
	return nil
}

func (s *Store) UpsertLinuxFile(ctx context.Context, f *LinuxPkgFile) error {
	ts := now()
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO pkg_linux_files(package_id,distribution,component,arch,version,filename,digest,size,metadata,creator,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(package_id,distribution,component,arch,filename) DO UPDATE SET
			version=excluded.version, digest=excluded.digest, size=excluded.size,
			metadata=excluded.metadata, creator=excluded.creator, created_at=excluded.created_at
		RETURNING id`,
		f.PackageID, f.Distribution, f.Component, f.Arch, f.Version, f.Filename, f.Digest, f.Size, f.Metadata, f.Creator, ts).Scan(&f.ID)
	if err != nil {
		return err
	}
	f.CreatedAt = time.Unix(ts, 0)
	s.TouchPackage(ctx, f.PackageID)
	return nil
}

// LinuxFiles lists all files of one Linux package, newest first.
func (s *Store) LinuxFiles(ctx context.Context, pkgID int64) ([]*LinuxPkgFile, error) {
	return s.queryLinuxFiles(ctx, linuxFileSelect+` WHERE f.package_id=? ORDER BY f.created_at DESC, f.version, f.arch, f.filename`, pkgID)
}

// LinuxFilesByOwner lists all files of an owner for a package type and exact distribution/group/branch.
func (s *Store) LinuxFilesByOwnerDist(ctx context.Context, ownerID int64, typ, dist string) ([]*LinuxPkgFile, error) {
	return s.queryLinuxFiles(ctx, linuxFileSelect+` WHERE p.owner_id=? AND p.type=? AND f.distribution=? ORDER BY p.name, f.version, f.arch, f.filename`,
		ownerID, typ, dist)
}

// LinuxFilesByOwnerAlpine lists all Alpine files for an owner in branch/repo/arch.
func (s *Store) LinuxFilesByOwnerAlpine(ctx context.Context, ownerID int64, branch, repo, arch string) ([]*LinuxPkgFile, error) {
	return s.queryLinuxFiles(ctx, linuxFileSelect+` WHERE p.owner_id=? AND p.type=? AND f.distribution=? AND f.component=? AND f.arch=? ORDER BY p.name, f.version, f.filename`,
		ownerID, PkgAlpine, branch, repo, arch)
}

// LinuxFileDeb finds a single .deb file in pool/<dist>/<comp>/<name>/<file>.
func (s *Store) LinuxFileDeb(ctx context.Context, ownerID int64, dist, comp, pkgName, filename string) (*LinuxPkgFile, error) {
	return scanLinuxFile(s.read.QueryRowContext(ctx,
		linuxFileSelect+` WHERE p.owner_id=? AND p.type=? AND p.name=? AND f.distribution=? AND f.component=? AND f.filename=?`,
		ownerID, PkgDebian, pkgName, dist, comp, filename))
}

// LinuxFileRPM finds a single .rpm file in [group/]packages/<arch>/<file>.
func (s *Store) LinuxFileRPM(ctx context.Context, ownerID int64, group, arch, filename string) (*LinuxPkgFile, error) {
	return scanLinuxFile(s.read.QueryRowContext(ctx,
		linuxFileSelect+` WHERE p.owner_id=? AND p.type=? AND f.distribution=? AND f.arch=? AND f.filename=?`,
		ownerID, PkgRPM, group, arch, filename))
}

// LinuxFileAlpine finds a single .apk file in <branch>/<repo>/<arch>/<file>.
func (s *Store) LinuxFileAlpine(ctx context.Context, ownerID int64, branch, repo, arch, filename string) (*LinuxPkgFile, error) {
	return scanLinuxFile(s.read.QueryRowContext(ctx,
		linuxFileSelect+` WHERE p.owner_id=? AND p.type=? AND f.distribution=? AND f.component=? AND f.arch=? AND f.filename=?`,
		ownerID, PkgAlpine, branch, repo, arch, filename))
}

// DeleteLinuxFileByID removes a single Linux package file row.
func (s *Store) DeleteLinuxFileByID(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pkg_linux_files WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteLinuxFiles removes one file (when filename != "") or every file of a version.
func (s *Store) DeleteLinuxFiles(ctx context.Context, pkgID int64, version, filename string) error {
	var res sql.Result
	var err error
	if filename == "" {
		res, err = s.db.ExecContext(ctx, `DELETE FROM pkg_linux_files WHERE package_id=? AND version=?`, pkgID, version)
	} else {
		res, err = s.db.ExecContext(ctx, `DELETE FROM pkg_linux_files WHERE package_id=? AND version=? AND filename=?`, pkgID, version, filename)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
