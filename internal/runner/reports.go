package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	stdpath "path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
)

// collectReports parses declared test and coverage reports inside ws on the
// runner and uploads a single bounded JSON summary to the server.
func (r *Runner) collectReports(ctx context.Context, p *ci.JobPayload, ws string, out io.Writer) error {
	if p.Spec.Reports == nil {
		return nil
	}
	if err := p.Spec.Reports.Validate(); err != nil {
		return err
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return fmt.Errorf("open workspace: %w", err)
	}
	defer root.Close()
	fsys := root.FS()

	var (
		report     ci.TestReport
		filesRead  int
		totalBytes int64
		parsedAny  bool
	)
	addProblem := func(msg string) {
		fmt.Fprintf(out, "%s[frg] reports: %s%s\n", cYellow, msg, cReset)
		if len(report.Problems) < ci.MaxReportProblems {
			report.Problems = append(report.Problems, ci.CleanText(msg, ci.MaxReportMessage))
		}
	}

	type kindSpec struct {
		name     string
		patterns ci.StringList
		maxSize  int64
		parse    func(*ci.TestReport, io.Reader) error
	}
	specs := []kindSpec{
		{"junit", p.Spec.Reports.JUnit, ci.MaxReportFileSize, parseJUnit},
		{"cobertura", p.Spec.Reports.Cobertura, ci.MaxReportFileSize, parseCobertura},
		{"lcov", p.Spec.Reports.LCOV, ci.MaxReportFileSize, parseLCOV},
		{"go-coverage", p.Spec.Reports.GoCoverage, ci.MaxReportFileSize, parseGoCoverage},
		{"sarif", p.Spec.Reports.SARIF, ci.MaxSARIFFileSize, parseSARIF},
		{"trivy", p.Spec.Reports.Trivy, ci.MaxTrivyFileSize, parseTrivy},
		{"cyclonedx", p.Spec.Reports.CycloneDX, ci.MaxSBOMFileSize, parseCycloneDX},
		{"spdx", p.Spec.Reports.SPDX, ci.MaxSBOMFileSize, parseSPDX},
		{"secrets", p.Spec.Reports.Secrets, ci.MaxSecretsFileSize, parseSecretReport},
	}

	for _, ks := range specs {
		seen := map[string]bool{}
		for _, pat := range ks.patterns {
			cleanPat := stdpath.Clean("/" + filepath.ToSlash(pat))[1:]
			matches, err := fs.Glob(fsys, cleanPat)
			if err != nil {
				addProblem(fmt.Sprintf("%s %q: invalid pattern: %v", ks.name, pat, err))
				continue
			}
			if len(matches) == 0 {
				fmt.Fprintf(out, "%sno %s report files match %q%s\n", cDim, ks.name, pat, cReset)
				continue
			}
			for _, rel := range matches {
				if seen[rel] {
					continue
				}
				seen[rel] = true
				if filesRead >= ci.MaxReportFiles {
					addProblem(fmt.Sprintf("%s: exceeded limit of %d report files", rel, ci.MaxReportFiles))
					goto done
				}
				if totalBytes >= ci.MaxReportTotalRaw {
					addProblem(fmt.Sprintf("%s: exceeded total report size limit (%d MiB)", rel, ci.MaxReportTotalRaw>>20))
					goto done
				}
				n, err := parseWorkspaceReportLimit(root, rel, ks.maxSize, ci.MaxReportTotalRaw-totalBytes, &report, ks.parse)
				totalBytes += n
				filesRead++
				if err != nil {
					addProblem(fmt.Sprintf("%s: %v", rel, err))
					continue
				}
				parsedAny = true
			}
		}
	}

done:
	if !parsedAny && len(report.Problems) == 0 {
		return nil
	}
	report.Sanitize()
	if err := r.uploadReport(ctx, p, &report); err != nil {
		return err
	}
	var parts []string
	if report.HasTests || report.Tests > 0 || (report.Lines == 0 && report.Security == nil) {
		parts = append(parts, fmt.Sprintf("%d test(s), %d failed", report.Tests, report.Failed))
	}
	if cov, ok := report.Coverage(); ok {
		parts = append(parts, fmt.Sprintf("coverage %.1f%%", cov))
	}
	if report.Security != nil {
		parts = append(parts, fmt.Sprintf("%d security finding(s)", report.Security.Total()))
	}
	if report.Secrets != nil {
		parts = append(parts, fmt.Sprintf("%d secret finding(s)", report.Secrets.Total))
	}
	if report.SBOM != nil {
		parts = append(parts, fmt.Sprintf("%d SBOM component(s)", report.SBOM.TotalComponents))
	}
	fmt.Fprintf(out, "uploaded report summary (%s)\n", strings.Join(parts, ", "))
	return nil
}

func parseWorkspaceReport(root *os.Root, rel string, remaining int64, dst *ci.TestReport, fn func(*ci.TestReport, io.Reader) error) (int64, error) {
	return parseWorkspaceReportLimit(root, rel, ci.MaxReportFileSize, remaining, dst, fn)
}

func parseWorkspaceReportLimit(root *os.Root, rel string, maxFile, remaining int64, dst *ci.TestReport, fn func(*ci.TestReport, io.Reader) error) (int64, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("not a regular file")
	}
	limit := min(maxFile, remaining)
	if info.Size() > limit {
		return 0, fmt.Errorf("file exceeds size limit (%d bytes)", limit)
	}
	f, err := root.Open(rel)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !st.Mode().IsRegular() {
		return 0, errors.New("not a regular file")
	}
	lr := &limitReader{r: f, limit: limit}
	err = fn(dst, lr)
	if lr.exceeded {
		return lr.read, fmt.Errorf("file exceeds size limit (%d bytes)", limit)
	}
	return lr.read, err
}

type limitReader struct {
	r        io.Reader
	limit    int64
	read     int64
	exceeded bool
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.read > l.limit {
		l.exceeded = true
		return 0, io.EOF
	}
	rem := l.limit - l.read + 1
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := l.r.Read(p)
	l.read += int64(n)
	if l.read > l.limit {
		l.exceeded = true
		return n, errors.New("report exceeds size limit")
	}
	return n, err
}

func (r *Runner) uploadReport(ctx context.Context, p *ci.JobPayload, rep *ci.TestReport) error {
	body, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/api/v1/runner/jobs/%d/report?attempt=%d", r.cfg.Server, p.JobID, p.Attempt)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("upload report: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}

// ------------------------------------------------------------------ XML helpers

func newSafeXMLDecoder(r io.Reader) *xml.Decoder {
	dec := xml.NewDecoder(r)
	dec.Strict = true
	dec.Entity = nil // only predefined XML entities (&lt;, &gt;, &amp;, &apos;, &quot;)
	return dec
}

func checkXMLDirective(d xml.Directive) error {
	// Reject internal DTD subsets and ENTITY declarations (Billion Laughs / XXE).
	// External SYSTEM DOCTYPE without internal subset (common in Cobertura) is harmless
	// because Go's encoding/xml never fetches external DTDs and Entity is nil.
	if bytes.Contains(d, []byte{'['}) || bytes.Contains(bytes.ToUpper(d), []byte("ENTITY")) {
		return errors.New("XML DTD entity declarations are not allowed")
	}
	return nil
}

func xmlAttr(attrs []xml.Attr, name string) (string, bool) {
	for _, a := range attrs {
		if a.Name.Local == name {
			return a.Value, true
		}
	}
	return "", false
}

// ------------------------------------------------------------------ JUnit XML

func parseJUnit(dst *ci.TestReport, r io.Reader) error {
	dec := newSafeXMLDecoder(r)
	var (
		tmp          ci.TestReport
		tokens       int
		depth        int
		started      bool
		suiteStack   []string
		caseDepth    int
		caseSuite    string
		caseName     string
		caseFile     string
		caseLine     int
		caseFailed   bool
		caseSkipped  bool
		failDepth    int
		failMsgAttr  string
		failTypeAttr string
		failFileAttr string
		failLineAttr int
		failBody     strings.Builder
		maxFailBuf   = ci.MaxReportMessage * 4
		failureRoom  = max(0, ci.MaxReportFailures-len(dst.Failures))
	)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			if !started || depth != 0 {
				return errors.New("missing or incomplete JUnit XML")
			}
			tmp.HasTests = true
			dst.HasTests = true
			dst.Tests = min(dst.Tests+tmp.Tests, ci.MaxReportCount)
			dst.Failed = min(dst.Failed+tmp.Failed, ci.MaxReportCount)
			dst.Skipped = min(dst.Skipped+tmp.Skipped, ci.MaxReportCount)
			room := max(0, ci.MaxReportFailures-len(dst.Failures))
			dst.Failures = append(dst.Failures, tmp.Failures[:min(room, len(tmp.Failures))]...)
			return nil
		}
		if err != nil {
			return err
		}
		tokens++
		if tokens > ci.MaxReportXMLTokens {
			return errors.New("JUnit XML exceeds token limit")
		}
		switch t := tok.(type) {
		case xml.Directive:
			if err := checkXMLDirective(t); err != nil {
				return err
			}
		case xml.StartElement:
			depth++
			if depth > ci.MaxReportXMLDepth {
				return errors.New("JUnit XML nested too deeply")
			}
			if depth == 1 {
				if started {
					return errors.New("multiple root elements in JUnit XML")
				}
				started = true
				if t.Name.Local != "testsuites" && t.Name.Local != "testsuite" {
					return fmt.Errorf("expected JUnit <testsuite> or <testsuites>, got <%s>", ci.CleanText(t.Name.Local, 40))
				}
			}
			switch t.Name.Local {
			case "testsuite":
				name, _ := xmlAttr(t.Attr, "name")
				suiteStack = append(suiteStack, name)
			case "testcase":
				if caseDepth != 0 {
					return errors.New("nested <testcase> in JUnit XML")
				}
				caseDepth = depth
				caseFailed = false
				caseSkipped = false
				caseName, _ = xmlAttr(t.Attr, "name")
				caseSuite, _ = xmlAttr(t.Attr, "classname")
				caseFile, _ = xmlAttr(t.Attr, "file")
				caseLine = 0
				if ls, ok := xmlAttr(t.Attr, "line"); ok {
					if ln, err := strconv.Atoi(strings.TrimSpace(ls)); err == nil && ln > 0 {
						caseLine = min(ln, ci.MaxReportCount)
					}
				}
				if caseSuite == "" && len(suiteStack) > 0 {
					caseSuite = suiteStack[len(suiteStack)-1]
				}
				if tmp.Tests < ci.MaxReportCount {
					tmp.Tests++
				}
			case "failure", "error":
				if caseDepth != 0 && failDepth == 0 && !caseFailed {
					failDepth = depth
					failMsgAttr, _ = xmlAttr(t.Attr, "message")
					failTypeAttr, _ = xmlAttr(t.Attr, "type")
					failFileAttr, _ = xmlAttr(t.Attr, "file")
					failLineAttr = 0
					if ls, ok := xmlAttr(t.Attr, "line"); ok {
						if ln, err := strconv.Atoi(strings.TrimSpace(ls)); err == nil && ln > 0 {
							failLineAttr = min(ln, ci.MaxReportCount)
						}
					}
					failBody.Reset()
				}
			case "skipped":
				if caseDepth != 0 && !caseFailed && !caseSkipped {
					caseSkipped = true
					if tmp.Skipped < ci.MaxReportCount {
						tmp.Skipped++
					}
				}
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return errors.New("unexpected text outside JUnit XML root")
			}
			if failDepth != 0 && failBody.Len() < maxFailBuf {
				rem := maxFailBuf - failBody.Len()
				if len(t) > rem {
					failBody.Write(t[:rem])
				} else {
					failBody.Write(t)
				}
			}
		case xml.EndElement:
			if depth == failDepth && failDepth != 0 {
				caseFailed = true
				if caseSkipped {
					// A testcase with both skipped and failure counts as failed.
					caseSkipped = false
					if tmp.Skipped > 0 {
						tmp.Skipped--
					}
				}
				if tmp.Failed < ci.MaxReportCount {
					tmp.Failed++
				}
				if len(tmp.Failures) < failureRoom {
					msg := combineFailureMessage(failMsgAttr, failBody.String(), failTypeAttr)
					name := ci.CleanText(caseName, ci.MaxReportName)
					if name == "" {
						name = "(unnamed)"
					}
					fPath := caseFile
					if fPath == "" {
						fPath = failFileAttr
					}
					fLine := caseLine
					if fLine == 0 {
						fLine = failLineAttr
					}
					tmp.Failures = append(tmp.Failures, ci.TestFailure{
						Suite:   ci.CleanText(caseSuite, ci.MaxReportName),
						Name:    name,
						Message: msg,
						File:    cleanSARIFURI(fPath),
						Line:    fLine,
					})
				}
				failDepth = 0
			}
			if depth == caseDepth {
				caseDepth = 0
			}
			if t.Name.Local == "testsuite" && len(suiteStack) > 0 {
				suiteStack = suiteStack[:len(suiteStack)-1]
			}
			depth--
		}
	}
}

func combineFailureMessage(attrMsg, body, attrType string) string {
	m := ci.CleanText(attrMsg, ci.MaxReportMessage)
	b := ci.CleanText(body, ci.MaxReportMessage)
	switch {
	case m != "" && b != "" && !strings.Contains(b, m) && !strings.Contains(m, b):
		return ci.CleanText(m+" — "+b, ci.MaxReportMessage)
	case m != "" && len(b) > len(m) && strings.Contains(b, m):
		return b
	case m != "":
		return m
	case b != "":
		return b
	default:
		return ci.CleanText(attrType, ci.MaxReportMessage)
	}
}

// ------------------------------------------------------------------ Cobertura XML

func parseCobertura(dst *ci.TestReport, r io.Reader) error {
	dec := newSafeXMLDecoder(r)
	var (
		tokens      int
		depth       int
		started     bool
		hasAttrs    bool
		attrValid   int64
		attrCovered int64
		inLines     int
		lineCount   int64
		lineCovered int64
	)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			if !started || depth != 0 {
				return errors.New("missing or incomplete Cobertura XML")
			}
			var lines, covered int64
			switch {
			case hasAttrs:
				lines, covered = attrValid, attrCovered
			case lineCount > 0:
				lines, covered = lineCount, lineCovered
			default:
				return errors.New("cobertura XML has no line coverage data")
			}
			dst.Lines = min(dst.Lines+lines, ci.MaxReportCount)
			dst.Covered = min(dst.Covered+covered, dst.Lines)
			return nil
		}
		if err != nil {
			return err
		}
		tokens++
		if tokens > ci.MaxReportXMLTokens {
			return errors.New("cobertura XML exceeds token limit")
		}
		switch t := tok.(type) {
		case xml.Directive:
			if err := checkXMLDirective(t); err != nil {
				return err
			}
		case xml.StartElement:
			depth++
			if depth > ci.MaxReportXMLDepth {
				return errors.New("cobertura XML nested too deeply")
			}
			if depth == 1 {
				if started {
					return errors.New("multiple root elements in Cobertura XML")
				}
				started = true
				if t.Name.Local != "coverage" {
					return fmt.Errorf("expected Cobertura <coverage>, got <%s>", ci.CleanText(t.Name.Local, 40))
				}
				lv, okV := xmlAttr(t.Attr, "lines-valid")
				lc, okC := xmlAttr(t.Attr, "lines-covered")
				if okV != okC {
					return errors.New("cobertura <coverage> must specify both lines-valid and lines-covered")
				}
				if okV {
					v, err1 := strconv.ParseInt(strings.TrimSpace(lv), 10, 64)
					c, err2 := strconv.ParseInt(strings.TrimSpace(lc), 10, 64)
					if err1 != nil || err2 != nil || v < 0 || c < 0 || c > v || v > ci.MaxReportCount {
						return errors.New("invalid Cobertura lines-valid/lines-covered counts")
					}
					hasAttrs = true
					attrValid, attrCovered = v, c
				}
			}
			if !hasAttrs {
				switch t.Name.Local {
				case "lines":
					inLines++
				case "line":
					if inLines > 0 {
						hs, ok := xmlAttr(t.Attr, "hits")
						if !ok {
							return errors.New("cobertura <line> missing hits attribute")
						}
						hits, err := strconv.ParseInt(strings.TrimSpace(hs), 10, 64)
						if err != nil || hits < 0 {
							return errors.New("invalid Cobertura <line> hits attribute")
						}
						if lineCount < ci.MaxReportCount {
							lineCount++
							if hits > 0 {
								lineCovered++
							}
						}
					}
				}
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return errors.New("unexpected text outside Cobertura XML root")
			}
		case xml.EndElement:
			if !hasAttrs && t.Name.Local == "lines" && inLines > 0 {
				inLines--
			}
			depth--
		}
	}
}

// ------------------------------------------------------------------ Go coverprofile

type goCoverBlock struct {
	stmts   int64
	covered bool
}

func parseGoCoverage(dst *ci.TestReport, r io.Reader) error {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 4096), 64<<10)
	if !scan.Scan() {
		if err := scan.Err(); err != nil {
			return err
		}
		return errors.New("empty Go coverage profile")
	}
	switch strings.TrimRight(scan.Text(), "\r") {
	case "mode: set", "mode: count", "mode: atomic":
	default:
		return errors.New("invalid Go coverage profile header")
	}
	blocks := map[string]goCoverBlock{}
	for scan.Scan() {
		line := strings.TrimRight(scan.Text(), "\r")
		if line == "" {
			continue
		}
		pos, stmts, hits, err := parseGoCoverLine(line)
		if err != nil {
			return err
		}
		if b, exists := blocks[pos]; exists {
			if hits > 0 {
				b.covered = true
				blocks[pos] = b
			}
			continue
		}
		if len(blocks) >= ci.MaxGoCoverBlocks {
			return fmt.Errorf("go coverage profile exceeds %d blocks", ci.MaxGoCoverBlocks)
		}
		blocks[pos] = goCoverBlock{stmts: stmts, covered: hits > 0}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	var lines, covered int64
	for _, b := range blocks {
		lines = min(lines+b.stmts, ci.MaxReportCount)
		if b.covered {
			covered = min(covered+b.stmts, ci.MaxReportCount)
		}
	}
	dst.Lines = min(dst.Lines+lines, ci.MaxReportCount)
	dst.Covered = min(dst.Covered+covered, dst.Lines)
	return nil
}

// parseGoCoverLine parses "<file>:<l1>.<c1>,<l2>.<c2> <stmts> <hits>" from the
// right without regexes to avoid backtracking on hostile input.
func parseGoCoverLine(line string) (pos string, stmts int64, hits uint64, err error) {
	i := strings.LastIndexByte(line, ' ')
	if i <= 0 {
		return "", 0, 0, errors.New("invalid Go coverage line")
	}
	hits, err = strconv.ParseUint(line[i+1:], 10, 64)
	if err != nil {
		return "", 0, 0, errors.New("invalid Go coverage hit count")
	}
	rest := line[:i]
	j := strings.LastIndexByte(rest, ' ')
	if j <= 0 {
		return "", 0, 0, errors.New("invalid Go coverage line")
	}
	stmts, err = strconv.ParseInt(rest[j+1:], 10, 64)
	if err != nil || stmts < 0 || stmts > ci.MaxReportCount {
		return "", 0, 0, errors.New("invalid Go coverage statement count")
	}
	pos = rest[:j]
	colon := strings.LastIndexByte(pos, ':')
	if colon <= 0 || !validGoSpan(pos[colon+1:]) {
		return "", 0, 0, errors.New("invalid Go coverage position")
	}
	return pos, stmts, hits, nil
}

func validGoSpan(s string) bool {
	a, b, ok := strings.Cut(s, ",")
	if !ok {
		return false
	}
	return validDotPair(a) && validDotPair(b)
}

func validDotPair(s string) bool {
	a, b, ok := strings.Cut(s, ".")
	if !ok || a == "" || b == "" {
		return false
	}
	for _, part := range []string{a, b} {
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

// ------------------------------------------------------------------ SARIF 2.1.0

type sarifLog struct {
	Version string      `json:"version"`
	Runs    *[]sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifTool struct {
	Driver     sarifComponent   `json:"driver"`
	Extensions []sarifComponent `json:"extensions"`
}

type sarifComponent struct {
	Name  string      `json:"name"`
	Rules []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID                   string         `json:"id"`
	Name                 string         `json:"name"`
	ShortDescription     *sarifMessage  `json:"shortDescription"`
	FullDescription      *sarifMessage  `json:"fullDescription"`
	DefaultConfiguration *sarifRuleConf `json:"defaultConfiguration"`
	Properties           *sarifProps    `json:"properties"`
}

type sarifRuleConf struct {
	Level string `json:"level"`
}

type sarifResult struct {
	RuleID              string             `json:"ruleId"`
	RuleIndex           *int               `json:"ruleIndex"`
	Level               string             `json:"level"`
	Kind                string             `json:"kind"`
	Message             *sarifMessage      `json:"message"`
	Locations           []sarifLocation    `json:"locations"`
	Suppressions        []sarifSuppression `json:"suppressions"`
	PartialFingerprints map[string]string  `json:"partialFingerprints"`
	Properties          *sarifProps        `json:"properties"`
}

type sarifMessage struct {
	Text     string `json:"text"`
	Markdown string `json:"markdown"`
}

type sarifLocation struct {
	PhysicalLocation *sarifPhysicalLocation `json:"physicalLocation"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation *sarifArtifactLocation `json:"artifactLocation"`
	Region           *sarifRegion           `json:"region"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

type sarifRegion struct {
	StartLine int `json:"startLine"`
}

type sarifSuppression struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
}

type sarifProps struct {
	SecuritySeverity sarifScore `json:"security-severity"`
}

type sarifScore struct {
	set bool
	val float64
}

func (s *sarifScore) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	var raw string
	if b[0] == '"' {
		if err := json.Unmarshal(b, &raw); err != nil {
			return nil
		}
		raw = strings.TrimSpace(raw)
	} else {
		raw = string(b)
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	s.set = true
	s.val = v
	return nil
}

func checkJSONDepth(data []byte, maxDepth int) error {
	depth := 0
	inStr := false
	esc := false
	for _, c := range data {
		if inStr {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return errors.New("SARIF JSON nested too deeply")
			}
		case '}', ']':
			depth--
		}
	}
	return nil
}

func parseSARIF(dst *ci.TestReport, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("empty SARIF JSON")
	}
	if err := checkJSONDepth(data, ci.MaxReportJSONDepth); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var doc sarifLog
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("invalid SARIF JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing data in SARIF JSON")
	}
	if strings.TrimSpace(doc.Version) != "2.1.0" {
		return fmt.Errorf("unsupported SARIF version %q (want 2.1.0)", ci.CleanText(doc.Version, 32))
	}
	if doc.Runs == nil {
		return errors.New("SARIF JSON missing runs array")
	}
	if len(*doc.Runs) > ci.MaxSARIFRuns {
		return fmt.Errorf("SARIF JSON exceeds run limit (%d)", ci.MaxSARIFRuns)
	}

	var (
		tmp          ci.SecurityReport
		buckets      [5][]ci.SecurityFinding
		totalResults int
	)
	for i := range *doc.Runs {
		run := &(*doc.Runs)[i]
		toolName := ci.CleanText(run.Tool.Driver.Name, ci.MaxSecurityToolName)
		if toolName != "" {
			tmp.Tools = append(tmp.Tools, toolName)
		}
		rulesByID := make(map[string]*sarifRule, len(run.Tool.Driver.Rules))
		for ri := range run.Tool.Driver.Rules {
			rule := &run.Tool.Driver.Rules[ri]
			if rule.ID != "" {
				rulesByID[rule.ID] = rule
			}
		}
		for ei := range run.Tool.Extensions {
			ext := &run.Tool.Extensions[ei]
			for ri := range ext.Rules {
				rule := &ext.Rules[ri]
				if rule.ID != "" && rulesByID[rule.ID] == nil {
					rulesByID[rule.ID] = rule
				}
			}
		}

		for resIdx := range run.Results {
			totalResults++
			if totalResults > ci.MaxSARIFResults {
				return fmt.Errorf("SARIF JSON exceeds result limit (%d)", ci.MaxSARIFResults)
			}
			res := &run.Results[resIdx]
			if sarifSuppressed(res.Suppressions) {
				continue
			}
			kind := strings.ToLower(strings.TrimSpace(res.Kind))
			if kind == "pass" || kind == "notapplicable" {
				continue
			}

			var rule *sarifRule
			ruleID := strings.TrimSpace(res.RuleID)
			if ruleID != "" {
				rule = rulesByID[ruleID]
			}
			if rule == nil && res.RuleIndex != nil && *res.RuleIndex >= 0 && *res.RuleIndex < len(run.Tool.Driver.Rules) {
				rule = &run.Tool.Driver.Rules[*res.RuleIndex]
				if ruleID == "" {
					ruleID = strings.TrimSpace(rule.ID)
				}
			}

			sev := mapSARIFSeverity(res, rule, kind)
			var bidx int
			switch sev {
			case ci.SeverityCritical:
				tmp.Critical = min(tmp.Critical+1, ci.MaxReportCount)
				bidx = 0
			case ci.SeverityHigh:
				tmp.High = min(tmp.High+1, ci.MaxReportCount)
				bidx = 1
			case ci.SeverityMedium:
				tmp.Medium = min(tmp.Medium+1, ci.MaxReportCount)
				bidx = 2
			case ci.SeverityLow:
				tmp.Low = min(tmp.Low+1, ci.MaxReportCount)
				bidx = 3
			default:
				tmp.Info = min(tmp.Info+1, ci.MaxReportCount)
				bidx = 4
			}

			if len(buckets[bidx]) < ci.MaxSecurityFindings {
				var file string
				var line int
				if len(res.Locations) > 0 && res.Locations[0].PhysicalLocation != nil {
					pl := res.Locations[0].PhysicalLocation
					if pl.ArtifactLocation != nil {
						file = cleanSARIFURI(pl.ArtifactLocation.URI)
					}
					if pl.Region != nil && pl.Region.StartLine > 0 {
						line = min(pl.Region.StartLine, ci.MaxReportCount)
					}
				}
				cleanRuleID := ci.CleanText(ruleID, ci.MaxSecurityRuleID)
				msg := sarifResultMessage(res, rule, cleanRuleID)
				fp := firstSARIFPFP(res.PartialFingerprints)
				buckets[bidx] = append(buckets[bidx], ci.SecurityFinding{
					Tool:        toolName,
					Category:    "sast",
					RuleID:      cleanRuleID,
					Severity:    sev,
					Message:     msg,
					File:        file,
					Line:        line,
					Fingerprint: fp,
				})
			}
		}
	}

	if dst.Security == nil {
		dst.Security = &ci.SecurityReport{}
	}
	dst.Security.Tools = append(dst.Security.Tools, tmp.Tools...)
	dst.Security.Critical = min(dst.Security.Critical+tmp.Critical, ci.MaxReportCount)
	dst.Security.High = min(dst.Security.High+tmp.High, ci.MaxReportCount)
	dst.Security.Medium = min(dst.Security.Medium+tmp.Medium, ci.MaxReportCount)
	dst.Security.Low = min(dst.Security.Low+tmp.Low, ci.MaxReportCount)
	dst.Security.Info = min(dst.Security.Info+tmp.Info, ci.MaxReportCount)
	for i := range buckets {
		dst.Security.Findings = append(dst.Security.Findings, buckets[i]...)
	}
	dst.Security.Sanitize()
	return nil
}

func sarifSuppressed(sups []sarifSuppression) bool {
	for _, s := range sups {
		if !strings.EqualFold(strings.TrimSpace(s.Status), "rejected") {
			return true
		}
	}
	return false
}

func mapSARIFSeverity(res *sarifResult, rule *sarifRule, kind string) string {
	var score sarifScore
	if res.Properties != nil && res.Properties.SecuritySeverity.set {
		score = res.Properties.SecuritySeverity
	} else if rule != nil && rule.Properties != nil && rule.Properties.SecuritySeverity.set {
		score = rule.Properties.SecuritySeverity
	}
	if score.set {
		switch {
		case score.val >= 9.0:
			return ci.SeverityCritical
		case score.val >= 7.0:
			return ci.SeverityHigh
		case score.val >= 4.0:
			return ci.SeverityMedium
		case score.val > 0:
			return ci.SeverityLow
		}
	}

	level := strings.ToLower(strings.TrimSpace(res.Level))
	if level == "" && rule != nil && rule.DefaultConfiguration != nil {
		level = strings.ToLower(strings.TrimSpace(rule.DefaultConfiguration.Level))
	}
	switch level {
	case "error":
		return ci.SeverityHigh
	case "warning":
		return ci.SeverityMedium
	case "note":
		return ci.SeverityLow
	case "none":
		return ci.SeverityInfo
	case "":
		if kind == "informational" || (score.set && score.val == 0) {
			return ci.SeverityInfo
		}
		return ci.SeverityMedium
	default:
		return ci.SeverityInfo
	}
}

func sarifResultMessage(res *sarifResult, rule *sarifRule, ruleID string) string {
	candidates := []string{}
	if res.Message != nil {
		candidates = append(candidates, res.Message.Text, res.Message.Markdown)
	}
	if rule != nil {
		if rule.ShortDescription != nil {
			candidates = append(candidates, rule.ShortDescription.Text, rule.ShortDescription.Markdown)
		}
		if rule.FullDescription != nil {
			candidates = append(candidates, rule.FullDescription.Text, rule.FullDescription.Markdown)
		}
	}
	for _, c := range candidates {
		if s := ci.CleanText(c, ci.MaxSecurityMessage); s != "" {
			return s
		}
	}
	if ruleID != "" {
		return ruleID
	}
	return "(no description)"
}

func cleanSARIFURI(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(s, "file://"); ok {
		s = rest
	}
	if unesc, err := url.PathUnescape(s); err == nil {
		s = unesc
	}
	s = strings.TrimPrefix(s, "./")
	return ci.CleanText(s, ci.MaxSecurityPath)
}
