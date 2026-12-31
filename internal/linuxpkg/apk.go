package linuxpkg

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxPkgInfoSize = 2 << 20 // 2 MiB cap for .PKGINFO

var (
	apkNameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	apkVersionRe = regexp.MustCompile(`^[0-9][A-Za-z0-9._+~]{0,110}(-r[0-9]{1,10})?$`)
	apkBranchRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ValidAPKBranchOrRepo checks an Alpine branch, repository, or architecture segment.
func ValidAPKBranchOrRepo(s string) bool { return apkBranchRe.MatchString(s) }

// APKMeta holds metadata extracted from an Alpine .apk package.
type APKMeta struct {
	Name             string   `json:"name"`
	Version          string   `json:"version"`
	Arch             string   `json:"arch"`
	Description      string   `json:"description,omitempty"`
	URL              string   `json:"url,omitempty"`
	License          string   `json:"license,omitempty"`
	Origin           string   `json:"origin,omitempty"`
	Maintainer       string   `json:"maintainer,omitempty"`
	Commit           string   `json:"commit,omitempty"`
	InstalledSize    int64    `json:"installed_size"`
	PackageSize      int64    `json:"package_size"`
	BuildDate        int64    `json:"build_date"`
	ProviderPriority int64    `json:"provider_priority,omitempty"`
	Depends          []string `json:"depends,omitempty"`
	Provides         []string `json:"provides,omitempty"`
	Replaces         []string `json:"replaces,omitempty"`
	Checksum         string   `json:"checksum"` // "Q1" + base64(SHA-1 of compressed control gzip stream)
}

// Filename returns the canonical APK filename: <name>-<version>.apk.
func (m *APKMeta) Filename() string {
	return fmt.Sprintf("%s-%s.apk", m.Name, m.Version)
}

// hashingByteReader wraps a *bufio.Reader and hashes every byte consumed by
// gzip.Reader. Implementing io.ByteReader ensures compress/gzip does not wrap
// it in a second bufio.Reader, so with Multistream(false) the hash covers the
// exact bytes of a single gzip member.
type hashingByteReader struct {
	br *bufio.Reader
	h  hash.Hash
}

func (r *hashingByteReader) Read(p []byte) (int, error) {
	n, err := r.br.Read(p)
	if n > 0 {
		r.h.Write(p[:n])
	}
	return n, err
}

func (r *hashingByteReader) ReadByte() (byte, error) {
	b, err := r.br.ReadByte()
	if err == nil {
		r.h.Write([]byte{b})
	}
	return b, err
}

// ParseAPK reads and validates an Alpine v2 .apk archive, extracting .PKGINFO
// and computing the Q1 control-stream checksum required by APKINDEX.
func ParseAPK(filePath string) (*APKMeta, error) {
	fh, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer fh.Close()

	st, err := fh.Stat()
	if err != nil {
		return nil, err
	}

	br := bufio.NewReader(fh)
	hr := &hashingByteReader{br: br, h: sha1.New()}

	var gz *gzip.Reader
	var pkgInfo []byte
	var controlSum []byte

	// An .apk contains at most 3 gzip streams: [signature], control, data.
	for member := 0; member < 3; member++ {
		if _, err := br.Peek(1); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("read .apk stream: %w", err)
		}
		hr.h.Reset()
		if gz == nil {
			gz, err = gzip.NewReader(hr)
			if err != nil {
				return nil, fmt.Errorf("not a valid .apk gzip stream: %w", err)
			}
		} else {
			if err := gz.Reset(hr); err != nil {
				return nil, fmt.Errorf("corrupt .apk gzip stream %d: %w", member, err)
			}
		}
		gz.Multistream(false)

		const maxAPKControlDecompressed = 16 << 20 // 16 MiB cap per control/sig stream
		lim := &io.LimitedReader{R: gz, N: maxAPKControlDecompressed + 1}
		tr := tar.NewReader(lim)
		foundControl := false
		foundSig := false
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				if lim.N == 0 {
					return nil, fmt.Errorf(".apk control stream %d exceeds decompressed size limit", member)
				}
				return nil, fmt.Errorf("read .apk tar member %d: %w", member, err)
			}
			clean := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
			switch {
			case strings.HasPrefix(clean, ".SIGN."):
				foundSig = true
			case clean == ".PKGINFO":
				b, err := io.ReadAll(io.LimitReader(tr, maxPkgInfoSize+1))
				if err != nil {
					return nil, fmt.Errorf("read .PKGINFO: %w", err)
				}
				if len(b) > maxPkgInfoSize {
					return nil, fmt.Errorf(".PKGINFO exceeds %d bytes", maxPkgInfoSize)
				}
				pkgInfo = b
				foundControl = true
			}
		}
		// Drain remaining uncompressed padding and verify gzip trailer within cap.
		if _, err := io.Copy(io.Discard, lim); err != nil {
			return nil, fmt.Errorf("finish .apk gzip member %d: %w", member, err)
		}
		if lim.N == 0 {
			return nil, fmt.Errorf(".apk control stream %d exceeds decompressed size limit", member)
		}
		if err := gz.Close(); err != nil {
			return nil, fmt.Errorf("verify .apk gzip member %d: %w", member, err)
		}

		if foundControl {
			controlSum = hr.h.Sum(nil)
			break
		}
		if !foundSig {
			return nil, fmt.Errorf("invalid .apk: first non-signature stream did not contain .PKGINFO")
		}
	}

	if len(pkgInfo) == 0 {
		return nil, fmt.Errorf("invalid .apk: missing .PKGINFO")
	}

	m, err := parsePKGINFO(pkgInfo)
	if err != nil {
		return nil, err
	}
	m.PackageSize = st.Size()
	m.Checksum = "Q1" + base64.StdEncoding.EncodeToString(controlSum)
	return m, nil
}

func parsePKGINFO(data []byte) (*APKMeta, error) {
	m := &APKMeta{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), maxPkgInfoSize)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "pkgname":
			if m.Name != "" {
				return nil, fmt.Errorf("duplicate apk pkgname field")
			}
			m.Name = v
		case "pkgver":
			if m.Version != "" {
				return nil, fmt.Errorf("duplicate apk pkgver field")
			}
			m.Version = v
		case "arch":
			if m.Arch != "" {
				return nil, fmt.Errorf("duplicate apk arch field")
			}
			m.Arch = v
		case "pkgdesc":
			m.Description = v
		case "url":
			m.URL = v
		case "license":
			m.License = v
		case "origin":
			m.Origin = v
		case "maintainer":
			m.Maintainer = v
		case "commit":
			m.Commit = v
		case "size":
			m.InstalledSize, _ = strconv.ParseInt(v, 10, 64)
		case "builddate":
			m.BuildDate, _ = strconv.ParseInt(v, 10, 64)
		case "provider_priority":
			m.ProviderPriority, _ = strconv.ParseInt(v, 10, 64)
		case "depend":
			if v != "" {
				m.Depends = append(m.Depends, v)
			}
		case "provides":
			if v != "" {
				m.Provides = append(m.Provides, v)
			}
		case "replaces":
			if v != "" {
				m.Replaces = append(m.Replaces, v)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !apkNameRe.MatchString(m.Name) {
		return nil, fmt.Errorf("invalid apk pkgname %q", m.Name)
	}
	if !apkVersionRe.MatchString(m.Version) {
		return nil, fmt.Errorf("invalid apk pkgver %q", m.Version)
	}
	if !apkBranchRe.MatchString(m.Arch) {
		return nil, fmt.Errorf("invalid apk arch %q", m.Arch)
	}
	return m, nil
}

// BuildAPKIndex builds a signed Alpine APKINDEX.tar.gz composed of two
// concatenated gzip streams:
//  1. A tar segment (without end-of-archive zero blocks) containing
//     .SIGN.RSA256.<keyName> with the RSA-SHA256 signature over stream 2.
//  2. A gzipped tar archive containing DESCRIPTION and APKINDEX.
func BuildAPKIndex(description string, entries []*APKMeta, keyName, privPEM string, now time.Time) ([]byte, error) {
	sorted := make([]*APKMeta, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Name != sorted[j].Name {
			return sorted[i].Name < sorted[j].Name
		}
		return sorted[i].Version < sorted[j].Version
	})

	var idx bytes.Buffer
	for _, m := range sorted {
		fmt.Fprintf(&idx, "C:%s\n", m.Checksum)
		fmt.Fprintf(&idx, "P:%s\n", m.Name)
		fmt.Fprintf(&idx, "V:%s\n", m.Version)
		fmt.Fprintf(&idx, "A:%s\n", m.Arch)
		fmt.Fprintf(&idx, "S:%d\n", m.PackageSize)
		fmt.Fprintf(&idx, "I:%d\n", m.InstalledSize)
		if m.Description != "" {
			fmt.Fprintf(&idx, "T:%s\n", m.Description)
		}
		if m.URL != "" {
			fmt.Fprintf(&idx, "U:%s\n", m.URL)
		}
		if m.License != "" {
			fmt.Fprintf(&idx, "L:%s\n", m.License)
		}
		if m.Origin != "" {
			fmt.Fprintf(&idx, "o:%s\n", m.Origin)
		}
		if m.Maintainer != "" {
			fmt.Fprintf(&idx, "m:%s\n", m.Maintainer)
		}
		if m.BuildDate != 0 {
			fmt.Fprintf(&idx, "t:%d\n", m.BuildDate)
		}
		if m.Commit != "" {
			fmt.Fprintf(&idx, "c:%s\n", m.Commit)
		}
		if len(m.Depends) > 0 {
			fmt.Fprintf(&idx, "D:%s\n", strings.Join(m.Depends, " "))
		}
		if len(m.Provides) > 0 {
			fmt.Fprintf(&idx, "p:%s\n", strings.Join(m.Provides, " "))
		}
		if len(m.Replaces) > 0 {
			fmt.Fprintf(&idx, "r:%s\n", strings.Join(m.Replaces, " "))
		}
		if m.ProviderPriority != 0 {
			fmt.Fprintf(&idx, "k:%d\n", m.ProviderPriority)
		}
		idx.WriteByte('\n')
	}

	// Stream 2: gzipped tar archive containing DESCRIPTION and APKINDEX.
	descBytes := []byte(strings.TrimSpace(description) + "\n")
	var dataStream bytes.Buffer
	gw := gzip.NewWriter(&dataStream)
	tw := tar.NewWriter(gw)
	writeEntry := func(name string, body []byte) error {
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			ModTime:  now.UTC(),
			Typeflag: tar.TypeReg,
			Format:   tar.FormatUSTAR,
		}); err != nil {
			return err
		}
		_, err := tw.Write(body)
		return err
	}
	if err := writeEntry("DESCRIPTION", descBytes); err != nil {
		return nil, err
	}
	if err := writeEntry("APKINDEX", idx.Bytes()); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}

	// Sign the exact compressed bytes of Stream 2.
	sig, err := SignRSA256(privPEM, dataStream.Bytes())
	if err != nil {
		return nil, err
	}

	// Stream 1: tar segment containing .SIGN.RSA256.<keyName> WITHOUT the two
	// trailing 512-byte EOF zero blocks (required by apk-tools).
	var sigTar bytes.Buffer
	stw := tar.NewWriter(&sigTar)
	if err := stw.WriteHeader(&tar.Header{
		Name:     ".SIGN.RSA256." + keyName,
		Mode:     0o644,
		Size:     int64(len(sig)),
		ModTime:  now.UTC(),
		Typeflag: tar.TypeReg,
		Format:   tar.FormatUSTAR,
	}); err != nil {
		return nil, err
	}
	if _, err := stw.Write(sig); err != nil {
		return nil, err
	}
	// Flush pads the entry to a 512-byte boundary without writing EOF blocks.
	if err := stw.Flush(); err != nil {
		return nil, err
	}

	var sigStream bytes.Buffer
	sgw := gzip.NewWriter(&sigStream)
	if _, err := sgw.Write(sigTar.Bytes()); err != nil {
		return nil, err
	}
	if err := sgw.Close(); err != nil {
		return nil, err
	}

	out := make([]byte, 0, sigStream.Len()+dataStream.Len())
	out = append(out, sigStream.Bytes()...)
	out = append(out, dataStream.Bytes()...)
	return out, nil
}
