package forge

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

// Expanded specs are visible to everyone who can see the consuming repo,
// including future readers. Only import code readable by that whole audience.
func (f *Forge) template(ctx context.Context, name, ref string) (*gitx.Repo, string, error) {
	r, _, err := f.ResolveRepo(ctx, nil, name, store.AccessRead)
	if err != nil {
		return nil, "", err
	}
	tag := strings.HasPrefix(ref, "refs/tags/")
	if tag {
		if err := gitx.CheckRefName(ctx, ref); err != nil {
			return nil, "", err
		}
	} else if _, err := hex.DecodeString(ref); err != nil || len(ref) != 40 {
		return nil, "", fmt.Errorf("template ref must be a full commit or protected refs/tags/ name")
	}
	g := f.Git(r)
	sha, err := g.ResolveRef(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	if tag && !f.onProtected(ctx, r, ref, sha) {
		return nil, "", fmt.Errorf("template tag must be protected")
	}
	if !tag && !strings.EqualFold(sha, ref) {
		return nil, "", fmt.Errorf("template must name a commit")
	}
	return g, sha, nil
}
