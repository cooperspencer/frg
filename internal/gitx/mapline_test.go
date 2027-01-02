package gitx

import (
	"context"
	"errors"
	"testing"
)

func TestMapLine(t *testing.T) {
	t.Parallel()
	r, c := commitFiles(t,
		map[string]string{"a": "1\n2\n3\n4\n5\n6\n", "*": "x\n"},
		map[string]string{"a": "0\n0\n1\n2\nthree\nmore\n5\n6\n", "*": "y\n"},
		map[string]string{"b": "other\n"})
	ctx := context.Background()
	for _, x := range []struct {
		from, to, path string
		line, want     int // 0 = gone
	}{
		{c[0], c[0], "a", 3, 3},
		{c[0], c[1], "a", 1, 3},
		{c[0], c[1], "a", 2, 4},
		{c[0], c[1], "a", 3, 0},
		{c[0], c[1], "a", 4, 0},
		{c[0], c[1], "a", 5, 7},
		{c[0], c[1], "a", 6, 8},
		{c[1], c[0], "a", 1, 0},
		{c[1], c[0], "a", 3, 1},
		{c[1], c[0], "a", 8, 6},
		{c[0], c[1], "a", 7, 9}, // past the end stays past the end
		{c[1], c[2], "b", 1, 2},
		{c[0], c[1], "*", 1, 0}, // a name, not a pattern
		{"0123456789012345678901234567890123456789", c[1], "a", 1, 0},
	} {
		got, err := r.MapLine(ctx, x.from, x.to, x.path, x.line)
		if x.want == 0 && !errors.Is(err, ErrNotFound) || x.want != 0 && err != nil || got != x.want {
			t.Errorf("line %d of %s from %.7s to %.7s: %d, %v; want %d", x.line, x.path, x.from, x.to, got, err, x.want)
		}
	}
}
