package forge

import (
	"context"
	"fmt"
	"strings"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/sigverify"
	"github.com/cooperspencer/frg/internal/store"
)

// AddGPGKey parses an ASCII-armored GPG public key and attaches it to u, as u
// or a site admin.
func (f *Forge) AddGPGKey(ctx context.Context, actor, u *store.User, armored string) (*store.GPGKey, error) {
	if err := canAddKeys(actor, u); err != nil {
		return nil, err
	}
	parsed, err := sigverify.ParseGPGKey(armored)
	if err != nil {
		return nil, err
	}
	k, err := f.Store.AddGPGKey(ctx, &store.GPGKey{
		UserID:      u.ID,
		KeyID:       parsed.KeyID,
		Fingerprint: parsed.Fingerprint,
		SubkeyIDs:   parsed.SubkeyIDs,
		Emails:      parsed.Emails,
		PrimaryUID:  parsed.PrimaryUID,
		PublicKey:   parsed.PublicKey,
		ExpiresAt:   parsed.ExpiresAt,
	})
	if err != nil {
		return nil, err
	}
	f.AuditEvent(ctx, actor, "gpg_key.add", u.Name, "ok", "", "fingerprint="+k.Fingerprint)
	return k, nil
}

// GPGKeys lists a user's registered GPG keys.
func (f *Forge) GPGKeys(ctx context.Context, userID int64) ([]store.GPGKey, error) {
	return f.Store.GPGKeys(ctx, userID)
}

// DeleteGPGKey removes one of u's GPG keys.
func (f *Forge) DeleteGPGKey(ctx context.Context, u *store.User, keyID int64) error {
	if u == nil || u.Suspended || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return ErrForbidden
	}
	if err := f.Store.DeleteGPGKey(ctx, u.ID, keyID); err != nil {
		return err
	}
	f.AuditEvent(ctx, u, "gpg_key.delete", u.Name, "ok", "", fmt.Sprintf("key_id=%d", keyID))
	return nil
}

// LoadKeyring builds a verification keyring from all registered GPG and SSH keys,
// caching the parsed keyring until signing keys or user identities change.
func (f *Forge) LoadKeyring(ctx context.Context) (*sigverify.Keyring, error) {
	gen := f.Store.KeyringGen()
	f.keyringMu.RLock()
	if f.keyring != nil && f.keyringGen == gen {
		kr := f.keyring
		f.keyringMu.RUnlock()
		return kr, nil
	}
	f.keyringMu.RUnlock()

	gpgKeys, err := f.Store.AllGPGKeys(ctx)
	if err != nil {
		return nil, err
	}
	sshKeys, err := f.Store.AllSSHKeysWithUser(ctx)
	if err != nil {
		return nil, err
	}
	gpgRecs := make([]sigverify.GPGKeyRecord, len(gpgKeys))
	for i, k := range gpgKeys {
		gpgRecs[i] = sigverify.GPGKeyRecord{
			UserID:      k.UserID,
			Username:    k.Username,
			UserEmail:   k.UserEmail,
			KeyID:       k.KeyID,
			Fingerprint: k.Fingerprint,
			SubkeyIDs:   k.SubkeyIDs,
			Emails:      k.Emails,
			PublicKey:   k.PublicKey,
			ExpiresAt:   k.ExpiresAt,
		}
	}
	sshRecs := make([]sigverify.SSHKeyRecord, len(sshKeys))
	for i, k := range sshKeys {
		sshRecs[i] = sigverify.SSHKeyRecord{
			UserID:      k.UserID,
			Username:    k.Username,
			UserEmail:   k.UserEmail,
			Fingerprint: k.Fingerprint,
			PublicKey:   k.PublicKey,
		}
	}
	kr := sigverify.NewKeyring(gpgRecs, sshRecs)
	f.keyringMu.Lock()
	f.keyring = kr
	f.keyringGen = gen
	f.keyringMu.Unlock()
	return kr, nil
}

// VerifyCommits populates Verification and Account on every commit in cs, loading the
// keyring once only if at least one commit carries a signature.
func (f *Forge) VerifyCommits(ctx context.Context, cs []gitx.Commit) {
	if len(cs) == 0 {
		return
	}
	hasSigned := false
	for i := range cs {
		if cs[i].Sig.Signature != "" {
			hasSigned = true
			break
		}
	}
	var kr *sigverify.Keyring
	if hasSigned {
		var err error
		kr, err = f.LoadKeyring(ctx)
		if err != nil {
			f.Log.Warn().Err(err).Msg("loading signing keyring")
		}
	}
	for i := range cs {
		v := sigverify.VerifyCommitSig(cs[i].Sig, kr)
		cs[i].Verification = &v
	}
	f.nameAuthors(ctx, cs)
}

// VerifyCommit populates Verification and Account on a single commit.
func (f *Forge) VerifyCommit(ctx context.Context, c *gitx.Commit) {
	if c == nil {
		return
	}
	var kr *sigverify.Keyring
	if c.Sig.Signature != "" {
		var err error
		kr, err = f.LoadKeyring(ctx)
		if err != nil {
			f.Log.Warn().Err(err).Msg("loading signing keyring")
		}
	}
	v := sigverify.VerifyCommitSig(c.Sig, kr)
	c.Verification = &v
	c.Account = f.authorAccount(ctx, c)
}

// nameAuthors finds the accounts of the commits' authors.
func (f *Forge) nameAuthors(ctx context.Context, cs []gitx.Commit) {
	known := map[string]string{}
	for i := range cs {
		c := &cs[i]
		if signedByAuthor(c) {
			c.Account = c.Verification.Signer
			continue
		}
		acc, ok := known[c.AuthorEmail]
		if !ok {
			acc = f.accountByEmail(ctx, c.AuthorEmail)
			known[c.AuthorEmail] = acc
		}
		c.Account = acc
	}
}

func (f *Forge) authorAccount(ctx context.Context, c *gitx.Commit) string {
	if signedByAuthor(c) {
		return c.Verification.Signer
	}
	return f.accountByEmail(ctx, c.AuthorEmail)
}

// signedByAuthor: a verified signature is the committer's, which says who the
// author is only if they are the same person.
func signedByAuthor(c *gitx.Commit) bool {
	return c.Verification != nil && c.Verification.Verified && strings.EqualFold(c.Sig.AuthorEmail, c.Sig.CommitterEmail)
}

// accountByEmail also knows the addresses that signature makes up for users
// who haven't set one.
func (f *Forge) accountByEmail(ctx context.Context, email string) string {
	if acc := f.Store.AccountByEmail(ctx, email); acc != "" {
		return acc
	}
	name, host, ok := strings.Cut(email, "@")
	if !ok || name == "" || !strings.EqualFold(host, f.mailHost()) {
		return ""
	}
	if u, err := f.Store.UserByName(ctx, name); err == nil && !u.IsOrg && u.Email == "" {
		return u.Name
	}
	return ""
}

// mailHost is the domain of made-up addresses.
func (f *Forge) mailHost() string { return strings.Split(f.Cfg.SSH.PublicAddr, ":")[0] }
