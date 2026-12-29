package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
)

func firstSARIFPFP(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if v := ci.CleanText(m[k], 128); v != "" {
			return v
		}
	}
	return ""
}

// ------------------------------------------------------------------ LCOV

// parseLCOV parses an LCOV tracefile (SF:/DA:/LF:/LH:/end_of_record) with
// strict line-count bounds. If LF/LH summary lines are missing for a record,
// line coverage is computed from the record's DA: entries.
func parseLCOV(dst *ci.TestReport, r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)

	var (
		linesRead  int
		records    int
		totalLines int64
		totalHit   int64
		inRecord   bool
		hasLF      bool
		hasLH      bool
		recLF      int64
		recLH      int64
		daLines    map[int]bool
	)
	flush := func() {
		if !inRecord {
			return
		}
		if hasLF && (hasLH || len(daLines) == 0) {
			lf := min(max(recLF, 0), ci.MaxReportCount)
			lh := min(max(recLH, 0), lf)
			totalLines = min(totalLines+lf, ci.MaxReportCount)
			totalHit = min(totalHit+lh, totalLines)
		} else if len(daLines) > 0 {
			var lf, lh int64
			for _, hit := range daLines {
				lf++
				if hit {
					lh++
				}
			}
			totalLines = min(totalLines+lf, ci.MaxReportCount)
			totalHit = min(totalHit+lh, totalLines)
		}
		records++
		inRecord = false
		hasLF, hasLH = false, false
		recLF, recLH = 0, 0
		daLines = nil
	}

	for sc.Scan() {
		linesRead++
		if linesRead > ci.MaxLCOVLines {
			return fmt.Errorf("LCOV report exceeds limit of %d lines", ci.MaxLCOVLines)
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "TN:") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "SF:"):
			if inRecord {
				flush()
			}
			inRecord = true
			daLines = map[int]bool{}
		case line == "end_of_record":
			flush()
		case strings.HasPrefix(line, "LF:"):
			if !inRecord {
				inRecord = true
			}
			v, err := strconv.ParseInt(strings.TrimSpace(line[3:]), 10, 64)
			if err != nil || v < 0 {
				return fmt.Errorf("invalid LCOV LF line %q", ci.CleanText(line, 64))
			}
			recLF, hasLF = v, true
		case strings.HasPrefix(line, "LH:"):
			if !inRecord {
				inRecord = true
			}
			v, err := strconv.ParseInt(strings.TrimSpace(line[3:]), 10, 64)
			if err != nil || v < 0 {
				return fmt.Errorf("invalid LCOV LH line %q", ci.CleanText(line, 64))
			}
			recLH, hasLH = v, true
		case strings.HasPrefix(line, "DA:"):
			if !inRecord {
				inRecord = true
				daLines = map[int]bool{}
			}
			parts := strings.Split(line[3:], ",")
			if len(parts) < 2 {
				continue
			}
			ln, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
			hits, err2 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			if err1 != nil || err2 != nil || ln <= 0 {
				continue
			}
			if len(daLines) < ci.MaxGoCoverBlocks {
				if hits > 0 {
					daLines[ln] = true
				} else if _, exists := daLines[ln]; !exists {
					daLines[ln] = false
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("invalid LCOV report: %w", err)
	}
	flush()
	if records == 0 {
		return errors.New("not a valid LCOV report (no records found)")
	}
	dst.Lines = min(dst.Lines+totalLines, ci.MaxReportCount)
	dst.Covered = min(dst.Covered+totalHit, dst.Lines)
	return nil
}

// ------------------------------------------------------------------ Trivy JSON

type trivyDoc struct {
	SchemaVersion int           `json:"SchemaVersion"`
	ArtifactName  string        `json:"ArtifactName"`
	Results       []trivyResult `json:"Results"`
}

type trivyResult struct {
	Target            string               `json:"Target"`
	Class             string               `json:"Class"`
	Type              string               `json:"Type"`
	Vulnerabilities   []trivyVuln          `json:"Vulnerabilities"`
	Misconfigurations []trivyMisconfig     `json:"Misconfigurations"`
	Secrets           []trivySecretFinding `json:"Secrets"`
}

type trivyVuln struct {
	VulnerabilityID  string `json:"VulnerabilityID"`
	PkgName          string `json:"PkgName"`
	InstalledVersion string `json:"InstalledVersion"`
	FixedVersion     string `json:"FixedVersion"`
	Title            string `json:"Title"`
	Description      string `json:"Description"`
	Severity         string `json:"Severity"`
}

type trivyMisconfig struct {
	ID         string `json:"ID"`
	Title      string `json:"Title"`
	Message    string `json:"Message"`
	Severity   string `json:"Severity"`
	Status     string `json:"Status"`
	CauseMeta  struct {
		StartLine int `json:"StartLine"`
	} `json:"CauseMetadata"`
}

// trivySecretFinding intentionally omits the raw `Match` field so leaked secret
// values from Trivy JSON never enter FRG's stored report summaries.
type trivySecretFinding struct {
	RuleID    string `json:"RuleID"`
	Category  string `json:"Category"`
	Severity  string `json:"Severity"`
	Title     string `json:"Title"`
	StartLine int    `json:"StartLine"`
}

func parseTrivy(dst *ci.TestReport, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if err := checkJSONDepth(raw, ci.MaxReportJSONDepth); err != nil {
		return err
	}
	var doc trivyDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("invalid Trivy JSON: %w", err)
	}
	if doc.SchemaVersion == 0 && doc.ArtifactName == "" && doc.Results == nil {
		return errors.New("not a Trivy JSON report")
	}

	var (
		sec     ci.SecurityReport
		secrets ci.SecretReport
		hasSec  bool
		hasLeak bool
		buckets [5][]ci.SecurityFinding
		scanned int
	)
	sec.Tools = []string{"trivy"}
	secrets.Tools = []string{"trivy"}

	for _, res := range doc.Results {
		target := cleanSARIFURI(res.Target)
		for _, v := range res.Vulnerabilities {
			scanned++
			if scanned > ci.MaxSARIFResults {
				return fmt.Errorf("Trivy report exceeds limit of %d findings", ci.MaxSARIFResults)
			}
			hasSec = true
			sev := ci.NormalizeSeverity(v.Severity)
			idx := addSeverityCount(&sec, sev)
			if len(buckets[idx]) < ci.MaxSecurityFindings {
				msg := ci.CleanText(v.Title, ci.MaxSecurityMessage)
				if msg == "" {
					msg = ci.CleanText(v.Description, ci.MaxSecurityMessage)
				}
				if msg == "" {
					msg = ci.CleanText(v.VulnerabilityID, ci.MaxSecurityMessage)
				}
				fp := ci.CleanText(v.VulnerabilityID+":"+v.PkgName+":"+target, 128)
				buckets[idx] = append(buckets[idx], ci.SecurityFinding{
					Tool:             "trivy",
					Category:         "vuln",
					RuleID:           ci.CleanText(v.VulnerabilityID, ci.MaxSecurityRuleID),
					Severity:         sev,
					Message:          msg,
					File:             target,
					Package:          ci.CleanText(v.PkgName, ci.MaxReportName),
					InstalledVersion: ci.CleanText(v.InstalledVersion, 128),
					FixedVersion:     ci.CleanText(v.FixedVersion, 128),
					Fingerprint:      fp,
				})
			}
		}
		for _, mc := range res.Misconfigurations {
			if strings.EqualFold(mc.Status, "PASS") {
				continue
			}
			scanned++
			if scanned > ci.MaxSARIFResults {
				return fmt.Errorf("Trivy report exceeds limit of %d findings", ci.MaxSARIFResults)
			}
			hasSec = true
			sev := ci.NormalizeSeverity(mc.Severity)
			idx := addSeverityCount(&sec, sev)
			if len(buckets[idx]) < ci.MaxSecurityFindings {
				msg := ci.CleanText(mc.Message, ci.MaxSecurityMessage)
				if msg == "" {
					msg = ci.CleanText(mc.Title, ci.MaxSecurityMessage)
				}
				fp := ci.CleanText(mc.ID+":"+target+":"+strconv.Itoa(mc.CauseMeta.StartLine), 128)
				buckets[idx] = append(buckets[idx], ci.SecurityFinding{
					Tool:        "trivy",
					Category:    "misconfig",
					RuleID:      ci.CleanText(mc.ID, ci.MaxSecurityRuleID),
					Severity:    sev,
					Message:     msg,
					File:        target,
					Line:        max(0, mc.CauseMeta.StartLine),
					Fingerprint: fp,
				})
			}
		}
		for _, sf := range res.Secrets {
			scanned++
			if scanned > ci.MaxSARIFResults {
				return fmt.Errorf("Trivy report exceeds limit of %d findings", ci.MaxSARIFResults)
			}
			hasLeak = true
			secrets.Total = min(secrets.Total+1, ci.MaxReportCount)
			if len(secrets.Findings) < ci.MaxSecretFindings {
				msg := ci.CleanText(sf.Title, ci.MaxSecurityMessage)
				if msg == "" {
					msg = "potential secret detected (" + ci.CleanText(sf.RuleID, 64) + ")"
				}
				secrets.Findings = append(secrets.Findings, ci.SecretFinding{
					Tool:        "trivy",
					RuleID:      ci.CleanText(sf.RuleID, ci.MaxSecurityRuleID),
					File:        target,
					Line:        max(0, sf.StartLine),
					Message:     msg,
					Fingerprint: ci.CleanText("trivy:"+sf.RuleID+":"+target+":"+strconv.Itoa(sf.StartLine), 128),
				})
			}
		}
	}

	if hasSec || len(doc.Results) > 0 {
		for i := range buckets {
			sec.Findings = append(sec.Findings, buckets[i]...)
		}
		mergeSecurityReport(dst, &sec)
	}
	if hasLeak {
		mergeSecretReport(dst, &secrets)
	}
	return nil
}

func addSeverityCount(sec *ci.SecurityReport, sev string) int {
	switch sev {
	case ci.SeverityCritical:
		sec.Critical = min(sec.Critical+1, ci.MaxReportCount)
		return 0
	case ci.SeverityHigh:
		sec.High = min(sec.High+1, ci.MaxReportCount)
		return 1
	case ci.SeverityMedium:
		sec.Medium = min(sec.Medium+1, ci.MaxReportCount)
		return 2
	case ci.SeverityLow:
		sec.Low = min(sec.Low+1, ci.MaxReportCount)
		return 3
	default:
		sec.Info = min(sec.Info+1, ci.MaxReportCount)
		return 4
	}
}

func mergeSecurityReport(dst *ci.TestReport, add *ci.SecurityReport) {
	if dst.Security == nil {
		dst.Security = &ci.SecurityReport{}
	}
	dst.Security.Tools = append(dst.Security.Tools, add.Tools...)
	dst.Security.Critical = min(dst.Security.Critical+add.Critical, ci.MaxReportCount)
	dst.Security.High = min(dst.Security.High+add.High, ci.MaxReportCount)
	dst.Security.Medium = min(dst.Security.Medium+add.Medium, ci.MaxReportCount)
	dst.Security.Low = min(dst.Security.Low+add.Low, ci.MaxReportCount)
	dst.Security.Info = min(dst.Security.Info+add.Info, ci.MaxReportCount)
	dst.Security.Findings = append(dst.Security.Findings, add.Findings...)
	dst.Security.Sanitize()
}

func mergeSecretReport(dst *ci.TestReport, add *ci.SecretReport) {
	if dst.Secrets == nil {
		dst.Secrets = &ci.SecretReport{}
	}
	dst.Secrets.Tools = append(dst.Secrets.Tools, add.Tools...)
	dst.Secrets.Total = min(dst.Secrets.Total+add.Total, ci.MaxReportCount)
	dst.Secrets.Findings = append(dst.Secrets.Findings, add.Findings...)
	dst.Secrets.Sanitize()
}

func mergeSBOMReport(dst *ci.TestReport, add *ci.SBOMReport) {
	if dst.SBOM == nil {
		dst.SBOM = &ci.SBOMReport{}
	}
	dst.SBOM.Formats = append(dst.SBOM.Formats, add.Formats...)
	dst.SBOM.SpecVersions = append(dst.SBOM.SpecVersions, add.SpecVersions...)
	dst.SBOM.TotalComponents = min(dst.SBOM.TotalComponents+add.TotalComponents, ci.MaxReportCount)
	dst.SBOM.Licenses = append(dst.SBOM.Licenses, add.Licenses...)
	dst.SBOM.Packages = append(dst.SBOM.Packages, add.Packages...)
	dst.SBOM.Sanitize()
}

// ------------------------------------------------------------------ CycloneDX SBOM (JSON & XML)

type cdxJSONDoc struct {
	BOMFormat   string         `json:"bomFormat"`
	SpecVersion string         `json:"specVersion"`
	Components  []cdxComponent `json:"components"`
}

type cdxComponent struct {
	Type     string       `json:"type"`
	Name     string       `json:"name"`
	Version  string       `json:"version"`
	PURL     string       `json:"purl"`
	Licenses []cdxLicense `json:"licenses"`
}

type cdxLicense struct {
	Expression string `json:"expression"`
	License    *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"license"`
}

func parseCycloneDX(dst *ci.TestReport, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty CycloneDX SBOM")
	}
	if trimmed[0] == '<' {
		return parseCycloneDXXML(dst, bytes.NewReader(trimmed))
	}
	if err := checkJSONDepth(trimmed, ci.MaxReportJSONDepth); err != nil {
		return err
	}
	var doc cdxJSONDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return fmt.Errorf("invalid CycloneDX JSON: %w", err)
	}
	if !strings.EqualFold(doc.BOMFormat, "CycloneDX") && doc.SpecVersion == "" && len(doc.Components) == 0 {
		return errors.New("not a valid CycloneDX JSON document")
	}
	out := &ci.SBOMReport{
		Formats: []string{"cyclonedx"},
	}
	if doc.SpecVersion != "" {
		out.SpecVersions = []string{"cyclonedx-" + doc.SpecVersion}
	}
	licMap := map[string]int{}
	for _, c := range doc.Components {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		out.TotalComponents = min(out.TotalComponents+1, ci.MaxReportCount)
		var licNames []string
		for _, l := range c.Licenses {
			name := ""
			if l.Expression != "" {
				name = l.Expression
			} else if l.License != nil {
				if l.License.ID != "" {
					name = l.License.ID
				} else {
					name = l.License.Name
				}
			}
			if name = ci.CleanText(name, ci.MaxReportName); name != "" {
				licNames = append(licNames, name)
				licMap[name]++
			}
		}
		if len(out.Packages) < ci.MaxSBOMComponents {
			out.Packages = append(out.Packages, ci.SBOMComponent{
				Name:    c.Name,
				Version: c.Version,
				Type:    c.Type,
				License: strings.Join(licNames, ", "),
				PURL:    c.PURL,
			})
		}
	}
	for k, v := range licMap {
		out.Licenses = append(out.Licenses, ci.SBOMLicenseCount{Name: k, Count: v})
	}
	mergeSBOMReport(dst, out)
	return nil
}

func parseCycloneDXXML(dst *ci.TestReport, r io.Reader) error {
	dec := newSafeXMLDecoder(r)
	var (
		tokens       int
		depth        int
		isBOM        bool
		specVer      string
		inComponents int
		compDepth    int
		cur          ci.SBOMComponent
		curLics      []string
		textTarget   string
		textBuf      strings.Builder
		licMap       = map[string]int{}
		out          = &ci.SBOMReport{Formats: []string{"cyclonedx"}}
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid CycloneDX XML: %w", err)
		}
		tokens++
		if tokens > ci.MaxReportXMLTokens {
			return fmt.Errorf("CycloneDX XML exceeds token limit (%d)", ci.MaxReportXMLTokens)
		}
		switch t := tok.(type) {
		case xml.Directive:
			if err := checkXMLDirective(t); err != nil {
				return err
			}
		case xml.StartElement:
			depth++
			if depth > ci.MaxReportXMLDepth {
				return fmt.Errorf("CycloneDX XML exceeds nesting depth (%d)", ci.MaxReportXMLDepth)
			}
			local := t.Name.Local
			if depth == 1 {
				if local != "bom" {
					return fmt.Errorf("unexpected root element <%s> in CycloneDX XML", ci.CleanText(local, 32))
				}
				isBOM = true
				if v, ok := xmlAttr(t.Attr, "version"); ok {
					specVer = v
				}
			}
			if local == "components" && inComponents == 0 {
				inComponents = depth
			} else if local == "component" && inComponents != 0 && compDepth == 0 {
				compDepth = depth
				cur = ci.SBOMComponent{}
				curLics = nil
				if tp, ok := xmlAttr(t.Attr, "type"); ok {
					cur.Type = tp
				}
			} else if compDepth != 0 {
				switch local {
				case "name", "version", "purl", "id", "expression":
					if depth == compDepth+1 || (local == "id" || local == "name" || local == "expression") {
						textTarget = local
						textBuf.Reset()
					}
				}
			}
		case xml.CharData:
			if textTarget != "" && textBuf.Len() < 512 {
				textBuf.Write(t)
			}
		case xml.EndElement:
			local := t.Name.Local
			if compDepth != 0 && textTarget == local {
				val := strings.TrimSpace(textBuf.String())
				switch {
				case local == "name" && depth == compDepth+1:
					cur.Name = val
				case local == "version" && depth == compDepth+1:
					cur.Version = val
				case local == "purl" && depth == compDepth+1:
					cur.PURL = val
				case local == "id" || local == "expression" || (local == "name" && depth > compDepth+1):
					if c := ci.CleanText(val, ci.MaxReportName); c != "" {
						curLics = append(curLics, c)
					}
				}
				textTarget = ""
				textBuf.Reset()
			}
			if depth == compDepth && local == "component" {
				if strings.TrimSpace(cur.Name) != "" {
					out.TotalComponents = min(out.TotalComponents+1, ci.MaxReportCount)
					for _, ln := range curLics {
						licMap[ln]++
					}
					cur.License = strings.Join(curLics, ", ")
					if len(out.Packages) < ci.MaxSBOMComponents {
						out.Packages = append(out.Packages, cur)
					}
				}
				compDepth = 0
			}
			if depth == inComponents && local == "components" {
				inComponents = 0
			}
			depth--
		}
	}
	if !isBOM {
		return errors.New("not a valid CycloneDX XML document")
	}
	if specVer != "" {
		out.SpecVersions = []string{"cyclonedx-xml-" + specVer}
	}
	for k, v := range licMap {
		out.Licenses = append(out.Licenses, ci.SBOMLicenseCount{Name: k, Count: v})
	}
	mergeSBOMReport(dst, out)
	return nil
}

// ------------------------------------------------------------------ SPDX SBOM (JSON & tag-value)

type spdxJSONDoc struct {
	SPDXVersion string        `json:"spdxVersion"`
	SPDXID      string        `json:"SPDXID"`
	Packages    []spdxPackage `json:"packages"`
}

type spdxPackage struct {
	Name             string `json:"name"`
	VersionInfo      string `json:"versionInfo"`
	LicenseConcluded string `json:"licenseConcluded"`
	LicenseDeclared  string `json:"licenseDeclared"`
	ExternalRefs     []struct {
		ReferenceType    string `json:"referenceType"`
		ReferenceLocator string `json:"referenceLocator"`
	} `json:"externalRefs"`
}

func spdxLicense(concluded, declared string) string {
	for _, cand := range []string{concluded, declared} {
		c := strings.TrimSpace(cand)
		if c != "" && !strings.EqualFold(c, "NOASSERTION") && !strings.EqualFold(c, "NONE") {
			return c
		}
	}
	return ""
}

func parseSPDX(dst *ci.TestReport, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty SPDX SBOM")
	}
	if trimmed[0] == '{' {
		if err := checkJSONDepth(trimmed, ci.MaxReportJSONDepth); err != nil {
			return err
		}
		var doc spdxJSONDoc
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return fmt.Errorf("invalid SPDX JSON: %w", err)
		}
		if doc.SPDXVersion == "" && doc.SPDXID == "" {
			return errors.New("not a valid SPDX JSON document")
		}
		out := &ci.SBOMReport{Formats: []string{"spdx"}}
		if doc.SPDXVersion != "" {
			out.SpecVersions = []string{doc.SPDXVersion}
		}
		licMap := map[string]int{}
		for _, p := range doc.Packages {
			if strings.TrimSpace(p.Name) == "" {
				continue
			}
			out.TotalComponents = min(out.TotalComponents+1, ci.MaxReportCount)
			lic := spdxLicense(p.LicenseConcluded, p.LicenseDeclared)
			if lic != "" {
				licMap[lic]++
			}
			purl := ""
			for _, er := range p.ExternalRefs {
				if strings.EqualFold(er.ReferenceType, "purl") {
					purl = er.ReferenceLocator
					break
				}
			}
			if len(out.Packages) < ci.MaxSBOMComponents {
				out.Packages = append(out.Packages, ci.SBOMComponent{
					Name:    p.Name,
					Version: p.VersionInfo,
					License: lic,
					PURL:    purl,
				})
			}
		}
		for k, v := range licMap {
			out.Licenses = append(out.Licenses, ci.SBOMLicenseCount{Name: k, Count: v})
		}
		mergeSBOMReport(dst, out)
		return nil
	}

	// SPDX tag-value format.
	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
	var (
		linesRead int
		version   string
		hasPkg    bool
		cur       ci.SBOMComponent
		concluded string
		declared  string
		licMap    = map[string]int{}
		out       = &ci.SBOMReport{Formats: []string{"spdx"}}
	)
	flushPkg := func() {
		if !hasPkg || strings.TrimSpace(cur.Name) == "" {
			hasPkg = false
			cur = ci.SBOMComponent{}
			concluded, declared = "", ""
			return
		}
		out.TotalComponents = min(out.TotalComponents+1, ci.MaxReportCount)
		cur.License = spdxLicense(concluded, declared)
		if cur.License != "" {
			licMap[cur.License]++
		}
		if len(out.Packages) < ci.MaxSBOMComponents {
			out.Packages = append(out.Packages, cur)
		}
		hasPkg = false
		cur = ci.SBOMComponent{}
		concluded, declared = "", ""
	}
	for sc.Scan() {
		linesRead++
		if linesRead > ci.MaxLCOVLines {
			return fmt.Errorf("SPDX tag-value report exceeds limit of %d lines", ci.MaxLCOVLines)
		}
		line := strings.TrimSpace(sc.Text())
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "SPDXVersion":
			version = v
		case "PackageName":
			flushPkg()
			hasPkg = true
			cur.Name = v
		case "PackageVersion":
			if hasPkg {
				cur.Version = v
			}
		case "PackageLicenseConcluded":
			if hasPkg {
				concluded = v
			}
		case "PackageLicenseDeclared":
			if hasPkg {
				declared = v
			}
		case "ExternalRef":
			if hasPkg {
				fields := strings.Fields(v)
				if len(fields) >= 3 && strings.EqualFold(fields[1], "purl") {
					cur.PURL = fields[2]
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("invalid SPDX tag-value report: %w", err)
	}
	flushPkg()
	if version == "" && out.TotalComponents == 0 {
		return errors.New("not a valid SPDX document")
	}
	if version != "" {
		out.SpecVersions = []string{version}
	}
	for k, v := range licMap {
		out.Licenses = append(out.Licenses, ci.SBOMLicenseCount{Name: k, Count: v})
	}
	mergeSBOMReport(dst, out)
	return nil
}

// ------------------------------------------------------------------ Secret Detection (Gitleaks & TruffleHog)

// gitleaksFinding deliberately omits `Secret` and `Match` so raw leaked
// secrets are never read into memory structures or persisted in FRG.
type gitleaksFinding struct {
	RuleID      string `json:"RuleID"`
	Description string `json:"Description"`
	File        string `json:"File"`
	StartLine   int    `json:"StartLine"`
	Fingerprint string `json:"Fingerprint"`
}

// truffleHogFinding deliberately omits `Raw` and `RawV2` so raw leaked
// secrets are never retained.
type truffleHogFinding struct {
	DetectorName   string `json:"DetectorName"`
	Verified       bool   `json:"Verified"`
	SourceMetadata struct {
		Data struct {
			Git *struct {
				File string `json:"file"`
				Line int    `json:"line"`
			} `json:"Git"`
			Filesystem *struct {
				File string `json:"file"`
				Line int    `json:"line"`
			} `json:"Filesystem"`
		} `json:"Data"`
	} `json:"SourceMetadata"`
}

func parseSecretReport(dst *ci.TestReport, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		// Empty output (e.g. TruffleHog with 0 findings) is a valid clean scan.
		mergeSecretReport(dst, &ci.SecretReport{Tools: []string{"secrets"}})
		return nil
	}

	// Case 1: JSON array (Gitleaks default JSON output, or TruffleHog JSON array).
	if trimmed[0] == '[' {
		if err := checkJSONDepth(trimmed, ci.MaxReportJSONDepth); err != nil {
			return err
		}
		var rawItems []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			return fmt.Errorf("invalid secret report JSON: %w", err)
		}
		if len(rawItems) == 0 {
			mergeSecretReport(dst, &ci.SecretReport{Tools: []string{"gitleaks"}})
			return nil
		}
		out := &ci.SecretReport{}
		for i, item := range rawItems {
			if i >= ci.MaxSARIFResults {
				return fmt.Errorf("secret report exceeds limit of %d findings", ci.MaxSARIFResults)
			}
			if !appendSecretJSONItem(out, item) {
				return errors.New("unrecognized secret report JSON entry")
			}
		}
		mergeSecretReport(dst, out)
		return nil
	}

	// Case 2: NDJSON (TruffleHog --json default line-delimited output).
	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	out := &ci.SecretReport{}
	var count int
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if err := checkJSONDepth(line, ci.MaxReportJSONDepth); err != nil {
			return err
		}
		count++
		if count > ci.MaxSARIFResults {
			return fmt.Errorf("secret report exceeds limit of %d findings", ci.MaxSARIFResults)
		}
		if !appendSecretJSONItem(out, line) {
			return errors.New("unrecognized secret report entry")
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("invalid secret report: %w", err)
	}
	mergeSecretReport(dst, out)
	return nil
}

func appendSecretJSONItem(out *ci.SecretReport, raw []byte) bool {
	var gl gitleaksFinding
	if err := json.Unmarshal(raw, &gl); err == nil && (gl.RuleID != "" || gl.Fingerprint != "") {
		out.Tools = append(out.Tools, "gitleaks")
		out.Total = min(out.Total+1, ci.MaxReportCount)
		if len(out.Findings) < ci.MaxSecretFindings {
			msg := ci.CleanText(gl.Description, ci.MaxSecurityMessage)
			if msg == "" {
				msg = "potential secret detected (" + ci.CleanText(gl.RuleID, 64) + ")"
			}
			fp := gl.Fingerprint
			if fp == "" {
				fp = fmt.Sprintf("gitleaks:%s:%s:%d", gl.RuleID, cleanSARIFURI(gl.File), gl.StartLine)
			}
			out.Findings = append(out.Findings, ci.SecretFinding{
				Tool:        "gitleaks",
				RuleID:      ci.CleanText(gl.RuleID, ci.MaxSecurityRuleID),
				File:        cleanSARIFURI(gl.File),
				Line:        max(0, gl.StartLine),
				Message:     msg,
				Fingerprint: ci.CleanText(fp, 128),
			})
		}
		return true
	}
	var th truffleHogFinding
	if err := json.Unmarshal(raw, &th); err == nil && th.DetectorName != "" {
		out.Tools = append(out.Tools, "trufflehog")
		out.Total = min(out.Total+1, ci.MaxReportCount)
		if len(out.Findings) < ci.MaxSecretFindings {
			var file string
			var line int
			if th.SourceMetadata.Data.Git != nil {
				file = cleanSARIFURI(th.SourceMetadata.Data.Git.File)
				line = max(0, th.SourceMetadata.Data.Git.Line)
			} else if th.SourceMetadata.Data.Filesystem != nil {
				file = cleanSARIFURI(th.SourceMetadata.Data.Filesystem.File)
				line = max(0, th.SourceMetadata.Data.Filesystem.Line)
			}
			msg := "potential secret detected by " + ci.CleanText(th.DetectorName, 64)
			if th.Verified {
				msg += " (verified)"
			}
			out.Findings = append(out.Findings, ci.SecretFinding{
				Tool:        "trufflehog",
				RuleID:      ci.CleanText(th.DetectorName, ci.MaxSecurityRuleID),
				File:        file,
				Line:        line,
				Message:     msg,
				Fingerprint: ci.CleanText(fmt.Sprintf("trufflehog:%s:%s:%d", th.DetectorName, file, line), 128),
				Verified:    th.Verified,
			})
		}
		return true
	}
	return false
}
