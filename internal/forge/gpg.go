package forge

import (
	"context"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/sigverify"
	"github.com/cooperspencer/frg/internal/store"
)

// AddGPGKey parses an ASCII-armored GPG public key and attaches it to u.
func (f *Forge) AddGPGKey(ctx context.Context, u *store.User, armored string) (*store.GPGKey, error) {
	if u == nil || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return nil, ErrForbidden
	}
	parsed, err := sigverify.ParseGPGKey(armored)
	if err != nil {
		return nil, err
	}
	return f.Store.AddGPGKey(ctx, &store.GPGKey{
		UserID:      u.ID,
		KeyID:       parsed.KeyID,
		Fingerprint: parsed.Fingerprint,
		SubkeyIDs:   parsed.SubkeyIDs,
		Emails:      parsed.Emails,
		PrimaryUID:  parsed.PrimaryUID,
		PublicKey:   parsed.PublicKey,
		ExpiresAt:   parsed.ExpiresAt,
	})
}

// GPGKeys lists a user's registered GPG keys.
func (f *Forge) GPGKeys(ctx context.Context, userID int64) ([]store.GPGKey, error) {
	return f.Store.GPGKeys(ctx, userID)
}

// DeleteGPGKey removes one of u's GPG keys.
func (f *Forge) DeleteGPGKey(ctx context.Context, u *store.User, keyID int64) error {
	if u == nil || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return ErrForbidden
	}
	return f.Store.DeleteGPGKey(ctx, u.ID, keyID)
}

// LoadKeyring builds a verification keyring from all registered GPG and SSH keys.
func (f *Forge) LoadKeyring(ctx context.Context) (*sigverify.Keyring, error) {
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
	return sigverify.NewKeyring(gpgRecs, sshRecs), nil
}

// VerifyCommits populates Verification on every commit in cs, loading the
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
}

// VerifyCommit populates Verification on a single commit.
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
}
