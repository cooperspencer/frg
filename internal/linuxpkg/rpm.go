package linuxpkg

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	rpmLeadSize          = 96
	rpmHeaderMax         = 32 << 20 // 32 MiB cap for RPM header store
	rpmMaxIndexCnt       = 65536
	rpmMaxFilePathsBytes = 2 << 20 // 2 MiB total cap across reconstructed file paths
	rpmMaxSinglePathLen  = 4096
	rpmMaxStringBytes    = 8 << 20 // cap on all strings taken from one header, see rpmHeader.take
)

var (
	rpmLeadMagic   = [4]byte{0xed, 0xab, 0xee, 0xdb}
	rpmHeaderMagic = [4]byte{0x8e, 0xad, 0xe8, 0x01}

	rpmNameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	rpmVersionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+~^]{0,127}$`) // RPM spec forbids '-' in Version and Release
	rpmGroupRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

// ValidRPMGroup checks an optional RPM repository group path (empty = default root repo).
func ValidRPMGroup(g string) bool {
	if g == "" {
		return true
	}
	if !rpmGroupRe.MatchString(g) {
		return false
	}
	for _, seg := range strings.Split(g, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == "repodata" || seg == "packages" || seg == "upload" || strings.HasSuffix(seg, ".repo") {
			return false
		}
	}
	return true
}

// RPM header value types.
const (
	rpmTypeNull        = 0
	rpmTypeChar        = 1
	rpmTypeInt8        = 2
	rpmTypeInt16       = 3
	rpmTypeInt32       = 4
	rpmTypeInt64       = 5
	rpmTypeString      = 6
	rpmTypeBin         = 7
	rpmTypeStringArray = 8
	rpmTypeI18NString  = 9
)

// RPM main header tag numbers.
const (
	rpmTagName            = 1000
	rpmTagVersion         = 1001
	rpmTagRelease         = 1002
	rpmTagEpoch           = 1003
	rpmTagSummary         = 1004
	rpmTagDescription     = 1005
	rpmTagBuildTime       = 1006
	rpmTagBuildHost       = 1007
	rpmTagSize            = 1009
	rpmTagVendor          = 1011
	rpmTagLicense         = 1014
	rpmTagPackager        = 1015
	rpmTagGroup           = 1016
	rpmTagURL             = 1020
	rpmTagArch            = 1022
	rpmTagFileModes       = 1030 // RPMTAG_FILEMODES is 1030
	rpmTagFileFlags       = 1037 // RPMTAG_FILEFLAGS is 1037
	rpmTagSourceRPM       = 1044
	rpmTagArchiveSize     = 1046
	rpmTagProvideName     = 1047
	rpmTagRequireFlags    = 1048
	rpmTagRequireName     = 1049
	rpmTagRequireVersion  = 1050
	rpmTagConflictFlags   = 1053
	rpmTagConflictName    = 1054
	rpmTagConflictVersion = 1055
	rpmTagChangelogTime   = 1080
	rpmTagChangelogName   = 1081
	rpmTagChangelogText   = 1082
	rpmTagObsoleteName    = 1090
	rpmTagSourcePackage   = 1106
	rpmTagProvideFlags    = 1112
	rpmTagProvideVersion  = 1113
	rpmTagObsoleteFlags   = 1114
	rpmTagObsoleteVersion = 1115
	rpmTagDirIndexes      = 1116
	rpmTagBaseNames       = 1117
	rpmTagDirNames        = 1118
	rpmTagLongSize        = 1146
	rpmTagLongArchiveSize = 1147
)

// RPMMeta holds metadata extracted from an .rpm file header.
type RPMMeta struct {
	Name          string         `json:"name"`
	Version       string         `json:"version"`
	Release       string         `json:"release"`
	Epoch         string         `json:"epoch"`
	Arch          string         `json:"arch"`
	Summary       string         `json:"summary,omitempty"`
	Description   string         `json:"description,omitempty"`
	License       string         `json:"license,omitempty"`
	Vendor        string         `json:"vendor,omitempty"`
	Group         string         `json:"group,omitempty"`
	URL           string         `json:"url,omitempty"`
	Packager      string         `json:"packager,omitempty"`
	BuildHost     string         `json:"build_host,omitempty"`
	SourceRPM     string         `json:"source_rpm,omitempty"`
	BuildTime     int64          `json:"build_time"`
	InstalledSize int64          `json:"installed_size"`
	ArchiveSize   int64          `json:"archive_size"`
	PackageSize   int64          `json:"package_size"`
	HeaderStart   int64          `json:"header_start"`
	HeaderEnd     int64          `json:"header_end"`
	SHA256        string         `json:"sha256"`
	Provides      []RPMEntry     `json:"provides,omitempty"`
	Requires      []RPMEntry     `json:"requires,omitempty"`
	Conflicts     []RPMEntry     `json:"conflicts,omitempty"`
	Obsoletes     []RPMEntry     `json:"obsoletes,omitempty"`
	Files         []RPMFile      `json:"files,omitempty"`
	Changelogs    []RPMChangelog `json:"changelogs,omitempty"`
}

type RPMEntry struct {
	Name    string `json:"name"`
	Flags   string `json:"flags,omitempty"`
	Epoch   string `json:"epoch,omitempty"`
	Version string `json:"version,omitempty"`
	Release string `json:"release,omitempty"`
	Pre     bool   `json:"pre,omitempty"`
}

type RPMFile struct {
	Path string `json:"path"`
	Type string `json:"type,omitempty"` // "", "dir", "ghost"
}

type RPMChangelog struct {
	Author string `json:"author"`
	Date   int64  `json:"date"`
	Text   string `json:"text"`
}

// FullVersion returns [epoch:]version-release (or version-release when epoch is 0).
func (m *RPMMeta) FullVersion() string {
	if m.Epoch != "" && m.Epoch != "0" {
		return fmt.Sprintf("%s:%s-%s", m.Epoch, m.Version, m.Release)
	}
	return fmt.Sprintf("%s-%s", m.Version, m.Release)
}

// Filename returns the canonical RPM filename: <name>-<version>-<release>.<arch>.rpm.
func (m *RPMMeta) Filename() string {
	return fmt.Sprintf("%s-%s-%s.%s.rpm", m.Name, m.Version, m.Release, m.Arch)
}

type rpmIndexEntry struct {
	tag    uint32
	typ    uint32
	offset uint32
	count  uint32
}

type rpmHeader struct {
	entries map[uint32]rpmIndexEntry
	store   []byte
	start   int64
	end     int64
	strings int // bytes taken from store as strings, see take
}

// take copies a string out of the store. Any number of tags can point at the
// same bytes, so what the store's size limits is not what is copied: past
// rpmMaxStringBytes nothing more is, and ParseRPM refuses the package.
func (h *rpmHeader) take(b []byte) string {
	h.strings += len(b)
	if h.strings > rpmMaxStringBytes {
		return ""
	}
	return string(b)
}

func readRPMHeader(r io.ReadSeeker) (*rpmHeader, error) {
	start, err := r.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	var intro [16]byte
	if _, err := io.ReadFull(r, intro[:]); err != nil {
		return nil, fmt.Errorf("read rpm header intro: %w", err)
	}
	if [4]byte(intro[0:4]) != rpmHeaderMagic {
		return nil, fmt.Errorf("invalid rpm header magic %x", intro[0:4])
	}
	nindex := binary.BigEndian.Uint32(intro[8:12])
	hsize := binary.BigEndian.Uint32(intro[12:16])
	if nindex > rpmMaxIndexCnt || hsize > rpmHeaderMax {
		return nil, fmt.Errorf("rpm header too large (nindex=%d, hsize=%d)", nindex, hsize)
	}
	idxBuf := make([]byte, int(nindex)*16)
	if _, err := io.ReadFull(r, idxBuf); err != nil {
		return nil, fmt.Errorf("read rpm header index: %w", err)
	}
	storeBuf := make([]byte, hsize)
	if _, err := io.ReadFull(r, storeBuf); err != nil {
		return nil, fmt.Errorf("read rpm header store: %w", err)
	}
	entries := make(map[uint32]rpmIndexEntry, nindex)
	for i := uint32(0); i < nindex; i++ {
		off := int(i) * 16
		e := rpmIndexEntry{
			tag:    binary.BigEndian.Uint32(idxBuf[off : off+4]),
			typ:    binary.BigEndian.Uint32(idxBuf[off+4 : off+8]),
			offset: binary.BigEndian.Uint32(idxBuf[off+8 : off+12]),
			count:  binary.BigEndian.Uint32(idxBuf[off+12 : off+16]),
		}
		entries[e.tag] = e
	}
	end := start + 16 + int64(len(idxBuf)) + int64(len(storeBuf))
	return &rpmHeader{entries: entries, store: storeBuf, start: start, end: end}, nil
}

func (h *rpmHeader) getString(tag uint32) string {
	e, ok := h.entries[tag]
	if !ok || (e.typ != rpmTypeString && e.typ != rpmTypeI18NString && e.typ != rpmTypeStringArray) {
		return ""
	}
	if int(e.offset) >= len(h.store) {
		return ""
	}
	rest := h.store[e.offset:]
	if i := bytes.IndexByte(rest, 0); i >= 0 {
		rest = rest[:i]
	}
	return h.take(rest)
}

const maxRPMStringArray = 65536

func (h *rpmHeader) getStrings(tag uint32) []string {
	return h.firstStrings(tag, maxRPMStringArray)
}

// firstStrings is getStrings for at most n strings.
func (h *rpmHeader) firstStrings(tag uint32, n uint32) []string {
	e, ok := h.entries[tag]
	if !ok || (e.typ != rpmTypeStringArray && e.typ != rpmTypeI18NString && e.typ != rpmTypeString) {
		return nil
	}
	if int(e.offset) >= len(h.store) {
		return nil
	}
	limit := min(e.count, n)
	rest := h.store[e.offset:]
	out := make([]string, 0, min(limit, 1024))
	for i := uint32(0); i < limit && len(rest) > 0; i++ {
		idx := bytes.IndexByte(rest, 0)
		if idx < 0 {
			out = append(out, h.take(rest))
			break
		}
		out = append(out, h.take(rest[:idx]))
		rest = rest[idx+1:]
	}
	return out
}

func (h *rpmHeader) getInt64(tag uint32) (int64, bool) {
	e, ok := h.entries[tag]
	if !ok || e.count == 0 {
		return 0, false
	}
	off := int(e.offset)
	switch e.typ {
	case rpmTypeInt8:
		if off+1 > len(h.store) {
			return 0, false
		}
		return int64(h.store[off]), true
	case rpmTypeInt16:
		if off+2 > len(h.store) {
			return 0, false
		}
		return int64(binary.BigEndian.Uint16(h.store[off : off+2])), true
	case rpmTypeInt32:
		if off+4 > len(h.store) {
			return 0, false
		}
		return int64(binary.BigEndian.Uint32(h.store[off : off+4])), true
	case rpmTypeInt64:
		if off+8 > len(h.store) {
			return 0, false
		}
		return int64(binary.BigEndian.Uint64(h.store[off : off+8])), true
	}
	return 0, false
}

func (h *rpmHeader) getUint32s(tag uint32) []uint32 {
	e, ok := h.entries[tag]
	if !ok || e.typ != rpmTypeInt32 {
		return nil
	}
	off := int(e.offset)
	need := off + int(e.count)*4
	if need > len(h.store) || need < off {
		return nil
	}
	out := make([]uint32, e.count)
	for i := uint32(0); i < e.count; i++ {
		p := off + int(i)*4
		out[i] = binary.BigEndian.Uint32(h.store[p : p+4])
	}
	return out
}

func (h *rpmHeader) getUint16s(tag uint32) []uint16 {
	e, ok := h.entries[tag]
	if !ok || e.typ != rpmTypeInt16 {
		return nil
	}
	off := int(e.offset)
	need := off + int(e.count)*2
	if need > len(h.store) || need < off {
		return nil
	}
	out := make([]uint16, e.count)
	for i := uint32(0); i < e.count; i++ {
		p := off + int(i)*2
		out[i] = binary.BigEndian.Uint16(h.store[p : p+2])
	}
	return out
}

// ParseRPM parses the binary lead and headers of an .rpm file on disk.
func ParseRPM(filePath string) (*RPMMeta, error) {
	fh, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer fh.Close()

	hSHA256 := sha256.New()
	pkgSize, err := io.Copy(hSHA256, fh)
	if err != nil {
		return nil, err
	}
	if _, err := fh.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	var lead [rpmLeadSize]byte
	if _, err := io.ReadFull(fh, lead[:]); err != nil {
		return nil, fmt.Errorf("not a valid .rpm file (truncated lead): %w", err)
	}
	if [4]byte(lead[0:4]) != rpmLeadMagic {
		return nil, fmt.Errorf("not a valid .rpm file (bad magic)")
	}
	isSourceLead := binary.BigEndian.Uint16(lead[6:8]) == 1

	// Signature header (padded to 8-byte boundary).
	sigHdr, err := readRPMHeader(fh)
	if err != nil {
		return nil, fmt.Errorf("rpm signature header: %w", err)
	}
	if rem := len(sigHdr.store) % 8; rem != 0 {
		if _, err := fh.Seek(int64(8-rem), io.SeekCurrent); err != nil {
			return nil, fmt.Errorf("rpm signature padding: %w", err)
		}
	}

	// Main header.
	hdr, err := readRPMHeader(fh)
	if err != nil {
		return nil, fmt.Errorf("rpm main header: %w", err)
	}

	m := &RPMMeta{
		Name:        hdr.getString(rpmTagName),
		Version:     hdr.getString(rpmTagVersion),
		Release:     hdr.getString(rpmTagRelease),
		Arch:        hdr.getString(rpmTagArch),
		Summary:     hdr.getString(rpmTagSummary),
		Description: hdr.getString(rpmTagDescription),
		License:     hdr.getString(rpmTagLicense),
		Vendor:      hdr.getString(rpmTagVendor),
		Group:       hdr.getString(rpmTagGroup),
		URL:         hdr.getString(rpmTagURL),
		Packager:    hdr.getString(rpmTagPackager),
		BuildHost:   hdr.getString(rpmTagBuildHost),
		SourceRPM:   hdr.getString(rpmTagSourceRPM),
		PackageSize: pkgSize,
		HeaderStart: hdr.start,
		HeaderEnd:   hdr.end,
		SHA256:      hex.EncodeToString(hSHA256.Sum(nil)),
	}
	if _, isSrcTag := hdr.entries[rpmTagSourcePackage]; isSrcTag || (isSourceLead && m.SourceRPM == "") {
		m.Arch = "src"
	}
	if ep, ok := hdr.getInt64(rpmTagEpoch); ok {
		m.Epoch = strconv.FormatInt(ep, 10)
	} else {
		m.Epoch = "0"
	}
	if bt, ok := hdr.getInt64(rpmTagBuildTime); ok {
		m.BuildTime = bt
	}
	if sz, ok := hdr.getInt64(rpmTagLongSize); ok {
		m.InstalledSize = sz
	} else if sz, ok := hdr.getInt64(rpmTagSize); ok {
		m.InstalledSize = sz
	}
	if asz, ok := hdr.getInt64(rpmTagLongArchiveSize); ok {
		m.ArchiveSize = asz
	} else if asz, ok := hdr.getInt64(rpmTagArchiveSize); ok {
		m.ArchiveSize = asz
	}

	if !rpmNameRe.MatchString(m.Name) {
		return nil, fmt.Errorf("invalid rpm Name %q", m.Name)
	}
	if !rpmVersionRe.MatchString(m.Version) {
		return nil, fmt.Errorf("invalid rpm Version %q", m.Version)
	}
	if !rpmVersionRe.MatchString(m.Release) {
		return nil, fmt.Errorf("invalid rpm Release %q", m.Release)
	}
	if !rpmVersionRe.MatchString(m.Arch) {
		return nil, fmt.Errorf("invalid rpm Arch %q", m.Arch)
	}

	m.Provides = parseRPMDeps(hdr, rpmTagProvideName, rpmTagProvideFlags, rpmTagProvideVersion, false)
	m.Requires = parseRPMDeps(hdr, rpmTagRequireName, rpmTagRequireFlags, rpmTagRequireVersion, true)
	m.Conflicts = parseRPMDeps(hdr, rpmTagConflictName, rpmTagConflictFlags, rpmTagConflictVersion, false)
	m.Obsoletes = parseRPMDeps(hdr, rpmTagObsoleteName, rpmTagObsoleteFlags, rpmTagObsoleteVersion, false)

	// Reconstruct file paths from DIRNAMES + DIRINDEXES + BASENAMES, bounding
	// per-path and total allocated bytes to prevent quadratic OOM expansion
	// (e.g. one large dirName repeated across 65,536 baseNames).
	dirNames := hdr.getStrings(rpmTagDirNames)
	dirIndexes := hdr.getUint32s(rpmTagDirIndexes)
	baseNames := hdr.getStrings(rpmTagBaseNames)
	fileModes := hdr.getUint16s(rpmTagFileModes)
	fileFlags := hdr.getUint32s(rpmTagFileFlags)
	var totalPathBytes int
	for i, base := range baseNames {
		var dir string
		if i < len(dirIndexes) && int(dirIndexes[i]) < len(dirNames) {
			dir = dirNames[dirIndexes[i]]
		}
		pathLen := len(dir) + len(base)
		if pathLen > rpmMaxSinglePathLen {
			return nil, fmt.Errorf("rpm file path exceeds maximum length (%d bytes)", rpmMaxSinglePathLen)
		}
		totalPathBytes += pathLen
		if totalPathBytes > rpmMaxFilePathsBytes {
			return nil, fmt.Errorf("rpm file list exceeds maximum total size (%d bytes)", rpmMaxFilePathsBytes)
		}
		typ := ""
		if i < len(fileFlags) && fileFlags[i]&(1<<6) != 0 { // RPMFILE_GHOST
			typ = "ghost"
		} else if i < len(fileModes) && fileModes[i]&0o170000 == 0o040000 { // S_IFDIR
			typ = "dir"
		}
		m.Files = append(m.Files, RPMFile{Path: dir + base, Type: typ})
	}

	// Changelogs (up to 10 most recent entries, matching createrepo_c default).
	clTimes := hdr.getUint32s(rpmTagChangelogTime)
	clNames := hdr.firstStrings(rpmTagChangelogName, 10)
	clTexts := hdr.firstStrings(rpmTagChangelogText, 10)
	for i := range min(len(clTimes), len(clNames), len(clTexts)) {
		m.Changelogs = append(m.Changelogs, RPMChangelog{
			Author: clNames[i],
			Date:   int64(clTimes[i]),
			Text:   clTexts[i],
		})
	}
	if hdr.strings > rpmMaxStringBytes {
		return nil, fmt.Errorf("rpm header strings exceed maximum total size (%d bytes)", rpmMaxStringBytes)
	}

	return m, nil
}

func parseRPMDeps(hdr *rpmHeader, nameTag, flagsTag, verTag uint32, trackPre bool) []RPMEntry {
	names := hdr.getStrings(nameTag)
	flags := hdr.getUint32s(flagsTag)
	vers := hdr.getStrings(verTag)
	var out []RPMEntry
	for i, name := range names {
		if name == "" {
			continue
		}
		var fl uint32
		if i < len(flags) {
			fl = flags[i]
		}
		var evr string
		if i < len(vers) {
			evr = vers[i]
		}
		entry := RPMEntry{Name: name}
		if flagStr := rpmSenseString(fl); flagStr != "" && evr != "" {
			entry.Flags = flagStr
			entry.Epoch, entry.Version, entry.Release = splitEVR(evr)
		}
		// RPMSENSE_PREREQ (0x40), SCRIPT_PRE (0x200), SCRIPT_POST (0x400),
		// SCRIPT_PREUN (0x800), SCRIPT_POSTUN (0x1000)
		if trackPre && fl&(0x40|0x200|0x400|0x800|0x1000) != 0 {
			entry.Pre = true
		}
		out = append(out, entry)
	}
	return out
}

func rpmSenseString(fl uint32) string {
	switch fl & 0x0e {
	case 0x02:
		return "LT"
	case 0x04:
		return "GT"
	case 0x08:
		return "EQ"
	case 0x0a:
		return "LE"
	case 0x0c:
		return "GE"
	default:
		return ""
	}
}

func splitEVR(s string) (epoch, ver, rel string) {
	epoch = "0"
	if e, rest, ok := strings.Cut(s, ":"); ok {
		epoch, s = e, rest
	}
	if v, r, ok := strings.Cut(s, "-"); ok {
		return epoch, v, r
	}
	return epoch, s, ""
}

// ---------------------------------------------------------------- repodata XML

// RPMIndexEntry is one package included in repodata generation.
type RPMIndexEntry struct {
	Meta     *RPMMeta
	Location string // relative href, e.g. packages/<arch>/<file>
	FileTime int64  // upload unix timestamp
}

// RPMRepodata holds the generated YUM/DNF metadata files.
type RPMRepodata struct {
	RepomdXML     []byte
	PrimaryName   string
	PrimaryGZ     []byte
	FilelistsName string
	FilelistsGZ   []byte
	OtherName     string
	OtherGZ       []byte
}

// BuildRPMMetadata generates primary.xml.gz, filelists.xml.gz, other.xml.gz,
// and repomd.xml for entries.
func BuildRPMMetadata(entries []RPMIndexEntry, now time.Time) (*RPMRepodata, error) {
	sorted := make([]RPMIndexEntry, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Meta.Name != sorted[j].Meta.Name {
			return sorted[i].Meta.Name < sorted[j].Meta.Name
		}
		if sorted[i].Meta.FullVersion() != sorted[j].Meta.FullVersion() {
			return sorted[i].Meta.FullVersion() < sorted[j].Meta.FullVersion()
		}
		return sorted[i].Meta.Arch < sorted[j].Meta.Arch
	})

	primaryRaw, err := marshalPrimaryXML(sorted)
	if err != nil {
		return nil, err
	}
	filelistsRaw, err := marshalFilelistsXML(sorted)
	if err != nil {
		return nil, err
	}
	otherRaw, err := marshalOtherXML(sorted)
	if err != nil {
		return nil, err
	}

	primaryGZ, err := GzipBytes(primaryRaw)
	if err != nil {
		return nil, err
	}
	filelistsGZ, err := GzipBytes(filelistsRaw)
	if err != nil {
		return nil, err
	}
	otherGZ, err := GzipBytes(otherRaw)
	if err != nil {
		return nil, err
	}

	ts := now.UTC().Unix()
	makeData := func(typ string, raw, gz []byte) (xmlRepomdData, string) {
		openSum := sha256.Sum256(raw)
		gzSum := sha256.Sum256(gz)
		gzHex := hex.EncodeToString(gzSum[:])
		fname := gzHex + "-" + typ + ".xml.gz"
		return xmlRepomdData{
			Type:         typ,
			Checksum:     xmlChecksum{Type: "sha256", Value: gzHex},
			OpenChecksum: xmlChecksum{Type: "sha256", Value: hex.EncodeToString(openSum[:])},
			Location:     xmlLocation{Href: "repodata/" + fname},
			Timestamp:    ts,
			Size:         len(gz),
			OpenSize:     len(raw),
		}, fname
	}

	pData, pName := makeData("primary", primaryRaw, primaryGZ)
	fData, fName := makeData("filelists", filelistsRaw, filelistsGZ)
	oData, oName := makeData("other", otherRaw, otherGZ)

	repomd := xmlRepomd{
		XMLNS:    "http://linux.duke.edu/metadata/repo",
		XMLNSRpm: "http://linux.duke.edu/metadata/rpm",
		Revision: ts,
		Data:     []xmlRepomdData{pData, fData, oData},
	}
	repomdXML, err := marshalXMLDoc(repomd)
	if err != nil {
		return nil, err
	}
	return &RPMRepodata{
		RepomdXML:     repomdXML,
		PrimaryName:   pName,
		PrimaryGZ:     primaryGZ,
		FilelistsName: fName,
		FilelistsGZ:   filelistsGZ,
		OtherName:     oName,
		OtherGZ:       otherGZ,
	}, nil
}

// BuildRPMRepoFile builds a ready-to-use DNF/YUM .repo configuration file.
func BuildRPMRepoFile(id, name, baseURL, gpgKeyURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\n", id)
	fmt.Fprintf(&b, "name=%s\n", name)
	fmt.Fprintf(&b, "baseurl=%s\n", baseURL)
	b.WriteString("enabled=1\n")
	b.WriteString("gpgcheck=0\n")
	b.WriteString("repo_gpgcheck=1\n")
	fmt.Fprintf(&b, "gpgkey=%s\n", gpgKeyURL)
	return b.String()
}

func marshalXMLDoc(v any) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// ---------------------------------------------------------------- XML structs

type xmlChecksum struct {
	Type  string `xml:"type,attr"`
	PkgID string `xml:"pkgid,attr,omitempty"`
	Value string `xml:",chardata"`
}

type xmlLocation struct {
	Href string `xml:"href,attr"`
}

type xmlVersion struct {
	Epoch string `xml:"epoch,attr"`
	Ver   string `xml:"ver,attr"`
	Rel   string `xml:"rel,attr"`
}

type xmlRepomd struct {
	XMLName  xml.Name        `xml:"repomd"`
	XMLNS    string          `xml:"xmlns,attr"`
	XMLNSRpm string          `xml:"xmlns:rpm,attr"`
	Revision int64           `xml:"revision"`
	Data     []xmlRepomdData `xml:"data"`
}

type xmlRepomdData struct {
	Type         string      `xml:"type,attr"`
	Checksum     xmlChecksum `xml:"checksum"`
	OpenChecksum xmlChecksum `xml:"open-checksum"`
	Location     xmlLocation `xml:"location"`
	Timestamp    int64       `xml:"timestamp"`
	Size         int         `xml:"size"`
	OpenSize     int         `xml:"open-size"`
}

type xmlPrimaryMetadata struct {
	XMLName  xml.Name            `xml:"metadata"`
	XMLNS    string              `xml:"xmlns,attr"`
	XMLNSRpm string              `xml:"xmlns:rpm,attr"`
	Packages int                 `xml:"packages,attr"`
	Items    []xmlPrimaryPackage `xml:"package"`
}

type xmlPrimaryPackage struct {
	Type        string           `xml:"type,attr"`
	Name        string           `xml:"name"`
	Arch        string           `xml:"arch"`
	Version     xmlVersion       `xml:"version"`
	Checksum    xmlChecksum      `xml:"checksum"`
	Summary     string           `xml:"summary"`
	Description string           `xml:"description"`
	Packager    string           `xml:"packager"`
	URL         string           `xml:"url"`
	Time        xmlPkgTime       `xml:"time"`
	Size        xmlPkgSize       `xml:"size"`
	Location    xmlLocation      `xml:"location"`
	Format      xmlPrimaryFormat `xml:"format"`
}

type xmlPkgTime struct {
	File  int64 `xml:"file,attr"`
	Build int64 `xml:"build,attr"`
}

type xmlPkgSize struct {
	Package   int64 `xml:"package,attr"`
	Installed int64 `xml:"installed,attr"`
	Archive   int64 `xml:"archive,attr"`
}

type xmlHeaderRange struct {
	Start int64 `xml:"start,attr"`
	End   int64 `xml:"end,attr"`
}

type xmlPrimaryFormat struct {
	License     string          `xml:"rpm:license"`
	Vendor      string          `xml:"rpm:vendor"`
	Group       string          `xml:"rpm:group"`
	BuildHost   string          `xml:"rpm:buildhost"`
	SourceRPM   string          `xml:"rpm:sourcerpm"`
	HeaderRange xmlHeaderRange  `xml:"rpm:header-range"`
	Provides    *xmlEntryList   `xml:"rpm:provides,omitempty"`
	Requires    *xmlEntryList   `xml:"rpm:requires,omitempty"`
	Conflicts   *xmlEntryList   `xml:"rpm:conflicts,omitempty"`
	Obsoletes   *xmlEntryList   `xml:"rpm:obsoletes,omitempty"`
	Files       []xmlRPMFileTag `xml:"file,omitempty"`
}

type xmlEntryList struct {
	Entries []xmlRPMEntry `xml:"rpm:entry"`
}

type xmlRPMEntry struct {
	Name  string `xml:"name,attr"`
	Flags string `xml:"flags,attr,omitempty"`
	Epoch string `xml:"epoch,attr,omitempty"`
	Ver   string `xml:"ver,attr,omitempty"`
	Rel   string `xml:"rel,attr,omitempty"`
	Pre   string `xml:"pre,attr,omitempty"`
}

type xmlRPMFileTag struct {
	Type string `xml:"type,attr,omitempty"`
	Path string `xml:",chardata"`
}

func toXMLEntryList(in []RPMEntry) *xmlEntryList {
	if len(in) == 0 {
		return nil
	}
	out := make([]xmlRPMEntry, len(in))
	for i, e := range in {
		pre := ""
		if e.Pre {
			pre = "1"
		}
		out[i] = xmlRPMEntry{Name: e.Name, Flags: e.Flags, Epoch: e.Epoch, Ver: e.Version, Rel: e.Release, Pre: pre}
	}
	return &xmlEntryList{Entries: out}
}

func isPrimaryFile(p string) bool {
	return strings.HasPrefix(p, "/etc/") || strings.Contains(p, "bin/") || p == "/usr/lib/sendmail"
}

func marshalPrimaryXML(entries []RPMIndexEntry) ([]byte, error) {
	doc := xmlPrimaryMetadata{
		XMLNS:    "http://linux.duke.edu/metadata/common",
		XMLNSRpm: "http://linux.duke.edu/metadata/rpm",
		Packages: len(entries),
		Items:    make([]xmlPrimaryPackage, 0, len(entries)),
	}
	for _, e := range entries {
		m := e.Meta
		var pfiles []xmlRPMFileTag
		for _, f := range m.Files {
			if isPrimaryFile(f.Path) {
				pfiles = append(pfiles, xmlRPMFileTag{Type: f.Type, Path: f.Path})
			}
		}
		doc.Items = append(doc.Items, xmlPrimaryPackage{
			Type:        "rpm",
			Name:        m.Name,
			Arch:        m.Arch,
			Version:     xmlVersion{Epoch: m.Epoch, Ver: m.Version, Rel: m.Release},
			Checksum:    xmlChecksum{Type: "sha256", PkgID: "YES", Value: m.SHA256},
			Summary:     m.Summary,
			Description: m.Description,
			Packager:    m.Packager,
			URL:         m.URL,
			Time:        xmlPkgTime{File: e.FileTime, Build: m.BuildTime},
			Size:        xmlPkgSize{Package: m.PackageSize, Installed: m.InstalledSize, Archive: m.ArchiveSize},
			Location:    xmlLocation{Href: e.Location},
			Format: xmlPrimaryFormat{
				License:     m.License,
				Vendor:      m.Vendor,
				Group:       m.Group,
				BuildHost:   m.BuildHost,
				SourceRPM:   m.SourceRPM,
				HeaderRange: xmlHeaderRange{Start: m.HeaderStart, End: m.HeaderEnd},
				Provides:    toXMLEntryList(m.Provides),
				Requires:    toXMLEntryList(m.Requires),
				Conflicts:   toXMLEntryList(m.Conflicts),
				Obsoletes:   toXMLEntryList(m.Obsoletes),
				Files:       pfiles,
			},
		})
	}
	return marshalXMLDoc(doc)
}

type xmlFilelistsDoc struct {
	XMLName  xml.Name            `xml:"filelists"`
	XMLNS    string              `xml:"xmlns,attr"`
	Packages int                 `xml:"packages,attr"`
	Items    []xmlFilelistsEntry `xml:"package"`
}

type xmlFilelistsEntry struct {
	PkgID   string          `xml:"pkgid,attr"`
	Name    string          `xml:"name,attr"`
	Arch    string          `xml:"arch,attr"`
	Version xmlVersion      `xml:"version"`
	Files   []xmlRPMFileTag `xml:"file"`
}

func marshalFilelistsXML(entries []RPMIndexEntry) ([]byte, error) {
	doc := xmlFilelistsDoc{
		XMLNS:    "http://linux.duke.edu/metadata/filelists",
		Packages: len(entries),
		Items:    make([]xmlFilelistsEntry, 0, len(entries)),
	}
	for _, e := range entries {
		m := e.Meta
		files := make([]xmlRPMFileTag, len(m.Files))
		for i, f := range m.Files {
			files[i] = xmlRPMFileTag{Type: f.Type, Path: f.Path}
		}
		doc.Items = append(doc.Items, xmlFilelistsEntry{
			PkgID:   m.SHA256,
			Name:    m.Name,
			Arch:    m.Arch,
			Version: xmlVersion{Epoch: m.Epoch, Ver: m.Version, Rel: m.Release},
			Files:   files,
		})
	}
	return marshalXMLDoc(doc)
}

type xmlOtherDoc struct {
	XMLName  xml.Name        `xml:"otherdata"`
	XMLNS    string          `xml:"xmlns,attr"`
	Packages int             `xml:"packages,attr"`
	Items    []xmlOtherEntry `xml:"package"`
}

type xmlOtherEntry struct {
	PkgID      string             `xml:"pkgid,attr"`
	Name       string             `xml:"name,attr"`
	Arch       string             `xml:"arch,attr"`
	Version    xmlVersion         `xml:"version"`
	Changelogs []xmlChangelogItem `xml:"changelog"`
}

type xmlChangelogItem struct {
	Author string `xml:"author,attr"`
	Date   int64  `xml:"date,attr"`
	Text   string `xml:",chardata"`
}

func marshalOtherXML(entries []RPMIndexEntry) ([]byte, error) {
	doc := xmlOtherDoc{
		XMLNS:    "http://linux.duke.edu/metadata/other",
		Packages: len(entries),
		Items:    make([]xmlOtherEntry, 0, len(entries)),
	}
	for _, e := range entries {
		m := e.Meta
		cls := make([]xmlChangelogItem, len(m.Changelogs))
		for i, c := range m.Changelogs {
			cls[i] = xmlChangelogItem(c)
		}
		doc.Items = append(doc.Items, xmlOtherEntry{
			PkgID:      m.SHA256,
			Name:       m.Name,
			Arch:       m.Arch,
			Version:    xmlVersion{Epoch: m.Epoch, Ver: m.Version, Rel: m.Release},
			Changelogs: cls,
		})
	}
	return marshalXMLDoc(doc)
}
