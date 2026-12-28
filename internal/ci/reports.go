package ci

import (
	"fmt"
	"path"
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
	MaxReportTotalRaw   = 64 << 20 // 64 MiB max raw bytes read across all report files in a job
	MaxReportXMLDepth   = 64       // max XML element nesting depth
	MaxReportXMLTokens  = 500_000  // max XML tokens processed per report file
	MaxReportJSONDepth  = 64       // max JSON nesting depth in SARIF reports
	MaxSARIFRuns        = 64       // max runs processed per SARIF file
	MaxSARIFResults     = 100_000  // max results scanned per SARIF file
	MaxGoCoverBlocks    = 250_000  // max distinct statement blocks in a Go coverage profile
	MaxReportCount      = 1_000_000_000
	MaxReportFailures   = 50        // max failing test entries retained per job
	MaxSecurityFindings = 100       // max security findings retained per job
	MaxSecurityTools    = 16        // max distinct security scanner tool names retained per job
	MaxSecurityToolName = 128       // max bytes for scanner tool name
	MaxSecurityRuleID   = 128       // max bytes for SARIF rule ID
	MaxSecurityPath     = 256       // max bytes for finding file path
	MaxSecurityMessage  = 256       // max bytes for finding message
	MaxReportProblems   = 10        // max parse/read problem messages retained per job
	MaxReportName       = 256       // max bytes for suite or test name
	MaxReportMessage    = 512       // max bytes for truncated failure message or problem note
	MaxReportBody       = 256 << 10 // 256 KiB max JSON summary body accepted by the server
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
	GoCoverage StringList `yaml:"go-coverage" json:"go_coverage,omitempty"`
	SARIF      StringList `yaml:"sarif" json:"sarif,omitempty"`
}

// UnmarshalYAML strictly rejects unknown report types during Parse and ci lint.
func (r *Reports) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("reports must be a mapping of report types (junit, cobertura, go-coverage, sarif) to file patterns")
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
		case "junit", "cobertura", "go-coverage", "sarif":
		default:
			return fmt.Errorf("unknown report type %q (want junit, cobertura, go-coverage, or sarif)", clip(k.Value))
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
	for _, list := range []StringList{r.JUnit, r.Cobertura, r.GoCoverage, r.SARIF} {
		for _, p := range list {
			n++
			if err := ValidReportPattern(p); err != nil {
				return fmt.Errorf("reports: %w", err)
			}
		}
	}
	if n == 0 {
		return fmt.Errorf("reports: at least one pattern is required (junit, cobertura, go-coverage, or sarif)")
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
		GoCoverage: expandList(r.GoCoverage),
		SARIF:      expandList(r.SARIF),
	}
}

// TestReport is the bounded summary of a job's test, coverage, and security
// reports produced on the runner and stored by the server.
type TestReport struct {
	HasTests bool `json:"has_tests,omitempty"`
	Tests    int  `json:"tests"`
	Failed   int  `json:"failed"` // failures and errors
	Skipped  int  `json:"skipped"`
	// Covered of Lines (lines for Cobertura, statements for Go); Lines == 0 means no coverage.
	Covered  int64           `json:"covered,omitempty"`
	Lines    int64           `json:"lines,omitempty"`
	Failures []TestFailure   `json:"failures,omitempty"` // first MaxReportFailures
	Security *SecurityReport `json:"security,omitempty"` // SARIF security findings summary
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
	Tool     string `json:"tool,omitempty"`
	RuleID   string `json:"rule_id,omitempty"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	// New is set by the server when comparing a pull request against its base branch.
	New bool `json:"new,omitempty"`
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
