package runner

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
)

func TestParseLCOV(t *testing.T) {
	t.Parallel()

	raw := `TN:unit
SF:pkg/a.go
DA:1,1
DA:2,0
DA:3,5
LF:3
LH:2
end_of_record
SF:pkg/b.go
DA:10,1
DA:11,1
DA:12,0
end_of_record
`
	var rep ci.TestReport
	if err := parseLCOV(&rep, strings.NewReader(raw)); err != nil {
		t.Fatalf("parseLCOV: %v", err)
	}
	if rep.Lines != 6 || rep.Covered != 4 {
		t.Fatalf("got covered=%d lines=%d, want 4/6", rep.Covered, rep.Lines)
	}

	// Reject non-LCOV garbage.
	var bad ci.TestReport
	if err := parseLCOV(&bad, strings.NewReader("not an lcov file\n")); err == nil {
		t.Fatalf("expected error on invalid LCOV")
	}
}

func TestParseTrivyAndSecretScrubbing(t *testing.T) {
	t.Parallel()

	rawSecret := "SYNTHETIC_DEMO_SECRET_VALUE_001"
	raw := `{
  "SchemaVersion": 2,
  "ArtifactName": "registry.local/acme/app:latest",
  "Results": [
    {
      "Target": "go.mod",
      "Class": "lang-pkgs",
      "Type": "gomod",
      "Vulnerabilities": [
        {
          "VulnerabilityID": "CVE-2025-0001",
          "PkgName": "golang.org/x/net",
          "InstalledVersion": "0.17.0",
          "FixedVersion": "0.23.0",
          "Title": "HTTP/2 DoS",
          "Severity": "CRITICAL"
        },
        {
          "VulnerabilityID": "CVE-2025-0002",
          "PkgName": "github.com/example/lib",
          "InstalledVersion": "1.0.0",
          "FixedVersion": "1.0.1",
          "Title": "Improper validation",
          "Severity": "HIGH"
        }
      ],
      "Misconfigurations": [
        {
          "ID": "DS002",
          "Title": "Image user should not be root",
          "Message": "Specify USER in Dockerfile",
          "Severity": "MEDIUM",
          "Status": "FAIL",
          "CauseMetadata": {"StartLine": 12}
        },
        {
          "ID": "DS099",
          "Title": "Passing check",
          "Severity": "LOW",
          "Status": "PASS"
        }
      ],
      "Secrets": [
        {
          "RuleID": "aws-access-key-id",
          "Category": "AWS",
          "Severity": "CRITICAL",
          "Title": "AWS Access Key ID",
          "StartLine": 8,
          "Match": "` + rawSecret + `"
        }
      ]
    }
  ]
}`
	var rep ci.TestReport
	if err := parseTrivy(&rep, strings.NewReader(raw)); err != nil {
		t.Fatalf("parseTrivy: %v", err)
	}
	if rep.Security == nil || rep.Security.Critical != 1 || rep.Security.High != 1 || rep.Security.Medium != 1 || rep.Security.Low != 0 {
		t.Fatalf("unexpected Trivy security counts: %+v", rep.Security)
	}
	if rep.Security.Findings[0].Package != "golang.org/x/net" || rep.Security.Findings[0].FixedVersion != "0.23.0" {
		t.Fatalf("missing Trivy package/version metadata: %+v", rep.Security.Findings[0])
	}
	if rep.Secrets == nil || rep.Secrets.Total != 1 || rep.Secrets.Findings[0].RuleID != "aws-access-key-id" || rep.Secrets.Findings[0].Line != 8 {
		t.Fatalf("unexpected Trivy secret findings: %+v", rep.Secrets)
	}
	// Ensure raw secret value never appears anywhere in serialized TestReport.
	b, _ := json.Marshal(rep)
	if strings.Contains(string(b), rawSecret) {
		t.Fatalf("Trivy secret value leaked into TestReport: %s", b)
	}

	// Deep JSON nesting must be rejected.
	deep := strings.Repeat("[", ci.MaxReportJSONDepth+5) + strings.Repeat("]", ci.MaxReportJSONDepth+5)
	if err := parseTrivy(&ci.TestReport{}, strings.NewReader(deep)); err == nil {
		t.Fatalf("expected depth error on deeply nested Trivy JSON")
	}
}

func TestParseCycloneDXJSONAndXML(t *testing.T) {
	t.Parallel()

	cdxJSON := `{
  "bomFormat": "CycloneDX",
  "specVersion": "1.5",
  "components": [
    {"type": "library", "name": "github.com/rs/zerolog", "version": "v1.33.0", "purl": "pkg:golang/github.com/rs/zerolog@v1.33.0", "licenses": [{"license": {"id": "MIT"}}]},
    {"type": "library", "name": "gopkg.in/yaml.v3", "version": "v3.0.1", "licenses": [{"expression": "Apache-2.0 OR MIT"}]}
  ]
}`
	var rep ci.TestReport
	if err := parseCycloneDX(&rep, strings.NewReader(cdxJSON)); err != nil {
		t.Fatalf("parseCycloneDX JSON: %v", err)
	}
	if rep.SBOM == nil || rep.SBOM.TotalComponents != 2 || len(rep.SBOM.Packages) != 2 || len(rep.SBOM.Licenses) != 2 {
		t.Fatalf("unexpected CycloneDX JSON SBOM: %+v", rep.SBOM)
	}

	cdxXML := `<?xml version="1.0" encoding="UTF-8"?>
<bom xmlns="http://cyclonedx.org/schema/bom/1.5" version="1">
  <components>
    <component type="library">
      <name>openssl</name>
      <version>3.2.1</version>
      <purl>pkg:apk/alpine/openssl@3.2.1</purl>
      <licenses><license><id>Apache-2.0</id></license></licenses>
    </component>
  </components>
</bom>`
	var repXML ci.TestReport
	if err := parseCycloneDX(&repXML, strings.NewReader(cdxXML)); err != nil {
		t.Fatalf("parseCycloneDX XML: %v", err)
	}
	if repXML.SBOM == nil || repXML.SBOM.TotalComponents != 1 || repXML.SBOM.Packages[0].Name != "openssl" || repXML.SBOM.Packages[0].License != "Apache-2.0" {
		t.Fatalf("unexpected CycloneDX XML SBOM: %+v", repXML.SBOM)
	}

	// XXE / DTD entity expansion must be rejected.
	xxe := `<?xml version="1.0"?>
<!DOCTYPE bom [<!ENTITY xxe SYSTEM "file:///etc/passwd">]>
<bom version="1"><components><component><name>&xxe;</name></component></components></bom>`
	if err := parseCycloneDX(&ci.TestReport{}, strings.NewReader(xxe)); err == nil || !strings.Contains(err.Error(), "DTD") {
		t.Fatalf("expected XXE/DTD rejection on CycloneDX XML, got %v", err)
	}
}

func TestParseSPDXJSONAndTagValue(t *testing.T) {
	t.Parallel()

	spdxJSON := `{
  "spdxVersion": "SPDX-2.3",
  "SPDXID": "SPDXRef-DOCUMENT",
  "packages": [
    {
      "name": "busybox",
      "versionInfo": "1.36.1",
      "licenseConcluded": "GPL-2.0-only",
      "externalRefs": [{"referenceType": "purl", "referenceLocator": "pkg:apk/alpine/busybox@1.36.1"}]
    }
  ]
}`
	var rep ci.TestReport
	if err := parseSPDX(&rep, strings.NewReader(spdxJSON)); err != nil {
		t.Fatalf("parseSPDX JSON: %v", err)
	}
	if rep.SBOM == nil || rep.SBOM.TotalComponents != 1 || rep.SBOM.Packages[0].PURL != "pkg:apk/alpine/busybox@1.36.1" {
		t.Fatalf("unexpected SPDX JSON SBOM: %+v", rep.SBOM)
	}

	spdxTV := `SPDXVersion: SPDX-2.3
PackageName: zlib
PackageVersion: 1.3.1
PackageLicenseConcluded: Zlib
ExternalRef: PACKAGE-MANAGER purl pkg:apk/alpine/zlib@1.3.1
`
	var repTV ci.TestReport
	if err := parseSPDX(&repTV, strings.NewReader(spdxTV)); err != nil {
		t.Fatalf("parseSPDX tag-value: %v", err)
	}
	if repTV.SBOM == nil || repTV.SBOM.TotalComponents != 1 || repTV.SBOM.Packages[0].Name != "zlib" || repTV.SBOM.Packages[0].License != "Zlib" {
		t.Fatalf("unexpected SPDX tag-value SBOM: %+v", repTV.SBOM)
	}
}

func TestParseSecretReportsGitleaksAndTruffleHog(t *testing.T) {
	t.Parallel()

	leaked1 := "SYNTHETIC_DEMO_TOKEN_VALUE_002"
	leaked2 := "SYNTHETIC_DEMO_API_KEY_003"

	gl := `[
  {
    "RuleID": "github-pat",
    "Description": "GitHub Personal Access Token",
    "File": "config/prod.env",
    "StartLine": 4,
    "Secret": "` + leaked1 + `",
    "Match": "TOKEN=` + leaked1 + `",
    "Fingerprint": "abc123:config/prod.env:github-pat:4"
  }
]`
	var rep ci.TestReport
	if err := parseSecretReport(&rep, strings.NewReader(gl)); err != nil {
		t.Fatalf("parseSecretReport Gitleaks: %v", err)
	}
	if rep.Secrets == nil || rep.Secrets.Total != 1 || rep.Secrets.Findings[0].File != "config/prod.env" || rep.Secrets.Findings[0].Line != 4 {
		t.Fatalf("unexpected Gitleaks summary: %+v", rep.Secrets)
	}

	th := `{"DetectorName":"Stripe","Verified":true,"Raw":"` + leaked2 + `","SourceMetadata":{"Data":{"Git":{"file":"pay/client.go","line":42}}}}` + "\n"
	if err := parseSecretReport(&rep, strings.NewReader(th)); err != nil {
		t.Fatalf("parseSecretReport TruffleHog: %v", err)
	}
	if rep.Secrets.Total != 2 || len(rep.Secrets.Findings) != 2 || !rep.Secrets.Findings[1].Verified || rep.Secrets.Findings[1].Line != 42 {
		t.Fatalf("unexpected combined secrets summary: %+v", rep.Secrets)
	}
	b, _ := json.Marshal(rep)
	if strings.Contains(string(b), leaked1) || strings.Contains(string(b), leaked2) {
		t.Fatalf("raw secret values leaked into TestReport JSON: %s", b)
	}
}

func TestJUnitFileLineAndSARIFFingerprint(t *testing.T) {
	t.Parallel()

	junit := `<testsuite name="pkg">
  <testcase classname="pkg" name="TestBoom" file="pkg/foo_test.go" line="27">
    <failure message="boom">stack</failure>
  </testcase>
</testsuite>`
	var rep ci.TestReport
	if err := parseJUnit(&rep, strings.NewReader(junit)); err != nil {
		t.Fatalf("parseJUnit: %v", err)
	}
	if len(rep.Failures) != 1 || rep.Failures[0].File != "pkg/foo_test.go" || rep.Failures[0].Line != 27 {
		t.Fatalf("expected file/line in JUnit failure, got %+v", rep.Failures)
	}

	sarif := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"gosec"}},"results":[{"ruleId":"G101","level":"error","message":{"text":"hardcoded cred"},"partialFingerprints":{"primaryLocationLineHash":"deadbeef1234"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"cmd/app/main.go"},"region":{"startLine":19}}}]}]}]}`
	if err := parseSARIF(&rep, strings.NewReader(sarif)); err != nil {
		t.Fatalf("parseSARIF: %v", err)
	}
	if rep.Security == nil || len(rep.Security.Findings) != 1 || rep.Security.Findings[0].Fingerprint != "deadbeef1234" {
		t.Fatalf("expected SARIF partialFingerprint, got %+v", rep.Security)
	}
}
