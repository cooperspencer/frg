package ci

import (
	"path"
	"strings"
)

// maxGlobSteps caps dynamic-programming transitions in MatchGlob so pathological
// patterns with many "**" segments can never cause CPU exhaustion.
const maxGlobSteps = 10000

// MatchGlob reports whether slash-separated path name matches pattern.
// It supports standard path.Match syntax (*, ?, [...]) plus recursive "**"
// segments matching zero or more path segments.
func MatchGlob(pattern, name string) bool {
	pattern = strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(pattern)), "/")
	name = strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(name)), "/")
	if pattern == "" || pattern == "." {
		return name == "" || name == "."
	}
	if !strings.Contains(pattern, "**") {
		ok, err := path.Match(pattern, name)
		return err == nil && ok
	}
	pSegs := strings.Split(pattern, "/")
	nSegs := strings.Split(name, "/")
	if name == "" {
		nSegs = nil
	}
	return matchSegments(pSegs, nSegs)
}

// MatchAnyGlob reports whether name matches at least one pattern in patterns.
func MatchAnyGlob(patterns []string, name string) bool {
	for _, p := range patterns {
		if MatchGlob(p, name) {
			return true
		}
	}
	return false
}

func matchSegments(pSegs, nSegs []string) bool {
	type key struct{ pi, ni int }
	memo := make(map[key]bool, len(pSegs)*2)
	steps := 0

	var match func(pi, ni int) bool
	match = func(pi, ni int) bool {
		steps++
		if steps > maxGlobSteps {
			return false
		}
		if pi == len(pSegs) {
			return ni == len(nSegs)
		}
		k := key{pi, ni}
		if v, ok := memo[k]; ok {
			return v
		}
		res := false
		seg := pSegs[pi]
		if seg == "**" {
			// Match zero segments OR consume one segment and stay on "**".
			if match(pi+1, ni) {
				res = true
			} else if ni < len(nSegs) && match(pi, ni+1) {
				res = true
			}
		} else if ni < len(nSegs) {
			if ok, err := path.Match(seg, nSegs[ni]); err == nil && ok {
				res = match(pi+1, ni+1)
			}
		}
		memo[k] = res
		return res
	}
	return match(0, 0)
}
