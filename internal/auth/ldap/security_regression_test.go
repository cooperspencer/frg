package ldap

import "testing"

func TestSecurityParseFilterOperatorPrecedence(t *testing.T) {
	// A username containing >=, <=, or ~= must NOT hijack the equality operator
	// or attribute name in `(uid=foo>=bar)`.
	for _, tc := range []struct {
		filter   string
		wantAttr string
		wantVal  string
	}{
		{"(uid=foo>=bar)", "uid", "foo>=bar"},
		{"(uid=foo<=bar)", "uid", "foo<=bar"},
		{"(uid=foo~=bar)", "uid", "foo~=bar"},
		{"(uid=a=b>=c)", "uid", "a=b>=c"},
	} {
		pkt, err := ParseFilter(tc.filter)
		if err != nil {
			t.Fatalf("ParseFilter(%q): %v", tc.filter, err)
		}
		// equalityMatch is context-specific constructed tag 3
		if pkt.Class != classContext || pkt.Tag != 3 || len(pkt.Children) != 2 {
			t.Fatalf("ParseFilter(%q): got class=%d tag=%d children=%d, want equalityMatch(3)", tc.filter, pkt.Class, pkt.Tag, len(pkt.Children))
		}
		if gotAttr := string(pkt.Children[0].Value); gotAttr != tc.wantAttr {
			t.Errorf("ParseFilter(%q): attr = %q, want %q", tc.filter, gotAttr, tc.wantAttr)
		}
		if gotVal := string(pkt.Children[1].Value); gotVal != tc.wantVal {
			t.Errorf("ParseFilter(%q): val = %q, want %q", tc.filter, gotVal, tc.wantVal)
		}
	}
}
