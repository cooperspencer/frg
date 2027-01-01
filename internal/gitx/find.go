package gitx

import (
	"context"
	"regexp"
	"strings"
)

var shortSHA = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// FindCommits returns the full hashes of the commits that the (abbreviated)
// hashes stand for. Those that don't exist or are ambiguous are left out. It
// takes one git process, and none for an empty list.
func (r *Repo) FindCommits(ctx context.Context, short []string) (map[string]string, error) {
	var in strings.Builder
	var asked []string
	for _, s := range short {
		if shortSHA.MatchString(s) {
			in.WriteString(s + "^{commit}\n")
			asked = append(asked, s)
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	out, err := r.run(ctx, []byte(in.String()), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	found := map[string]string{}
	for i, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		sha, typ, _ := strings.Cut(l, " ")
		// a branch can have a name that looks like a hash: not that one
		if i < len(asked) && typ == "commit" && strings.HasPrefix(sha, asked[i]) {
			found[asked[i]] = sha
		}
	}
	return found, nil
}
