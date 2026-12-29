package ldap

import (
	"errors"
	"fmt"
	"strings"
)

// EscapeFilter escapes s for safe substitution into an RFC 4515 LDAP search filter.
// All special filter metacharacters (\, *, (, ), NUL) and ASCII control characters
// are hex-escaped as \XX so user input can never alter filter structure.
func EscapeFilter(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		c := s[i]
		if c == '\\' || c == '*' || c == '(' || c == ')' || c < 0x20 || c == 0x7f {
			fmt.Fprintf(&b, "\\%02x", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// ParseFilter parses an RFC 4515 LDAP search filter string into its ASN.1 BER representation.
func ParseFilter(s string) (*Packet, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty LDAP filter")
	}
	p, rest, err := parseFilterAt(s, 0)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(rest) != "" {
		return nil, fmt.Errorf("unexpected trailing characters in LDAP filter: %q", rest)
	}
	return p, nil
}

func parseFilterAt(s string, depth int) (*Packet, string, error) {
	if depth > maxBERDepth {
		return nil, "", errors.New("LDAP filter nesting too deep")
	}
	if len(s) < 2 || s[0] != '(' {
		return nil, "", fmt.Errorf("expected '(' in LDAP filter at %q", s)
	}
	s = s[1:]
	if len(s) == 0 {
		return nil, "", errors.New("unterminated LDAP filter")
	}
	switch s[0] {
	case '&', '|':
		tag := byte(0) // and [0]
		if s[0] == '|' {
			tag = 1 // or [1]
		}
		rest := s[1:]
		var children []*Packet
		for len(rest) > 0 && rest[0] != ')' {
			child, next, err := parseFilterAt(rest, depth+1)
			if err != nil {
				return nil, "", err
			}
			children = append(children, child)
			rest = next
		}
		if len(rest) == 0 || rest[0] != ')' {
			return nil, "", errors.New("unterminated compound LDAP filter")
		}
		if len(children) == 0 {
			return nil, "", errors.New("empty compound LDAP filter")
		}
		return pktCtxSeq(tag, children...), rest[1:], nil

	case '!':
		child, rest, err := parseFilterAt(s[1:], depth+1)
		if err != nil {
			return nil, "", err
		}
		if len(rest) == 0 || rest[0] != ')' {
			return nil, "", errors.New("unterminated '!' LDAP filter")
		}
		return pktCtxSeq(2, child), rest[1:], nil
	}

	// Simple filter: find matching ')'
	end := strings.IndexByte(s, ')')
	if end < 0 {
		return nil, "", errors.New("unterminated LDAP filter item")
	}
	item := s[:end]
	rest := s[end+1:]
	if strings.ContainsRune(item, '(') {
		return nil, "", fmt.Errorf("unescaped '(' in LDAP filter item %q", item)
	}

	var attr, op, rawVal string
	// RFC 4515: locate the first '=' and inspect only the immediately preceding
	// character so values containing '>=', '<=', or '~=' (e.g. uid=foo>=bar)
	// cannot hijack the filter operator or attribute name.
	if eq := strings.IndexByte(item, '='); eq > 0 {
		switch item[eq-1] {
		case '>', '<', '~':
			if eq > 1 {
				attr = item[:eq-1]
				op = item[eq-1 : eq+1]
				rawVal = item[eq+1:]
			}
		default:
			attr = item[:eq]
			op = "="
			rawVal = item[eq+1:]
		}
	}
	if attr == "" || op == "" {
		return nil, "", fmt.Errorf("invalid LDAP filter item %q", item)
	}

	switch op {
	case "=":
		if rawVal == "*" {
			// present [7] AttributeDescription
			return pktCtx(7, []byte(attr)), rest, nil
		}
		if strings.ContainsRune(rawVal, '*') {
			// substrings [4] SEQUENCE { type AttributeDescription, substrings SEQUENCE OF CHOICE }
			parts := strings.Split(rawVal, "*")
			var subs []*Packet
			for i, part := range parts {
				if part == "" {
					continue
				}
				val, err := unescapeFilterValue(part)
				if err != nil {
					return nil, "", err
				}
				var subTag byte = 1 // any [1]
				if i == 0 {
					subTag = 0 // initial [0]
				} else if i == len(parts)-1 {
					subTag = 2 // final [2]
				}
				subs = append(subs, pktCtx(subTag, val))
			}
			if len(subs) == 0 {
				return pktCtx(7, []byte(attr)), rest, nil
			}
			return pktCtxSeq(4, pktString(attr), pktSeq(subs...)), rest, nil
		}
		val, err := unescapeFilterValue(rawVal)
		if err != nil {
			return nil, "", err
		}
		// equalityMatch [3] AttributeValueAssertion
		return pktCtxSeq(3, pktString(attr), pktBytes(val)), rest, nil

	case ">=":
		val, err := unescapeFilterValue(rawVal)
		if err != nil {
			return nil, "", err
		}
		return pktCtxSeq(5, pktString(attr), pktBytes(val)), rest, nil

	case "<=":
		val, err := unescapeFilterValue(rawVal)
		if err != nil {
			return nil, "", err
		}
		return pktCtxSeq(6, pktString(attr), pktBytes(val)), rest, nil

	case "~=":
		val, err := unescapeFilterValue(rawVal)
		if err != nil {
			return nil, "", err
		}
		return pktCtxSeq(8, pktString(attr), pktBytes(val)), rest, nil
	}
	return nil, "", fmt.Errorf("unsupported LDAP filter operator %q", op)
}

func unescapeFilterValue(s string) ([]byte, error) {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			out = append(out, s[i])
			continue
		}
		if i+2 >= len(s) {
			return nil, fmt.Errorf("truncated hex escape in LDAP filter value %q", s)
		}
		hi, ok1 := fromHex(s[i+1])
		lo, ok2 := fromHex(s[i+2])
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("invalid hex escape \\%c%c in LDAP filter value", s[i+1], s[i+2])
		}
		out = append(out, (hi<<4)|lo)
		i += 2
	}
	return out, nil
}

func fromHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
