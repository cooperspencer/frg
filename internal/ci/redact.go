package ci

import (
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"sort"
	"strings"
)

// BuildSecretMasks expands secret values into sorted (longest-first) redaction
// patterns covering raw values, individual lines of multi-line secrets, and
// common encodings (base64 std/raw/url, trailing-newline base64, hex, and
// URL-escaped) for secrets >= 6 bytes.
func BuildSecretMasks(secrets map[string]string) []string {
	seen := map[string]bool{}
	var masks []string
	add := func(s string) {
		if len(s) >= 3 && !seen[s] {
			seen[s] = true
			masks = append(masks, s)
		}
	}
	addEncodings := func(v string) {
		if len(v) < 6 {
			return
		}
		add(base64.StdEncoding.EncodeToString([]byte(v)))
		add(base64.RawStdEncoding.EncodeToString([]byte(v)))
		add(base64.URLEncoding.EncodeToString([]byte(v)))
		add(base64.RawURLEncoding.EncodeToString([]byte(v)))
		// Standard `echo "$SECRET" | base64` appends a newline which changes the final quantum.
		add(base64.StdEncoding.EncodeToString([]byte(v + "\n")))
		add(base64.RawStdEncoding.EncodeToString([]byte(v + "\n")))
		hx := hex.EncodeToString([]byte(v))
		add(hx)
		add(strings.ToUpper(hx))
		if esc := url.QueryEscape(v); esc != v {
			add(esc)
		}
	}
	for _, v := range secrets {
		if len(v) < 3 {
			continue
		}
		add(v)
		addEncodings(v)
		if strings.ContainsAny(v, "\r\n") {
			norm := strings.ReplaceAll(v, "\r\n", "\n")
			add(norm)
			addEncodings(norm)
			for _, line := range strings.Split(norm, "\n") {
				line = strings.TrimRight(line, "\r")
				if len(strings.TrimSpace(line)) >= 3 {
					add(line)
					addEncodings(line)
				}
			}
		}
	}
	sort.Slice(masks, func(i, j int) bool {
		if len(masks[i]) != len(masks[j]) {
			return len(masks[i]) > len(masks[j])
		}
		return masks[i] < masks[j]
	})
	return masks
}

// RedactString replaces all occurrences of masks in s with "***".
func RedactString(s string, masks []string) string {
	if len(masks) == 0 || s == "" {
		return s
	}
	for _, m := range masks {
		s = strings.ReplaceAll(s, m, "***")
	}
	return s
}

// RedactBytes replaces all occurrences of masks in b with "***".
func RedactBytes(b []byte, masks []string) []byte {
	if len(masks) == 0 || len(b) == 0 {
		return b
	}
	return []byte(RedactString(string(b), masks))
}
