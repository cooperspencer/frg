package gitx

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

// Archive writes the files of a commit to w: format is zip or tar.gz, and dir
// the directory that they are in.
func (r *Repo) Archive(ctx context.Context, sha, format, dir string, w io.Writer) error {
	if err := safe(sha, format, dir); err != nil {
		return err
	}
	c := r.cmd(ctx, "archive", "--format="+format, "--prefix="+dir+"/", sha)
	var stderr bytes.Buffer
	c.Stdout, c.Stderr = w, &stderr
	c.WaitDelay = 5 * time.Second // w may hang when ctx ends
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("git archive: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
