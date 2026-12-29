package ci

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Limits for test, coverage, and security reports. Report files come from untrusted
// code executed in CI jobs, so both the runner and server strictly enforce these bounds.
const (
	MaxReportPatterns   = 16       // max glob patterns per job across all report types
	MaxReportFiles      = 64       // max matched files read per job across all report types
	MaxReportFileSize   = 10 << 20 // 10 MiB max per raw test/coverage report file on the runner
	MaxSARIFFileSize    = 16 << 20 // 16 MiB max per raw SARIF file on the runner
	MaxSBOMFileSize     = 16 << 20 // 16 MiB max per raw CycloneDX/SPDX SBOM file on the runner
	MaxTrivyFileSize    = 16 << 20 // 16 MiB max per raw Trivy JSON file on the runner
	MaxSecretsFileSize  = 10 << 20 // 10 MiB max per raw secret scan report file on the runner
	MaxReportTotalRaw   = 64 << 20 // 64 MiB max raw bytes read across all report files in a job
	MaxReportXMLDepth   = 64       // max XML element nesting depth
	MaxReportXMLTokens  = 500_000  // max XML tokens processed per report file
	MaxReportJSONDepth  = 64       // max JSON nesting depth in JSON reports
	MaxLCOVLines        = 500_000  // max lines scanned in an LCOV or SPDX tag-value report
	MaxSARIFRuns        = 64       // max runs processed per SARIF file
	MaxSARIFResults     = 100_000  // max results scanned per SARIF file
	MaxGoCoverBlocks    = 250_000  // max distinct statement blocks in a Go coverage profile
	MaxReportCount      = 1_000_000_000
	MaxReportFailures   = 50        // max failing test entries retained per job
	MaxSecurityFindings = 100       // max security findings retained per job
	MaxSecurityTools    = 16        // max distinct security scanner tool names retained per job
	MaxSecurityToolName = 128       // max bytes for scanner tool name
	MaxSecurityRuleID   = 128       // max bytes for rule/CVE ID
	MaxSecurityPath     = 256       // max bytes for finding file path
	MaxSecurityMessage  = 256       // max bytes for finding message
	MaxSBOMComponents   = 100       // max SBOM components retained in summary per job
	MaxSBOMLicenses     = 32        // max distinct SBOM license summaries retained per job
	MaxSecretFindings   = 100       // max secret detection findings retained per job
	MaxSecretTools      = 16        // max distinct secret detector tools retained per job
	MaxReportProblems   = 10        // max parse/read problem messages retained per job
	MaxReportName       = 256       // max bytes for suite, test, package, or license name
	MaxReportMessage    = 512       // max bytes for truncated failure message or problem note
	MaxReportBody       = 512 << 10 // 512 KiB max JSON summary body accepted by the server
)

// Security finding severities in descending order.
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
	SeverityInfo     = "info"
)

// Reports declares typed test, coverage, and security report files produced by a
// job. The runner parses matching files after the job's steps finish (even when
// steps fail) and uploads a bounded summary to the server. Patterns are relative
// workspace globs, like artifacts.
type Reports struct {
	JUnit      StringList `yaml:"junit" json:"junit,omitempty"`
	Cobertura  StringList `yaml:"cobertura" json:"cobertura,omitempty"`
	LCOV       StringList `yaml:"lcov" json:"lcov,omitempty"`
	GoCoverage StringList `yaml:"go-coverage" json:"go_coverage,omitempty"`
	SARIF      StringList `yaml:"sarif" json:"sarif,omitempty"`
	Trivy      StringList `yaml:"trivy" json:"trivy,omitempty"`
	CycloneDX  StringList `yaml:"cyclonedx" json:"cyclonedx,omitempty"`
	SPDX       StringList `yaml:"spdx" json:"spdx,omitempty"`
	Secrets    StringList `yaml:"secrets" json:"secrets,omitempty"`
}

// UnmarshalYAML strictly rejects unknown report types during Parse and ci lint.
func (r *Reports) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("reports must be a mapping of report types (junit, cobertura, lcov, go-coverage, sarif, trivy, cyclonedx, spdx, secrets) to file patterns")
	}
	if err := checkReportKeys(n); err != nil {
		return err
	}
	type raw Reports
	return n.Decode((*raw)(r))
}

func checkReportKeys(n *yaml.Node) error {
	n = target(n)
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("reports must be a mapping")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Tag == "!!merge" {
			v = target(v)
			if v.Kind == yaml.SequenceNode {
				for _, c := range v.Content {
					if err := checkReportKeys(c); err != nil {
						return err
					}
				}
			} else if err := checkReportKeys(v); err != nil {
				return err
			}
			continue
		}
		switch k.Value {
		case "junit", "cobertura", "lcov", "go-coverage", "sarif", "trivy", "cyclonedx", "spdx", "secrets":
		default:
			return fmt.Errorf("unknown report type %q (want junit, cobertura, lcov, go-coverage, sarif, trivy, cyclonedx, spdx, or secrets)", clip(k.Value))
		}
	}
	return nil
}

// ValidReportPattern validates a single relative workspace glob pattern.
func ValidReportPattern(p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("report pattern must not be empty")
	}
	if len(p) > 256 {
		return fmt.Errorf("report pattern %q exceeds 256 bytes", clip(p))
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("report pattern %q contains control character", clip(p))
		}
	}
	if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\:") {
		return fmt.Errorf("report pattern %q must be a relative workspace path", clip(p))
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("report pattern %q must stay inside the workspace", clip(p))
		}
	}
	// Verify glob syntax after replacing matrix placeholders with a literal.
	probe := exprRe.ReplaceAllString(p, "x")
	if _, err := path.Match(probe, "x"); err != nil {
		return fmt.Errorf("invalid report glob %q: %v", clip(p), err)
	}
	return nil
}

// Validate checks that r has at least one valid pattern and stays within bounds.
func (r *Reports) Validate() error {
	if r == nil {
		return nil
	}
	n := 0
	for _, list := range []StringList{r.JUnit, r.Cobertura, r.LCOV, r.GoCoverage, r.SARIF, r.Trivy, r.CycloneDX, r.SPDX, r.Secrets} {
		for _, p := range list {
			n++
			if err := ValidReportPattern(p); err != nil {
				return fmt.Errorf("reports: %w", err)
			}
		}
	}
	if n == 0 {
		return fmt.Errorf("reports: at least one pattern is required (junit, cobertura, lcov, go-coverage, sarif, trivy, cyclonedx, spdx, or secrets)")
	}
	if n > MaxReportPatterns {
		return fmt.Errorf("reports: too many patterns (%d, max %d)", n, MaxReportPatterns)
	}
	return nil
}

// Expand substitutes matrix variables into all report patterns.
func (r *Reports) Expand(cell map[string]string) *Reports {
	if r == nil {
		return nil
	}
	expandList := func(l StringList) StringList {
		if len(l) == 0 {
			return nil
		}
		out := make(StringList, len(l))
		for i, p := range l {
			out[i] = interpolate(p, cell)
		}
		return out
	}
	return &Reports{
		JUnit:      expandList(r.JUnit),
		Cobertura:  expandList(r.Cobertura),
		LCOV:       expandList(r.LCOV),
		GoCoverage: expandList(r.GoCoverage),
		SARIF:      expandList(r.SARIF),
		Trivy:      expandList(r.Trivy),
		CycloneDX:  expandList(r.CycloneDX),
		SPDX:       expandList(r.SPDX),
		Secrets:    expandList(r.Secrets),
	}
}

// TestReport is the bounded summary of a job's test, coverage, security,
// SBOM, and secret-detection reports produced on the runner and stored by the server.
type TestReport struct {
	HasTests bool `json:"has_tests,omitempty"`
	Tests    int  `json:"tests"`
	Failed   int  `json:"failed"` // failures and errors
	Skipped  int  `json:"skipped"`
	// Covered of Lines (lines for Cobertura/LCOV, statements for Go); Lines == 0 means no coverage.
	Covered  int64           `json:"covered,omitempty"`
	Lines    int64           `json:"lines,omitempty"`
	Failures []TestFailure   `json:"failures,omitempty"` // first MaxReportFailures
	Security *SecurityReport `json:"security,omitempty"` // SARIF & Trivy security/vulnerability summary
	SBOM     *SBOMReport     `json:"sbom,omitempty"`     // CycloneDX & SPDX SBOM summary
	Secrets  *SecretReport   `json:"secrets,omitempty"`  // Gitleaks/TruffleHog/Trivy secret detections (values scrubbed)
	Problems []string        `json:"problems,omitempty"` // unreadable/invalid files
}

// SecurityReport is the bounded summary of SARIF 2.1.0 security scan results
// for a job. A non-nil SecurityReport indicates at least one SARIF report was
// parsed (even when all counts are zero).
type SecurityReport struct {
	Tools    []string          `json:"tools,omitempty"`
	Critical int               `json:"critical,omitempty"`
	High     int               `json:"high,omitempty"`
	Medium   int               `json:"medium,omitempty"`
	Low      int               `json:"low,omitempty"`
	Info     int               `json:"info,omitempty"`
	Findings []SecurityFinding `json:"findings,omitempty"` // sorted highest severity first, capped at MaxSecurityFindings
}

// SecurityFinding describes a single vulnerability or static-analysis alert.
type SecurityFinding struct {
	Tool             string `json:"tool,omitempty"`
	Category         string `json:"category,omitempty"` // sast | vuln | misconfig
	RuleID           string `json:"rule_id,omitempty"`
	Severity         string `json:"severity"`
	Message          string `json:"message"`
	File             string `json:"file,omitempty"`
	Line             int    `json:"line,omitempty"`
	Package          string `json:"package,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	FixedVersion     string `json:"fixed_version,omitempty"`
	Fingerprint      string `json:"fingerprint,omitempty"`
	// New is set by the server when comparing a pull request against its base branch.
	New bool `json:"new,omitempty"`
}

// SBOMReport is the bounded summary of CycloneDX and/or SPDX software bills of
// materials parsed on the runner.
type SBOMReport struct {
	Formats         []string           `json:"formats,omitempty"` // cyclonedx, spdx
	SpecVersions    []string           `json:"spec_versions,omitempty"`
	TotalComponents int                `json:"total_components"`
	Licenses        []SBOMLicenseCount `json:"licenses,omitempty"` // sorted descending by count
	Packages        []SBOMComponent    `json:"packages,omitempty"` // capped at MaxSBOMComponents
}

// SBOMLicenseCount counts components under a given SPDX license identifier.
type SBOMLicenseCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// SBOMComponent describes one package/library entry in an SBOM summary.
type SBOMComponent struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Type    string `json:"type,omitempty"`
	License string `json:"license,omitempty"`
	PURL    string `json:"purl,omitempty"`
	New     bool   `json:"new,omitempty"` // server-computed on PR comparison
}

// MorePackages returns how many components were omitted beyond Packages.
func (s *SBOMReport) MorePackages() int {
	if s == nil {
		return 0
	}
	return max(0, s.TotalComponents-len(s.Packages))
}

// Sanitize clamps counts and sanitizes all text fields on an SBOM summary.
func (s *SBOMReport) Sanitize() {
	if s == nil {
		return
	}
	s.TotalComponents = min(max(s.TotalComponents, 0), MaxReportCount)
	cleanStrs := func(in []string, maxLen, maxItems int) []string {
		seen := map[string]bool{}
		var out []string
		for _, v := range in {
			c := CleanText(v, maxLen)
			if c == "" || seen[c] {
				continue
			}
			seen[c] = true
			out = append(out, c)
			if len(out) >= maxItems {
				break
			}
		}
		return out
	}
	s.Formats = cleanStrs(s.Formats, 64, 8)
	s.SpecVersions = cleanStrs(s.SpecVersions, 64, 8)

	licCounts := map[string]int{}
	for _, l := range s.Licenses {
		name := CleanText(l.Name, MaxReportName)
		if name == "" || l.Count <= 0 {
			continue
		}
		licCounts[name] = min(licCounts[name]+l.Count, MaxReportCount)
	}
	if len(licCounts) > 0 {
		lics := make([]SBOMLicenseCount, 0, len(licCounts))
		for k, v := range licCounts {
			lics = append(lics, SBOMLicenseCount{Name: k, Count: v})
		}
		slices.SortFunc(lics, func(a, b SBOMLicenseCount) int {
			if c := cmp.Compare(b.Count, a.Count); c != 0 {
				return c
			}
			return cmp.Compare(a.Name, b.Name)
		})
		if len(lics) > MaxSBOMLicenses {
			lics = lics[:MaxSBOMLicenses]
		}
		s.Licenses = lics
	} else {
		s.Licenses = nil
	}

	if len(s.Packages) > MaxSBOMComponents {
		s.Packages = s.Packages[:MaxSBOMComponents]
	}
	cleanPkgs := make([]SBOMComponent, 0, len(s.Packages))
	for _, p := range s.Packages {
		p.Name = CleanText(p.Name, MaxReportName)
		if p.Name == "" {
			continue
		}
		p.Version = CleanText(p.Version, 128)
		p.Type = CleanText(p.Type, 64)
		p.License = CleanText(p.License, 128)
		p.PURL = CleanText(p.PURL, 256)
		p.New = false
		cleanPkgs = append(cleanPkgs, p)
	}
	s.Packages = cleanPkgs
	s.TotalComponents = min(max(s.TotalComponents, len(s.Packages)), MaxReportCount)
}

// SecretReport is the bounded summary of secret-detection scans (Gitleaks,
// TruffleHog, Trivy secrets). Raw secret values are NEVER stored.
type SecretReport struct {
	Tools    []string        `json:"tools,omitempty"`
	Total    int             `json:"total"`
	Findings []SecretFinding `json:"findings,omitempty"` // capped at MaxSecretFindings
}

// SecretFinding describes the location and detector rule of a leaked secret
// without storing the secret value itself.
type SecretFinding struct {
	Tool        string `json:"tool,omitempty"`
	RuleID      string `json:"rule_id,omitempty"`
	File        string `json:"file,omitempty"`
	Line        int    `json:"line,omitempty"`
	Message     string `json:"message"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Verified    bool   `json:"verified,omitempty"`
	New         bool   `json:"new,omitempty"` // server-computed on PR comparison
}

// Location returns "file:line", "file", or "".
func (f SecretFinding) Location() string {
	if f.File == "" {
		return ""
	}
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	return f.File
}

// MoreFindings returns how many secret detections were omitted beyond Findings.
func (s *SecretReport) MoreFindings() int {
	if s == nil {
		return 0
	}
	return max(0, s.Total-len(s.Findings))
}

// Sanitize clamps counts and cleans all text fields on a SecretReport.
func (s *SecretReport) Sanitize() {
	if s == nil {
		return
	}
	s.Total = min(max(s.Total, 0), MaxReportCount)
	seen := map[string]bool{}
	var tools []string
	for _, t := range s.Tools {
		ct := CleanText(t, MaxSecurityToolName)
		if ct == "" || seen[ct] {
			continue
		}
		seen[ct] = true
		tools = append(tools, ct)
		if len(tools) >= MaxSecretTools {
			break
		}
	}
	s.Tools = tools
	if len(s.Findings) > MaxSecretFindings {
		s.Findings = s.Findings[:MaxSecretFindings]
	}
	clean := make([]SecretFinding, 0, len(s.Findings))
	for _, f := range s.Findings {
		f.Tool = CleanText(f.Tool, MaxSecurityToolName)
		f.RuleID = CleanText(f.RuleID, MaxSecurityRuleID)
		f.File = CleanText(f.File, MaxSecurityPath)
		f.Line = min(max(f.Line, 0), MaxReportCount)
		f.Message = CleanText(f.Message, MaxSecurityMessage)
		if f.Message == "" {
			if f.RuleID != "" {
				f.Message = "potential secret detected (" + f.RuleID + ")"
			} else {
				f.Message = "potential secret detected"
			}
		}
		f.Fingerprint = CleanText(f.Fingerprint, 128)
		f.New = false
		clean = append(clean, f)
	}
	s.Findings = clean
	s.Total = min(max(s.Total, len(s.Findings)), MaxReportCount)
}

// SeverityRank returns an integer rank for ordering severities highest-first.
func SeverityRank(sev string) int {
	switch strings.ToLower(sev) {
	case SeverityCritical:
		return 5
	case SeverityHigh:
		return 4
	case SeverityMedium:
		return 3
	case SeverityLow:
		return 2
	case SeverityInfo:
		return 1
	default:
		return 0
	}
}

// NormalizeSeverity canonicalizes a severity string to one of the five known values.
func NormalizeSeverity(sev string) string {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case SeverityCritical:
		return SeverityCritical
	case SeverityHigh:
		return SeverityHigh
	case SeverityMedium:
		return SeverityMedium
	case SeverityLow:
		return SeverityLow
	default:
		return SeverityInfo
	}
}

// Total returns the total number of security findings across all severities.
func (s *SecurityReport) Total() int {
	if s == nil {
		return 0
	}
	sum := int64(s.Critical) + int64(s.High) + int64(s.Medium) + int64(s.Low) + int64(s.Info)
	if sum > MaxReportCount {
		return MaxReportCount
	}
	return int(max(0, sum))
}

// HighOrCritical returns the count of critical and high severity findings.
func (s *SecurityReport) HighOrCritical() int {
	if s == nil {
		return 0
	}
	sum := int64(s.Critical) + int64(s.High)
	if sum > MaxReportCount {
		return MaxReportCount
	}
	return int(max(0, sum))
}

// MoreFindings returns how many findings were omitted beyond Findings.
func (s *SecurityReport) MoreFindings() int {
	if s == nil {
		return 0
	}
	return max(0, s.Total()-len(s.Findings))
}

// Location returns "file:line", "file", or "" if no location is present.
func (f SecurityFinding) Location() string {
	if f.File == "" {
		return ""
	}
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	return f.File
}

// Headline formats a concise single-line description of the finding for text views.
func (f SecurityFinding) Headline() string {
	var b strings.Builder
	b.WriteByte('[')
	b.WriteString(strings.ToUpper(NormalizeSeverity(f.Severity)))
	b.WriteByte(']')
	if f.New {
		b.WriteString(" [new]")
	}
	if f.RuleID != "" {
		b.WriteByte(' ')
		b.WriteString(f.RuleID)
	}
	if loc := f.Location(); loc != "" {
		b.WriteString(" (")
		b.WriteString(loc)
		b.WriteByte(')')
	}
	if f.Message != "" {
		b.WriteString(": ")
		b.WriteString(f.Message)
	}
	if f.Tool != "" {
		b.WriteString(" [")
		b.WriteString(f.Tool)
		b.WriteByte(']')
	}
	return b.String()
}

// Sanitize clamps counts, bounds tools and findings, normalizes severities,
// strips control/ANSI/bidi characters, and sorts findings highest-severity first.
func (s *SecurityReport) Sanitize() {
	if s == nil {
		return
	}
	s.Critical = min(max(s.Critical, 0), MaxReportCount)
	s.High = min(max(s.High, 0), MaxReportCount)
	s.Medium = min(max(s.Medium, 0), MaxReportCount)
	s.Low = min(max(s.Low, 0), MaxReportCount)
	s.Info = min(max(s.Info, 0), MaxReportCount)

	seenTools := make(map[string]bool, min(len(s.Tools), MaxSecurityTools))
	cleanTools := make([]string, 0, min(len(s.Tools), MaxSecurityTools))
	for _, t := range s.Tools {
		ct := CleanText(t, MaxSecurityToolName)
		if ct == "" || seenTools[ct] {
			continue
		}
		seenTools[ct] = true
		cleanTools = append(cleanTools, ct)
		if len(cleanTools) >= MaxSecurityTools {
			break
		}
	}
	if len(cleanTools) == 0 {
		s.Tools = nil
	} else {
		s.Tools = cleanTools
	}

	if len(s.Findings) > 0 {
		var buckets [5][]SecurityFinding
		var counts [5]int
		for _, f := range s.Findings {
			f.Tool = CleanText(f.Tool, MaxSecurityToolName)
			f.RuleID = CleanText(f.RuleID, MaxSecurityRuleID)
			f.Severity = NormalizeSeverity(f.Severity)
			f.Message = CleanText(f.Message, MaxSecurityMessage)
			if f.Message == "" {
				if f.RuleID != "" {
					f.Message = f.RuleID
				} else {
					f.Message = "(no description)"
				}
			}
			f.File = CleanText(f.File, MaxSecurityPath)
			f.Line = min(max(f.Line, 0), MaxReportCount)
			f.Category = CleanText(f.Category, 32)
			f.Package = CleanText(f.Package, MaxReportName)
			f.InstalledVersion = CleanText(f.InstalledVersion, 128)
			f.FixedVersion = CleanText(f.FixedVersion, 128)
			f.Fingerprint = CleanText(f.Fingerprint, 128)
			f.New = false                       // server-computed only
			idx := 5 - SeverityRank(f.Severity) // 0=critical..4=info
			if idx < 0 || idx > 4 {
				idx = 4
			}
			counts[idx]++
			if len(buckets[idx]) < MaxSecurityFindings {
				buckets[idx] = append(buckets[idx], f)
			}
		}
		merged := make([]SecurityFinding, 0, min(len(s.Findings), MaxSecurityFindings))
		for i := range buckets {
			for _, f := range buckets[i] {
				if len(merged) >= MaxSecurityFindings {
					break
				}
				merged = append(merged, f)
			}
			if len(merged) >= MaxSecurityFindings {
				break
			}
		}
		s.Findings = merged
		s.Critical = min(max(s.Critical, counts[0]), MaxReportCount)
		s.High = min(max(s.High, counts[1]), MaxReportCount)
		s.Medium = min(max(s.Medium, counts[2]), MaxReportCount)
		s.Low = min(max(s.Low, counts[3]), MaxReportCount)
		s.Info = min(max(s.Info, counts[4]), MaxReportCount)
	}
}

// TestFailure describes a single failing or errored test case.
type TestFailure struct {
	Suite   string `json:"suite,omitempty"`
	Name    string `json:"name"`
	Message string `json:"message,omitempty"`
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
}

// Title returns the suite and name of a failing test.
func (t TestFailure) Title() string {
	if t.Suite == "" {
		return t.Name
	}
	return t.Suite + " › " + t.Name
}

// Passed returns the number of passing tests.
func (r *TestReport) Passed() int {
	return max(0, r.Tests-r.Failed-r.Skipped)
}

// MoreFailures returns how many failed tests were omitted beyond Failures.
func (r *TestReport) MoreFailures() int {
	return max(0, r.Failed-len(r.Failures))
}

// Coverage returns the coverage percentage (0..100) if coverage data is present.
func (r *TestReport) Coverage() (float64, bool) {
	if r.Lines <= 0 {
		return 0, false
	}
	return 100 * float64(r.Covered) / float64(r.Lines), true
}

// Sanitize clamps counts, bounds lists and text lengths, and strips control,
// ANSI escape, and Unicode formatting characters so untrusted report data is
// safe to persist and display in terminals, CLI, JSON API, and HTML.
func (r *TestReport) Sanitize() {
	r.Tests = min(max(r.Tests, 0), MaxReportCount)
	r.Failed = min(max(r.Failed, 0), MaxReportCount)
	r.Skipped = min(max(r.Skipped, 0), MaxReportCount)
	if len(r.Failures) > MaxReportFailures {
		r.Failures = r.Failures[:MaxReportFailures]
	}
	for i := range r.Failures {
		f := &r.Failures[i]
		f.Suite = CleanText(f.Suite, MaxReportName)
		f.Name = CleanText(f.Name, MaxReportName)
		if f.Name == "" {
			f.Name = "(unnamed)"
		}
		f.Message = CleanText(f.Message, MaxReportMessage)
		f.File = CleanText(f.File, MaxSecurityPath)
		f.Line = min(max(f.Line, 0), MaxReportCount)
	}
	r.Failed = max(r.Failed, len(r.Failures))
	if r.Failed+r.Skipped > MaxReportCount {
		r.Skipped = max(0, MaxReportCount-r.Failed)
	}
	r.Tests = max(r.Tests, r.Failed+r.Skipped)
	if r.Tests > 0 || len(r.Failures) > 0 {
		r.HasTests = true
	}

	r.Lines = min(max(r.Lines, 0), MaxReportCount)
	r.Covered = min(max(r.Covered, 0), r.Lines)

	if r.Security != nil {
		r.Security.Sanitize()
	}
	if r.SBOM != nil {
		r.SBOM.Sanitize()
	}
	if r.Secrets != nil {
		r.Secrets.Sanitize()
	}

	if len(r.Problems) > MaxReportProblems {
		r.Problems = r.Problems[:MaxReportProblems]
	}
	cleanProblems := r.Problems[:0]
	for _, p := range r.Problems {
		if s := CleanText(p, MaxReportMessage); s != "" {
			cleanProblems = append(cleanProblems, s)
		}
	}
	if len(cleanProblems) == 0 {
		r.Problems = nil
	} else {
		r.Problems = cleanProblems
	}
}

// CleanText strips ANSI escape sequences, control characters, and Unicode
// formatting characters (including bidirectional overrides), collapses
// whitespace to single spaces on one line, ensures valid UTF-8, and truncates
// to at most maxBytes bytes (ending with "…" if truncated).
func CleanText(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	s = stripANSI(strings.ToValidUTF8(s, "\uFFFD"))
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	needSpace := false
	truncated := false
	for _, c := range s {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) || unicode.IsSpace(c) {
			if b.Len() > 0 {
				needSpace = true
			}
			continue
		}
		rl := utf8.RuneLen(c)
		extra := rl
		if needSpace {
			extra++
		}
		if b.Len()+extra > maxBytes {
			truncated = true
			break
		}
		if needSpace {
			b.WriteByte(' ')
			needSpace = false
		}
		b.WriteRune(c)
	}
	if !truncated {
		return b.String()
	}
	const ellipsis = "…"
	if maxBytes < len(ellipsis) {
		return b.String()
	}
	out := b.String()
	// Trim trailing runes until ellipsis fits within maxBytes.
	for len(out)+len(ellipsis) > maxBytes {
		_, size := utf8.DecodeLastRuneInString(out)
		if size <= 0 {
			break
		}
		out = out[:len(out)-size]
	}
	out = strings.TrimRight(out, " ")
	return out + ellipsis
}

// stripANSI removes terminal escape sequences (CSI, OSC, DCS/APC/PM/SOS, and
// 2-byte ESC sequences) so hostile report text cannot manipulate terminals.
func stripANSI(s string) string {
	if !strings.ContainsAny(s, "\x1b\u009b") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if i+1 >= len(s) {
				break
			}
			switch s[i+1] {
			case '[': // CSI: ESC [ params intermediates final(0x40..0x7E)
				i += 2
				for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
					i++
				}
				if i < len(s) {
					i++
				}
			case ']', 'P', '^', '_', 'X': // OSC / DCS / PM / APC / SOS terminated by BEL or ST (ESC \)
				i += 2
				for i < len(s) {
					if s[i] == 0x07 {
						i++
						break
					}
					if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			default: // 2-byte ESC sequence
				i += 2
			}
			continue
		}
		if s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9b { // UTF-8 8-bit CSI (U+009B)
			i += 2
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
			if i < len(s) {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
