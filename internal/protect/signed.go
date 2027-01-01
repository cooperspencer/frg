package protect

import (
	"bufio"
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/sigverify"
	_ "modernc.org/sqlite"
)

// Git runs a git command in the repository being changed, with stdin as input.
type Git func(stdin []byte, args ...string) ([]byte, error)

func hookGit(stdin []byte, args ...string) ([]byte, error) {
	c := exec.Command("git", args...)
	c.Env = append(os.Environ(), "GIT_NO_REPLACE_OBJECTS=1")
	c.Stdin = bytes.NewReader(stdin)
	return gitx.Output(c)
}

// signedBatch bounds how many commits are held in memory at once.
const signedBatch = 1000

// CheckSigned refuses a change that brings commits without a verified
// signature to a branch that requires them. The pre-receive hook checks
// pushes with it, and the server the branches it creates itself.
func CheckSigned(rules []Rule, access string, u Update, git Git, loadKeyring func() (*sigverify.Keyring, error)) error {
	return CheckSignedFold(rules, access, u, git, loadKeyring, false)
}

// CheckSignedFold is CheckSigned with optional case-insensitive branch matching.
func CheckSignedFold(rules []Rule, access string, u Update, git Git, loadKeyring func() (*sigverify.Keyring, error), caseFold bool) error {
	branch, ok := strings.CutPrefix(u.Ref, "refs/heads/")
	if !ok || u.New == ZeroSHA {
		return nil
	}
	r, ok := EffectiveFold(rules, branch, caseFold)
	if !ok || !r.RequireSigned || (access == PushAdmin && r.AdminBypass) {
		return nil
	}
	shas, err := listNewCommits(git, rules, u.Old, u.New, caseFold)
	if err != nil {
		return fmt.Errorf("%s is protected: could not inspect pushed commits: %v", branch, err)
	}
	if len(shas) == 0 {
		return nil
	}
	kr, err := loadKeyring()
	if err != nil {
		return fmt.Errorf("%s is protected: could not load signing keys: %v", branch, err)
	}
	for batch := range slices.Chunk(shas, signedBatch) {
		if err := checkCommits(git, branch, batch, kr); err != nil {
			return err
		}
	}
	return nil
}

func checkCommits(git Git, branch string, shas []string, kr *sigverify.Keyring) error {
	raws, err := readRawCommits(git, shas)
	if err != nil {
		return fmt.Errorf("%s is protected: could not read pushed commits: %v", branch, err)
	}
	for _, sha := range shas {
		raw, ok := raws[sha]
		if !ok {
			return fmt.Errorf("%s is protected: could not read commit %s", branch, shortSHA(sha))
		}
		v := sigverify.VerifyRawCommit(raw, kr)
		if !v.Verified {
			if v.Reason == sigverify.ReasonUnsigned {
				return fmt.Errorf("%s is protected: commit %s is not signed (signed commits are required)", branch, shortSHA(sha))
			}
			return fmt.Errorf("%s is protected: commit %s has an unverified signature (%s)", branch, shortSHA(sha), v.HumanReason())
		}
	}
	return nil
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// listNewCommits lists the commits a change brings to a branch that requires
// signatures. For a new branch those are the ones that are neither on the
// default branch nor on another branch that requires signatures: being on any
// other branch or tag says nothing about a commit, anyone may push those.
func listNewCommits(git Git, rules []Rule, oldSHA, newSHA string, caseFold bool) ([]string, error) {
	revs := newSHA + "\n"
	if oldSHA != ZeroSHA && oldSHA != "" {
		revs += "^" + oldSHA + "\n"
	} else {
		// %(HEAD) marks the default branch, which HEAD of a bare repository names
		out, err := git(nil, "for-each-ref", "--format=%(HEAD)%(refname)", "refs/heads")
		if err != nil {
			return nil, err
		}
		for _, l := range strings.Fields(string(out)) {
			ref, isDefault := strings.CutPrefix(l, "*")
			r, ok := EffectiveFold(rules, strings.TrimPrefix(ref, "refs/heads/"), caseFold)
			if isDefault || ok && r.RequireSigned {
				revs += "^" + ref + "\n"
			}
		}
	}
	out, err := git([]byte(revs), "rev-list", "--stdin")
	if err != nil {
		return nil, err
	}
	var shas []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			shas = append(shas, l)
		}
	}
	return shas, nil
}

func readRawCommits(git Git, shas []string) (map[string][]byte, error) {
	var in bytes.Buffer
	for _, s := range shas {
		in.WriteString(s + "\n")
	}
	out, err := git(in.Bytes(), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	res := make(map[string][]byte, len(shas))
	br := bufio.NewReader(bytes.NewReader(out))
	for {
		hdr, err := br.ReadString('\n')
		if err != nil {
			break
		}
		f := strings.Fields(hdr)
		if len(f) != 3 {
			continue
		}
		size, _ := strconv.Atoi(f[2])
		body := make([]byte, size+1)
		if _, err := io.ReadFull(br, body); err != nil {
			break
		}
		if f[1] == "commit" {
			res[f[0]] = body[:size]
		}
	}
	return res, nil
}

func sqliteReadOnlyDSN(dbPath string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(dbPath)
	return "file:" + esc + "?_pragma=query_only(1)&_pragma=busy_timeout(5000)"
}

type pushCredential struct {
	tokenHash, fingerprint string
	wiki, siteAdmin        bool
}

// loadLivePushState re-evaluates repository mirror state, actor suspension,
// live repository access level, and current branch/tag protection rules from
// SQLite right before refs move in pre-receive.
func loadLivePushState(dbPath string, repoID, actorID int64, grantAdmin bool, cred pushCredential) ([]Rule, string, error) {
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(dbPath))
	if err != nil {
		return nil, "", fmt.Errorf("could not open database: %v", err)
	}
	defer db.Close()

	var ownerID int64
	if err := db.QueryRow(`SELECT owner_id FROM repos WHERE id=?`, repoID).Scan(&ownerID); err != nil {
		return nil, "", errors.New("repository no longer exists")
	}
	var mirror int
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM mirrors WHERE repo_id=? AND direction='pull')`, repoID).Scan(&mirror); err != nil {
		return nil, "", fmt.Errorf("could not check whether the repository is a mirror: %v", err)
	} else if mirror != 0 && !cred.wiki {
		return nil, "", errors.New("repository is a read-only pull mirror")
	}

	if actorID <= 0 {
		return nil, "", errors.New("missing pushing account")
	}
	if cred.tokenHash != "" {
		var ok int
		if err := db.QueryRow("SELECT 1 FROM access_tokens WHERE user_id=? AND token_hash=? AND expires_at>?", actorID, cred.tokenHash, time.Now().Unix()).Scan(&ok); err != nil {
			return nil, "", errors.New("push token expired or revoked")
		}
	}
	if cred.fingerprint != "" {
		var ok int
		if err := db.QueryRow("SELECT 1 FROM ssh_keys WHERE user_id=? AND fingerprint=? AND access IN ('','git','full')", actorID, cred.fingerprint).Scan(&ok); err != nil {
			return nil, "", errors.New("push key revoked or read-only")
		}
	}
	access := PushWrite
	var isAdmin, suspended int
	if err := db.QueryRow(`SELECT is_admin, suspended FROM users WHERE id=?`, actorID).Scan(&isAdmin, &suspended); err != nil {
		return nil, "", errors.New("account no longer exists")
	}
	if suspended != 0 {
		return nil, "", errors.New("account is suspended")
	}
	level := 0 // 0=none, 1=read, 2=write, 3=admin
	if (isAdmin != 0 && cred.siteAdmin) || actorID == ownerID {
		level = 3
	} else {
		var orgRole string
		if err := db.QueryRow(`SELECT role FROM org_members WHERE org_id=? AND user_id=?`, ownerID, actorID).Scan(&orgRole); err == nil {
			switch orgRole {
			case "owner":
				level = 3
			case "member":
				if level < 2 {
					level = 2
				}
			}
		}
		var collabRole string
		if err := db.QueryRow(`SELECT role FROM collaborators WHERE repo_id=? AND user_id=?`, repoID, actorID).Scan(&collabRole); err == nil {
			switch collabRole {
			case "admin":
				level = 3
			case "write":
				if level < 2 {
					level = 2
				}
			case "read":
				if level < 1 {
					level = 1
				}
			}
		}
	}
	if level < 2 {
		return nil, "", errors.New("permission denied: repository write access was revoked")
	}
	if level >= 3 && grantAdmin {
		access = PushAdmin
	}

	if cred.wiki {
		return nil, access, nil
	}
	rows, err := db.Query(`SELECT pattern, push, allow_force, allow_delete, approvals, checks, block_changes, admin_bypass, require_signed, merge_result
		FROM branch_protections WHERE repo_id=? ORDER BY pattern`, repoID)
	if err != nil {
		return nil, "", fmt.Errorf("could not load protection rules: %v", err)
	}
	defer rows.Close()
	var rules []Rule
	for rows.Next() {
		var r Rule
		var checks string
		if err := rows.Scan(&r.Pattern, &r.Push, &r.AllowForce, &r.AllowDelete, &r.Approvals, &checks, &r.BlockOnChanges, &r.AdminBypass, &r.RequireSigned, &r.MergeResult); err != nil {
			return nil, "", fmt.Errorf("could not read protection rules: %v", err)
		}
		if checks != "" {
			r.Checks = strings.Split(checks, ",")
		}
		rules = append(rules, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	return rules, access, nil
}

func loadKeyringFromDB(dbPath string) (*sigverify.Keyring, error) {
	if dbPath == "" {
		return sigverify.NewKeyring(nil, nil), nil
	}
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(dbPath))
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var gpgRecs []sigverify.GPGKeyRecord
	rows, err := db.Query(`SELECT k.user_id,u.name,u.email,k.key_id,k.fingerprint,k.subkey_ids,k.emails,k.public_key,k.expires_at
		FROM gpg_keys k JOIN users u ON u.id=k.user_id WHERE u.suspended=0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r sigverify.GPGKeyRecord
		var subIDs, emails string
		var exp int64
		if err := rows.Scan(&r.UserID, &r.Username, &r.UserEmail, &r.KeyID, &r.Fingerprint, &subIDs, &emails, &r.PublicKey, &exp); err != nil {
			return nil, err
		}
		for _, s := range strings.Split(subIDs, ",") {
			if s = strings.TrimSpace(s); s != "" {
				r.SubkeyIDs = append(r.SubkeyIDs, s)
			}
		}
		for _, e := range strings.Split(emails, ",") {
			if e = strings.TrimSpace(e); e != "" {
				r.Emails = append(r.Emails, e)
			}
		}
		if exp > 0 {
			r.ExpiresAt = time.Unix(exp, 0)
		}
		gpgRecs = append(gpgRecs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var sshRecs []sigverify.SSHKeyRecord
	rows, err = db.Query(`SELECT k.user_id,u.name,u.email,k.fingerprint,k.public_key
		FROM ssh_keys k JOIN users u ON u.id=k.user_id WHERE u.suspended=0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r sigverify.SSHKeyRecord
		if err := rows.Scan(&r.UserID, &r.Username, &r.UserEmail, &r.Fingerprint, &r.PublicKey); err != nil {
			return nil, err
		}
		sshRecs = append(sshRecs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return sigverify.NewKeyring(gpgRecs, sshRecs), nil
}
