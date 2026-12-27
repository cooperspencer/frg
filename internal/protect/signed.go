package protect

import (
	"bufio"
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/sigverify"
	_ "modernc.org/sqlite"
)

// Git runs a git command in the repository being changed, with stdin as input.
type Git func(stdin []byte, args ...string) ([]byte, error)

func hookGit(stdin []byte, args ...string) ([]byte, error) {
	c := exec.Command("git", args...)
	c.Stdin = bytes.NewReader(stdin)
	return c.Output()
}

// signedBatch bounds how many commits are held in memory at once.
const signedBatch = 1000

// CheckSigned refuses a change that brings commits without a verified
// signature to a branch that requires them. The pre-receive hook checks
// pushes with it, and the server the branches it creates itself.
func CheckSigned(rules []Rule, access string, u Update, git Git, loadKeyring func() (*sigverify.Keyring, error)) error {
	branch, ok := strings.CutPrefix(u.Ref, "refs/heads/")
	if !ok || u.New == ZeroSHA {
		return nil
	}
	r, ok := Effective(rules, branch)
	if !ok || !r.RequireSigned || (access == PushAdmin && r.AdminBypass) {
		return nil
	}
	shas, err := listNewCommits(git, rules, u.Old, u.New)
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
func listNewCommits(git Git, rules []Rule, oldSHA, newSHA string) ([]string, error) {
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
			r, ok := Effective(rules, strings.TrimPrefix(ref, "refs/heads/"))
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

func loadKeyringFromDB(dbPath string) (*sigverify.Keyring, error) {
	if dbPath == "" {
		return sigverify.NewKeyring(nil, nil), nil
	}
	dsn := fmt.Sprintf("file:%s?_pragma=query_only(1)&_pragma=busy_timeout(5000)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var gpgRecs []sigverify.GPGKeyRecord
	rows, err := db.Query(`SELECT k.user_id,u.name,u.email,k.key_id,k.fingerprint,k.subkey_ids,k.emails,k.public_key,k.expires_at
		FROM gpg_keys k JOIN users u ON u.id=k.user_id`)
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
		FROM ssh_keys k JOIN users u ON u.id=k.user_id`)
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
