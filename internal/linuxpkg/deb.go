package linuxpkg

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

const (
	arMagic        = "!<arch>\n"
	maxControlSize = 2 << 20 // 2 MiB safety cap for DEBIAN/control
)

var (
	debPkgRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{0,127}$`)
	debVerRe  = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+:~-]{0,127}$`)
	debArchRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	debDistRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ValidDebDistOrComp checks a Debian distribution or component name.
func ValidDebDistOrComp(s string) bool { return debDistRe.MatchString(s) }

// DebField is a single key/value pair from DEBIAN/control (value may span lines).
type DebField struct {
	Key   string `json:"k"`
	Value string `json:"v"`
}

// DebMeta holds metadata extracted from a .deb archive.
type DebMeta struct {
	Package      string     `json:"package"`
	Version      string     `json:"version"`
	Architecture string     `json:"architecture"`
	Maintainer   string     `json:"maintainer,omitempty"`
	Description  string     `json:"description,omitempty"`
	Section      string     `json:"section,omitempty"`
	Priority     string     `json:"priority,omitempty"`
	Homepage     string     `json:"homepage,omitempty"`
	Source       string     `json:"source,omitempty"`
	Fields       []DebField `json:"fields"`
	Size         int64      `json:"size"`
	MD5          string     `json:"md5"`
	SHA1         string     `json:"sha1"`
	SHA256       string     `json:"sha256"`
	SHA512       string     `json:"sha512"`
}

// Filename returns the canonical pool filename for this .deb package.
func (m *DebMeta) Filename() string {
	v := strings.ReplaceAll(m.Version, ":", "_")
	return fmt.Sprintf("%s_%s_%s.deb", m.Package, v, m.Architecture)
}

// ParseDeb reads and validates a .deb file on disk, extracting DEBIAN/control
// and computing MD5, SHA1, SHA256, and SHA512 hashes.
func ParseDeb(filePath string) (*DebMeta, error) {
	fh, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer fh.Close()

	// Single streaming pass to hash the file while verifying its size.
	hMD5 := md5.New()
	hSHA1 := sha1.New()
	hSHA256 := sha256.New()
	hSHA512 := sha512.New()
	size, err := io.Copy(io.MultiWriter(hMD5, hSHA1, hSHA256, hSHA512), fh)
	if err != nil {
		return nil, err
	}
	if _, err := fh.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	var magic [8]byte
	if _, err := io.ReadFull(fh, magic[:]); err != nil || string(magic[:]) != arMagic {
		return nil, fmt.Errorf("not a valid .deb archive (missing ar header)")
	}

	var sawVersion bool
	var controlBytes []byte

	var hdr [60]byte
	for {
		_, err := io.ReadFull(fh, hdr[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("corrupt .deb ar member header: %w", err)
		}
		if hdr[58] != '`' || hdr[59] != '\n' {
			return nil, fmt.Errorf("corrupt .deb ar member magic")
		}
		name := strings.TrimSpace(string(hdr[0:16]))
		name = strings.TrimSuffix(name, "/")
		sizeStr := strings.TrimSpace(string(hdr[48:58]))
		memberSize, err := strconv.ParseInt(sizeStr, 10, 64)
		if err != nil || memberSize < 0 {
			return nil, fmt.Errorf("invalid .deb ar member size %q", sizeStr)
		}

		switch {
		case name == "debian-binary":
			if memberSize > 64 {
				return nil, fmt.Errorf("invalid debian-binary member")
			}
			b := make([]byte, memberSize)
			if _, err := io.ReadFull(fh, b); err != nil {
				return nil, fmt.Errorf("read debian-binary: %w", err)
			}
			if !strings.HasPrefix(strings.TrimSpace(string(b)), "2.") {
				return nil, fmt.Errorf("unsupported .deb format version %q", strings.TrimSpace(string(b)))
			}
			sawVersion = true
		case strings.HasPrefix(name, "control.tar"):
			if controlBytes == nil {
				lr := io.LimitReader(fh, memberSize)
				controlBytes, err = extractDebControl(name, lr)
				if err != nil {
					return nil, err
				}
				// Drain any unread bytes of this member so seek offset stays aligned.
				if _, err := io.Copy(io.Discard, lr); err != nil {
					return nil, err
				}
			} else {
				if _, err := fh.Seek(memberSize, io.SeekCurrent); err != nil {
					return nil, err
				}
			}
		default:
			if _, err := fh.Seek(memberSize, io.SeekCurrent); err != nil {
				return nil, err
			}
		}

		// ar members are 2-byte aligned.
		if memberSize%2 == 1 {
			var pad [1]byte
			if _, err := io.ReadFull(fh, pad[:]); err != nil && err != io.EOF {
				return nil, err
			}
		}
	}

	if !sawVersion {
		return nil, fmt.Errorf("invalid .deb: missing debian-binary member")
	}
	if len(controlBytes) == 0 {
		return nil, fmt.Errorf("invalid .deb: missing control file")
	}

	meta, err := parseDebControl(controlBytes)
	if err != nil {
		return nil, err
	}
	meta.Size = size
	meta.MD5 = hex.EncodeToString(hMD5.Sum(nil))
	meta.SHA1 = hex.EncodeToString(hSHA1.Sum(nil))
	meta.SHA256 = hex.EncodeToString(hSHA256.Sum(nil))
	meta.SHA512 = hex.EncodeToString(hSHA512.Sum(nil))
	return meta, nil
}

const maxControlArchiveBytes = 16 << 20 // 16 MiB decompressed cap for control.tar.*

var debFieldKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)

func extractDebControl(memberName string, r io.Reader) ([]byte, error) {
	var trSrc io.Reader
	var closer io.Closer
	switch memberName {
	case "control.tar":
		trSrc = r
	case "control.tar.gz":
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("decompress %s: %w", memberName, err)
		}
		trSrc, closer = gz, gz
	case "control.tar.bz2":
		trSrc = bzip2.NewReader(r)
	case "control.tar.xz":
		xr, err := xz.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("decompress %s: %w", memberName, err)
		}
		trSrc = xr
	case "control.tar.zst":
		zr, err := zstd.NewReader(r,
			zstd.WithDecoderMaxMemory(32<<20),
			zstd.WithDecoderMaxWindow(8<<20),
		)
		if err != nil {
			return nil, fmt.Errorf("decompress %s: %w", memberName, err)
		}
		defer zr.Close()
		trSrc = zr
	default:
		return nil, fmt.Errorf("unsupported control archive compression %q", memberName)
	}
	if closer != nil {
		defer closer.Close()
	}

	// Bound total decompressed bytes across all entries in control.tar.* to
	// block decompression bombs even when control is preceded by large entries.
	lim := &io.LimitedReader{R: trSrc, N: maxControlArchiveBytes + 1}
	tr := tar.NewReader(lim)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if lim.N == 0 {
				return nil, fmt.Errorf("%s exceeds decompressed size limit", memberName)
			}
			return nil, fmt.Errorf("read %s: %w", memberName, err)
		}
		clean := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if clean == "control" && hdr.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(io.LimitReader(tr, maxControlSize+1))
			if err != nil {
				return nil, fmt.Errorf("read control: %w", err)
			}
			if len(b) > maxControlSize {
				return nil, fmt.Errorf("control file exceeds %d bytes", maxControlSize)
			}
			return b, nil
		}
	}
	if lim.N == 0 {
		return nil, fmt.Errorf("%s exceeds decompressed size limit", memberName)
	}
	return nil, fmt.Errorf("control file not found inside %s", memberName)
}

var skipControlFields = map[string]bool{
	"filename": true,
	"size":     true,
	"md5sum":   true,
	"sha1":     true,
	"sha256":   true,
	"sha512":   true,
}

func parseDebControl(data []byte) (*DebMeta, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), maxControlSize)

	var fields []DebField
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			if len(fields) > 0 {
				break
			}
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if len(fields) == 0 {
				return nil, fmt.Errorf("invalid control file: unexpected continuation line")
			}
			fields[len(fields)-1].Value += "\n" + line
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("invalid control line: %q", line)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !debFieldKeyRe.MatchString(k) {
			return nil, fmt.Errorf("invalid control field name: %q", k)
		}
		if strings.ContainsAny(v, "\r\x00") {
			return nil, fmt.Errorf("invalid control field value for %q", k)
		}
		fields = append(fields, DebField{Key: k, Value: v})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	m := &DebMeta{}
	seenSingle := map[string]bool{}
	for _, f := range fields {
		lk := strings.ToLower(f.Key)
		if skipControlFields[lk] {
			continue
		}
		switch lk {
		case "package", "version", "architecture":
			// Reject duplicate identity fields so an attacker cannot slip a
			// second Package: field past upload authorization while APT reads
			// the first one from the signed Packages index.
			if seenSingle[lk] {
				return nil, fmt.Errorf("duplicate debian control field %q", f.Key)
			}
			seenSingle[lk] = true
		}
		m.Fields = append(m.Fields, f)
		switch lk {
		case "package":
			m.Package = f.Value
		case "version":
			m.Version = f.Value
		case "architecture":
			m.Architecture = f.Value
		case "maintainer":
			m.Maintainer = f.Value
		case "description":
			m.Description = f.Value
		case "section":
			m.Section = f.Value
		case "priority":
			m.Priority = f.Value
		case "homepage":
			m.Homepage = f.Value
		case "source":
			m.Source = f.Value
		}
	}

	if !debPkgRe.MatchString(m.Package) {
		return nil, fmt.Errorf("invalid debian Package name %q", m.Package)
	}
	if !debVerRe.MatchString(m.Version) {
		return nil, fmt.Errorf("invalid debian Version %q", m.Version)
	}
	if !debArchRe.MatchString(m.Architecture) {
		return nil, fmt.Errorf("invalid debian Architecture %q", m.Architecture)
	}
	return m, nil
}

// DebIndexEntry is one package entry rendered into a Debian Packages file.
type DebIndexEntry struct {
	Meta     *DebMeta
	Filename string // path relative to APT repo root, e.g. pool/<dist>/<comp>/<pkg>/<file>
}

// BuildDebPackages generates the plain-text Packages index file.
func BuildDebPackages(entries []DebIndexEntry) []byte {
	sorted := make([]DebIndexEntry, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Meta.Package != sorted[j].Meta.Package {
			return sorted[i].Meta.Package < sorted[j].Meta.Package
		}
		if sorted[i].Meta.Version != sorted[j].Meta.Version {
			return sorted[i].Meta.Version < sorted[j].Meta.Version
		}
		return sorted[i].Filename < sorted[j].Filename
	})

	var buf bytes.Buffer
	for i, e := range sorted {
		if i > 0 {
			buf.WriteByte('\n')
		}
		for _, f := range e.Meta.Fields {
			if f.Value == "" {
				fmt.Fprintf(&buf, "%s:\n", f.Key)
			} else {
				fmt.Fprintf(&buf, "%s: %s\n", f.Key, f.Value)
			}
		}
		fmt.Fprintf(&buf, "Filename: %s\n", e.Filename)
		fmt.Fprintf(&buf, "Size: %d\n", e.Meta.Size)
		fmt.Fprintf(&buf, "MD5sum: %s\n", e.Meta.MD5)
		fmt.Fprintf(&buf, "SHA1: %s\n", e.Meta.SHA1)
		fmt.Fprintf(&buf, "SHA256: %s\n", e.Meta.SHA256)
		fmt.Fprintf(&buf, "SHA512: %s\n", e.Meta.SHA512)
	}
	if buf.Len() > 0 {
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// GzipBytes compresses data with deterministic gzip headers.
func GzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DebReleaseFile is an index file referenced inside a Debian Release file.
type DebReleaseFile struct {
	Path string // relative to dists/<dist>/, e.g. main/binary-amd64/Packages.gz
	Data []byte
}

// BuildDebRelease generates a Debian Release file listing checksums for files.
func BuildDebRelease(origin, label, dist string, components, archs []string, now time.Time, files []DebReleaseFile) []byte {
	comps := append([]string(nil), components...)
	sort.Strings(comps)
	as := append([]string(nil), archs...)
	sort.Strings(as)
	fs := append([]DebReleaseFile(nil), files...)
	sort.Slice(fs, func(i, j int) bool { return fs[i].Path < fs[j].Path })

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Origin: %s\n", origin)
	fmt.Fprintf(&buf, "Label: %s\n", label)
	fmt.Fprintf(&buf, "Suite: %s\n", dist)
	fmt.Fprintf(&buf, "Codename: %s\n", dist)
	fmt.Fprintf(&buf, "Date: %s\n", now.UTC().Format("Mon, 02 Jan 2006 15:04:05 UTC"))
	fmt.Fprintf(&buf, "Architectures: %s\n", strings.Join(as, " "))
	fmt.Fprintf(&buf, "Components: %s\n", strings.Join(comps, " "))

	buf.WriteString("MD5Sum:\n")
	for _, f := range fs {
		sum := md5.Sum(f.Data)
		fmt.Fprintf(&buf, " %x %d %s\n", sum, len(f.Data), f.Path)
	}
	buf.WriteString("SHA256:\n")
	for _, f := range fs {
		sum := sha256.Sum256(f.Data)
		fmt.Fprintf(&buf, " %x %d %s\n", sum, len(f.Data), f.Path)
	}
	buf.WriteString("SHA512:\n")
	for _, f := range fs {
		sum := sha512.Sum512(f.Data)
		fmt.Fprintf(&buf, " %x %d %s\n", sum, len(f.Data), f.Path)
	}
	return buf.Bytes()
}
