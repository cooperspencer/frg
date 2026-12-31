package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// WriteRefs writes all refs in the format of git's packed-refs file.
func (r *Repo) WriteRefs(ctx context.Context, w io.Writer) error {
	c := r.cmd(ctx, "for-each-ref", "--format=%(objectname) %(refname)")
	var stderr bytes.Buffer
	c.Stdout, c.Stderr = w, &stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("git for-each-ref: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// CheckObjects reports whether everything that the refs need is there. With
// contents, it also reads all of it and compares it with its hashes.
func (r *Repo) CheckObjects(ctx context.Context, contents bool) error {
	objects := "--objects"
	if contents {
		objects = "--verify-objects"
	}
	// the commit graph would hide that a commit is missing
	c := r.cmd(ctx, "-c", "core.commitGraph=false", "rev-list", objects, "--all", "--quiet")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	err := c.Run()
	for l := range strings.Lines(stderr.String()) {
		// git goes on after a wrong hash, and ends successfully
		if strings.HasPrefix(l, "error: ") || strings.HasPrefix(l, "fatal: ") {
			return errors.New(strings.TrimSpace(l))
		}
	}
	return err
}

// CopyObjects calls add for each file with objects. The repository may be in
// use: all objects that were there at the start are in one of the files. It
// skips the files in done, and adds those it handled.
func (r *Repo) CopyObjects(ctx context.Context, done map[string]bool, add func(name string) error) error {
	// copied reports whether the file was there and is copied now
	copied := func(name string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if done[name] {
			return true, nil
		}
		err := add(name)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil // gc has put it into a pack in the meantime
		}
		done[name] = err == nil
		return err == nil, err
	}
	// Single objects first: git deletes them when they are in a pack.
	for i := range 256 {
		dir := fmt.Sprintf("objects/%02x", i)
		es, err := os.ReadDir(filepath.Join(r.Path, dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, e := range es {
			if len(e.Name()) == 38 || len(e.Name()) == 62 { // not a temporary file
				if _, err := copied(dir + "/" + e.Name()); err != nil {
					return err
				}
			}
		}
	}
	// A pack can be replaced by a new one that is there before the old one is
	// deleted: look again until all packs that are there are copied.
	for range 20 {
		complete := true
		es, err := os.ReadDir(filepath.Join(r.Path, "objects/pack"))
		if err != nil {
			return err
		}
		for _, e := range es {
			base, ok := strings.CutSuffix(e.Name(), ".idx") // the last file that git writes
			if !ok || !strings.HasPrefix(base, "pack-") || done["objects/pack/"+e.Name()] {
				continue
			}
			complete = false
			// the index last, as a pack is only used if it has one
			for _, ext := range []string{".pack", ".rev", ".mtimes", ".idx"} {
				ok, err := copied("objects/pack/" + base + ext)
				if err != nil {
					return err
				}
				if !ok && ext == ".pack" {
					break // replaced
				}
			}
		}
		if complete {
			return nil
		}
	}
	return fmt.Errorf("%s: there is always another pack, or an index without its pack", r.Path)
}

// ParseConfig returns the settings in a git config file as git reads them,
// without following includes. A setting without a value has an empty one.
func ParseConfig(ctx context.Context, b []byte) ([][2]string, error) {
	c := exec.CommandContext(ctx, "git", "config", "--file", "-", "--no-includes", "--list", "-z")
	c.Env, c.Stdin = CleanEnv(), bytes.NewReader(b)
	out, err := Output(c)
	if err != nil {
		return nil, fmt.Errorf("git config: %w", err)
	}
	var settings [][2]string
	for _, s := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if k, v, _ := strings.Cut(s, "\n"); k != "" {
			settings = append(settings, [2]string{k, v})
		}
	}
	return settings, nil
}
