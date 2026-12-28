package langpkg

import (
	"strconv"
	"strings"
)

const maxVersionLen = 128

// ValidSemver reports whether v is a valid SemVer 2.0 version (without leading 'v').
func ValidSemver(v string) bool {
	if len(v) == 0 || len(v) > maxVersionLen {
		return false
	}
	main, build, hasBuild := strings.Cut(v, "+")
	if hasBuild {
		if !validSemverMeta(build) {
			return false
		}
	}
	core, pre, hasPre := strings.Cut(main, "-")
	if hasPre {
		if !validSemverPre(pre) {
			return false
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if !isNumericIdent(p) {
			return false
		}
	}
	return true
}

// ValidGoVersion reports whether v is a valid Go module version (vMAJOR.MINOR.PATCH[-pre][+build]).
func ValidGoVersion(v string) bool {
	if len(v) < 2 || v[0] != 'v' {
		return false
	}
	return ValidSemver(v[1:])
}

func isNumericIdent(s string) bool {
	if len(s) == 0 {
		return false
	}
	if len(s) > 1 && s[0] == '0' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isIdentChar(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-'
}

func validSemverPre(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, id := range strings.Split(s, ".") {
		if len(id) == 0 {
			return false
		}
		if isAllDigits(id) {
			if len(id) > 1 && id[0] == '0' {
				return false
			}
			continue
		}
		for i := 0; i < len(id); i++ {
			if !isIdentChar(id[i]) {
				return false
			}
		}
	}
	return true
}

func validSemverMeta(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, id := range strings.Split(s, ".") {
		if len(id) == 0 {
			return false
		}
		for i := 0; i < len(id); i++ {
			if !isIdentChar(id[i]) {
				return false
			}
		}
	}
	return true
}

// IsPrerelease reports whether a semver string (with or without leading 'v') has a prerelease suffix.
func IsPrerelease(v string) bool {
	v = strings.TrimPrefix(v, "v")
	main, _, _ := strings.Cut(v, "+")
	_, pre, hasPre := strings.Cut(main, "-")
	return hasPre && pre != ""
}

// CompareSemver compares two SemVer 2.0 versions (with or without leading 'v').
// Returns -1 if a < b, 0 if a == b (ignoring build metadata), +1 if a > b.
func CompareSemver(a, b string) int {
	a = strings.TrimPrefix(a, "v")
	b = strings.TrimPrefix(b, "v")
	aMain, _, _ := strings.Cut(a, "+")
	bMain, _, _ := strings.Cut(b, "+")
	aCore, aPre, aHasPre := strings.Cut(aMain, "-")
	bCore, bPre, bHasPre := strings.Cut(bMain, "-")

	aParts := strings.Split(aCore, ".")
	bParts := strings.Split(bCore, ".")
	for i := 0; i < 3; i++ {
		var ap, bp string
		if i < len(aParts) {
			ap = aParts[i]
		}
		if i < len(bParts) {
			bp = bParts[i]
		}
		if c := compareNumericStrings(ap, bp); c != 0 {
			return c
		}
	}

	if !aHasPre && !bHasPre {
		return 0
	}
	if !aHasPre {
		return 1 // release > prerelease
	}
	if !bHasPre {
		return -1
	}

	aIDs := strings.Split(aPre, ".")
	bIDs := strings.Split(bPre, ".")
	for i := 0; i < len(aIDs) && i < len(bIDs); i++ {
		ai, bi := aIDs[i], bIDs[i]
		if ai == bi {
			continue
		}
		aNum, bNum := isAllDigits(ai), isAllDigits(bi)
		switch {
		case aNum && bNum:
			if c := compareNumericStrings(ai, bi); c != 0 {
				return c
			}
		case aNum:
			return -1 // numeric < alphanumeric per SemVer 2.0
		case bNum:
			return 1
		default:
			if ai < bi {
				return -1
			}
			return 1
		}
	}
	if len(aIDs) < len(bIDs) {
		return -1
	}
	if len(aIDs) > len(bIDs) {
		return 1
	}
	return 0
}

func compareNumericStrings(a, b string) int {
	an, aerr := strconv.ParseUint(a, 10, 64)
	bn, berr := strconv.ParseUint(b, 10, 64)
	if aerr == nil && berr == nil {
		if an < bn {
			return -1
		}
		if an > bn {
			return 1
		}
		return 0
	}
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// SelectLatestGoVersion returns the highest Go version from versions,
// preferring non-prerelease versions over prereleases.
func SelectLatestGoVersion(versions []string) string {
	var bestRelease, bestPre string
	for _, v := range versions {
		if IsPrerelease(v) {
			if bestPre == "" || CompareSemver(v, bestPre) > 0 {
				bestPre = v
			}
		} else {
			if bestRelease == "" || CompareSemver(v, bestRelease) > 0 {
				bestRelease = v
			}
		}
	}
	if bestRelease != "" {
		return bestRelease
	}
	return bestPre
}
