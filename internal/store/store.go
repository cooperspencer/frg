// Package store persists forge metadata in SQLite. Git objects themselves
// live in plain bare repositories on disk; this package never touches them.
package store

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cooperspencer/frg/internal/filelock"
	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

// Store has one connection for writing and some for reading. SQLite has one
// writer at a time anyway, so a single connection avoids waiting for locks; in
// WAL mode, readers and the writer don't wait for each other.
//
// A read sees everything that was committed before it started. It doesn't see
// the changes of a transaction in progress: inside one, use the transaction.
// To write something that depends on a read, do both in a transaction of db.
type Store struct {
	db        *writer
	read      *sql.DB // can't write
	schemaVer int     // schema version currently open (for backward-compatible migration tests)

	// OnNotify is an optional hook called after RecordChangeEvent commits a new
	// event (used by optional outbound email notifications). Nil when unused.
	OnNotify func(ev Event, recipients []EmailRecipient)

	avatarVerMu sync.RWMutex
	avatarVer   map[string]string // bounded name -> avatar version cache
	keyringGen  atomic.Uint64     // incremented when GPG/SSH keys or user identities change
}

// KeyringGen returns a monotonically increasing generation counter that bumps
// whenever signing keys or user identities (name/email/deletion) change.
func (s *Store) KeyringGen() uint64 { return s.keyringGen.Load() }

func (s *Store) bumpKeyring() { s.keyringGen.Add(1) }

func (s *Store) clearAvatarCache() {
	s.avatarVerMu.Lock()
	clear(s.avatarVer)
	s.avatarVerMu.Unlock()
}

// pragmas are for every connection to the database.
const pragmas = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)"

// sqliteURI builds a safe SQLite file: URI, escaping characters that would
// otherwise truncate or inject URI query parameters (?, #, %).
func sqliteURI(path, query string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	return "file:" + esc + "?" + query
}

// Open opens a database, and creates or upgrades it if necessary.
func Open(path string) (*Store, error) { return open(path, (*Store).migrate) }

func open(path string, prepare func(*Store, string) error) (*Store, error) {
	// Transactions take the write lock at once. Otherwise one that reads first
	// fails if another process, such as frg admin, writes in between.
	db, err := sql.Open(driverName, sqliteURI(path, pragmas+"&_pragma=journal_mode(WAL)&_pragma=secure_delete(1)&_txlock=immediate"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: &writer{DB: db, wal: path + "-wal"}}
	if err := prepare(s, path); err != nil {
		db.Close()
		return nil, err
	}
	// Strip world-readable bits from newly created database and WAL/SHM files
	// when DataDir relies on a permissive umask (preserving owner/group mode).
	if path != "" && path != ":memory:" {
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if fi, statErr := os.Stat(p); statErr == nil && fi.Mode().Perm()&0o007 != 0 {
				_ = os.Chmod(p, fi.Mode().Perm()&0o660)
			}
		}
	}
	if s.read, err = sql.Open(driverName, sqliteURI(path, pragmas+"&_pragma=query_only(1)")); err != nil {
		db.Close()
		return nil, err
	}
	s.read.SetMaxOpenConns(maxReaders)
	s.read.SetMaxIdleConns(maxReaders)
	s.read.SetConnMaxIdleTime(time.Minute)
	return s, nil
}

// maxReaders: more aren't faster, not even with many processors, and with 8
// small reads got slower (BenchmarkReads).
const maxReaders = 4

// driverName is changed by tests.
var driverName = "sqlite"

func (s *Store) Close() error {
	var rerr error
	if s.read != nil {
		rerr = s.read.Close()
	}
	if s.db != nil {
		// Best-effort WAL checkpoint on clean shutdown so the main DB file is
		// self-contained and WAL files do not linger on disk.
		s.db.mu.Lock()
		_, _ = s.db.DB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		s.db.mu.Unlock()
		return errors.Join(rerr, s.db.Close())
	}
	return rerr
}

// readMigrationVersion rejects damaged histories even if the last version
// happens to match this binary. Migrations are numbered consecutively from 1.
func (s *Store) readMigrationVersion(version *int) error {
	var count, first int
	if err := s.db.QueryRow("SELECT COUNT(*), COALESCE(MIN(version),1), COALESCE(MAX(version),0) FROM schema_migrations").Scan(&count, &first, version); err != nil {
		return err
	}
	if first != 1 || count != *version {
		return errors.New("inconsistent migration history")
	}
	return nil
}

func (s *Store) migrate(path string) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("migrate: %w", err)
		}
	}()
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	var cur int
	if err := s.readMigrationVersion(&cur); err != nil {
		return err
	}
	if cur > len(migrations) {
		return fmt.Errorf("%s has schema version %d, but this version of frg only knows %d: it was used by a newer frg. Start that one again, or restore a copy from before the upgrade", path, cur, len(migrations))
	}
	if cur == len(migrations) {
		s.schemaVer = len(migrations)
		return nil
	}
	// Serialize concurrent startups / admin processes so two processes never
	// race on schema_migrations or the pre-upgrade backup file. Remove the
	// lock file before closing; filelock.Lock verifies os.SameFile against races.
	if path != "" && path != ":memory:" {
		if dir := filepath.Dir(path); dir != "" {
			if _, statErr := os.Stat(dir); statErr == nil {
				lockPath := path + ".migrate.lock"
				deadline := time.Now().Add(30 * time.Second)
				for {
					if lf, oerr := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY, 0o600); oerr == nil {
						_ = lf.Close()
					}
					lk, lerr := filelock.Lock(lockPath)
					if lerr == nil {
						defer func() {
							_ = os.Remove(lockPath)
							_ = lk.Close()
						}()
						break
					}
					if !errors.Is(lerr, filelock.ErrLocked) && !errors.Is(lerr, os.ErrNotExist) || time.Now().After(deadline) {
						return fmt.Errorf("acquiring migration lock: %w", lerr)
					}
					time.Sleep(50 * time.Millisecond)
				}
				// Re-read schema version under the lock.
				if err := s.readMigrationVersion(&cur); err != nil {
					return err
				}
				if cur > len(migrations) {
					return fmt.Errorf("%s has schema version %d, but this version of frg only knows %d: it was used by a newer frg. Start that one again, or restore a copy from before the upgrade", path, cur, len(migrations))
				}
				if cur == len(migrations) {
					s.schemaVer = len(migrations)
					return nil
				}
			}
		}
	}
	if cur > 0 {
		saved, cerr := s.saveCopy(path, cur)
		if cerr != nil {
			return fmt.Errorf("copying the database before upgrading it (nothing was changed): %w", cerr)
		}
		defer func() {
			if err != nil {
				err = fmt.Errorf("%w (the database from before the upgrade is in %s)", err, saved)
			}
		}()
	}
	if _, err := s.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer s.db.Exec(`PRAGMA foreign_keys = ON`)
	for i := cur; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		// Re-check inside transaction in case another process migrated while we waited.
		var txCur int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&txCur); err != nil {
			tx.Rollback()
			return err
		}
		if txCur >= i+1 {
			tx.Rollback()
			continue
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version) VALUES (?)`, i+1); err != nil {
			tx.Rollback()
			return err
		}
		if cur == 0 && i+1 == settingsVersion {
			if err := saveInstallDefaults(tx); err != nil {
				tx.Rollback()
				return err
			}
		}
		if cur > 0 && i+1 == closesVersion {
			if err := findCloses(tx); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %d: %w", i+1, err)
			}
		}
		// Validate foreign keys BEFORE committing so a broken migration rolls
		// back cleanly instead of recording schema_migrations permanently.
		// On a brand-new empty database (cur == 0), validate once on the final
		// migration to avoid repeating empty-table scans on every step.
		if cur > 0 || i == len(migrations)-1 {
			if err := validateFKsTx(tx); err != nil {
				tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
		return err
	}
	s.schemaVer = len(migrations)
	return nil
}

// saveCopy writes a consistent copy of the database next to it, readable by
// the same owner/group (never world-readable), and returns its path.
func (s *Store) saveCopy(path string, version int) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	dst := fmt.Sprintf("%s.schema-%d.bak", path, version)
	tmp := dst + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp) // gone already if all went well
	defer f.Close()
	if err := f.Chmod(fi.Mode().Perm() & 0o660); err != nil {
		return "", err
	}
	// VACUUM INTO accepts an existing file if it is empty
	if _, err := s.db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return dst, os.Rename(tmp, dst)
}

func now() int64 { return time.Now().Unix() }

// RandomToken returns a URL-safe random secret and its storage hash.
func RandomToken(prefix string) (token, hash string) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	token = prefix + hex.EncodeToString(b)
	return token, HashToken(token)
}

func HashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ------------------------------------------------------------------ users

type User struct {
	ID                 int64
	Name               string
	FullName           string
	Email              string
	EmailNotifications bool
	IsAdmin            bool
	IsOrg              bool
	Suspended          bool
	SuspendedAt        time.Time
	CreatedAt          time.Time
	// Grant limits what this user may do when they authenticated with an
	// access token; nil (SSH, the TUI) means the user's own permissions.
	Grant *Grant
	// Kept private so user responses never serialize credential identifiers.
	pushTokenHash      string
	tokenExpires       time.Time
	pushKeyFingerprint string
}

// TokenExpiry bounds long-lived sessions authorized by a personal token.
func (u *User) TokenExpiry() time.Time { return u.tokenExpires }

// PushCredential identifies the credential to recheck in pre-receive.
func (u *User) PushCredential() (string, string) { return u.pushTokenHash, u.pushKeyFingerprint }

const (
	userCols             = `id, name, full_name, email, email_notifications, is_admin, is_org, suspended, suspended_at, created_at`
	userColsPreSuspended = `id, name, full_name, email, email_notifications, is_admin, is_org, 0, 0, created_at`
	userColsLegacy       = `id, name, full_name, email, 0, is_admin, is_org, 0, 0, created_at`
)

func (s *Store) userSelectCols() string {
	if s.schemaVer > 0 && s.schemaVer < 39 {
		return userColsLegacy
	}
	if s.schemaVer > 0 && s.schemaVer < 49 {
		return userColsPreSuspended
	}
	return userCols
}

// Authentication queries read the credential and its user's current roles
// in the same SQLite snapshot, with credential fields after the user columns.
const authUserCols = `u.id,u.name,u.full_name,u.email,u.email_notifications,u.is_admin,u.is_org,u.suspended,u.suspended_at,u.created_at`

func scanUser(sc interface{ Scan(...any) error }, extra ...any) (*User, error) {
	var u User
	var ts, suspAt int64
	fields := []any{&u.ID, &u.Name, &u.FullName, &u.Email, &u.EmailNotifications, &u.IsAdmin, &u.IsOrg, &u.Suspended, &suspAt, &ts}
	if err := sc.Scan(append(fields, extra...)...); err != nil {
		return nil, notFound(err)
	}
	if suspAt > 0 {
		u.SuspendedAt = time.Unix(suspAt, 0)
	}
	u.CreatedAt = time.Unix(ts, 0)
	return &u, nil
}

// reservedNames collide with top-level HTTP paths (/v2/ is the container
// registry, /api/ the REST API and package endpoints).
var reservedNames = map[string]bool{"v2": true, "api": true, "healthz": true, "readyz": true}

// ValidUserName checks a user or organization name.
func ValidUserName(name string) error {
	if err := ValidName(name); err != nil {
		return err
	}
	if reservedNames[strings.ToLower(name)] {
		return fmt.Errorf("name %q is reserved", name)
	}
	return nil
}

func (s *Store) CreateUser(ctx context.Context, name string, admin, org bool) (*User, error) {
	if err := ValidUserName(name); err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO users(name, is_admin, is_org, created_at) VALUES (?,?,?,?)`, name, b2i(admin), b2i(org), now())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("name %q is taken", name)
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.UserByID(ctx, id)
}

// RegisterUser atomically checks user count, creates the user (making the very
// first non-org user a site admin), and attaches their initial SSH key in one
// transaction so concurrent signups cannot race for admin or bypass
// allowRegistration.
func (s *Store) RegisterUser(ctx context.Context, name string, keys []SSHKey, allowRegistration, allowFirstAdmin bool) (*User, error) {
	if len(keys) == 0 {
		return nil, errors.New("SSH key required")
	}
	if err := ValidUserName(name); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE is_org=0`).Scan(&n); err != nil {
		return nil, err
	}
	if n == 0 && !allowFirstAdmin {
		return nil, errors.New("initial administrator must be provisioned locally")
	}
	if !allowRegistration && n > 0 {
		return nil, fmt.Errorf("registration is disabled; ask an administrator to add your key")
	}
	ts := now()
	res, err := tx.ExecContext(ctx, `INSERT INTO users(name, is_admin, is_org, created_at) VALUES (?,?,0,?)`, name, b2i(n == 0), ts)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("name %q is taken", name)
		}
		return nil, err
	}
	uid, _ := res.LastInsertId()
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, `INSERT INTO ssh_keys(user_id, title, fingerprint, public_key, created_at) VALUES (?,?,?,?,?)`,
			uid, key.Title, key.Fingerprint, key.PublicKey, ts); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return nil, fmt.Errorf("key is already registered")
			}
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.UserByID(ctx, uid)
}

func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.read.QueryRowContext(ctx, `SELECT `+s.userSelectCols()+` FROM users WHERE id=?`, id))
}

func (s *Store) UserByName(ctx context.Context, name string) (*User, error) {
	return scanUser(s.read.QueryRowContext(ctx, `SELECT `+s.userSelectCols()+` FROM users WHERE name=?`, name))
}

func (s *Store) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+s.userSelectCols()+` FROM users ORDER BY is_org, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) SetProfile(ctx context.Context, userID int64, fullName, email string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET full_name=?, email=? WHERE id=?`, fullName, email, userID)
	if err == nil {
		s.bumpKeyring()
	}
	return err
}

func (s *Store) SetEmailNotifications(ctx context.Context, userID int64, on bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET email_notifications=? WHERE id=?`, b2i(on), userID)
	return err
}

// SetAdmin makes a user a site admin or takes that away, but not from the
// last active (non-suspended) one.
func (s *Store) SetAdmin(ctx context.Context, userID int64, on bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET is_admin=?1 WHERE id=?2
		AND (?1=1 OR is_org=1 OR EXISTS (SELECT 1 FROM users WHERE is_admin=1 AND is_org=0 AND suspended=0 AND id<>?2))`, b2i(on), userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("there has to be another site admin")
	}
	if !on {
		return s.PruneWatches(ctx, 0, userID)
	}
	return nil
}

// AccountByEmail is the name of the user with an email address. Addresses are
// not verified, so one that several users claim belongs to none of them.
func (s *Store) AccountByEmail(ctx context.Context, email string) string {
	if email = strings.TrimSpace(email); email == "" {
		return ""
	}
	rows, err := s.read.QueryContext(ctx, `SELECT name FROM users WHERE is_org=0 AND email<>'' AND lower(trim(email))=lower(?) LIMIT 2`, email)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) != nil {
			return ""
		}
		names = append(names, n)
	}
	if len(names) != 1 || rows.Err() != nil {
		return ""
	}
	return names[0]
}

// UserTheme is the TUI theme the user picked, "" for the server's default.
func (s *Store) UserTheme(ctx context.Context, id int64) string {
	var t string
	s.read.QueryRowContext(ctx, `SELECT theme FROM users WHERE id=?`, id).Scan(&t)
	return t
}

// SetUserTheme remembers the user's TUI theme ("" = the server's default).
func (s *Store) SetUserTheme(ctx context.Context, id int64, theme string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET theme=? WHERE id=?`, theme, id)
	return err
}

// RenameUser changes a user's or organization's name. Everything else refers
// to users by ID; the caller moves the repository directory.
func (s *Store) RenameUser(ctx context.Context, id int64, name string) error {
	if err := ValidUserName(name); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE users SET name=? WHERE id=?`, name, id)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("name %q is taken", name)
	}
	if err == nil {
		s.clearAvatarCache()
		s.bumpKeyring()
	}
	return err
}

func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id=?`, id)
	if err == nil {
		s.clearAvatarCache()
		s.bumpKeyring()
	}
	return err
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE is_org=0`).Scan(&n)
	return n, err
}

// ValidName restricts user, org and repo names to a filesystem- and URL-safe set.
func ValidName(n string) error {
	if n == "" || len(n) > 64 {
		return fmt.Errorf("name must be 1-64 characters")
	}
	if n[0] == '.' || n[0] == '-' || strings.HasSuffix(n, ".git") || strings.HasSuffix(strings.ToLower(n), ".wiki") {
		return fmt.Errorf("invalid name %q", n)
	}
	for _, r := range n {
		ok := r == '-' || r == '_' || r == '.' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return fmt.Errorf("invalid character %q in name", r)
		}
	}
	return nil
}

// ------------------------------------------------------------------ orgs

type OrgMember struct {
	User *User
	Role string
}

func (s *Store) SetOrgMember(ctx context.Context, orgID, userID int64, role string) error {
	if role != "owner" && role != "member" {
		return fmt.Errorf("role must be owner or member")
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO org_members(org_id,user_id,role) VALUES (?,?,?)
		ON CONFLICT(org_id,user_id) DO UPDATE SET role=excluded.role WHERE excluded.role='owner' OR role='member' OR `+otherOwnerSQL, orgID, userID, role)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errLastOwner
	}
	return nil
}

var errLastOwner = errors.New("an organization needs an owner: make someone else one first")

// otherOwnerSQL: the organization has an owner besides this member.
const otherOwnerSQL = `EXISTS (SELECT 1 FROM org_members o WHERE o.org_id=org_members.org_id AND o.role='owner' AND o.user_id<>org_members.user_id)`

// RemoveOrgMember refuses to remove the last owner. Someone who isn't a member
// is no error.
func (s *Store) RemoveOrgMember(ctx context.Context, orgID, userID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM org_members WHERE org_id=? AND user_id=? AND (role='member' OR `+otherOwnerSQL+`)`, orgID, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if role, err := s.OrgRole(ctx, orgID, userID); err != nil || role != "" {
			return cmp.Or(err, errLastOwner)
		}
	}
	return s.PruneWatches(ctx, 0, userID)
}

func (s *Store) OrgRole(ctx context.Context, orgID, userID int64) (string, error) {
	var role string
	err := s.read.QueryRowContext(ctx, `SELECT role FROM org_members WHERE org_id=? AND user_id=?`, orgID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

// OrgMembership is an organization and a user's role in it.
type OrgMembership struct {
	Org  *User
	Role string // owner | member
}

// UserOrgs lists the organizations userID belongs to.
func (s *Store) UserOrgs(ctx context.Context, userID int64) ([]OrgMembership, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT u.id, u.name, u.full_name, u.email, u.email_notifications, u.is_admin, u.is_org, u.created_at, m.role
		FROM org_members m JOIN users u ON u.id=m.org_id WHERE m.user_id=? ORDER BY u.name`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrgMembership
	for rows.Next() {
		var u User
		var ts int64
		var m OrgMembership
		if err := rows.Scan(&u.ID, &u.Name, &u.FullName, &u.Email, &u.EmailNotifications, &u.IsAdmin, &u.IsOrg, &ts, &m.Role); err != nil {
			return nil, err
		}
		u.CreatedAt = time.Unix(ts, 0)
		m.Org = &u
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) OrgMembers(ctx context.Context, orgID int64) ([]OrgMember, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT u.id, u.name, u.full_name, u.email, u.email_notifications, u.is_admin, u.is_org, u.created_at, m.role
		FROM org_members m JOIN users u ON u.id=m.user_id WHERE m.org_id=? ORDER BY u.name`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrgMember
	for rows.Next() {
		var u User
		var ts int64
		var m OrgMember
		if err := rows.Scan(&u.ID, &u.Name, &u.FullName, &u.Email, &u.EmailNotifications, &u.IsAdmin, &u.IsOrg, &ts, &m.Role); err != nil {
			return nil, err
		}
		u.CreatedAt = time.Unix(ts, 0)
		m.User = &u
		out = append(out, m)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ keys

// SSH key access modes.
const (
	KeyAccessFull    = "full"     // TUI, CLI, git pull & push
	KeyAccessGit     = "git"      // git pull & push only (no TUI or CLI)
	KeyAccessGitRead = "git-read" // git pull/clone only (no push, TUI or CLI)
)

// NormalizeKeyAccess validates and normalizes an SSH key access mode.
func NormalizeKeyAccess(access string) (string, error) {
	access = strings.ToLower(strings.TrimSpace(access))
	switch access {
	case "", KeyAccessFull:
		return KeyAccessFull, nil
	case KeyAccessGit, KeyAccessGitRead:
		return access, nil
	default:
		return "", fmt.Errorf("invalid key access %q: use full, git-read, or git", access)
	}
}

type SSHKey struct {
	ID          int64
	UserID      int64
	Title       string
	Fingerprint string
	PublicKey   string
	Access      string
	CreatedAt   time.Time
}

func (k *SSHKey) AllowsTUI() bool     { return k.Access == "" || k.Access == KeyAccessFull }
func (k *SSHKey) AllowsCLI() bool     { return k.Access == "" || k.Access == KeyAccessFull }
func (k *SSHKey) AllowsGitRead() bool { return true }
func (k *SSHKey) AllowsGitWrite() bool {
	return k.Access == "" || k.Access == KeyAccessFull || k.Access == KeyAccessGit
}

func (s *Store) AddSSHKey(ctx context.Context, userID int64, title, fingerprint, pub string) error {
	return s.AddSSHKeyWithAccess(ctx, userID, title, fingerprint, pub, KeyAccessFull)
}

func (s *Store) AddSSHKeyWithAccess(ctx context.Context, userID int64, title, fingerprint, pub, access string) error {
	access, err := NormalizeKeyAccess(access)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO ssh_keys(user_id,title,fingerprint,public_key,access,created_at) VALUES (?,?,?,?,?,?)`,
		userID, title, fingerprint, pub, access, now())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("key is already registered")
	}
	if err == nil {
		s.bumpKeyring()
	}
	return err
}

// ChangeOwnKey changes access or, for an empty access string, deletes a key.
// Self-service changes must preserve a way to sign in.
func (s *Store) ChangeOwnKey(ctx context.Context, userID, keyID int64, access string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var full bool
	var others, otherFull int
	err = tx.QueryRowContext(ctx, `SELECT access IN ('','full'),
 (SELECT count(*) FROM ssh_keys WHERE user_id=k.user_id AND id<>k.id),
 (SELECT count(*) FROM ssh_keys WHERE user_id=k.user_id AND id<>k.id AND access IN ('','full'))
 FROM ssh_keys k WHERE user_id=? AND id=?`, userID, keyID).Scan(&full, &others, &otherFull)
	if err != nil {
		return notFound(err)
	}
	if access == "" && others == 0 {
		return errors.New("refusing to remove your last key")
	}
	if access != KeyAccessFull && full && otherFull == 0 {
		return errors.New("refusing to change your last full-access key")
	}
	if access == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM ssh_keys WHERE id=? AND user_id=?`, keyID, userID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE ssh_keys SET access=? WHERE id=? AND user_id=?`, access, keyID, userID)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.bumpKeyring()
	return nil
}

func (s *Store) SetSSHKeyAccess(ctx context.Context, userID, keyID int64, access string) error {
	access, err := NormalizeKeyAccess(access)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE ssh_keys SET access=? WHERE id=? AND user_id=?`, access, keyID, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteSSHKey(ctx context.Context, userID, keyID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM ssh_keys WHERE id=? AND user_id=?`, keyID, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.bumpKeyring()
	return nil
}

func (s *Store) SSHKeys(ctx context.Context, userID int64) ([]SSHKey, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id,user_id,title,fingerprint,public_key,access,created_at FROM ssh_keys WHERE user_id=? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SSHKey
	for rows.Next() {
		var k SSHKey
		var ts int64
		if err := rows.Scan(&k.ID, &k.UserID, &k.Title, &k.Fingerprint, &k.PublicKey, &k.Access, &ts); err != nil {
			return nil, err
		}
		k.CreatedAt = time.Unix(ts, 0)
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) UserByFingerprint(ctx context.Context, fp string) (*User, error) {
	u, _, err := s.UserAndKeyByFingerprint(ctx, fp)
	return u, err
}

func (s *Store) UserAndKeyByFingerprint(ctx context.Context, fp string) (*User, *SSHKey, error) {
	var k SSHKey
	var kts int64
	u, err := scanUser(s.read.QueryRowContext(ctx, `SELECT `+authUserCols+`,
		k.id, k.user_id, k.title, k.fingerprint, k.public_key, k.access, k.created_at
		FROM users u JOIN ssh_keys k ON k.user_id=u.id WHERE k.fingerprint=?`, fp),
		&k.ID, &k.UserID, &k.Title, &k.Fingerprint, &k.PublicKey, &k.Access, &kts)
	if err != nil {
		return nil, nil, err
	}
	if u.Suspended || u.IsOrg {
		return nil, nil, ErrAccountSuspended
	}
	u.pushKeyFingerprint = k.Fingerprint
	k.CreatedAt = time.Unix(kts, 0)
	return u, &k, nil
}

// Compact rewrites the database file and truncates the WAL so that deleted or
// overwritten content (e.g. plaintext secrets after encryption) no longer
// lingers in free pages.
func (s *Store) Compact(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}
