package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/alecthomas/kong"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/mattn/go-isatty"
)

// The commands in this file work on the files of the data directory. The
// server may run during backup and verify.

type backupCmd struct {
	File      string `arg:"" help:"The new file, or - for the standard output."`
	WithKeys  bool   `help:"Include secret.key and the SSH host key. Whoever has such a backup can read the CI secrets."`
	RateLimit int64  `placeholder:"MB" help:"Write at most so many megabytes per second."`
}

func (backupCmd) Help() string {
	return `Writes one tar file with the database, repositories, wikis, packages, LFS
objects, files in issues, logs and artifacts. The server can go on working. The
configuration isn't included.

Without --with-keys, keep a copy of <data_dir>/secret.key somewhere else.`
}

type restoreCmd struct {
	File       string `arg:"" help:"The backup, or - for the standard input."`
	KeyFile    string `placeholder:"PATH" help:"The secret.key of the server, if the backup was made without it."`
	WithoutKey bool   `help:"Restore without the key. The CI secrets, mirror credentials, webhook secrets, package signing keys and authenticator secrets are lost."`
}

func (restoreCmd) Help() string {
	return `Restores into the data directory of the configuration, which must be empty, and
checks that nothing is missing. Run it as the user that the server runs as.

A restored server does what the old one did: it runs pipelines and updates
mirrors. Don't start it while the old one is still in use.`
}

type verifyCmd struct {
	File string `arg:"" optional:"" help:"A backup, or - for the standard input. Without it: the data directory."`
}

func (verifyCmd) Help() string {
	return `Checks the database, that no repository, package, LFS object, file in an
issue or artifact is missing or damaged, and that the secret key fits. With a
file: that the backup is complete and undamaged.`
}

type dataCmd struct {
	desc string
	cmd  interface {
		Run(ctx context.Context, cfgPath string) error
		Help() string
	}
}

func dataCommand(name string) *dataCmd {
	switch name {
	case "backup":
		return &dataCmd{"Back up the data directory.", &backupCmd{}}
	case "restore":
		return &dataCmd{"Restore a backup.", &restoreCmd{}}
	case "verify":
		return &dataCmd{"Check the data directory or a backup.", &verifyCmd{}}
	}
	return nil
}

func (d *dataCmd) parseAndRun(cfgPath string, args []string) error {
	p, err := kong.New(d.cmd, kong.Name("frg admin "+args[0]), kong.Description(d.desc))
	if err != nil {
		return err
	}
	if _, err := p.Parse(args[1:]); err != nil {
		p.Errorf("%s", err)
		return exitCode(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return d.cmd.Run(ctx, cfgPath)
}

// say prints to standard error, as a backup may go to the standard output.
func say(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }

func (c *backupCmd) Run(ctx context.Context, cfgPath string) (err error) {
	cfg, log, err := loadConfig(cfgPath, false)
	if err != nil {
		return err
	}
	if c.RateLimit < 0 {
		return errors.New("--rate-limit can't be negative")
	}
	out, tmp := os.Stdout, ""
	if c.File == "-" {
		if isatty.IsTerminal(out.Fd()) {
			return errors.New("not writing a backup to the terminal")
		}
	} else {
		if _, err := os.Lstat(c.File); err == nil {
			return fmt.Errorf("%s exists already", c.File)
		}
		tmp = c.File + ".partial"
		// Remove any stale regular partial file, refusing to follow symlinks.
		if fi, lerr := os.Lstat(tmp); lerr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to follow symlink at %s", tmp)
			}
			_ = os.Remove(tmp)
		}
		if out, err = os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err != nil {
			return err
		}
		defer func() {
			if err != nil && tmp != "" {
				out.Close()
				os.Remove(tmp)
			}
		}()
	}
	start := time.Now()
	res, err := forge.Backup(ctx, cfg, log, out, forge.BackupOptions{Version: version, Keys: c.WithKeys, RateLimit: c.RateLimit << 20})
	if ctx.Err() != nil {
		return errors.New("interrupted: there is no backup")
	}
	if err != nil {
		return err
	}
	if len(res.Problems) > 0 {
		for _, p := range res.Problems {
			say("problem: %s", p)
		}
		return fmt.Errorf("backup finished with %d problem(s); partial archive discarded", len(res.Problems))
	}
	if tmp != "" {
		if err := errors.Join(out.Sync(), out.Close()); err != nil {
			return err
		}
		if err := os.Rename(tmp, c.File); err != nil {
			return err
		}
		tmp = ""
	}
	say("backed up %d repositories, %d files, %s in %s", res.Repos, res.Files, size(res.Bytes), time.Since(start).Round(time.Second/10))
	external := ""
	switch {
	case cfg.SecretKey != "":
		external = "FRG_SECRET_KEY"
	case cfg.SecretKeyFile != "":
		external = cfg.SecretKeyFile
	}
	switch {
	case external != "":
		say("The key for the CI secrets is NOT in the backup: keep a copy of %s.", external)
	case !c.WithKeys:
		say("The secret key is NOT in the backup, and without it the CI secrets are lost: keep a copy of %s.", cfg.Path("secret.key"))
	}
	if !c.WithKeys {
		say("The SSH host key (%s) isn't in it either: with another one, everybody's SSH client warns.", cfg.Path("ssh_host_ed25519"))
	}
	for _, d := range res.Deleted {
		say("deleted while the backup ran: %s", d)
	}
	return problems(res.Problems, "the backup is written, but these were not all right before")
}

func (c *restoreCmd) Run(ctx context.Context, cfgPath string) error {
	cfg, log, err := loadConfig(cfgPath, false)
	if err != nil {
		return err
	}
	opt := forge.RestoreOptions{WithoutKey: c.WithoutKey}
	if c.KeyFile != "" {
		if opt.Key, err = os.ReadFile(c.KeyFile); err != nil {
			return err
		}
	}
	in, err := open(c.File)
	if err != nil {
		return err
	}
	defer in.Close()
	res, err := forge.Restore(ctx, cfg, log, in, opt)
	if errors.Is(err, forge.ErrKeyMissing) {
		return fmt.Errorf("%w: pass the server's secret.key with --key-file, or do without the secrets with --without-key", err)
	}
	if err != nil {
		return err
	}
	say("restored %d repositories, %d files, %s into %s, as of %s", res.Repos, res.Files, size(res.Bytes), cfg.DataDir, res.Info.Created.Local().Format("2006-01-02 15:04"))
	if !res.Info.Keys {
		say("The SSH host key wasn't in the backup: if you have it, copy it to %s before you start the server.", cfg.Path("ssh_host_ed25519"))
	}
	return problems(res.Problems, "everything in the backup is restored, but these are not all right")
}

func (c *verifyCmd) Run(ctx context.Context, cfgPath string) error {
	if c.File != "" {
		in, err := open(c.File)
		if err != nil {
			return err
		}
		defer in.Close()
		res, err := forge.CheckBackup(ctx, in)
		if err != nil {
			return err
		}
		keys := "without keys"
		if res.Info.Keys {
			keys = "with keys"
		}
		say("the backup is complete: %d repositories, %d files, %s, %s, made on %s by frg %s", res.Repos, res.Files, size(res.Bytes), keys,
			res.Info.Created.Local().Format("2006-01-02 15:04"), res.Info.Version)
		return nil
	}
	cfg, log, err := loadConfig(cfgPath, false)
	if err != nil {
		return err
	}
	res, err := forge.VerifyData(ctx, cfg, log)
	if err != nil {
		return err
	}
	say("checked the database, %d repositories, %d files and %d secrets", res.Repos, res.Files, res.Secrets)
	return problems(res.Problems, "these are not all right")
}

func problems(ps []string, what string) error {
	if len(ps) == 0 {
		return nil
	}
	for _, p := range ps {
		say("problem: %s", p)
	}
	return fmt.Errorf("%s (%d)", what, len(ps))
}

func open(path string) (io.ReadCloser, error) {
	if path == "-" {
		return io.NopCloser(os.Stdin), nil
	}
	return os.Open(filepath.Clean(path))
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KB", (n+1023)>>10)
}
