# Demo recordings

The GIFs and screenshots of the terminal in `docs/images` are recorded with
[vhs](https://github.com/charmbracelet/vhs) from the tapes in this directory. Those of the web UI
(`web-*.png`) are taken by `web.mjs` with Chrome or Chromium and Node 22 or newer.

```sh
docs/demo/record.sh            # every tape and the web UI (about two minutes)
docs/demo/record.sh tour       # just tour.tape
docs/demo/record.sh web        # just the web UI, without vhs (set CHROME if it isn't found)
KEEP=1 docs/demo/record.sh     # seed, then keep the demo server running
```

`record.sh` builds frg and starts a throwaway server plus a CI runner in a temp
directory (ports 23251/23252, override with `SSH_PORT`/`HTTP_PORT`). Then it fills the
server with demo data through the SSH CLI: users alice and bob with their own new SSH keys,
an `acme` org, repositories with commits, issues, a board, pull requests, a wiki, a release
and pipeline runs. It records the tapes and removes everything again. Your own keys and
config are not used.

The demo pipeline runs on the **shell executor**, so its steps (only `echo` and `sleep`) run
on your machine. The activity graph's past year is made up: `sqlite3` adds backdated events
to the demo database, because everything else is created on the day you record.

The pages of the web UI are in the list `WEB` in `record.sh`: the file, light or dark mode, and the address.

Writing a tape: start with `KEEP=1`, run the printed `demo` command to use the TUI as alice,
and try the keys before putting them in a `.tape`. Every tape starts with `Source settings.tape`
(window size, font, theme). Prefer `Wait+Screen /text/` to fixed sleeps, so a slow machine
doesn't break the recording.
