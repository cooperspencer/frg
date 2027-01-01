package store

import (
	"context"
	"errors"
	"time"
)

// PkgVersion is a version of a package.
type PkgVersion struct {
	PackageID int64
	Version   string
}

// ReleaseFile is a file of a package version that a release lists.
type ReleaseFile struct {
	PkgFile
	ReleaseID int64
	Package   *Package
}

// PublishRelease creates the release of a tag, unless there is one, and adds
// versions to the packages whose files it lists. It reports whether it created
// the release; an existing one keeps its title and notes.
func (s *Store) PublishRelease(ctx context.Context, repoID, authorID int64, tag, title, notes string, versions []PkgVersion) (created bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if title == "" {
		title = tag
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO releases(repo_id,tag,title,notes,author_id,created_at) VALUES (?,?,?,?,?,?)
		ON CONFLICT(repo_id,tag) DO NOTHING`, repoID, tag, title, notes, orNull(authorID), now())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	for _, v := range versions {
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_packages(release_id,package_id,version)
			SELECT id, ?, ? FROM releases WHERE repo_id=? AND tag=? ON CONFLICT DO NOTHING`, v.PackageID, v.Version, repoID, tag); err != nil {
			return false, err
		}
	}
	return n > 0, tx.Commit()
}

// UpdateRelease changes the title and notes of a release.
func (s *Store) UpdateRelease(ctx context.Context, repoID int64, tag, title, notes string) error {
	if title == "" {
		title = tag
	}
	res, err := s.db.ExecContext(ctx, `UPDATE releases SET title=?, notes=? WHERE repo_id=? AND tag=?`, title, notes, repoID, tag)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Release finds the release of a tag.
func (s *Store) Release(ctx context.Context, repoID int64, tag string) (*Release, error) {
	rs, err := s.releases(ctx, `r.repo_id=? AND r.tag=?`, repoID, tag)
	if err != nil {
		return nil, err
	}
	if len(rs) == 0 {
		return nil, ErrNotFound
	}
	return rs[0], nil
}

// ReleaseFiles lists the files of a repository's releases, of all of them or
// of that of one tag.
func (s *Store) ReleaseFiles(ctx context.Context, repoID int64, tag string) ([]*ReleaseFile, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT l.release_id, f.version, f.filename, f.digest, f.size, f.creator, f.created_at, f.package_id
		FROM releases r JOIN release_packages l ON l.release_id=r.id
		JOIN pkg_files f ON f.package_id=l.package_id AND f.version=l.version
		WHERE r.repo_id=? AND (?='' OR r.tag=?) ORDER BY l.release_id, f.filename, f.package_id`, repoID, tag, tag)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ReleaseFile
	for rows.Next() {
		var f ReleaseFile
		var at int64
		if err := rows.Scan(&f.ReleaseID, &f.Version, &f.Filename, &f.Digest, &f.Size, &f.Creator, &at, &f.PackageID); err != nil {
			return nil, err
		}
		f.CreatedAt = time.Unix(at, 0)
		out = append(out, &f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pkgs := map[int64]*Package{}
	for _, f := range out {
		p, ok := pkgs[f.PackageID]
		if !ok {
			if p, err = s.PackageByID(ctx, f.PackageID); err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			pkgs[f.PackageID] = p
		}
		f.Package = p
	}
	return out, nil
}
