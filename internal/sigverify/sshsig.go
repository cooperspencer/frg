package sigverify

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"strings"

	gossh "golang.org/x/crypto/ssh"
)

const (
	sshSigBegin = "-----BEGIN SSH SIGNATURE-----"
	sshSigEnd   = "-----END SSH SIGNATURE-----"
	sshSigMagic = "SSHSIG"
)

// sshSigEnvelope matches OpenSSH PROTOCOL.sshsig v1 wire format after the
// 6-byte "SSHSIG" preamble.
type sshSigEnvelope struct {
	Version       uint32
	PublicKey     []byte
	Namespace     string
	Reserved      []byte
	HashAlgorithm string
	Signature     []byte
}

// sshSigData is the structure prefixed by the raw 6-byte "SSHSIG" magic that
// OpenSSH signs for SSHSIG v1.
type sshSigData struct {
	Namespace     string
	Reserved      []byte
	HashAlgorithm string
	Hash          []byte
}

func verifySSH(sigBlock string, payload []byte, committerEmail string, kr *Keyring) Verification {
	raw, err := decodeSSHArmor(sigBlock)
	if err != nil {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatSSH}
	}
	if !bytes.HasPrefix(raw, []byte(sshSigMagic)) {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatSSH}
	}
	var env sshSigEnvelope
	if err := gossh.Unmarshal(raw[len(sshSigMagic):], &env); err != nil {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatSSH}
	}
	if env.Version != 1 || env.Namespace != "git" {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatSSH}
	}
	pubKey, err := gossh.ParsePublicKey(env.PublicKey)
	if err != nil {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatSSH}
	}
	var sig gossh.Signature
	if err := gossh.Unmarshal(env.Signature, &sig); err != nil {
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatSSH}
	}

	var digest []byte
	switch env.HashAlgorithm {
	case "sha256":
		sum := sha256.Sum256(payload)
		digest = sum[:]
	case "sha512":
		sum := sha512.Sum512(payload)
		digest = sum[:]
	default:
		return Verification{Verified: false, Reason: ReasonMalformedSignature, Format: FormatSSH}
	}

	fp := gossh.FingerprintSHA256(pubKey)
	if kr == nil {
		return Verification{Verified: false, Reason: ReasonUnknownKey, Format: FormatSSH, KeyID: fp}
	}
	rec, ok := kr.sshByFP[fp]
	if !ok {
		return Verification{Verified: false, Reason: ReasonUnknownKey, Format: FormatSSH, KeyID: fp}
	}

	signed := append([]byte(sshSigMagic), gossh.Marshal(sshSigData{
		Namespace:     env.Namespace,
		Reserved:      env.Reserved,
		HashAlgorithm: env.HashAlgorithm,
		Hash:          digest,
	})...)
	if err := pubKey.Verify(signed, &sig); err != nil {
		return Verification{Verified: false, Reason: ReasonBadSignature, Format: FormatSSH, Signer: rec.Username, KeyID: fp}
	}

	email := strings.ToLower(strings.TrimSpace(committerEmail))
	userEmail := strings.ToLower(strings.TrimSpace(rec.UserEmail))
	if email == "" || userEmail == "" || email != userEmail {
		return Verification{Verified: false, Reason: ReasonEmailMismatch, Format: FormatSSH, Signer: rec.Username, KeyID: fp}
	}

	return Verification{
		Verified: true,
		Reason:   ReasonValid,
		Format:   FormatSSH,
		Signer:   rec.Username,
		KeyID:    fp,
	}
}

func decodeSSHArmor(s string) ([]byte, error) {
	start := strings.Index(s, sshSigBegin)
	if start < 0 {
		return nil, fmt.Errorf("missing SSH signature header")
	}
	rest := s[start+len(sshSigBegin):]
	end := strings.Index(rest, sshSigEnd)
	if end < 0 {
		return nil, fmt.Errorf("missing SSH signature footer")
	}
	b64 := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, rest[:end])
	return base64.StdEncoding.DecodeString(b64)
}
