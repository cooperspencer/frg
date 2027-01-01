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
		if s != "" && !seen[s] {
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
		add(url.PathEscape(v))
		if esc := url.QueryEscape(v); esc != v {
			add(esc)
		}
	}
	for _, v := range secrets {
		if len(v) == 0 {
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
				if strings.TrimSpace(line) != "" {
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
	out, _ := RedactChunk(s, masks, true)
	return out
}

// RedactChunk consumes masks from BuildSecretMasks in longest-first order.
// Hold a possible longer match even if a shorter secret already matches at
// that position. Match original bytes only, never the replacement markers.
func RedactChunk(data string, masks []string, final bool) (emit, keep string) {
	if data == "" || len(masks) == 0 {
		return data, ""
	}
	var byFirst [256][]string
	for _, m := range masks {
		if m != "" {
			byFirst[m[0]] = append(byFirst[m[0]], m)
		}
	}
	var out strings.Builder
	start := 0
next:
	for i := 0; i < len(data); {
		for _, m := range byFirst[data[i]] {
			if !final && len(data)-i < len(m) && strings.HasPrefix(m, data[i:]) {
				// Don't retain an entire log upload for a short suffix.
				keep = strings.Clone(data[i:])
				data = data[:i]
				break next
			}
			if strings.HasPrefix(data[i:], m) {
				out.WriteString(data[start:i])
				out.WriteString("***")
				i += len(m)
				start = i
				continue next
			}
		}
		i++
	}
	if start == 0 {
		return data, keep
	}
	out.WriteString(data[start:])
	return out.String(), keep
}

// RedactBytes replaces all occurrences of masks in b with "***".
func RedactBytes(b []byte, masks []string) []byte {
	if len(masks) == 0 || len(b) == 0 {
		return b
	}
	return []byte(RedactString(string(b), masks))
}
