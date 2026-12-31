// Package sigverify parses GPG public keys and verifies Git commit
// signatures in pure Go (both OpenPGP/GPG and OpenSSH SSHSIG formats).
package sigverify

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	pgperrors "github.com/ProtonMail/go-crypto/openpgp/errors"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// Signature formats recognized in git commit gpgsig headers.
const (
	FormatNone = ""
	FormatGPG  = "gpg"
	FormatSSH  = "ssh"
)

// Verification reason codes (following GitHub / Forgejo conventions).
const (
	ReasonValid              = "valid"
	ReasonUnsigned           = "unsigned"
	ReasonUnknownKey         = "unknown_key"
	ReasonBadSignature       = "bad_signature"
	ReasonExpiredKey         = "expired_key"
	ReasonRevokedKey         = "revoked_key"
	ReasonEmailMismatch      = "email_mismatch"
	ReasonMalformedSignature = "malformed_signature"
	ReasonUnsupportedFormat  = "unsupported_format"
)

// Verification is the result of checking a commit's cryptographic signature.
type Verification struct {
	Verified bool   `json:"verified"`
	Reason   string `json:"reason"`
	Format   string `json:"format,omitempty"` // "gpg" | "ssh"
	Signer   string `json:"signer,omitempty"` // frg username of the registered key owner
	KeyID    string `json:"key_id,omitempty"` // 16-char GPG key ID or SHA256:... SSH fingerprint
}

// HumanReason returns a short human-readable description of v.Reason.
func (v Verification) HumanReason() string {
	switch v.Reason {
	case ReasonValid:
		return "verified"
	case ReasonUnsigned:
		return "unsigned"
	case ReasonUnknownKey:
		return "unknown key"
	case ReasonBadSignature:
		return "bad signature"
	case ReasonExpiredKey:
		return "expired key"
	case ReasonRevokedKey:
		return "revoked key"
	case ReasonEmailMismatch:
		if v.Format == FormatSSH {
			return "email mismatch (check your account email)"
		}
		return "committer email does not match key UID"
	case ReasonMalformedSignature:
		return "malformed signature"
	case ReasonUnsupportedFormat:
		return "unsupported signature format"
	default:
		return v.Reason
	}
}

// ParsedGPGKey holds metadata extracted from an ASCII-armored OpenPGP public key.
type ParsedGPGKey struct {
	KeyID       string    // 16-char uppercase hex primary key ID
	Fingerprint string    // uppercase hex primary fingerprint
	SubkeyIDs   []string  // 16-char uppercase hex key IDs of signing-capable keys (including primary)
	Emails      []string  // lowercased, deduplicated emails from non-revoked UIDs
	PrimaryUID  string    // primary identity display string (e.g. "Alice <alice@example.com>")
	PublicKey   string    // trimmed ASCII-armored public key block
	CreatedAt   time.Time // primary key creation time
	ExpiresAt   time.Time // zero if the key does not expire
}

// ParseGPGKey parses and validates an ASCII-armored OpenPGP public key block.
func ParseGPGKey(armored string) (*ParsedGPGKey, error) {
	armored = strings.TrimSpace(armored)
	if armored == "" {
		return nil, fmt.Errorf("empty GPG public key")
	}
	block, err := armor.Decode(strings.NewReader(armored))
	if err != nil {
		return nil, fmt.Errorf("invalid ASCII-armored GPG key: %w", err)
	}
	if block.Type == openpgp.PrivateKeyType {
		return nil, fmt.Errorf("private keys are not accepted; export only the public key (gpg --armor --export)")
	}
	if block.Type != openpgp.PublicKeyType {
		return nil, fmt.Errorf("expected %q, got %q", openpgp.PublicKeyType, block.Type)
	}
	el, err := openpgp.ReadKeyRing(block.Body)
	if err != nil {
		return nil, fmt.Errorf("invalid GPG public key: %w", err)
	}
	if len(el) == 0 {
		return nil, fmt.Errorf("no GPG key found in input")
	}
	if len(el) > 1 {
		return nil, fmt.Errorf("multiple GPG keys in one block; add one key at a time")
	}
	e := el[0]
	if e.PrimaryKey == nil {
		return nil, fmt.Errorf("GPG key has no primary key")
	}
	if e.PrivateKey != nil {
		return nil, fmt.Errorf("private keys are not accepted; export only the public key")
	}
	now := time.Now()
	if e.Revoked(now) {
		return nil, fmt.Errorf("GPG key is revoked")
	}

	keyID := strings.ToUpper(e.PrimaryKey.KeyIdString())
	fp := strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))

	subSet := map[string]bool{keyID: true}
	subIDs := []string{keyID}
	for _, sub := range e.Subkeys {
		if sub.PublicKey == nil || !sub.PublicKey.PubKeyAlgo.CanSign() {
			continue
		}
		if sub.Sig != nil && sub.Sig.FlagsValid && !sub.Sig.FlagSign {
			continue
		}
		id := strings.ToUpper(sub.PublicKey.KeyIdString())
		if !subSet[id] {
			subSet[id] = true
			subIDs = append(subIDs, id)
		}
	}

	emailSet := map[string]bool{}
	var emails []string
	for _, ident := range e.Identities {
		if ident == nil || ident.UserId == nil || ident.Revoked(now) {
			continue
		}
		em := strings.ToLower(strings.TrimSpace(ident.UserId.Email))
		if em != "" && !emailSet[em] {
			emailSet[em] = true
			emails = append(emails, em)
		}
	}
	sort.Strings(emails)

	primaryUID := ""
	if pi := e.PrimaryIdentity(); pi != nil {
		primaryUID = pi.Name
	}

	var expiresAt time.Time
	if pss, _ := e.PrimarySelfSignature(); pss != nil && pss.KeyLifetimeSecs != nil && *pss.KeyLifetimeSecs > 0 {
		expiresAt = e.PrimaryKey.CreationTime.Add(time.Duration(*pss.KeyLifetimeSecs) * time.Second)
	}

	return &ParsedGPGKey{
		KeyID:       keyID,
		Fingerprint: fp,
		SubkeyIDs:   subIDs,
		Emails:      emails,
		PrimaryUID:  primaryUID,
		PublicKey:   armored,
		CreatedAt:   e.PrimaryKey.CreationTime,
		ExpiresAt:   expiresAt,
	}, nil
}

// GPGKeyRecord is a registered GPG public key belonging to a forge user.
type GPGKeyRecord struct {
	UserID      int64
	Username    string
	UserEmail   string
	KeyID       string
	Fingerprint string
	SubkeyIDs   []string
	Emails      []string
	PublicKey   string
	ExpiresAt   time.Time
}

// SSHKeyRecord is a registered SSH public key belonging to a forge user.
type SSHKeyRecord struct {
	UserID      int64
	Username    string
	UserEmail   string
	Fingerprint string
	PublicKey   string
}

type gpgEntry struct {
	rec      GPGKeyRecord
	entities openpgp.EntityList
	emails   map[string]bool
}

// Keyring holds indexed GPG and SSH keys for fast batch verification of commits.
type Keyring struct {
	gpgByKeyID map[string][]*gpgEntry
	sshByFP    map[string]SSHKeyRecord
	Now        func() time.Time // optional clock override for tests
}

// NewKeyring indexes registered GPG and SSH keys for signature verification.
func NewKeyring(gpgKeys []GPGKeyRecord, sshKeys []SSHKeyRecord) *Keyring {
	kr := &Keyring{
		gpgByKeyID: map[string][]*gpgEntry{},
		sshByFP:    map[string]SSHKeyRecord{},
	}
	for _, k := range gpgKeys {
		el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(k.PublicKey))
		if err != nil || len(el) == 0 {
			continue
		}
		em := map[string]bool{}
		for _, e := range k.Emails {
			if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
				em[e] = true
			}
		}
		ent := &gpgEntry{rec: k, entities: el, emails: em}
		ids := map[string]bool{}
		if k.KeyID != "" {
			ids[strings.ToUpper(k.KeyID)] = true
		}
		for _, sid := range k.SubkeyIDs {
			if sid != "" {
				ids[strings.ToUpper(sid)] = true
			}
		}
		for _, e := range el {
			if e.PrimaryKey != nil {
				ids[strings.ToUpper(e.PrimaryKey.KeyIdString())] = true
			}
			for _, sub := range e.Subkeys {
				if sub.PublicKey != nil {
					ids[strings.ToUpper(sub.PublicKey.KeyIdString())] = true
				}
			}
		}
		for id := range ids {
			kr.gpgByKeyID[id] = append(kr.gpgByKeyID[id], ent)
		}
	}
	for _, k := range sshKeys {
		if k.Fingerprint != "" {
			kr.sshByFP[k.Fingerprint] = k
		}
	}
	return kr
}

func (kr *Keyring) now() time.Time {
	if kr != nil && kr.Now != nil {
		return kr.Now()
	}
	return time.Now()
}

// CommitSig holds the signature fields extracted from a raw git commit object.
type CommitSig struct {
	Signature      string    // reconstructed ASCII-armored signature block (empty if unsigned)
	Payload        []byte    // exact commit object bytes with gpgsig header removed
	CommitterEmail string    // email from the committer header
	AuthorEmail    string    // email from the author header
	CommitTime     time.Time // timestamp from the committer header
}

// ExtractCommitSignature parses a raw git commit object (as produced by
// `git cat-file commit <sha>`) and extracts any gpgsig header, the exact signed
// payload bytes, and the committer/author emails.
func ExtractCommitSignature(raw []byte) CommitSig {
	var out CommitSig
	var payload bytes.Buffer
	var sigLines []string

	// Split headers and body at the first empty line ("\n\n"), or handle
	// header-only objects safely.
	var hdrPart, bodyPart []byte
	if idx := bytes.Index(raw, []byte("\n\n")); idx >= 0 {
		hdrPart = raw[:idx+1] // includes trailing \n of last header line
		bodyPart = raw[idx+1:]
	} else {
		hdrPart = raw
	}

	inSig := false
	foundSig := false
	pos := 0
	for pos < len(hdrPart) {
		nl := bytes.IndexByte(hdrPart[pos:], '\n')
		var line, lineWithNL []byte
		if nl < 0 {
			line = hdrPart[pos:]
			lineWithNL = line
			pos = len(hdrPart)
		} else {
			line = hdrPart[pos : pos+nl]
			lineWithNL = hdrPart[pos : pos+nl+1]
			pos += nl + 1
		}

		if inSig {
			if len(line) > 0 && line[0] == ' ' {
				sigLines = append(sigLines, string(line[1:]))
				continue
			}
			inSig = false
		}

		if !foundSig {
			if rest, ok := bytes.CutPrefix(line, []byte("gpgsig ")); ok {
				inSig = true
				foundSig = true
				sigLines = append(sigLines, string(rest))
				continue
			}
			if rest, ok := bytes.CutPrefix(line, []byte("gpgsig-sha256 ")); ok {
				inSig = true
				foundSig = true
				sigLines = append(sigLines, string(rest))
				continue
			}
		}

		if rest, ok := bytes.CutPrefix(line, []byte("committer ")); ok {
			out.CommitterEmail, out.CommitTime = parseIdentityLine(string(rest))
		} else if rest, ok := bytes.CutPrefix(line, []byte("author ")); ok {
			out.AuthorEmail, _ = parseIdentityLine(string(rest))
		}

		payload.Write(lineWithNL)
	}

	if foundSig {
		payload.Write(bodyPart)
		out.Signature = strings.Join(sigLines, "\n")
		out.Payload = payload.Bytes()
	}
	return out
}

// parseIdentityLine extracts email and unix timestamp from "Name <email> 1700000000 +0000".
func parseIdentityLine(s string) (string, time.Time) {
	lt := strings.LastIndexByte(s, '<')
	gt := strings.LastIndexByte(s, '>')
	if lt < 0 || gt <= lt {
		return "", time.Time{}
	}
	email := strings.TrimSpace(s[lt+1 : gt])
	var when time.Time
	rest := strings.Fields(s[gt+1:])
	if len(rest) >= 1 {
		if ts, err := strconv.ParseInt(rest[0], 10, 64); err == nil {
			when = time.Unix(ts, 0)
		}
	}
	return email, when
}

// VerifyRawCommit parses a raw git commit object and verifies its signature.
func VerifyRawCommit(raw []byte, kr *Keyring) Verification {
	cs := ExtractCommitSignature(raw)
	return VerifyCommitSig(cs, kr)
}

// VerifyCommitSig verifies an extracted CommitSig against kr.
func VerifyCommitSig(cs CommitSig, kr *Keyring) Verification {
	sig := strings.TrimSpace(cs.Signature)
	if sig == "" {
		return Verification{Verified: false, Reason: ReasonUnsigned}
	}
	switch {
	case strings.Contains(sig, "-----BEGIN PGP SIGNATURE-----"):
		return verifyGPG(sig, cs.Payload, cs.CommitterEmail, kr)
	case strings.Contains(sig, "-----BEGIN SSH SIGNATURE-----"):
		return verifySSH(sig, cs.Payload, cs.CommitterEmail, kr)
	default:
		return Verification{Verified: false, Reason: ReasonUnsupportedFormat}
	}
}

func verifyGPG(sigBlock string, payload []byte, committerEmail string, kr *Keyring) Verification {
	block, err := armor.Decode(strings.NewReader(sigBlock))
	if err != nil || block.Type != openpgp.SignatureType {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatGPG}
	}
	rawSig, err := io.ReadAll(block.Body)
	if err != nil {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatGPG}
	}
	keyID, err := extractPGPIssuerKeyID(rawSig)
	if err != nil {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatGPG}
	}
	if kr == nil {
		return Verification{Verified: false, Reason: ReasonUnknownKey, Format: FormatGPG, KeyID: keyID}
	}
	entries := kr.gpgByKeyID[keyID]
	if len(entries) == 0 {
		return Verification{Verified: false, Reason: ReasonUnknownKey, Format: FormatGPG, KeyID: keyID}
	}

	cfg := &packet.Config{Time: kr.now}
	var lastErr error
	var lastEntry *gpgEntry
	for _, ent := range entries {
		_, err := openpgp.CheckDetachedSignature(ent.entities, bytes.NewReader(payload), bytes.NewReader(rawSig), cfg)
		if err == nil {
			email := strings.ToLower(strings.TrimSpace(committerEmail))
			userEmail := strings.ToLower(strings.TrimSpace(ent.rec.UserEmail))
			// Require the committer email to match BOTH a UID on the GPG key
			// AND the owning account's configured email so a user cannot upload
			// a GPG key with another user's UID email to spoof verified commits.
			if email == "" || !ent.emails[email] || userEmail == "" || email != userEmail {
				return Verification{
					Verified: false,
					Reason:   ReasonEmailMismatch,
					Format:   FormatGPG,
					Signer:   ent.rec.Username,
					KeyID:    keyID,
				}
			}
			return Verification{
				Verified: true,
				Reason:   ReasonValid,
				Format:   FormatGPG,
				Signer:   ent.rec.Username,
				KeyID:    keyID,
			}
		}
		lastErr = err
		lastEntry = ent
	}

	signer := ""
	if lastEntry != nil {
		signer = lastEntry.rec.Username
	}
	return Verification{
		Verified: false,
		Reason:   classifyPGPError(lastErr),
		Format:   FormatGPG,
		Signer:   signer,
		KeyID:    keyID,
	}
}

func extractPGPIssuerKeyID(rawSig []byte) (string, error) {
	pr := packet.NewReader(bytes.NewReader(rawSig))
	p, err := pr.Next()
	if err != nil {
		return "", err
	}
	sig, ok := p.(*packet.Signature)
	if !ok {
		return "", fmt.Errorf("non-signature packet")
	}
	if sig.IssuerKeyId != nil {
		return fmt.Sprintf("%016X", *sig.IssuerKeyId), nil
	}
	if len(sig.IssuerFingerprint) >= 8 {
		// v4 fingerprints end with the 64-bit key ID; v6 begin with it.
		var b []byte
		if sig.Version == 6 {
			b = sig.IssuerFingerprint[:8]
		} else {
			b = sig.IssuerFingerprint[len(sig.IssuerFingerprint)-8:]
		}
		return strings.ToUpper(hex.EncodeToString(b)), nil
	}
	return "", fmt.Errorf("signature missing issuer key ID")
}

func classifyPGPError(err error) string {
	switch {
	case errors.Is(err, pgperrors.ErrKeyRevoked):
		return ReasonRevokedKey
	case errors.Is(err, pgperrors.ErrKeyExpired), errors.Is(err, pgperrors.ErrSignatureExpired):
		return ReasonExpiredKey
	case errors.Is(err, pgperrors.ErrUnknownIssuer):
		return ReasonUnknownKey
	default:
		return ReasonBadSignature
	}
}
