// Package linuxpkg implements pure-Go parsing, metadata index generation, and
// cryptographic signing for Linux package repositories: Debian (APT .deb),
// RPM (YUM/DNF .rpm), and Alpine Linux (APK .apk).
package linuxpkg

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

const signingKeyBits = 3072

func sanitizePGPField(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch r {
		case '(', ')', '<', '>', '\r', '\n', 0:
			return -1
		}
		return r
	}, s))
}

// GeneratePGPKey creates a new RSA OpenPGP signing keypair and returns the
// ASCII-armored public key, ASCII-armored private key, and uppercase hex
// fingerprint.
func GeneratePGPKey(name, comment, email string) (pubArmored, privArmored, fingerprint string, err error) {
	name = sanitizePGPField(name)
	comment = sanitizePGPField(comment)
	email = sanitizePGPField(email)
	cfg := &packet.Config{
		Algorithm:   packet.PubKeyAlgoRSA,
		RSABits:     signingKeyBits,
		DefaultHash: crypto.SHA256,
	}
	e, err := openpgp.NewEntity(name, comment, email, cfg)
	if err != nil {
		return "", "", "", fmt.Errorf("generate pgp key: %w", err)
	}
	var pubBuf bytes.Buffer
	w, err := armor.Encode(&pubBuf, openpgp.PublicKeyType, nil)
	if err != nil {
		return "", "", "", err
	}
	if err := e.Serialize(w); err != nil {
		return "", "", "", err
	}
	if err := w.Close(); err != nil {
		return "", "", "", err
	}
	pubBuf.WriteByte('\n')

	var privBuf bytes.Buffer
	pw, err := armor.Encode(&privBuf, openpgp.PrivateKeyType, nil)
	if err != nil {
		return "", "", "", err
	}
	if err := e.SerializePrivate(pw, nil); err != nil {
		return "", "", "", err
	}
	if err := pw.Close(); err != nil {
		return "", "", "", err
	}
	privBuf.WriteByte('\n')

	fp := strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
	return pubBuf.String(), privBuf.String(), fp, nil
}

func loadPGPEntity(armored string) (*openpgp.Entity, error) {
	el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(armored))
	if err != nil || len(el) == 0 {
		return nil, fmt.Errorf("read pgp key: %w", err)
	}
	return el[0], nil
}

// ClearSignPGP produces an OpenPGP clearsigned document (used for APT InRelease).
func ClearSignPGP(privArmored string, data []byte) ([]byte, error) {
	e, err := loadPGPEntity(privArmored)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	w, err := clearsign.Encode(&out, e.PrivateKey, &packet.Config{DefaultHash: crypto.SHA256})
	if err != nil {
		return nil, fmt.Errorf("clearsign: %w", err)
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// DetachSignPGP produces an ASCII-armored detached OpenPGP signature
// (used for APT Release.gpg and RPM repomd.xml.asc).
func DetachSignPGP(privArmored string, data []byte) ([]byte, error) {
	e, err := loadPGPEntity(privArmored)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&out, e, bytes.NewReader(data), &packet.Config{DefaultHash: crypto.SHA256}); err != nil {
		return nil, fmt.Errorf("detach sign: %w", err)
	}
	if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// VerifyPGPClearSign verifies an InRelease clearsigned document against pubArmored
// and returns the verified plaintext.
func VerifyPGPClearSign(pubArmored string, signed []byte) ([]byte, error) {
	el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(pubArmored))
	if err != nil {
		return nil, err
	}
	block, _ := clearsign.Decode(signed)
	if block == nil {
		return nil, fmt.Errorf("no clearsigned block found")
	}
	if _, err := openpgp.CheckDetachedSignature(el, bytes.NewReader(block.Bytes), block.ArmoredSignature.Body, nil); err != nil {
		return nil, err
	}
	return block.Plaintext, nil
}

// VerifyPGPDetachSign verifies an ASCII-armored detached signature over data.
func VerifyPGPDetachSign(pubArmored string, data, sig []byte) error {
	el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(pubArmored))
	if err != nil {
		return err
	}
	_, err = openpgp.CheckArmoredDetachedSignature(el, bytes.NewReader(data), bytes.NewReader(sig), nil)
	return err
}

// GenerateRSAKey creates an RSA keypair for signing Alpine APKINDEX.tar.gz files.
// Public key is PKIX PEM (compatible with /etc/apk/keys/*.rsa.pub), private key
// is PKCS#8 PEM, and fingerprint is the uppercase SHA-256 hex of the public DER.
func GenerateRSAKey() (pubPEM, privPEM, fingerprint string, err error) {
	key, err := rsa.GenerateKey(rand.Reader, signingKeyBits)
	if err != nil {
		return "", "", "", fmt.Errorf("generate rsa key: %w", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", "", "", err
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", "", err
	}
	pubBytes := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	privBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	sum := sha256.Sum256(pubDER)
	return string(pubBytes), string(privBytes), strings.ToUpper(hex.EncodeToString(sum[:])), nil
}

// SignRSA256 computes a PKCS#1 v1.5 SHA-256 signature over data.
func SignRSA256(privPEM string, data []byte) ([]byte, error) {
	block, _ := pem.Decode([]byte(privPEM))
	if block == nil {
		return nil, fmt.Errorf("invalid rsa private key pem")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if pk1, err2 := x509.ParsePKCS1PrivateKey(block.Bytes); err2 == nil {
			k = pk1
		} else {
			return nil, fmt.Errorf("parse rsa private key: %w", err)
		}
	}
	rsaKey, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("key is not RSA")
	}
	sum := sha256.Sum256(data)
	return rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, sum[:])
}

// VerifyRSA256 verifies a PKCS#1 v1.5 SHA-256 signature over data.
func VerifyRSA256(pubPEM string, data, sig []byte) error {
	block, _ := pem.Decode([]byte(pubPEM))
	if block == nil {
		return fmt.Errorf("invalid rsa public key pem")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return err
	}
	rsaPub, ok := k.(*rsa.PublicKey)
	if !ok {
		return fmt.Errorf("key is not RSA public key")
	}
	sum := sha256.Sum256(data)
	return rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, sum[:], sig)
}
