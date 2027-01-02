<div align="center">

![The frg logo](docs/images/logo.svg)

[docu](https://cooperspencer.github.io/frg-docu/)

</div>

# frg

A lightweight, self-hosted git forge with integrated CI/CD, where the **terminal is the primary interface**.

## Preface

After I saw that [soft-serve](https://github.com/charmbracelet/soft-serve) was archived, I got kinda sad because I really liked the "everything in the terminal" approach. So I booted up Claude and let it go to work.
Needless to say, this project was done by Claude with my input. Usually I wouldn't upload it, but I think it is a cool project and I'd be happy if someone used it.

## What it does

```
ssh -p 23231 git.example.com
```

That one command gives you repositories, code browsing, commits and diffs, issues, pull
requests with reviews, releases, pipelines with live build logs, runners, users, permissions
and secrets — without a browser.

![A tour: the repository list, a repository with its rendered README, a file with syntax highlighting and a commit's diff](docs/images/tour.gif)

- **TUI-first** — a Bubble Tea app served over SSH. Keyboard-driven, split panes, filterable lists, adapts to the terminal size.
- **Scriptable** — almost every TUI action is also an SSH command (`ssh host pr merge acme/api 12`) and a JSON HTTP API.
- **Git-native** — plain bare repositories on disk, standard git over SSH and smart HTTP. No proprietary format.
- **Issues and pull requests** — a kanban board, templates, assignees, drafts, review threads with suggested changes, conflict resolution in the browser, and merging as soon as the checks pass.
- **CI/CD built in** — YAML pipelines in the repo, matrix builds, `needs` graphs, Docker/Podman/Kubernetes runners ([docs/runners.md](docs/runners.md)), streaming logs, artifacts, dependency caches, integrated JUnit/coverage/SARIF/Trivy/SBOM/secret reports & deployment environments ([docs/reports-and-deployments.md](docs/reports-and-deployments.md)), secrets.
- **Package registry** — container images (`docker push`), generic files, signed Linux package repositories (Debian/APT `.deb`, RPM/YUM/DNF `.rpm`, Alpine/APK `.apk`), and language package registries (**npm**, **PyPI**, and **Go module proxy**), with repository permissions.
- **Git LFS** — per repository, over HTTP and SSH, including file locking (`git lfs lock`), fetched automatically in CI.
- **Wiki** — Markdown pages per repository, rendered in the terminal and the browser, stored in a cloneable git repo.
- **Code search** — across all your repositories or one, with path/repo filters and regexes.
- **Mirrors** — pull mirrors of GitHub & co., push mirrors to them, over https or ssh.
- **Webhooks** — signed JSON POSTs for pushes, tags, pull requests, issues, comments and pipelines, with durable queuing, exponential backoff retries, delivery logs and SSRF protection.
- **Branch and tag protection** — no force pushes or deletion, pull-request-only branches, required approvals, checks and signed commits; released versions can't be replaced.
- **Commit signature verification** — verifies GPG (OpenPGP) and SSH (`gpg.format=ssh`) commit signatures in pure Go, with Verified badges across the TUI, web UI, CLI and API.
- **Web UI, if you want one** — everything the terminal does, in the browser, in the same themes. Off by default; the TUI can be switched off too.
- **Small** — one Go binary, one SQLite file. No Kubernetes, no Redis, no message queue.

## Screenshots

### In the browser

| | |
|---|---|
| ![A repository in the web UI](docs/images/web-repo.png) | ![A pull request with a suggested change](docs/images/web-pr.png) |
| A repository with its rendered README | Pull requests with suggestions, reviews and checks |
| ![A failed pipeline job in the web UI](docs/images/web-run.png) | ![The start page in light mode](docs/images/web-home.png) |
| Pipelines: every job with its live log | The start page, in light mode |

The [web UI](#web-ui) is off by default.

### In the terminal

| | |
|---|---|
| ![Issues on a kanban board](docs/images/board.png) | ![A pull request with its checks and an approval](docs/images/pr.png) |
| Kanban board: `H`/`L` move a card, the last column closes the issue | Pull requests with reviews, checks and merge status |
| ![A failed pipeline job with its log](docs/images/run.png) | ![The command palette](docs/images/palette.png) |
| Pipelines: the job graph and live logs | `ctrl+k`: find any action, tab or repository by typing |

<details>
<summary>More: collaboration, CI, the command palette and themes as GIFs</summary>

![Issues, the board and a pull request](docs/images/collaborate.gif)

![Pipelines and a failing job's log](docs/images/pipelines.gif)

![The command palette](docs/images/palette.gif)

![Previewing themes](docs/images/themes.gif)

</details>

The images are recorded against a demo server, with [vhs](https://github.com/charmbracelet/vhs) and Chrome:
`docs/demo/record.sh` rebuilds them all (see [docs/demo](docs/demo/README.md)).

## Quick start

```sh
go build -o frg ./cmd/frg        # needs Go ≥ 1.26, and git ≥ 2.40 on the server

FRG_INITIAL_ADMIN_KEYS="$(cat ~/.ssh/id_ed25519.pub)" ./frg serve
# In another terminal
ssh -p 23231 localhost
```

The server listens on SSH port 23231 and HTTP at `127.0.0.1:23232` and stores data in `./data`.
For public access, terminate TLS at a reverse proxy. Web sign-in and OIDC require an HTTPS
`http.public_url` outside loopback. Before upgrading, read the [upgrade checklist](docs/security/deployment-hardening.md#upgrade-checklist).
On first start it creates `admin` with the public key above. Alternatively, provision the
account locally before starting the server.

```sh
./frg admin user create --admin admin "$(cat ~/.ssh/id_ed25519.pub)"
./frg serve
```

Push an existing project (pushing to a repo that doesn't exist creates it, private by default):

```sh
git remote add frg ssh://localhost:23231/admin/myproject.git
git push frg main
```

For a local test with trusted code, create a runner and save the printed token to a file
readable only by the runner account (mode `0600`).

```sh
ssh -p 23231 localhost runner create builder-1                # prints a token (admin only)
./frg runner --server http://localhost:23232 --token-file /path/to/runner.token
```

In production, use dedicated [runner hosts](docs/runners.md) and the HTTPS server URL.
Keep protected jobs and untrusted builds on separate machines.

## Using the TUI

| Key | Action |
| --- | --- |
| `↑↓` / `j k` | move · `ctrl+u/d` half page |
| `enter` | open |
| `tab` / `shift+tab` | switch between left and right panes |
| `1`–`9`, `0` | jump directly to a tab |
| `/` | filter the current list (space-separated terms) |
| `esc` | clear filter / go back · `H` home · `q` back/quit |
| `r` | refresh · `?` help for the current screen |
| `ctrl+k` | command palette: type to find any action, tab or repository |
| `T` | pick a colour theme |

The mouse works too: click a tab, a row (click it again to open it), a breadcrumb to go back, a form
field, or any key hint in the footer to run it; the wheel scrolls. To select text, press `ctrl+g`
to turn the mouse off (and again to turn it back on), or hold your terminal's bypass modifier while
dragging (`shift` in most terminals, `⌥ option` in iTerm2, `fn` in macOS Terminal).

Don't know the key? Press `ctrl+k` and type a few letters of what you want: the palette searches
the current screen's actions and tabs, general commands (home, theme, help, …) and every
repository you can see; `enter` runs the match (letters can be scattered: `nwis` finds *New issue*).

Themes: press `T` anywhere to pick one. The whole TUI previews each theme as you move through
the list; `enter` keeps it for your account, `esc` goes back. Included are `default` (follows your
terminal's light or dark background), Catppuccin (mocha, macchiato, frappé, latte), Nord (dark,
light), One Dark / One Light, Monokai, Monokai Pro (and its Machine, Octagon, Ristretto, Spectrum
and Light filters), Rosé Pine (main, moon, dawn), Tokyo Night (night, storm, moon, day), Dracula,
Gruvbox (dark, light, material), Kanagawa (wave, dragon, lotus), Everforest (dark, light),
Solarized (dark, light), GitHub (dark, dark dimmed, light), Ayu (dark, mirage, light), Flexoki
(dark, light), Oxocarbon (dark, light), Modus (Vivendi, Operandi), Night Owl, Palenight, Vesper,
Poimandres, Synthwave '84, Cyberdream, Horizon, Pastellar and Neon Alley.
Every theme but `default` paints its own background, so a light theme works in a dark terminal
too (with 256 or true colours; on 16-colour terminals the terminal's background stays). `ssh host theme` lists them and `ssh host theme nord` picks one; `theme:` in the config
(`FRG_THEME`) sets the default for users who haven't picked one.

Screens and their main actions:

- **Home** — Repositories (`n` new, `m` new mirror), Search (code in all repositories, `S` from anywhere), Activity (your contribution graph of the last year above the feed; `ssh host activity [user]` prints anyone's, `GET /api/v1/users/{name}/heatmap` returns it as JSON), Packages, Inbox (`m` mark read), To review (pull requests that wait for you), Orgs (members, org-wide CI secrets and variables), Account (SSH keys with `full` / `git-read` / `git` access modes — `enter` edits access, `g` GPG keys, `t` API tokens, `s` CI secrets for all your repos (`P` protects one), `V` CI variables, `e` profile, `R` rename), and for admins Runners (`n` new, `G` registration token, `L` labels, `a` repositories and protection, `D` drain, `T` new token, `e` enable/disable) and Users (`n` new, `k` add a key, `a` make admin, `R` rename).
- **Repository** — Code (browse tree with syntax highlighting; a directory's README is rendered below its files, `v` reads all of it; `b` switch branch/tag, open files with line numbers, `L` file history, `B` blame, `N` new file, `e` edit, `D` delete), Commits (diff view, `R` revert a commit, `P` cherry-pick it onto another branch; both straight onto the branch or as a pull request), Branches (`n` new branch from the selected one, `p` open PR from branch, `d` delete; ★ default, 🔒 protected), Tags (`n` new tag, with a message for an annotated tag; ● has a release, 🔒 protected, `d` delete), Issues, Board (kanban: `←→↑↓` select, `H`/`L` move a card between columns, `K`/`J` reorder, `n` new issue in a column, `a`/`E`/`D`/`<`/`>` add, rename, delete, move columns; moving a card into the last column closes the issue, moving it out reopens it), Pull requests (`s` cycle open/closed/all; in a PR `V` asks people to review it, the Revisions tab shows what changed between pushes, incl. jj rewrites; in a merged PR `R` reverts it, `P` cherry-picks it onto another branch (backports)), Wiki (`n` new page, `enter` read; on a page `e` edit, `o` follow a link, `h` history), Pipelines (`t` trigger, `i` analytics, `D` deployments, `A` approve, `c` cancel, `R` rerun), Releases, Packages, Activity, Settings (Git LFS usage; admins: `e` edit incl. the Git LFS checkbox, `p` protect a branch, `t` tags (`enter` edits a rule), `M` add a push mirror, `y` sync a mirror, `K` its deploy key, `W` add a webhook, `v` its deliveries, `g` ping, `c` collaborators, `s` secrets (`P` protects one), `V` variables, `E` environments, `C` purge the caches, `R` rename, `T` transfer, `A` archive, `X` delete). `w` watch, `f` fork, `S` search the repository's code anywhere in a repo.
- **Issue / PR** — conversation with `c` comment, `e` edit, `E` edit a comment, `L` labels, `a` assignees, `x` close/reopen, `w` watch/unwatch; PRs add `A` approve, `C` request changes, `V` ask for reviews, `T` reply to or resolve a thread, `D` draft or ready, `m` merge (merge / squash / fast-forward, now or when the checks pass), `M` resolve conflicts, plus Commits, Files (`v` line review comment) and Checks tabs.
- **Pipeline run** — job list beside the live log (stacked on narrow terminals; of a long log the last megabyte, `ci logs` prints all of it). `tab` switches focus, `f` toggles follow, `A` approve a held run, `c` cancel, `R` rerun all, `F` rerun failed, `r` retry and `m` start the selected job, `a` artifacts, `s` resolved job spec.

Light terminal? `ssh -o SetEnv=FRG_THEME=light …` (also honours `COLORFGBG`).

## Web UI

Off by default. Turn it on with `web.enabled: true` (`FRG_WEB_ENABLED=true`) and open the HTTP address
in a browser: `https://git.example.com/acme/api` shows a repository, and a pasted clone URL works too.

- Code with syntax highlighting and rendered READMEs, history and diffs, branches, tags, issues, pull
  requests (conversation, commits, files with review comments, checks, all pipelines with their jobs), the board,
  pipelines with live logs and artifacts, releases, the wiki and code search.
- Files can be added, edited and deleted there, straight on the branch or on a new one.
- `ctrl+k` (`⌘K` on a Mac) opens a command palette with the page's actions and tabs, their shortcuts and every
  repository you can see. `/` finds just repositories, `ctrl+/` (`⌘/`) jumps to the code search box.
- The *Pipelines* tab of a repository counts the pipelines that are running or waiting for a runner, and keeps that
  up to date. Runs that only wait for a person, such as for a manual job, don't count. Above the files, the latest
  commit has the status of its pipelines; a failed one is shown first.
- *Pipelines → Analytics* shows success rates, durations, runner time and flaky jobs of the last days.
- After you push a branch, the repository's start page and its pull requests offer to open one for it, for a day: in
  the parent if it is a fork, and not if the branch had one or has nothing new. The TUI's *Pull requests* tab does too.
- Signed-in users see the version of frg at the bottom of every page.
- Profile pictures for users and organizations, under *Settings*. The server cuts them to 256 × 256 and removes
  photo metadata such as the location; nothing is fetched from Gravatar.
- Commits show the account of their author, here and in the TUI: whose verified signature it is, or who has
  the author's email address in their profile (if exactly one account does). Otherwise, the name in the commit.
- Your contribution graph of the last year on the start page, and everyone's on their profile.
- The same themes as the TUI, configured under *Settings* (`/-/account`) and shared with your terminal
  sessions. `default` follows the browser's light or dark mode; `theme:` in the config sets the default.
  The logo and the favicon take the theme's colours.
- **Sign in with your SSH key**: `ssh -p 23231 host web-login` prints a link that works once, within
  5 minutes. Without signing in, visitors see what anonymous clients may read; with
  `anonymous_read: false` that is only the sign-in page.
- **Optional OIDC and LDAP sign-in** (both off by default): configure `auth.oidc` for OpenID Connect
  providers (Authorization Code + PKCE `S256`, lazy discovery and JWKS caching, account linking in
  *Settings*, optional JIT provisioning and `admin_group` sync) and/or `auth.ldap` for LDAPv3 directory
  authentication (Simple Bind + Search over `ldap://`, `ldaps://` or StartTLS, RFC 4515 filter escaping,
  optional `admin_group_dn` sync, and HTTP Basic Auth fallback). See [External authentication (OIDC and LDAP)](#external-authentication-oidc-and-ldap).
- **Passkeys and two-step sign-in**, under *Settings → Two-step sign-in*:
  - A passkey (fingerprint, face, screen lock or security key) signs you in directly, without a terminal. The
    device must check who you are, so it counts as two factors. Passkeys need `http.public_url` to be an https
    address with a host name, and belong to that name: if you change it, they have to be added again.
  - An authenticator app (6-digit codes) works everywhere. Its secret is stored encrypted, like CI secrets.
  - With either set up, the link from `web-login` asks for it as well. After ten wrong codes, none are accepted
    for 15 minutes.
  - You get ten recovery codes, each good for one sign-in. If those are lost too, `mfa reset` over SSH removes
    the second factor and signs out your browsers. Site admins can do it for others: `mfa reset NAME`, on the
    user's page under *Administration*, or `frg admin mfa reset NAME`.
  - Changing any of this, adding SSH keys and creating API tokens ask for the second factor again if the last
    time was more than 15 minutes ago. For site admins, so do creating users, granting admin rights, and adding
    keys or resetting the second factor for others.
  - It protects the web UI only. SSH, git and API tokens work as before, and your SSH key can reset all of it.
- Signed in, you can create and fork repositories; open, edit, label, comment on and close issues;
  move cards on the board; open, review (also line by line), approve and merge pull requests; run,
  approve, cancel and rerun pipelines; and read your inbox. The rules are those of the TUI and the
  API, branch protection included.
- Pictures and other files in issues, pull requests and comments: choose them under the text, or paste or drop them
  into it. Comments can be edited, too. See [Files in issues and comments](#files-in-issues-and-comments).
- Mention people with `@name`, and follow or leave a single conversation. See
  [Mentions and notifications](#mentions-and-notifications).
- Ask people to review a pull request, and see in your inbox which ones wait for you. See
  [Asking for reviews](#asking-for-reviews).
- *Merge when checks pass* merges a pull request automatically. See [Merging when checks pass](#merging-when-checks-pass).
- Conflicts of a pull request can be resolved on its page, without JavaScript too. See
  [Resolving merge conflicts](#resolving-merge-conflicts).
- *Sessions* in the account menu lists the browsers signed in to your account and signs them out. A
  session also ends when the SSH key or passkey it was opened with is removed, when that SSH key loses
  `full` access, after two weeks without use, and after 60 days at the latest.
- The SSH address is shown only to signed-in users, on every page and in the API (`ssh_url`). Tell your
  users where to connect; the sign-in page doesn't.
- Everything else the TUI and the SSH commands do is there too: branches, tags, releases, revert and
  cherry-pick, wiki editing with history, board columns, packages, pull request revisions and stacks;
  *Settings* of a repository (people, protection, secrets, mirrors, webhooks); *Settings* in the account
  menu (profile, SSH and GPG keys, API tokens, secrets, organizations); and for site admins
  *Administration* (users, runners, package cleanup).
- Serve it over https (`http.public_url: https://…`): then its cookie is only ever sent encrypted.
- Part of the binary, and works without JavaScript, except for passkeys, previews, line comments, dragging cards, and
  pasting or dropping files. Images in READMEs that point to other sites are
  loaded from there by the visitor's browser.

To run without the TUI, set `tui.enabled: false` (`FRG_TUI_ENABLED=false`). `ssh host` then prints a
short hint; git and every SSH command keep working. Users sign up in the TUI, so without it create
them with `frg admin user create` or `ssh host user create`; `allow_registration` has no effect.

## SSH command line

```sh
ssh -p 23231 host help
ssh -p 23231 host web-login                                      # a link that signs you in to the web UI
ssh -p 23231 host mfa reset                                      # remove your second factor there, after losing a device
ssh -p 23231 host repo create --private -d "API server" acme/api
ssh -p 23231 host 'issue create -t "Crash on start" -b "Steps: …" acme/api'
ssh -p 23231 host 'issue move acme/api 12 "In progress"'
ssh -p 23231 host 'issue edit -t "Crash on first start" acme/api 12'    # also: pr edit
ssh -p 23231 host issue upload acme/api shot.png < shot.png      # prints the Markdown that shows it, for a comment
ssh -p 23231 host 'issue edit-comment -b "Better text" acme/api 12 345'   # issue view shows the IDs of the comments
ssh -p 23231 host issue watch acme/api 12 off                    # no more notifications of it, except when mentioned
ssh -p 23231 host 'board view acme/api'
ssh -p 23231 host repo branch acme/api hotfix v1.2.0              # new branch from a tag (or branch/commit)
ssh -p 23231 host 'repo tag -m "Stable" acme/api v1.3.0 main'    # annotated tag; without -m lightweight
ssh -p 23231 host repo revert acme/api 3f2a9c1                   # undo a commit on the default branch (--branch b, --pr)
ssh -p 23231 host pr revert --pr acme/api 4                     # undo a merged PR through a new PR
ssh -p 23231 host repo pick --branch release/1.x acme/api 3f2a9c1   # cherry-pick a commit (keeps its author)
ssh -p 23231 host pr pick --pr --branch release/1.x acme/api 4      # backport a merged PR through a new PR
ssh -p 23231 host pr create acme/api my-branch           # from a fork: targets the parent; --draft if it isn't finished
ssh -p 23231 host pr view acme/api 4
ssh -p 23231 host pr revisions acme/api 4                       # every push, incl. force pushes / jj rewrites
ssh -p 23231 host pr interdiff -p acme/api 4 2 3                # what changed from revision 2 to 3
ssh -p 23231 host pr conflicts acme/api 4                       # what both branches changed
ssh -p 23231 host pr resolve --keep-head a.go --keep-base go.sum acme/api 4   # merge the base branch, choosing versions
ssh -p 23231 host pr request-review acme/api 4 bob carol        # ask them to review it (again, after new commits)
ssh -p 23231 host pr to-review                                  # pull requests that wait for your review
ssh -p 23231 host pr merge --method squash acme/api 4
ssh -p 23231 host pr merge --auto acme/api 4                    # as soon as its checks pass
ssh -p 23231 host pr merge --head <full SHA> acme/api 4         # only the commit you looked at (also: pr approve)
ssh -p 23231 host ci runs acme/api                       # --pr 4: those of pull request #4
ssh -p 23231 host ci logs -f acme/api 17                 # stream logs of all jobs of run #17
ssh -t -p 23231 host ci debug acme/api 17 42             # attach a debug shell to running job #42 (when ci.allow_debug is enabled)
ssh -p 23231 host ci approve acme/api 18                 # run a held PR from a fork
ssh -p 23231 host ci trigger -p deploy acme/api v1.2.0
echo -n "$TOKEN" | ssh -p 23231 host secret set acme/api DEPLOY_TOKEN
echo -n "$KEY"   | ssh -p 23231 host secret set acme REGISTRY_KEY   # org-wide: every acme/* repo
ssh -p 23231 host secret protect acme/api DEPLOY_TOKEN   # only for protected branches and tags
ssh -p 23231 host ci artifact acme/api 9 > build.tar.gz
ssh -p 23231 host user rename andy                       # rename yourself (or: user rename acme acme-corp)
ssh -p 23231 host key add --read-only ssh-ed25519 AAAA… deploy  # git-read: pull/clone only, no TUI/CLI/push (or --access git)
ssh -p 23231 host key access 2 git-read                  # change an existing key's access mode
ssh -p 23231 host webhook add --events push,pull_request acme/api https://hooks.example.com/frg
ssh -p 23231 host webhook deliveries acme/api 1          # inspect recent deliveries (add a delivery id for payload/response)
```

OpenSSH joins remote arguments with spaces, so quote multi-word values twice as shown.
`-b -` reads a body from stdin.

## Runners on other machines

The server never runs jobs itself; it only schedules them. Runners are separate `frg runner`
processes that can live anywhere that can reach the server's HTTP port — a build box, your
laptop, an ARM board, a cloud VM. They connect **out** to the server, so they work behind NAT
and firewalls with no inbound ports.

```sh
# as an admin: register the runner and note the token
ssh -p 23231 git.example.com runner create build-box

# on the build machine: copy the frg binary over, then
frg runner --server https://git.example.com --token fgr_… --labels gpu --concurrency 4
```

- The runner fetches jobs, clones and uploads artifacts all through `--server`, so the address you
  give it is the only one that has to work from that machine.
- **Labels** route jobs: a job with `runs-on: [gpu]` only goes to runners with the `gpu` label.
  A runner's labels are its executor, OS and architecture (e.g. `docker`, `linux`, `arm64`) plus
  anything in `--labels`, reported when it connects, plus labels an admin gives it on the server:
  at `runner create` or later with `ssh host runner labels NAME gpu,big` (`--add gpu`, `--rm big`,
  `--clear`; without changes it shows both sets), Home › Runners › `L`, or
  `PATCH /api/v1/runners/{name}`. Server-side labels take effect on the runner's next poll, no
  restart needed. Jobs without `runs-on` go to any eligible runner.
- **Executors**: `--executor docker` (default) runs each job in a container, using Docker or Podman
  (detected automatically; force one with `--executor podman`). `--executor kubernetes` runs each in a
  [pod of its own](docs/runners.md#kubernetes-executor). Job containers use Docker's default
  Linux capabilities (with `no-new-privileges`) so package managers (`apt-get`, `apk`, `dnf`, …)
  work out of the box; pass `--cap-drop` / `--cap-add` (e.g. `--cap-drop ALL` to disable package
  installs) to tighten or customize them. `--executor shell` runs on the host
  with no isolation, for trusted machines only.
- **Limits**: a job container may have 512 processes (`--pids-limit`), but as much memory and CPU as
  the machine has, unless you set `--memory 2g` and `--cpus 2`. Do that where one job could slow down
  others, or the server on the same machine. The limits are per container: with `--concurrency 4`, four jobs
  can use them at once, and each [service](#services) of a job has them, too.
- **Images**: before each job the runner asks the registry whether the image's tag points at a newer
  one. If that fails, for example offline or for an image built on the runner's machine, it uses the one
  it has. `--pull missing` asks only for images that aren't there; images given with a digest
  (`alpine@sha256:…`) are never asked for again. Replaced images stay on disk until you run `docker image prune`.
- **Cleanup**: containers and workspaces are removed after each job. If a runner is killed, the next one to
  start with the same `--workdir` removes what it left; several runners can share the directory. What a
  shell job started keeps running if only the runner is killed (systemd stops both).
- **Dependency cache**: runner-local dependency caches live under `--cache-dir` (`FRG_RUNNER_CACHE_DIR`,
  default `<workdir>/cache`) and stay within `--cache-max-mb` (`FRG_RUNNER_CACHE_MAX_MB`, default `1024`
  MiB; `0` disables caching on that runner), evicting least-recently-used archives when over limit.
  One compressed archive may have `--cache-max-entry-mb` (`FRG_RUNNER_CACHE_MAX_ENTRY_MB`, default `256` MiB).
  Several runner processes can safely share the same cache directory.
- Run as many runners as you like; each job goes to exactly one. `ssh host runner list` shows which
  are online, `runner disable NAME` stops new jobs going to one.
- Use `https://` for `--server` when the runner is outside a trusted network: the runner token,
  clone tokens and secrets travel over this connection.
- Its settings can also be in a file: `frg runner --config runner.yaml`, see
  [the example](docs/runners.md#runner-configuration-examples).
- Runners can also belong to one organization or repository, and register themselves with a token that works once.
  See [Runner management](docs/runners.md#runner-management).
- To run it as a service, see [`deploy/frg-runner.service`](deploy/frg-runner.service).

### Runner access and upgrades

Site admins decide which repositories a runner serves, in Home › Runners › `a`, the web UI's
*Administration*, the API, or with:

```sh
ssh host runner repos builder-1 acme/api acme/web   # only these
ssh host runner repos my-runner '*'                 # every repository, new ones included
ssh host runner create release --repos acme/api --protected
```

Every shell runner and every runner with a Docker socket needs such a list and gets no jobs without
one. Other container runners serve every repository unless they have a list. Renaming a repository
keeps it on the list; if all listed repositories are deleted, the runner serves none.

`*` spares you the list. On a shell runner or one with a Docker socket it means that everyone who
can push to any repository, including one they create themselves, can take over the runner's machine.
That is fine if you are the only one with write access, or trust everyone who has it.

**Protected runs require protected runners.** The rules for [protected secrets](#secrets)
determine whether a branch or tag qualifies. Put these runners on separate hosts, restrict their
repository lists and use `runner protect NAME`. They refuse pull requests and everything else that isn't protected. Ordinary runners
cannot claim protected runs even with matching labels. If a protected revision loses protection,
start a fresh run on a reviewed ref. See the [upgrade checklist](docs/security/deployment-hardening.md#upgrade-checklist).

A job that no runner can take stays queued, and the run says why: no runner has its labels, serves the
repository, is enabled or online, or the runner is protected.

An idle runner waits up to 25 seconds for a matching job or a change to its settings.
The server updates its last-seen time at most once every 30 seconds unless its version or reported
labels change, and treats a runner as offline after 90 seconds without an update.

The lists can also be in the server's config, by runner name:

```yaml
ci:
  runner_repos:
    builder-1: [acme/api, acme/web]
    my-runner: ["*"]
```

or in `FRG_CI_RUNNER_REPOS='{"builder-1":["acme/api","acme/web"]}'`, which replaces the whole map.
If a runner has both, a repository must be allowed by both. To move a list out of the config, set it
with `runner repos` first and then remove the entry: without either, a container runner serves every
repository. Entries in the config go by name, so update them before you rename or reuse one.

**Upgrading from v1.0.0 or earlier** changes the protocol between server and runners, so both have to be upgraded. Drain and stop runners,
configure their repository lists, upgrade the server, then start the updated runners. Older
runners cannot claim jobs. Each job update now includes its attempt number so delayed updates
from an earlier run are discarded. Runners also say which newer job features they support: a job with
`services:` fails with "upgrade the runner" on one that is too old, instead of running without them.

## Pipelines

Put a pipeline in `.frg.yml` or any number in `.frg/pipelines/*.yml`. See
[`docs/ci-cd.md`](docs/ci-cd.md) for the complete reference covering schema `version: 1`, `stages:`
and DAG `needs:` bypass, `parallel: N` sharding, `defaults:`/`templates:`/`extends:`, typed
`inputs:`, boolean `if:` expressions, job-level `paths:`, `when: delayed|always|on_failure|never`,
pipeline `timeout:`, retry backoff, `interruptible:`, exclusive `resource_group:` locks, dry-run
planning (`ci plan` / `POST .../ci/plan`), global queue (`ci queue`), and explicit run/job state
machines, and [`docs/artifacts-and-caches.md`](docs/artifacts-and-caches.md) for structured
artifacts, archive browsing, preservation, shared dependency caching, and optional S3-compatible
object storage (MinIO, AWS S3, OCI Object Storage).

```yaml
name: ci

on:                    # omit `on` to run on every push, PR and manual trigger
  push:
    branches: [main, "release/*"]
    tags: ["v*"]
    paths: ["src/**", "go.mod"]   # optional
  pull_request:
    branches: [main]              # matches the PR's target branch
    paths: ["src/**"]             # optional; compares the whole PR with its target branch
  manual: true                    # allow `t` in the TUI / `ci trigger`
  schedule:                       # on the default branch, at cron times
    - cron: "0 18 * * *"          # minute hour day month weekday; @daily, @hourly … work too
      timezone: Europe/Vienna     # optional, default UTC

env:
  CGO_ENABLED: "0"

jobs:
  lint:
    image: golang:1.26
    steps:
      - go vet ./...              # a bare string is a step

  test:
    image: golang:${{ matrix.go }}
    needs: lint
    matrix:
      go: ["1.25", "1.26"]       # cartesian product of all keys
    steps:
      - name: unit tests
        run: go test -coverprofile=cover.out ./...
    reports:                     # parsed on the runner even when steps fail
      junit: reports/*.xml       # JUnit XML test results
      go-coverage: cover.out     # or cobertura: coverage.xml
      sarif: reports/*.sarif     # SARIF 2.1.0 security scan results

  build:
    image: golang:1.26
    needs: [test]
    runs-on: [docker, amd64]     # only runners with all these labels (${{ matrix.* }} supported)
    timeout: 20m
    secrets: [DEPLOY_TOKEN]      # exposed as env vars, masked in logs
    steps:
      - go build -o dist/app ./cmd/app
    artifacts: [dist/*]          # files, or directories (uploaded as .tar.gz)
    keep_artifact_days: 14       # optional: delete them earlier than the repository does
    packages:                    # published to frg's package registry on success
      - dist/*.deb               # auto-detected: .deb -> debian, .rpm -> rpm, .apk -> alpine
      - type: generic            # explicit options: dist, component, group, branch, repository, name, version, replace
        files: [dist/*]
        replace: true

  deploy:
    image: alpine
    needs: [build, test]
    download:                    # artifacts of needed jobs, put in place before the first step
      - build                    # all artifacts of all matrix cells of build
      - job: test
        artifacts: [report.xml]  # by name; a directory is <name>.tar.gz and is unpacked
        matrix: {go: "1.26"}     # one matrix cell (${{ matrix.* }} of this job works too)
        path: reports            # directory in the workspace, default its root
    steps: ["./dist/app deploy"]

  notify:
    image: alpine
    needs: build
    if: always                   # run even if dependencies failed
    steps: ["echo done"]
```

Each job runs in one container (state carries over between steps) with the repository checked out
at `/workspace`. Steps run with `sh -e`. Artifacts are stored under their base name, so names must be
unique within a job; the job fails if one can't be uploaded. Jobs get `CI=true` and `FRG_REPO`, `FRG_REF`,
`FRG_BRANCH`, `FRG_TAG`, `FRG_SHA`, `FRG_TRIGGER`, `FRG_PIPELINE`, `FRG_RUN_NUMBER`,
`FRG_JOB`, `FRG_JOB_ID`, `FRG_ATTEMPT`, `FRG_PR_NUMBER`, `FRG_ACTOR`, `FRG_SERVER_URL`, `FRG_REGISTRY`, `FRG_TOKEN`
(a job-scoped token, see [Packages](#packages)), plus `MATRIX_<KEY>` for matrix
values, and [a few more](docs/ci-cd.md). `${{ matrix.key }}` is interpolated in `image`, `runs-on`, names, `env`, `reports`, `packages`, `cache` and `run`.

#### Dependency cache

Jobs can keep dependencies between runs. The runner has a copy, and so has the server, for the other runners
(`ci.cache_enabled: false` turns that off):

```yaml
name: cached
jobs:
  test:
    image: golang:1.26
    env:
      GOMODCACHE: /workspace/.gomodcache
    cache:
      key: go-mods
      files: [go.sum]
      restore_keys: [go-mods-]
      paths: [.gomodcache]
    steps:
      - go test ./...
```

Before steps start, the runner restores the first valid cache archive matching `key` (plus a content
hash of any matched `files` patterns), then each entry of `restore_keys` in order (exact match first,
then the most-recently-used key with that prefix). On success, the job saves `paths` under the primary
key. A missing, corrupt or unreadable cache archive is treated as a clean miss and evicted so it never
fails a build.

- **Limits and paths**: use up to 8 `restore_keys`, 16 `files` patterns and 16 non-overlapping
  workspace-relative `paths` (no absolute paths, `..`, globs, symlinks or `.git`). Choose paths absent
  from the checkout; existing checkout files are never overwritten. `${{ matrix.* }}` works in `key`,
  `files`, `restore_keys` and `paths`. Each archive holds up to 256 MiB compressed, 1 GiB unpacked and
  65,536 entries, within the runner's `--cache-max-mb` limit (default 1 GiB, up to 256 archives).
  `--cache-max-entry-mb` changes the compressed limit; above 256 MiB, four times as much may be unpacked.
  For [shared caches](docs/artifacts-and-caches.md), raise `ci.max_cache_entry_mb` on the server as well.
- **Security scoping**: caches are isolated by server URL, a non-reusable per-repository scope token
  (surviving renames, reset if a repository is deleted and recreated), path list and protection scope.
  Protected branches and tags (by the rules of [protected secrets](#secrets)) share their own isolated
  scope; unprotected branches, tags and same-repository pull requests share a separate unprotected
  scope; pull requests from forks get an isolated per-PR scope. Forks and unprotected branches can
  never read or poison a protected branch's cache. Never cache credentials. Use separate, disposable
  container runners for untrusted code (shell runners and jobs with the Docker socket control their
  host, including cache files).
- **Runner capabilities**: runners advertise `"cache"` in their claim `features`. A job using `cache:`
  fails immediately on an older runner that does not support it instead of silently running without a
  cache; upgrade runners together with the server.

#### Artifacts between jobs

`download` brings artifacts of the jobs in `needs` of the same run into the workspace after the
checkout, also when the jobs ran on different runners: `ci lint` refuses other jobs, matrix values the
job doesn't have and paths outside the workspace. Files keep their names and directories are unpacked
as they were uploaded (`artifacts: [dist]` gives `dist/…`). Nothing is replaced: two artifacts with the
same file, or a file that the checkout has, fail the job, so select one matrix cell or give a `path`.
If an artifact is missing, because the job didn't upload it or it has expired, the job fails before
its first step and its log says which one. Only files and directories are unpacked, never links or
names that lead outside the workspace, and the artifacts of one job unpack to at most 10 GB in
100,000 files (`--max-download-mb`, `--max-download-files` of the runner). The server streams them
from disk. A runner that is too old for this can't take such jobs: the job fails and says so.

#### Manual and delayed jobs

Set `when: manual` on a job so it waits for a repository writer once its `needs`
and `if:` conditions permit it to run. Start a waiting job with the **Start job**
button on the run page, `m` in the TUI, `ssh host ci start owner/repo 42 <job>`,
or `POST .../runs/42/jobs/<id>/start`. The starter's username is recorded on the
job and in repository activity. A manual job has no automatic retries (including
on lost runners) and needs a fresh start on every retry or rerun.

Alternatively, set `delay: 15m` to hold a job for a duration between `1s` and
`168h` (7 days) from when its dependencies and `if:` conditions first allow it
to run (`when: manual` and `delay:` are mutually exclusive). The server persists
the due timestamp in SQLite and schedules all delayed jobs with a single timer
set to the earliest due deadline — no polling and no runner is occupied while
waiting. Both manual and delayed waiting states survive server restarts, and a
writer can also start a delayed job early with **Start now** / `ci start` / `m`
/ `POST .../start` (recording who started it).

Runs waiting on fork pull request approval (`approval`) must be approved before
any manual or delayed job can enter its waiting state or be started. Cancelling
a run cancels its waiting manual and delayed jobs.

**Run status and required checks.** While any manual or delayed job is waiting,
its run stays `pending` (if no jobs have finished yet) or `running` (if earlier
jobs have finished), never `success`. Branch protection required checks therefore
wait until required manual or delayed jobs actually run and succeed. If a manual
or delayed job should not block pull request merges, put it in a separate
pipeline file and list only your automated check pipelines in `required_checks`.

#### Retries and job history

A job can request up to three automatic retries with `retry: 2` or
`retry: {max: 2, when: [failure, error, runner_lost]}`. Without `retry:`, the server
requeues a job once if its runner stops responding (`runner_lost`). Set `retry: 0`
to disable automatic requeueing. Mark jobs with external side effects using
`deployment: true` to prevent automatic retries and lost-runner requeueing; jobs
declaring `packages` also never retry automatically.

Every attempt gets its own `FRG_JOB_ID`, an incrementing `FRG_ATTEMPT`, and its own
log, artifacts and attempt-scoped credentials. Rerunning or retrying never erases
earlier attempts' logs or artifacts. The web run page, TUI and
`ssh host ci view owner/repo 42` list previous attempts alongside current ones.
Read any attempt's log with `ssh host ci logs owner/repo 42 <job-id>` (or
`--attempt N`), or download its artifacts with `ci artifact`. The API returns
`previous_attempts` beside the current `jobs` on `GET .../runs/{n}`. Retention
and backup/restore apply to all attempts, while latest-artifact protection only
applies to current attempts.

A writer can retry a single finished job (and any downstream jobs skipped because
it failed) with `ssh host ci retry owner/repo 42 <job>` (or `ci rerun --job <id>`),
the **Retry job** button, `r` in the TUI, or `POST .../runs/42/jobs/<id>/retry`.
Other completed jobs keep their results. Each job is bounded to 32 attempts per
run; start a fresh run after that.

#### Test, coverage, and security reports

Declare `reports` on a job with `junit` (JUnit XML), `cobertura`
(Cobertura XML), `go-coverage` (`go test -coverprofile`), or `sarif` (SARIF 2.1.0 JSON from
scanners such as Trivy, Semgrep, gosec, CodeQL, or govulncheck) using relative workspace glob
patterns. The runner parses matching files after the job's steps finish—including when steps
fail—and uploads a bounded JSON summary (test counts, coverage, up to 50 failing tests, and
security severity counts with up to 100 highest-severity findings) to the server. For SARIF
reports, `properties.security-severity` CVSS scores map to `critical` (>=9.0), `high` (>=7.0),
`medium` (>=4.0), and `low` (>0), falling back to SARIF `level` (`error` -> `high`, `warning` ->
`medium`, `note` -> `low`, `none` -> `info`). Pull requests display the test summary, failing
tests, coverage delta, and security findings with severity deltas and newly introduced alerts
against the target branch's latest successful push run across the REST API, SSH CLI, TUI, and web
UI. Report summaries follow artifact retention (keeping the latest push baseline per branch and
reports for open pull requests) and are included in database backups.

#### Interactive job debugging

Interactive job debugging lets authorized users attach a live shell to a **running** CI job
(inside the job's Docker/Podman container, or in the job's workspace for the shell executor).
It is **off by default** (`ci.allow_debug: false`) so there is zero attack surface unless a site
administrator opts in:

```yaml
ci:
  allow_debug: true        # FRG_CI_ALLOW_DEBUG=true (default: false)
  debug_max_minutes: 30    # FRG_CI_DEBUG_MAX_MINUTES (default: 30, hard cap: 60)
  debug_max_sessions: 4    # FRG_CI_DEBUG_MAX_SESSIONS (default: 4, hard cap: 64)
```

Attach over SSH (use `-t` for an interactive PTY with window resizing):

```sh
ssh -t -p 23231 host ci debug owner/repo <run-number> <job-id-or-name>
```

When enabled and authorized, the web UI run page and the TUI display the ready-to-copy `ci debug`
command for running jobs. Programmatic clients can also attach via
`POST /api/v1/repos/{owner}/{repo}/runs/{n}/jobs/{id}/debug` with `Connection: Upgrade` and
`Upgrade: frg-debug`.

Security and operational properties:

- **No inbound ports on runners**: when a user attaches, the server notifies the runner on its
  existing job heartbeat and the runner opens an outbound HTTP upgrade connection back to the
  server.
- **Strict authorization**: repository writers may debug unprotected runs whose job uses no
  secrets or deployment environments. Debugging protected runs, environment jobs, or any job that
  requests secrets requires **repository admin** access (because a shell can inspect the job's
  environment). Anonymous users and read-only collaborators are always refused.
- **Bounded & audited**: every debug session start and end is written to the repository event log
  and server audit log. Sessions are capped by `debug_max_minutes`, `debug_max_sessions`
  server-wide (and at most 2 per job), and terminate immediately when the job finishes, is
  cancelled, or times out, and when a token of the user is revoked.

#### How long logs and artifacts are kept

Logs and artifacts are deleted 180 days after their run finished. The server's `ci.keep_log_days` and
`ci.keep_artifact_days` change that (`0`: never). A repository can choose fewer days in its settings
(`ssh host repo edit --keep-logs 30 --keep-artifacts 14 owner/name`), and a job fewer still for its
artifacts with `keep_artifact_days`. The shortest time counts. These artifacts stay regardless: of each
pipeline, those of the latest successful run on the default branch and of the latest successful run for a tag.
The runs themselves stay in the list, and rerunning one brings logs and artifacts back.

One artifact can have 256 MB, those of a job 1 GB together and those of a repository 10 GB. An upload
over a limit fails the job, and its log says which limit it was. `ssh host repo info owner/name` and the
repository's settings show how much is used. To make room, keep artifacts for fewer days: what is too old
goes within an hour.

**Servers installed with v1.0.0 or earlier** keep everything and have no limit per job or repository, until you set
these options: an upgrade deletes nothing. What applies is decided when the database is created.

To keep a build for good, publish it as a [package](#packages).

#### Schedules

Scheduled runs use the pipeline as it is on the default branch, with `FRG_TRIGGER=schedule`.
Schedules are parsed and stored whenever the default branch changes (and once on startup after an
upgrade), so the scheduler sleeps until the next due time instead of polling repositories.
They are not caught up after downtime (like cron), and forks don't run their parent's schedules.

#### Conditions and matrix jobs

A job waits for all its direct dependencies. By default all must succeed.
Use `if: failure` on a cleanup job to run only after a failure or error, or `if: always` to
ignore dependency results. Jobs and steps accept up to 512 bytes of conditions joined by
`&&`, including `success`, `failure` (also `on_failure`), `always`, `ref == 'refs/heads/main'`,
`event != 'manual'` and `needs.build.result == 'failure'`. Use single or double quotes.
An explicit result test replaces the default success requirement. Matrix results use the worst
cell (error, failure, cancelled, skipped, success). The server selects steps from the same
dependency results before execution. A failed step still ends the job. Set a step's own
`timeout: 30s` within the job timeout.

Alongside `matrix: {os: [linux, mac], arch: [amd64, arm64]}`, write `exclude: [{os: mac}]`
to drop both Mac cells and `include: [{os: mac, arch: arm64}]` to add one back. Each include
needs every axis. Set `fail-fast: true` to stop sibling cells on failure. With
`allow_failure: true`, failed steps remain visible but count as successful for dependencies
and the overall result. Infrastructure errors still fail the run.

#### Concurrent runs

Add `concurrency: {group: build, cancel-in-progress: true}` at the top
level to supersede older builds on each push. Runs in a group execute one at a time, in order.
Only runs that opt in can be cancelled by another run. Omit `cancel-in-progress` for deployments.
Groups are separate for each repository, full ref, PR number and protection level.
Running jobs stop at their next heartbeat. A run waiting for fork approval cannot cancel other runs.

#### Services

A job can have up to 8 service containers, such as a database for its tests:

```yaml
  test:
    image: golang:1.26
    services:
      db:                                   # the host name the job reaches it by
        image: postgres:17-alpine
        env: {POSTGRES_PASSWORD: test}      # one line per value; secrets aren't passed to services
        ready: pg_isready -h 127.0.0.1 -U postgres   # run in the service until it succeeds
        ready_timeout: 1m                   # default 2m, at most 30m
    env: {DATABASE_URL: "postgres://postgres:test@db/postgres?sslmode=disable"}
    steps: [go test ./...]
```

The steps start once every service is ready: its `ready` command succeeded, or without one, it is
still running. Otherwise the job ends with an error and the service's last output. Services run on a
network of the job's own, so other jobs can't reach them, and are removed with it (also after a
timeout, cancellation or a killed runner). They get the runner's limits for job containers each: with
`--memory 2g`, a job with two services can use 6 GB. They need a runner with Docker, Podman or Kubernetes (there,
the job reaches them at `localhost` instead of by name). The shell executor fails such jobs, and `ci lint` notes which jobs need services.
`${{ matrix.key }}` works in their `image`, `env` and `ready`. A `command:`, health checks over TCP or HTTP, and limits
for one service are described in [docs/runners.md](docs/runners.md#service-containers).

#### Including jobs

Use `include: [ci/build.yml, ci/test.yml]` to import jobs from the same commit, with paths
relative to the repository root. Keep templates outside `.frg/pipelines/` to avoid starting
them as standalone pipelines. Job names must be unique. Use `needs` across files as usual.
Templates may contain `jobs`, nested `include` and typed `inputs`. The limits per pipeline are
eight levels, 32 files and 1 MiB combined. Reruns use the stored expanded job specifications.

A template with `inputs: {version: int, verbose: bool, target: string}` receives all three
values as `INPUT_VERSION`, `INPUT_VERBOSE` and `INPUT_TARGET` in its jobs' environment.
For instance, a template in another repository on the same forge can be imported with

```yaml
include:
  - repo: tools/builds
    ref: refs/tags/v1
    file: ci/check.yml
    with: {version: 2, verbose: true, target: linux}
```

Use a full commit ID or a protected tag. Expanded jobs are visible to readers of the consuming
repository, so external templates must be readable anonymously and cannot request secrets.
Only include trusted code. It runs with the job's ordinary workspace and token permissions.
Check the combined jobs with `ssh host ci lint owner/repo branch` or the CI lint API.

#### Child and cross-project pipelines

A job can launch another pipeline run with a `trigger:`
block instead of running on a runner (`trigger:` is mutually exclusive with `image:`, `steps:`,
`services:`, `cache:`, `artifacts:`, `reports:`, `download:`, `packages:`, `secrets:`, `runs-on:`,
`environment:`, `deployment:`, and `timeout:`):

```yaml
jobs:
  build:
    image: golang:1.26
    steps: [go test ./...]

  child:
    needs: [build]
    trigger:
      include: ci/child.yml       # local pipeline file in the same repository & commit
      strategy: depend            # wait for child run status (omit or "fire" for fire-and-forget)
      inputs:
        TARGET: linux             # passed as INPUT_TARGET env var

  downstream:
    needs: [child]
    trigger:
      project: owner/other-repo   # cross-project pipeline (mutually exclusive with include)
      branch: main                # optional target branch (defaults to target repo's default branch)
      pipeline: deploy.yml        # optional specific pipeline file (defaults to all matching pipelines)
      strategy: depend
      inputs:
        VERSION: "1.2.3"
```

- **Child pipelines (`trigger.include`)** run from the exact same repository and commit as the
  parent run, inheriting its protection status, fork PR status, ref, and actor (so fork PR child
  pipelines never receive secrets or protected runners).
- **Cross-project pipelines (`trigger.project`)** are never allowed from fork pull requests and
  require the triggering actor to have write access to the target repository. The target
  repository's protection rules are evaluated freshly for the target branch; secrets are never
  forwarded across repositories. Downstream jobs receive explicit `inputs:` as `INPUT_*`
  environment variables plus read-only `FRG_UPSTREAM_REPO`, `FRG_UPSTREAM_RUN`, and
  `FRG_UPSTREAM_SHA` metadata variables.
- **Dependency & cancellation semantics.** With `strategy: depend`, the trigger job stays
  running until the triggered run finishes, mirrors its status (`success` → `success`,
  `failure`/`error`/`cancelled` → `failure`), and cancels active child runs if the parent run is
  cancelled. Nesting depth is bounded to 3 levels (`depth` 0 → 3) and ancestor trigger cycles are
  rejected. Parent and child run links appear in the REST API (`parent_run_id`, `parent_repo`,
  `parent_run_number`, `child_run_id`, `child_repo`, `child_run_number`, `child_status`), SSH CLI
  (`ci view`), Web UI, and TUI.

#### Building images

Jobs normally have no Docker. Start a runner with
`--docker-socket /var/run/docker.sock` (`FRG_RUNNER_DOCKER_SOCKET`) and say which repositories it
serves (`runner repos`). Only jobs explicitly requesting `runs-on: docker-socket` on this
runner get the host socket. They can use `image: docker:cli` for `docker build` / `docker buildx`. This gives jobs root on that
machine — only enable it on runners for code you trust. Jobs from fork pull requests never get it.

#### Checking a pipeline file

Validate without pushing a commit to `main`: `ssh host ci lint acme/api my-branch`.
A broken pipeline file shows up as an errored run with the parse error.

Parts of a pipeline file that have no effect are rejected as validation errors (with line numbers) in `ci lint` and on
runs: unknown keys (often a typo), a trigger without a value (`push:` instead of `push: {}`), unsupported `if:`
conditions, a `${{ matrix.x }}` that doesn't exist, `${{ … }}` in `artifacts`, and a matrix key without values.
Top-level keys starting with `x-` are ignored, so you can keep YAML anchors there.

### Secrets

- **Scopes**: environment secrets (repo admins, scoped to one deployment environment),
  repository secrets (repo admins), and user/organization secrets that every
  repository of that owner inherits (the user, or the org's owners). Environment secrets override
  repository secrets, which override inherited owner secrets of the same name. Manage them in the TUI (repo Settings, Orgs › Secrets,
  Account), with `ssh host secret set|list|protect|unprotect|rm owner/name|owner …`, `ssh host env secret …`, or the API.
- **Names** are upper-cased: letters, digits and `_`, not starting with a digit. `CI`, `FRG_*` and
  `MATRIX_*` are reserved.
- **Least exposure**: a job receives only the secrets it lists under `secrets:`, as environment
  variables, masked as `***` in logs. Values can be written and deleted, never read back.
  A listed secret that isn't defined anywhere produces a warning in the job log.
- **Protected secrets**: everyone with write access can push a branch whose pipeline prints a
  secret. Mark a secret as protected (`secret set … --protected`, `secret protect|unprotect
  owner/name|owner NAME`, or in the TUI, web UI and API) and only runs on protected branches and
  tags get it. A [protection rule](#branch-protection) counts if a writer can't change the
  branch or tag alone: only admins push, or changes go through pull requests with at least one
  required approval; for tags, only admins or nobody may create them. The default rule for `v*`
  doesn't count, because every writer may create such tags. Pull requests, manual runs on a bare
  commit and pull mirrors never get protected secrets, and a rerun only does if the run started on
  the protected branch or tag and its commit is still there. Other jobs run without the secret, and
  their log says why. Existing secrets stay unprotected until you change them. Before you protect a
  branch or tag pattern, look at what already matches it: those branches and tags count from then on.
  Repository admins decide the rules, so they can also reach the owner's protected secrets.
- **Fork PRs** run the pipeline **without secrets**, and their job token can't push packages.
- **Encrypted at rest** with AES-256-GCM, each value bound to its repository/owner/environment and name.
  Included in backups, verification, restores, and `frg admin rekey`.
  See [Security notes](#security-notes) for where the key lives.

### Variables

Settings for pipelines that aren't secret, such as a host name or a region, don't have to be in the
pipeline file.

```sh
ssh -p 23231 host variable set acme/api DEPLOY_HOST app.example.com
ssh -p 23231 host variable set acme REGION eu-west-1     # for every repository of acme
ssh -p 23231 host variable list acme/api                 # also get, rm; "var" for short
```

- **Scopes**: a repository's variables (repo admins), and those of a user or organization, which
  every repository of that owner inherits (the user, or the org's owners). Also in the web UI
  (Settings › Variables, the organization's page), the TUI (repo Settings, Account, Orgs › Variables)
  and the API. Deployment environments have [their own](#deployment-environments).
- **Every job gets them** as environment variables, without listing them, and conditions can compare
  them: `if: var.REGION == 'eu-west-1'` (or `env.REGION`).
- **The closest one wins**: owner, then repository, then what the pipeline sets under `env:` (or
  `variables:`), then the values of a manual run, then those of the job's deployment environment. A
  secret that a job lists always wins over a variable of the same name, which the job then doesn't
  get even if the secret is missing.
- **Not secret**: people with write access can read them, and logs don't mask them. Keep passwords and
  tokens in secrets.
- **Fork PRs** run without them, and conditions see them as empty.
- Names follow the same rules as secrets. A value has at most 8 KiB and may be empty or have several
  lines; a repository and an owner have at most 64 variables each. A rerun uses the current values.

### Deployment environments

Configure named deployment environments (such as `staging` or `production`) per repository to
control which branches or tags may deploy, require approvals, isolate environment-scoped secrets,
serialize active deployments, and track deployment history with rollback.

Reference an environment on a job in `.frg.yml` (supports `${{ matrix.* }}` interpolation):

```yaml
jobs:
  deploy:
    image: alpine:3.20
    needs: [test]
    environment:
      name: production
      url: https://app.example.com
    secrets: [PROD_DEPLOY_KEY]
    steps:
      - ./scripts/deploy.sh
```

Or use the shorthand `environment: production`. Jobs with `environment:` are treated as
deployments and are never automatically retried or requeued if a runner disappears.

- **Allowed branches and tags**: restrict an environment to specific branch or tag patterns
  (for example `refs/heads/main`, `refs/tags/v*`, or bare branch globs like `release/*`).
  Deployments from disallowed refs fail closed before claiming a runner. Pull requests
  (including fork PRs) can never deploy to environments or access environment secrets.
  Enable `--protected` (`protected_only`) to additionally require a matching
  [branch or tag protection rule](#branch-protection).
- **Required approvers & no self-approval**: list repository writers or admins who may approve
  deployments to the environment. When approvers are configured, deployment jobs pause in the
  `review` state—consuming no runner, surviving server restarts, and withholding all secrets
  until approved. Each approval is bound to the exact commit SHA, job attempt ID, and
  environment revision; modifying environment policy or secrets expires pending approvals before
  a runner can claim the job. By default, **self-approval is refused**: the user who pushed,
  started, retried, or triggered a rollback cannot approve their own deployment. Pass
  `--allow-self-approve` (or tick *Allow self-approval* in the web UI/TUI) to explicitly opt in
  on single-user installations.
- **Wait timer**: optionally configure a wait timer (`--wait 5m`) using the server's single
  persisted timer. Environment wait timers survive restarts and cannot be skipped via manual job
  start.
- **One deployment at a time**: active deployments to the same environment are serialized—a
  newer deployment queues cleanly until the active deployment finishes. Different environments
  deploy independently.
- **Environment-scoped secrets**: secrets set on an environment override repository and owner
  secrets of the same name for jobs targeting that environment. They are encrypted at rest with
  AES-256-GCM (included in backups, verification, and `frg admin rekey`) and are never sent to a
  runner until the deployment is approved and actively running.
- **Deployment history & rollback**: every deployment records its deployment ID, environment,
  run/job/attempt, commit SHA, ref, actor, approver or rejector, URL, status, and timestamps.
  Roll back an environment to any previous successful deployment from history; rollback starts a
  fresh deployment attempt for that commit and saved job spec, records who triggered the
  rollback, and enforces all current environment rules and approvals.
- **Interfaces**:
  - **SSH CLI**: `env list|set|rm`, `env secret list|set|rm`, `env deployments`, `env approve`,
    `env reject`, `env rollback`, plus environment and approval status in `ci view`.
  - **Web UI**: *Settings › Environments* (configure environments and environment secrets),
    *Pipelines › Deployments* (history and rollback), and *Approve deployment* / *Reject* buttons
    on the run page.
  - **TUI**: `A` / `x` on the run page to approve or reject a waiting deployment, `D` on the
    Pipelines tab for deployment history and rollback, and `E` / `enter` on the Settings tab to
    configure environments and environment secrets.
  - **REST API**: `/api/v1/repos/{owner}/{repo}/environments/...`,
    `/deployments`, and `/runs/{n}/jobs/{id}/approve|reject` (see `/api/v1/docs`).

### Mirrors

**Pull mirrors** keep a repository here as a copy of a remote one: Home › Repositories › `m`
(or `ssh host mirror create --interval 1h https://github.com/owner/repo.git`). frg fetches every
interval (10m to 30d, 8h if you don't choose), copies branches and tags exactly (deleted ones disappear too) and follows the
remote's default branch. A pull mirror is read-only; pipelines don't run for mirrored commits
unless you tick that. To stop mirroring, delete the mirror in Settings: the repository keeps its
contents and becomes a normal one.

**Push mirrors** copy a repository to remotes after every push (and optionally on an interval):
Settings › `M`, or `ssh host mirror push acme/api https://github.com/acme/api.git --user me --token -`.
They push branches and tags and delete remote branches frg doesn't have.

- **https remotes**: give a username and a password or token (GitHub/GitLab/Gitea/Codeberg tokens
  work); it's stored encrypted like CI secrets and sent only to that host.
- **ssh remotes** (`git@github.com:acme/api.git`): frg creates a deploy key for the mirror; `K`
  (or `mirror key`) shows it. Add it to the remote (with write access for push mirrors), then `y`.
- Status and errors show in Settings and, for pull mirrors, in the repository header;
  `ssh host mirror list acme/api` and `mirror sync` do the same from scripts.
- Remotes on this machine (localhost) are refused unless `mirror.allow_loopback` is set, and so
  are link-local addresses (cloud metadata), local paths and `file://`.
- Not mirrored: LFS objects, the wiki, issues and pull requests (git data only).

### Branch protection

Protect branches in **Settings › `p`** (repository admins), or with
`ssh host protect set --push none --approvals 1 --checks ci acme/api main`. A rule covers a branch
name or a pattern (`release/*`) and decides:

| Setting | Default | |
|---|---|---|
| Direct pushes | everyone with write access | or *admins only*, or *nobody* (changes only through pull requests) |
| Required approvals | 0 | approvals needed to merge a pull request; the author's own doesn't count, nor that of whoever pushed the latest commits |
| Required checks | none | pipelines that must have passed on the pull request's latest commit (`*` = all). One skipped by its `paths` filter counts as not passed |
| Merge-result pipelines | off | run `pull_request` pipelines against a temporary merge commit (`refs/pull/<n>/merge`) combining the target branch HEAD and the PR head |
| Block on changes | on | no merging while a reviewer's latest review requests changes |
| Block on threads | off | no merging while [review threads](#review-threads-and-suggested-changes) are open |
| Signed commits | off | every pushed or PR commit must carry a verified GPG or SSH signature |
| Force pushes | not allowed | rewriting the branch's history |
| Deletion | not allowed | deleting the branch (push `:branch` or `d` in Branches) |
| Admins bypass | off | repository admins aren't bound by the rule |

Pushes over SSH and HTTP are checked before anything is written: frg runs the push with a
pre-receive hook (the frg binary itself), and a rejected push changes nothing and tells you why:

```
remote: frg: ✗ main is protected: changes must go through a pull request
remote: frg:   push to another branch and open a pull request: ssh host pr create acme/api <branch>
```

Merges (TUI `m`, `pr merge`, API) check the approvals, checks and commit signatures; the pull request shows what's
still missing. The web UI and TUI approve and merge only the commit they showed you; scripts can do the same with
`--head` or `head_sha`. Protected branches have a 🔒 in the Branches tab. If several rules match a branch, the strictest setting of each wins.

**Merge-result pipelines.** By default, `pull_request` pipelines run on the PR's head commit (`refs/pull/<n>/head`).
When **Merge-result pipelines** is enabled on a target branch rule (TUI **Settings › `p`**, Web UI **Settings › Protection**,
`ssh host protect set --merge-result --checks ci acme/api main`, or `PUT …/protections/main` with `"merge_result_pipelines": true`):

- frg computes a virtual merge commit combining the target branch HEAD and the PR head at `refs/pull/<n>/merge` without mutating the target branch, and runs `pull_request` pipelines against that merged commit (recording both `head_sha` and `base_sha` on the run, and exposing `FRG_PR_HEAD_SHA` and `FRG_PR_BASE_SHA` to jobs).
- Whenever the target branch moves (a push or another PR merging into it), frg automatically cancels any superseded in-progress merge-result runs and triggers fresh merge-result runs for open PRs targeting that branch. When required checks are configured, a PR cannot be merged until its required merge-result checks pass against the *current* target branch tip — stale checks from an older base commit are not accepted.
- If a PR has a merge conflict with the target branch, frg does not run broken merge-result pipelines; the conflict is surfaced on the PR and blocks merging until resolved.
- Fork pull requests keep all fork protections unchanged: no secrets, no Docker socket, read-only package access, and untrusted fork PRs still require maintainer approval on each merge-result run (even when re-triggered by a maintainer pushing to the base branch).

A `pre-receive` hook of your own in the repository's `hooks` directory runs after these checks.

**Tags.** New repositories protect `v*`: everyone with write access can create such a tag, but nobody can move or
delete it, by git or in frg. Repository admins change that in **Settings** (`t` for more tag rules, `enter` to edit,
`d` to remove; to fix a wrong tag, allow deletion for a moment), or with `ssh host protect`:

```sh
ssh host protect set --tag --push admin acme/api 'v*'   # only admins create versions
ssh host protect set --tag --allow-delete acme/api 'v*' # versions can be deleted, but not moved
ssh host protect rm --tag acme/api 'v*'
```

As for branches, `*` doesn't match a `/`: `v*` covers `v1.2`, but not `api/v1.2`. Repositories created with
v1.0.0 or earlier have no rule for tags until you add one. Pull mirrors copy tags from their source regardless.

### Commit signature verification (GPG & SSH)

frg verifies commit signatures in pure Go (no `gpg` binary needed on the server) for both OpenPGP
(`gpg.format=openpgp`) and OpenSSH (`gpg.format=ssh`):

- **GPG keys** — add your armored public key in **Home › Account › `g`**, via SSH
  (`gpg --armor --export alice@example.com | ssh host gpg add`), or via the HTTP API
  (`POST /api/v1/user/gpg-keys`). Primary keys and signing subkeys are both matched; the commit's
  committer email must match one of the key's UID emails.
- **SSH signatures** — reuses the SSH keys already registered on your account. Set your email in
  **Home › Account › `e`** so it matches your git committer email, then sign commits with
  `git config gpg.format ssh` and `git commit -S`.
- **Where it shows up** — verified (`✓`) and unverified (`?` / `✗`) badges in the TUI Commits and
  PR Commits tabs, full signer and key details on the commit page, `repo log` / `repo show`, and
  the `verification` object on commit API responses. Enable **Signed commits** (`--require-signed`)
  in branch protection to reject unsigned or unverified commits on push and pull request merge.
  A new branch under such a rule may start with commits that are already on the default branch or on
  another branch that requires signatures; all others are checked, even if they are on some branch or tag.

### Pull requests from forks need approval

When a pull request comes from a fork and the person who pushed the code has no write access to
the target repository, its runs start as **needs approval**: no job is queued and no runner sees
them until someone with write access approves — `A` on the run (or in the Pipelines tab), `ssh host
ci approve owner/name N`, or `POST …/runs/N/approve`. Review the change first: approving runs that
code on your runners (still without secrets). Every new push to the PR needs a new approval; it
replaces the run still waiting. Collaborators with write access are trusted and run right away,
as do pushes to a fork's own pipelines in the fork.

Even after approval, fork PR jobs require an unprotected Docker, Podman or Kubernetes runner
without host socket access. A shell runner cannot take them, even with an explicit repository
allowlist. Treat the job token, repository contents, logs and outputs as visible to the job author.

## Jujutsu (jj)

frg is a plain git server, so [jj](https://jj-vcs.dev) works with it out of the box. It also
understands how jj works:

```sh
jj git clone ssh://git@host:23231/acme/api.git
jj git push -c @-                       # push the change as bookmark push-<change id>
ssh -p 23231 host pr create acme/api push-ztlmmotoltnk
# …amend, squash, rebase, then just push again:
jj git push
ssh -p 23231 host pr interdiff acme/api 4      # what changed since the last push
```

- **Change IDs**: commits jj made show their change ID (in purple) in the Commits tab, the PR
  Commits tab, the commit view and the API (`change_id`).
- **Revisions**: every head a pull request has had is kept (`refs/pull/N/rev/K`, safe from gc).
  The PR's Revisions tab (`enter`: since the previous push, `a`: since the first) and
  `pr interdiff` / `GET …/pulls/{n}/interdiff` show what changed between two pushes, per change:
  `unchanged`, `rebased`, `reworded`, `rewritten` (with the diff of just that change), `new` or
  `dropped`, plus the whole PR with the old revision replayed onto the new base, so a rebase
  doesn't drown the real changes. Changes are matched by change ID; plain git commits by identical
  patch.
- **Stacked pull requests**: open a PR whose base is another PR's branch (e.g. `push-b` onto
  `push-a`). The PR shows the stack (`#3 ← #4 ← #5`), and when the lower one is merged the PRs
  stacked on it are retargeted to its base. Rebase the rest of the stack with jj and push.
- Rewriting history is a force push to git; branch protection rules about force pushes apply as
  usual (bookmarks for PRs are normally unprotected).
- `jj abandon` deletes bookmarks pointing at the abandoned change, so pushing afterwards deletes
  the PR's branch; use `jj abandon --retain-bookmarks` to keep it.

## API tokens

Tokens authenticate git over HTTPS (as the password), the API, LFS and the package registry.
Create them in the web UI (*Settings*), the TUI (Home › Account › `t`) or over SSH. Each token has:

- **scopes**: `code` (git, files, releases, wiki, search), `issues` (issues, pull requests,
  reviews, board, notifications), `ci` (runs, logs, artifacts) and `packages`, each `:read` or
  `:write`, plus `admin` (repository and owner settings, secrets, mirrors, protection, creating
  and deleting repositories) and, for site admins, `site-admin`. `*` is full access: everything
  you can do, including scopes added in later versions.
- **repositories** (optional): `owner/name` or `owner/*`. Outside them a token gets only what an
  anonymous client gets. This also holds for pipelines started with the token: their `trigger:`
  jobs and downloads don't reach other projects.
- **an expiry** of at most one year. The default is 90 days. New tokens default to `code:read`.
  Restrict the repository list as well when the caller only needs one project.

```sh
ssh -p 23231 host token create --scopes code:read,packages:write --repos acme/api --expires 90d ci-deploy
ssh -p 23231 host token create --scopes '*' --expires 1y laptop        # the super token
ssh -p 23231 host token list
ssh -p 23231 host token rm 3
```

Tokens cannot create or rotate other tokens, and rotating one keeps its expiry. Upgrading from v1.0.0 or earlier
gives tokens without an expiry 90 days and shortens the others to at most one year; their scopes stay. Use the time
to replace broad tokens with narrow ones.

## Packages

frg includes a package registry: **container images** (anything that speaks the OCI/Docker
registry API — docker, podman, buildx, skopeo, crane), **generic files** (any file, by name and
version, over plain HTTP), **signed Linux package repositories** for **Debian/Ubuntu (APT `.deb`)**,
**RHEL/Fedora/SUSE (YUM/DNF `.rpm`)**, and **Alpine Linux (APK `.apk`)**, and **language package
registries** for **npm**, **PyPI** (PEP 503 / PEP 691 + `twine`), and **Go modules** (`GOPROXY`).
Content is deduplicated in one blob store under `data/packages/`.

**Ownership and permissions.** Packages belong to a user or organization and can be *linked* to
any repository of the same owner (in the package's Web UI page, TUI `l`, `ssh host package link`,
or `PATCH /api/v1/packages/{owner}/{type}/{name}`). Linked packages appear under that repository's
Packages tab and use its permissions: pull needs read (so public repos give public packages), push
needs write, and the repository's CI jobs can push. On first push, packages named after one of the
owner's repositories (`acme/api`, `acme/api/worker`), new packages pushed by a repository's CI job
(e.g. `acme/api-runner`), and container images carrying the `org.opencontainers.image.source` label
link automatically; unlinked packages are private to their owner (the user, or the org's members).
Linux repository metadata (`InRelease`, `repomd.xml`, `APKINDEX.tar.gz`) is generated per owner and
filtered to only the packages the requester can read.

```sh
# containers: log in with your username and an API token (Account tab → t, or `ssh host token create`)
docker login git.example.com -u alice
docker push git.example.com/acme/api:1.4.0
docker pull git.example.com/acme/api:1.4.0

# generic files: PUT to upload (immutable: delete first to replace), GET to download
curl -u alice:$TOKEN -T app.tar.gz https://git.example.com/api/packages/acme/generic/api/1.4.0/app.tar.gz
curl -LO https://git.example.com/api/packages/acme/generic/api/1.4.0/app.tar.gz
```

**Linux package repositories (`.deb`, `.rpm`, `.apk`).** Metadata is signed automatically with
per-owner keys (OpenPGP for Debian and RPM, RSA-SHA256 for Alpine), encrypted at rest with the
same key as CI secrets (`ssh host package key [owner] [--kind pgp|rsa] [--rotate]`):

```sh
# Debian / Ubuntu (APT) — upload .deb to <distribution>/<component>
curl -u alice:$TOKEN -T api_1.4.0_amd64.deb \
  https://git.example.com/api/packages/acme/debian/pool/bookworm/main/upload

# Client setup (APT):
curl -fsSL https://git.example.com/api/packages/acme/debian/repository.key \
  -o /etc/apt/keyrings/frg-acme.asc
echo "deb [signed-by=/etc/apt/keyrings/frg-acme.asc] https://git.example.com/api/packages/acme/debian bookworm main" \
  > /etc/apt/sources.list.d/frg-acme.list
apt-get update && apt-get install api

# RHEL / Fedora / SUSE (YUM/DNF) — upload .rpm (optionally into a group like el9)
curl -u alice:$TOKEN -T api-1.4.0-1.x86_64.rpm \
  https://git.example.com/api/packages/acme/rpm/el9/upload

# Client setup (DNF):
dnf config-manager addrepo --from-repofile=https://git.example.com/api/packages/acme/rpm/el9.repo
dnf install api

# Alpine Linux (APK) — upload .apk to <branch>/<repository>
curl -u alice:$TOKEN -T api-1.4.0-r0.apk \
  https://git.example.com/api/packages/acme/alpine/v3.20/main

# Client setup (APK):
curl -fsSL https://git.example.com/api/packages/acme/alpine/key \
  -o /etc/apk/keys/acme@git.example.com.rsa.pub
echo "https://git.example.com/api/packages/acme/alpine/v3.20/main" >> /etc/apk/repositories
apk update && apk add api
```

For private Linux repositories, supply HTTP Basic credentials (username + API token) via
`/etc/apt/auth.conf.d/` (APT), `username=`/`password=` in the `.repo` file (DNF), or
`https://user:token@…` (APK).

**Language package registries (npm, PyPI, Go module proxy).** All three share the same blob store,
permissions (scoped `@owner/repo` npm packages and `<host>/owner/repo` Go modules link to their
matching repository), storage quotas, retention policies, and garbage collection:

```sh
# npm — configure scoped (or default) registry and publish/install
npm config set @acme:registry https://git.example.com/api/packages/acme/npm/
npm config set //git.example.com/api/packages/acme/npm/:_authToken "$TOKEN"
npm publish
npm install @acme/api
npm dist-tag add @acme/api@1.4.0-rc.1 next

# PyPI — upload wheels/sdists with twine and install via PEP 503 / PEP 691 simple index
twine upload --repository-url https://git.example.com/api/packages/acme/pypi/ -u alice -p "$TOKEN" dist/*
pip install --extra-index-url https://git.example.com/api/packages/acme/pypi/simple/ api

# Go module proxy — publish a module zip and fetch via GOPROXY (supports !a case-encoding)
curl -u alice:$TOKEN -T mod-v1.4.0.zip \
  https://git.example.com/api/packages/acme/go/upload
# or explicitly: PUT /api/packages/acme/go/<escaped-module>/@v/<escaped-version>.zip
export GOPROXY="https://git.example.com/api/packages/acme/go,direct"
go get example.com/MyMod@v1.4.0
```

Browse them in the TUI (Home › Packages, or a repository's Packages tab: `l` link/unlink repo,
`d` delete a tag/file, `D` a version, `X` the package) or with
`ssh host package list|show|link|usage|quota|rm|key|expire|gc`.

**OCI Referrers (OCI Distribution Spec 1.1).** Container manifests and image indexes pushed with a
`subject` field (such as SBOMs, cosign signatures, or provenance attestations pushed by `oras`,
`cosign`, or `buildx`) are indexed by subject digest and returned from
`GET /v2/<owner>/<name>/referrers/<digest>` as an OCI Image Index
(`application/vnd.oci.image.index.v1+json`), with optional `?artifactType=<type>` filtering
(`OCI-Filters-Applied: artifactType`). When `artifactType` is omitted on a pushed manifest, it
falls back to `config.mediaType` per the OCI 1.1 spec. Attached referrers appear on the container
package page in the web UI, the `Referrers` tab in the TUI, `ssh host package show`, and
`GET /api/v1/packages/<owner>/container/<name>`. Referrers attached to live images are preserved by
garbage collection; orphaned referrers whose subject has been deleted are cleaned up automatically.

**Storage quotas and retention.** Set server-wide defaults under `packages:` (`max_owner_bytes` per
user or organization, `max_total_bytes` across the server, `keep_days` to expire versions older
than N days, and `keep_versions` to always preserve at least the latest N versions per package).
All four default to `0` (unlimited / keep forever) so upgrades never delete existing packages.
Uploads that would exceed an owner or server quota fail with HTTP `413` (`DENIED` for OCI). Site
admins can also override quota and retention per user or organization via
`ssh host package quota <owner>`, `PUT /api/v1/packages/{owner}/quota`, or Administration › Users.
Check usage with `ssh host package usage [owner]`, `GET /api/v1/packages/{owner}/usage`, the Web UI
(`/-/packages`), or the TUI Packages tab. Expired versions are deleted automatically in the hourly
expiry loop (or on demand with `ssh host package expire` / `POST /api/v1/packages/gc`), while
preserving live OCI tags, child manifests of live multi-platform indexes, and referrers of live
manifests; unreferenced blobs are reclaimed by garbage collection.

**From CI**, jobs can publish generic and Linux packages declaratively with a `packages:` block
(no `curl` or upload script needed — the runner uploads matched workspace files directly after the
steps succeed, using the job's short-lived token; skipped on pull requests from forks):

```yaml
jobs:
  release:
    image: rust:1-bookworm
    matrix:
      arch: [amd64, arm64]
    runs-on: [docker, linux, "${{ matrix.arch }}"]
    steps:
      - ./packaging/build.sh
    packages:
      - dist/*.deb                     # debian (defaults: dist=stable, component=main)
      - dist/*.rpm                     # rpm (default: root repo; set group: el9 for a subgroup)
      - type: generic                  # defaults: name=<repo>, version=<tag without leading v>
        files: [dist/*.tar.gz]
        replace: true                  # pass ?replace=1 to overwrite an existing version
    release: true                      # on a tag: publish its release with the generic files, see Releases
```

For container images (or custom uploads), every job also gets `FRG_REGISTRY` (host:port) and
`FRG_TOKEN` (valid only while the job runs, masked in logs). All generic, Debian, RPM, and Alpine
`PUT` endpoints also accept `?replace=1` to overwrite an existing file instead of returning `409`:

```yaml
jobs:
  image:
    image: docker:cli
    runs-on: docker-socket             # a runner that lends its Docker, see Building images
    env: {DOCKER_CONFIG: /tmp/.docker}
    steps:
      - |
        echo "$FRG_TOKEN" | docker login "$FRG_REGISTRY" -u frg-job --password-stdin
        IMAGE="$FRG_REGISTRY/$(echo $FRG_REPO | tr A-Z a-z)"
        docker build -t "$IMAGE:$FRG_SHA" . && docker push "$IMAGE:$FRG_SHA"
```

**Notes**

- Docker only talks plain HTTP to `localhost`/`127.0.0.1`. Elsewhere, put the HTTP port behind a TLS
  proxy (it must be served at the root of a host name, not under a path), or list it under
  `insecure-registries` in the Docker daemon config of each client.
- Image names must be lower case (`acme/api`, even if the repository is `Acme/API`).
- Deleting a tag or package frees space at the next garbage collection (hourly, or
  `ssh host package gc` as admin). Untagged manifests stay pullable by digest until deleted or
  expired by retention.
- Not yet: other formats (Maven, Cargo).

## Blame

*Blame* on the page of a file shows which commit last changed each line, who made it and when. `↰` beside a change shows
the file as it was before it, to follow a line further back. It works for text files of up to 1 MiB.

- **TUI**: `B` in a file; then `enter` opens the commit of a line and `b` goes back to before it.
- **SSH**: `repo blame acme/api main src/main.go`, with `--lines 10-20` for a part.
- **API**: `GET …/blame?ref=main&path=src/main.go&lines=10-20`.

## Code search

Search the code of every repository you can read: **Home › Search** (or `S` anywhere on the
home screen), or just one repository with `S` inside it. Type the query, `enter` to search,
`enter` on a match opens the file at that line; `/` edits the query again.

| Query | Finds |
|---|---|
| `listen port` | the phrase "listen port", any case |
| `ListenAndServe` | case-sensitive as soon as the query has capitals |
| `"a  b"` | a phrase with exact spacing |
| `/Listen(And)?Serve\(/` | a regular expression (extended syntax) |
| `path:*.go` `path:docs/` | only matching files / folders (repeatable) |
| `repo:api` `owner:acme` | only some repositories |
| `case:yes` `fork:yes` | force case-sensitivity / include forks (skipped otherwise) |

It searches each repository's default branch with `git grep`, so there is no index to build
and results are always current. Results stop at 100 matches per repository and 300 in total,
so narrow it down with `path:` or `repo:` when the limit is reached. From scripts:
`ssh host search code -n 50 'TODO path:*.go'` (grep-like output) or `GET /api/v1/search/code?q=`.

## Wiki

Every repository has a wiki: Markdown pages, rendered in the TUI (headings, lists, task lists,
tables, quotes, code blocks with syntax highlighting). Open the **Wiki** tab, press `n` to write
the Home page. On a page: `e` edit, `o` follow a link, `h` history (and older versions), `d` delete.

- Link pages with `[[Page Name]]`, `[[Page Name|link text]]` or `[text](Page-Name)`. A link to a
  page that doesn't exist yet opens the editor for it.
- Page names may contain spaces and folders: "Getting Started" is `Getting-Started.md`,
  "guides/Setup" is `guides/Setup.md`.
- **It's a git repository.** Clone it, edit pages in your editor, push:

  ```sh
  git clone ssh://host:23231/acme/api.wiki.git
  ```

  Pushes to the wiki never start pipelines.
- Readers of the repository can read the wiki, writers can edit it. Each save is a commit by you;
  if someone else saved the wiki while you were editing, your save is refused instead of
  overwriting their change.
- From scripts: `ssh host wiki edit acme/api "Getting Started" < page.md`, `wiki view`,
  `wiki list`, `wiki log`, `wiki rm`, or the `/wiki` API endpoints.

Issue and pull request descriptions and comments are rendered as Markdown too.

### References

| Write | for |
|---|---|
| `#12` | an issue or a pull request |
| `run #34` or `pipeline #34` | a pipeline run, which have numbers of their own |
| `1a2b3c4` | a commit, by 7 or more digits of its hash |
| `acme/api#12`, `acme/api@1a2b3c4` | the same in another repository |

They become links in the web UI, in descriptions, comments, release notes, the wiki, Markdown files and
on the page of a commit, and are highlighted in the TUI, in descriptions, comments and commits. What
doesn't exist stays plain text, and so does what is in a repository that the reader can't see.

URLs of your own forge (`http.public_url`) are shown as short: `https://git.example.com/acme/api` becomes
`acme/api`, and that of an issue, a pull request, a pipeline run or a commit becomes `#12`, `run #34` or
`1a2b3c4d`, with the repository in front if it is another one. The text itself stays as you wrote it. Links
with a text of their own, code, and URLs that say more (a file, a line, the files of a pull request) don't change.

### Files in issues and comments

Pictures and other files can be part of the description of an issue or pull request, and of any comment or review.
Uploading one gives a line of Markdown, and the file is shown wherever that line is:

- In the web UI, choose files below the text, paste a screenshot, or drop files on it.
- Over SSH, `issue upload REPO NAME < file` prints the line, and `issue download REPO UID > file` gets a file back.
- With the API, `POST /api/v1/repos/{owner}/{name}/attachments?name=shot.png` takes the file and returns the line.
- The TUI can't upload files, but shows their names and addresses.

To change or remove a file later, edit the text: *Edit* on an issue or comment, `e` and `E` in the TUI, `issue edit` and
`issue edit-comment` over SSH, or `PATCH` in the API. You can edit what you wrote, and people with write access can edit
everything; the comment then says that it was edited, and by whom.

- Who can read the repository can read its files: everybody, if it is public and `anonymous_read` is on. Before its line
  is posted, only you can open a file.
- A file that no text refers to any more is visible only to who uploaded it, and deleted after a day.
- PNG, JPEG, GIF and WebP pictures are shown. Everything else, SVG included, is only offered as a download.
- Files are stored as they are. **A photo can contain the place where it was taken**; remove that before uploading it.
- One file can have 25 MB and all of a repository 2 GB (`attachments.max_file_mb`, `attachments.max_repo_mb`; `0`: no
  limit). People without write access can upload 100 files or 100 MB to a repository. `attachments.enabled: false` stops
  uploads; files that are there stay.

### Mentions and notifications

Your inbox, and your email [if you turned that on](#email-notifications), has

- what happens in the issues and pull requests you take part in: because you wrote them or a comment, were asked for a
  review, or were mentioned. You hear of comments, reviews, closing, reopening and merging, but not of every push.
- who mentions you. Write `@name` in a description or comment to tell somebody. That works for those who can read the
  repository. Names in code and quotes don't count, and a text notifies at most 20 people. If you add a name by editing,
  that person is told once.
- who asks you for a review, and everything in the repositories you watch.

Each event is there once, even if several reasons apply. *Unwatch* an issue or pull request to only hear of it when
somebody mentions you, and *Watch* one that you don't take part in: beside it in the web UI, `w` in the TUI,
`issue watch acme/api 12 [off]` (or `pr watch`) over SSH and `PUT`/`DELETE …/issues/{n}/watch` in the API.

### Assignees and filters

Assign an issue or pull request to whoever is responsible for it. That takes write access; people can always remove
themselves. Everyone with write access can be assigned, and who takes part in the conversation, such as the author.
Who is assigned, or not any more, is notified, and hears of what happens there from then on.

- **Web UI**: *Assignees* beside an issue or pull request, with *Assign to me*, and a field for new issues.
- **TUI**: `a` in an issue or pull request, and a field for new issues.
- **SSH**: `issue assign [--remove] acme/api 12 bob @me` (or `pr assign`), `issue create --assign bob …`. `@me` is you.
- **API**: `PUT`/`DELETE …/issues/{n}/assignees/{user}`, `assignees` in `POST …/issues`.

Lists of issues and pull requests can be filtered by label and assignee: with the menus above the list in the web UI
(or a click on a label of an issue), `issue list --label bug,ui --assignee @me` over SSH, and `?label=bug&assignee=@none`
in the API. `@none` finds what nobody is assigned to, and several labels must all match. In the TUI, `/` searches
titles, authors, labels and assignees.

### Issue templates

New issues can start from a template, such as a bug report. A template is a Markdown file in `.frg/issue_templates/` on
the default branch:

```markdown
---
name: Bug report
about: Something doesn't work as it should
title: "[Bug] "
labels: bug, needs triage
assignees: bob
---
**What happened?**

**What did you expect?**
```

Everything between the `---` lines is optional, and so are the lines themselves: without a name, the template is called
like its file. Labels and assignees are lists, or texts with commas. They apply even if the person who opens the issue
couldn't set them; who has write access can choose other assignees. Assignees without write access are left out, and `"@me"`
is who opens the issue.

- **Web UI**: *New issue* offers the templates, and a blank issue. `…/issues/new?template=bug` links to one.
- **TUI**: `n` in the list of issues, and *Template* in the form.
- **SSH**: `issue templates acme/api` lists them and `issue templates acme/api bug` prints the text of one.
  `issue create --template bug -t "Login fails" acme/api` starts from it; `-b -` reads the filled in text.
- **API**: `GET …/issue-templates`, and `template` in `POST …/issues`.

Repositories without templates of their own there can use those of other forges: the Markdown files in
`.gitea/ISSUE_TEMPLATE/`, `.github/ISSUE_TEMPLATE/` or `.gitlab/issue_templates/`, the first of these that has some. Issue
forms (`.yml`) aren't supported. A template can have up to 64 KiB, and up to 30 of them are offered.

### Draft pull requests

Open a pull request as a draft to show work that isn't finished. Its pipelines run and people can comment and review
as usual, but nobody can merge it, not even admins who may bypass the branch protection. Lists show it as *draft*.

- **Web UI**: *Create draft* on the page for a new pull request, *Ready for review* on its page, and *Turn into a draft*
  beside an open one.
- **TUI**: the *Draft* box when opening one, `D` to change it.
- **SSH**: `pr create --draft acme/api my-branch`, `pr ready [--undo] acme/api 4`.
- **API**: `draft` in `POST …/pulls` and `PATCH …/pulls/{n}`.

The author and everyone with write access can change it. Who takes part is notified when it is ready. Turning a pull
request into a draft cancels a request to [merge it when its checks pass](#merging-when-checks-pass).

### Review threads and suggested changes

A review comment on a file or line starts a thread. Everyone who can read the repository can reply, and the pull
request shows how many threads are open. Whoever started a thread, the author of the pull request and everyone with
write access can resolve it once nothing is left to do, or open it again. Resolved threads are folded away.

- **Web UI**: *Reply*, *Reply and resolve* and *Resolve* below a thread, in the conversation and in *Files*.
- **TUI**: `T` in a pull request.
- **SSH**: `pr reply -b "Done" [--resolve] acme/api 4 123`, `pr resolve-thread [--undo] acme/api 4 123`.
  `pr view` shows the IDs of the comments.
- **API**: `reply_to` in `POST …/pulls/{n}/comments`, `PUT`/`DELETE …/comments/{id}/resolved`.

To allow merging only when all threads are resolved, turn on *Block on threads* in the
[branch protection](#branch-protection). Replying notifies who takes part, resolving doesn't.

A comment on a line, or a reply to one, can suggest a better version of that line:

````
This can be shorter:
```suggestion
return err
```
````

The block can have several lines, or none to remove the line. In *Files*, *Suggest a change* writes the block for you.
Everyone with write access to the branch can apply it: with *Apply suggestion* in the web UI, `T` in the TUI,
`pr apply-suggestion acme/api 4 123` over SSH, or `POST …/comments/{id}/apply`. That commits the change to the branch
in the name of who applies it, and resolves the thread. The protection rules of the branch apply.

- Other commits don't matter as long as they leave the line alone. If it was changed, the suggestion is outdated
  and can't be applied any more.
- The web UI and TUI apply only the text that they showed you, even if the comment was edited meanwhile.
- A comment with more than one such block can't be applied, and a suggestion always replaces exactly one line.
  Comments from v1.0.0 or earlier don't know their commit, so suggestions in replies to them can't be applied either.

### Asking for reviews

The author of an open pull request and everyone with write access can ask people to review it. Those need write
access too, as their approval wouldn't count otherwise. They find the request in their inbox even if they don't
watch the repository, and get an email if they [turned that on](#email-notifications).

- **Web UI**: *Reviews* beside the pull request. Your inbox starts with what waits for your review.
- **TUI**: `V` in a pull request; *Home → To review* lists what waits for you.
- **SSH**: `pr request-review [--withdraw] acme/api 4 bob carol`, `pr to-review`.
- **API**: `POST …/pulls/{n}/review-requests`, `DELETE …/review-requests/{user}`, `GET /api/v1/user/review-requests`.

The pull request shows who is still awaited, who approved and who requested changes. New commits void an approval,
so that person is awaited again. Ask again to notify them, or to have another look after they requested changes.
Nobody is notified twice about the same version. Taking a request back needs write access.

A request doesn't block merging. To require reviews, set the number of approvals in the
[branch protection](#branch-protection). Authors without write access, as with a fork, aren't shown whom they can
ask: they have to know the name.

### Merging when checks pass

If a pull request still waits for its pipelines or approvals, *Merge when checks pass* merges it as soon as it can be.
You need to be allowed to merge it yourself.

- **Web UI**: the button is where you merge. The box then shows who asked for it and what it still waits for.
- **TUI**: `m`, then *When*.
- **SSH**: `pr merge --auto [--method squash] [--delete-branch] acme/api 4`, `pr merge --cancel acme/api 4`.
- **API**: `PUT` and `DELETE …/pulls/{n}/auto-merge`.

It waits until every pipeline of the latest commit succeeded, required or not, nobody's latest review requests
changes, and the [branch protection](#branch-protection) is satisfied. Admins who may bypass the protection have to
merge by hand to do so. If there is nothing to wait for, it merges at once.

After a failed pipeline, it goes on waiting: retry the pipeline, or push a fix. New commits cancel the request, as nobody
has agreed to merge those. So do a conflict, another target branch, closing the pull request, and losing the
right to merge. You are told in your inbox when it is merged, cancelled by something else than you, or a pipeline
fails.

### Resolving merge conflicts

If a pull request conflicts with its base branch, *Resolve conflicts* on its page shows the places that both changed.
For each one, take what one of the branches has, take both, or write the text yourself. You can also edit a whole file,
or take all of it from one branch. The result is a merge commit on the branch of the pull request, as after
`git merge main` and a push; nothing else in the files changes.

- You need write access to that branch, which for a pull request from a fork is in the fork. Its protection rules apply:
  the server can't sign commits, so not if it requires signed ones.
- For files that were deleted in one branch, and for binary, Git LFS and large files, choose one of the two versions.
  Files that were renamed differently in both branches, or more than 50 files, have to be merged locally.
- If somebody pushes to the pull request meanwhile, nothing is saved, and you see the new conflicts.
- In the TUI, `M` on a pull request shows the conflicts and chooses between the branches; it can't edit the text.
- Over SSH, `pr conflicts` prints them, and `pr resolve` takes a version of each file, or the text of one from stdin. The
  API has `GET` and `POST /api/v1/repos/{owner}/{name}/pulls/{n}/conflicts`.

### Closing issues with a pull request

Write a keyword and the issue in the description of a pull request, and merging it into the default
branch closes the issue:

```
Closes #12
Fixes #4, #6 and #8
```

- The keywords are `close`, `closes`, `closed`, `fix`, `fixes`, `fixed`, `resolve`, `resolves` and
  `resolved`, in any case, optionally with a colon. Up to 50 issues of the same repository.
- The pull request lists the issues it closes, and the issue the pull requests that close it, in the
  TUI, the web UI, `pr view` / `issue view` and the API.
- What counts is the description when it is merged. Keywords in code, quotes, HTML comments, comments
  on the pull request and commit messages don't close anything.
- Merging into another branch closes nothing. A stacked pull request does once it targets the default
  branch.

## Releases

A release is a tag with a title, notes and files to download. Write one in the web UI, the TUI, over SSH
or the API, or let the pipeline of the tag publish it:

```yaml
on:
  push:
    tags: ["v*"]

jobs:
  release:
    image: golang:1.26
    steps:
      - make dist
    packages:
      - type: generic
        files: ["dist/*"]
    release: true
```

- `git tag -a v1.4.0 -m "Title" -m "Notes" && git push origin v1.4.0` is all it takes: the title and the
  notes are the message of the tag. A tag without a message gets its name as the title.
- If there is a release of the tag already, it keeps its title and notes, and gets the files. So you can
  also write the release first, which creates the tag and starts the pipeline, or edit it later.
- The files are those of the [generic packages](#packages) that the job publishes. Several jobs can
  add files to the same release. Linux packages are listed if they are published as `type: generic`.
- Each file is shown with its size and SHA-256, to everybody who can read the package, which are those who can
  read the repository. The download URL is that of the package:
  `https://git.example.com/api/packages/acme/generic/api/1.4.0/app.tar.gz`.
- The files count towards the quota of the owner. If you have old package versions deleted
  (`packages.keep_days`), the files of old releases go with them, and the release stays.
- Deleting a release keeps its tag, and its files unless you choose to delete them, too.
- Nothing is published for branches, pull requests and a tag that was moved since the pipeline started.
- Jobs with `release: true` need a runner that is as new as the server, and aren't retried automatically.

```sh
ssh -p 23231 host release view acme/api v1.4.0                   # notes, and files with checksums and URLs
ssh -p 23231 host release edit -n - acme/api v1.4.0 < notes.md
ssh -p 23231 host release delete --files acme/api v1.4.0
```

### Downloading the source

The files of any branch, tag or commit can be downloaded as a zip or tar.gz, without Git:

- **Web UI**: *zip* and *tar.gz* beside the files of a repository, at each tag and at each release.
- **SSH**: `repo archive acme/api v1.2 > api.zip`, or with `--format tar.gz`.
- **API**: `GET …/archive?ref=v1.2&format=zip`.

Archives are made when somebody asks for them and aren't stored. Files in Git LFS are in them as pointers, submodules as
empty directories, and what `.gitattributes` marks as `export-ignore` is left out. Like clones, they end after
`git.timeout_seconds`.

## Archiving a repository

A project that is finished can be archived: it becomes read-only for everyone, also for its admins. Everybody who could
see it still can, and can clone or fork it. Nobody can push, merge, open issues, comment, edit the wiki, publish releases
or its packages, or start pipelines.

- Repository admins archive it in the **Settings** of the web UI, with `A` in those of the TUI, with
  `ssh host repo edit --archived true acme/api`, or with `PATCH /api/v1/repos/acme/api {"archived": true}`. The same
  places unarchive it, and everything works as before.
- Pipelines that have started go on, and can be cancelled. Schedules start nothing, mirrors pause, and merges that wait
  for their checks are cancelled.
- Its settings can still be changed, for example to take somebody's access away.

## Transferring a repository

A repository can move to another owner, for example from you to an organization: in its **Settings** in the web UI, with
`T` in those of the TUI, with `ssh host repo transfer andy/api acme`, or with
`POST /api/v1/repos/andy/api/transfer {"owner": "acme"}`.

- You have to manage both sides: yourself and organizations you own. Site admins can transfer any repository to anybody.
  Being an admin of the repository, or a member of the organization, isn't enough: repository admins can get to the
  protected secrets of the owner.
- Issues, pull requests, pipelines, releases, the wiki, settings and the people you added move along.
- Secrets, variables and runners of the old owner no longer apply, and those of the new one do. Members of the old
  organization lose their access, and so does an old owner who isn't in the new organization, unless you add them.
- Packages stay with the old owner, and are no longer linked to the repository. Then only the old owner sees them, until
  they are linked to another repository.
- Old clone addresses stop working, as after renaming: there are no redirects.

## Webhooks

Repository admins (and users, org owners or site admins for owner-wide hooks covering all of an
owner's repositories) can register HTTP/HTTPS webhooks to receive signed JSON POSTs when events
happen. Manage them in the TUI (repository Settings › `W` add, `enter` edit, `v` deliveries, `g`
ping, `d` remove), the Web UI (*Settings → Webhooks*), over SSH (`ssh host webhook list|add|edit|rm|ping|deliveries|redeliver`),
or through the REST API (`/api/v1/repos/{owner}/{repo}/hooks` and `/api/v1/users/{owner}/hooks`,
requiring the `admin` scope).

```sh
ssh -p 23231 host webhook add --events push,pull_request,pipeline acme/api https://hooks.example.com/frg
ssh -p 23231 host webhook ping acme/api 1
ssh -p 23231 host webhook deliveries acme/api 1
ssh -p 23231 host webhook redeliver acme/api 1 42
```

- **Events**: `push`, `tag`, `pull_request` (`opened`, `updated`, `closed`, `reopened`, `merged`,
  `ready_for_review`, `converted_to_draft`, `assigned`, `unassigned`),
  `issue` (`opened`, `closed`, `reopened`, `assigned`, `unassigned`), `comment` (`created`, on issues and pull requests,
  including reviews; with `path`, `line` and `reply_to` for those in threads) and `pipeline` (`finished`), or `all`. Default is `push`. `ping` is sent on
  demand to verify connectivity.
- **Signature verification**: every webhook has a secret (encrypted at rest using the same key as
  CI secrets, rotated by `frg admin rekey`). If you leave the secret empty on creation, frg
  generates a random one and displays it once. Every delivery sends:
  - `X-Frg-Event`: event name (`push`, `pull_request`, `ping`, …)
  - `X-Frg-Delivery`: numeric delivery ID
  - `X-Frg-Signature-256`: `sha256=<hex HMAC-SHA256(secret, raw request body)>`

  Verify it in your receiver using a constant-time comparison against the raw request bytes before
  parsing JSON (for example, `hmac.Equal` in Go or `hmac.compare_digest` in Python).
- **Durable queuing & retries**: deliveries are stored in SQLite before sending (and push/PR merge
  deliveries are deduplicated per ref change, so server restarts never drop or duplicate them).
  Any non-2xx response or timeout (10 s per attempt) is retried with exponential backoff (15 s,
  1 m, 4 m, 16 m, then hourly) for up to 24 hours. Pending queues and concurrency are bounded,
  payloads and stored responses are size-capped, and the latest 100 finished deliveries are kept
  per webhook for inspection and manual redelivery.
- **SSRF protection**: receivers are validated both when saved and again on every connection using
  the same IP filter and dialer as mirrors. Loopback, private (RFC 1918 / ULA / CGNAT),
  link-local, multicast and reserved addresses are blocked, DNS is resolved and connected directly
  by IP to prevent DNS rebinding, HTTP proxies are bypassed, and HTTP redirects are never
  followed. To deliver to receivers on this host or private networks, set `mirror.allow_loopback`
  or `mirror.allow_private`.

## Git LFS

Large files can be stored with [Git LFS](https://git-lfs.com). It is switched on per repository:
tick **Git LFS** when creating the repository (TUI `n`, or `repo create --lfs`), or later in
Settings › `e` (or `ssh host repo edit --lfs true acme/media`, or `PATCH .../repos/{owner}/{repo}
{"lfs": true}`). Then use git-lfs as usual:

```sh
git lfs install                 # once per machine
git lfs track "*.psd" "*.mp4"   # writes .gitattributes; commit it
git add .gitattributes art.psd && git commit -m "add art" && git push
```

- **Both remotes work.** Over SSH, frg answers `git-lfs-authenticate` with a short-lived token,
  so your SSH key is all you need. Over HTTPS, the same token you use for git works.
- **Permissions** follow the repository: readers download, writers upload. Anonymous downloads of
  public repositories follow `anonymous_read`.
- **Storage.** Objects are stored once under `data/lfs/` by content hash. A repository serves only
  objects uploaded to it, so knowing a file's hash isn't enough to read it from another
  repository. Forks share their parent's objects. Merging a pull request from a fork makes its LFS
  files available in the target repository. Objects no repository uses any more are deleted
  together with the last repository that had them.
- **Turning it off** refuses new uploads; files already stored stay downloadable, so existing
  history keeps working. The Settings tab shows how many objects and bytes the repository holds.
- **CI.** Runners fetch LFS files right after checkout (the runner image includes git-lfs; for
  the `shell` executor install git-lfs on the host).
- **TUI.** The code view shows the real content of an LFS file, marked with "◆ Git LFS", instead
  of the pointer file.
- **File locking.** `git lfs lock`, `git lfs locks`, `git lfs unlock`, and lock verification
  (`POST …/info/lfs/locks`, `GET …/info/lfs/locks`, `POST …/info/lfs/locks/verify`,
  `POST …/info/lfs/locks/{id}/unlock`) work over both HTTPS and SSH (`git-lfs-authenticate`).
  Writers can lock files when LFS is enabled and unlock their own locks; repository admins can
  force-unlock locks held by others (`git lfs unlock --force`, `ssh host repo lfs unlock --force`,
  the REST API `/api/v1/repos/{owner}/{repo}/lfs/locks`, TUI Settings, or Web UI repo Settings).
- Limits: objects up to `lfs.max_object_mb` (default 5120).

## Email notifications

Optional and **disabled by default** (`smtp.enabled: false`). When disabled, frg starts no SMTP
workers and uses no extra resources.

To send what is in people's [inboxes](#mentions-and-notifications) by email, too, configure `smtp:` in `frg.yaml`
(or the `FRG_SMTP_*` environment variables):

```yaml
smtp:
  enabled: true
  host: smtp.example.com
  port: 587
  username: frg
  password: secret
  from: "frg <noreply@example.com>"
  tls: starttls   # starttls (default) | tls (implicit TLS, e.g. port 465) | none (local relay)
```

Users opt in per account (off by default) once they have an email address configured:

- **Web UI**: *Settings → Profile* → **Send what is in my inbox by email, too**
- **TUI**: *Home → Account* → `e` (Edit profile) → **Email notifications**
- **SSH CLI**: `ssh host user profile --email you@example.com --email-notifications on` or
  `ssh host notifications email on|off`
- **REST API**: `PATCH /api/v1/user` with `{"email": "you@example.com", "email_notifications": true}`

Deliveries run through a bounded asynchronous queue (fixed worker pool, per-send timeout, drained
on shutdown) and include direct links to the repository, issue, pull request, or pipeline run when
`http.public_url` is set.

## Architecture

```
                         ┌────────────────────────── frg serve ──────────────────────────┐
  ssh ── TUI / CLI ─────▶│ sshd ──┐                                                      │
  git (ssh)  ───────────▶│        ├─▶ forge (service layer: permissions, PRs, merges,    │
  git (https), browser ─▶│ web  ──┘     events, push handling) ──▶ store (SQLite)        │
  scripts (REST) ───────▶│                    │                     gitx  (git CLI, bare │
                         │                    ▼                            repos on disk)│
                         │            ci.Orchestrator  ──▶ logs (files + live pub/sub)   │
                         └───────────────────▲───────────────────────────────────────────┘
                                             │ HTTP: claim (long-poll), log, heartbeat,
                                             │       finish, artifacts
                              frg runner × N  (Docker, Podman, Kubernetes or shell)
```

- **Orchestration vs. execution**: the server decides what runs and when (trigger matching,
  matrix expansion, dependency graph, cancellation, stale-runner reaping). Runners are stateless
  pull-based agents: they claim a job, clone with a short-lived job-scoped token, run the steps,
  stream logs, heartbeat (which is also how cancellation reaches them), upload and download artifacts, report.
- **Git** is handled by the real `git` binary (`upload-pack`, `receive-pack`, `http-backend`,
  `merge-tree`), so repositories are byte-for-byte standard. A post-receive
  hook that frg sets up itself (in `data/hooks`) reports which refs a push changed, to record
  activity, update PRs and trigger pipelines.
  PR heads are mirrored to `refs/pull/N/head`, which clients cannot push to.
- **Stopping in the middle is safe**: a push or merge is noted (in `data/pushes` and the database) before
  a branch or tag moves, until its activity, PR updates and pipelines are done. If the server stops in between,
  the next start does the rest, without repeating what was done. A push that git was still
  working on can take a minute longer. After three failed attempts frg gives up on a change and logs an error.
- **Permissions**: site admin › owner / org owner › collaborator role (read, write, admin) ›
  org member (write) › public read. Private repositories are invisible to people without access.

Code layout: `cmd/frg` (binary), `internal/forge` (what all interfaces share),
`internal/{sshd,tui,web,webui}` (SSH commands, terminal UI, API and git over HTTP, web UI), `internal/{ci,runner}` (pipelines),
`internal/{store,gitx,storage}` (database, git, files).
API reference: [`/api/v1/docs`](internal/web/docs.go).

## Configuration

`frg config > frg.yaml` prints all options. Everything can also be set through the
environment, which overrides the file, so a config file is optional (e.g. in containers):

| Variable | Config key |
|---|---|
| `FRG_CONFIG` | config file path (instead of `-c`) |
| `FRG_NAME`, `FRG_DATA_DIR` | `name`, `data_dir` |
| `FRG_THEME` | `theme` — the TUI theme for users who haven't picked one |
| `FRG_TUI_ENABLED`, `FRG_WEB_ENABLED` | `tui.enabled` (default `true`), `web.enabled` (default `false`) — see [Web UI](#web-ui) |
| `FRG_SSH_LISTEN`, `FRG_HTTP_LISTEN` | `ssh.listen`, `http.listen` — where the server binds, e.g. `:23231` |
| `FRG_SSH_PUBLIC_ADDR`, `FRG_HTTP_PUBLIC_URL` | `ssh.public_addr`, `http.public_url` — what users see in clone URLs |
| `FRG_HTTP_TRUSTED_PROXIES` | `http.trusted_proxies` — networks of your reverse proxy, with commas, whose `X-Forwarded-For` is believed |
| `FRG_SSH_IDLE_TIMEOUT` | `ssh.idle_timeout` (seconds) |
| `FRG_ALLOW_REGISTRATION`, `FRG_ANONYMOUS_READ` | `allow_registration`, `anonymous_read` |
| `FRG_ALLOW_FIRST_ADMIN` | `allow_first_admin` (default `false`) enables first-admin signup over SSH |
| `FRG_CI_RUNNER_REPOS` | `ci.runner_repos` (JSON map for the environment variable) |
| `FRG_INITIAL_ADMIN_KEYS`, `FRG_INITIAL_ADMIN_NAME` | `initial_admin_keys` (one key per line), `initial_admin_name` |
| `FRG_SECRET_KEY_FILE`, `FRG_SECRET_KEY` | `secret_key_file`, or the key itself |
| `FRG_PACKAGES_ENABLED`, `FRG_PACKAGES_MAX_BLOB_MB` | `packages.enabled`, `packages.max_blob_mb` |
| `FRG_PACKAGES_MAX_OWNER_BYTES`, `FRG_PACKAGES_MAX_TOTAL_BYTES` | `packages.max_owner_bytes`, `packages.max_total_bytes` — per-owner and server-wide package storage quotas in bytes (`0`: unlimited) |
| `FRG_PACKAGES_KEEP_DAYS`, `FRG_PACKAGES_KEEP_VERSIONS` | `packages.keep_days`, `packages.keep_versions` — expire package versions older than this many days while preserving at least the newest N versions (`0`: keep forever / no minimum) |
| `FRG_CI_STALE_SECONDS`, `FRG_CI_MAX_ARTIFACT_MB`, `FRG_CI_MAX_LOG_MB` | `ci.stale_seconds`, `ci.max_artifact_mb`, `ci.max_log_mb` |
| `FRG_CI_MAX_JOB_ARTIFACTS_MB`, `FRG_CI_MAX_REPO_ARTIFACTS_MB` | `ci.max_job_artifacts_mb` (default `1024`), `ci.max_repo_artifacts_mb` (default `10240`) — total size of the artifacts of a job / repository (`0`: no limit, the default of older installations) |
| `FRG_CI_KEEP_LOG_DAYS`, `FRG_CI_KEEP_ARTIFACT_DAYS` | `ci.keep_log_days`, `ci.keep_artifact_days` — delete logs / artifacts this many days after their run finished (default `180`; `0`: never, the default of older installations) |
| `FRG_CI_MAX_TOTAL_ARTIFACTS_MB` | `ci.max_total_artifacts_mb` — all artifacts of the server together (default `0`: no limit) |
| `FRG_CI_CACHE_ENABLED`, `FRG_CI_MAX_CACHE_ENTRY_MB`, `FRG_CI_MAX_REPO_CACHE_MB`, `FRG_CI_MAX_TOTAL_CACHE_MB`, `FRG_CI_CACHE_TTL_DAYS` | `ci.cache_enabled` (default `true`), `ci.max_cache_entry_mb` (`256`), `ci.max_repo_cache_mb` (`2048`), `ci.max_total_cache_mb` (`0`: no limit), `ci.cache_ttl_days` (`14`) — see [Dependency cache](#dependency-cache) |
| `FRG_CI_ALLOW_DEBUG`, `FRG_CI_DEBUG_MAX_MINUTES`, `FRG_CI_DEBUG_MAX_SESSIONS` | `ci.allow_debug` (default `false`), `ci.debug_max_minutes`, `ci.debug_max_sessions` — see [Interactive job debugging](#interactive-job-debugging) |
| `FRG_STORAGE_BACKEND`, `FRG_STORAGE_S3_*` | `storage.backend` (default `local`, or `s3`), `storage.s3.*` — see [object storage](docs/artifacts-and-caches.md#storage-backends-local-filesystem--optional-s3) |
| `FRG_LFS_MAX_OBJECT_MB` | `lfs.max_object_mb` |
| `FRG_ATTACHMENTS_ENABLED`, `FRG_ATTACHMENTS_MAX_FILE_MB`, `FRG_ATTACHMENTS_MAX_REPO_MB` | `attachments.enabled` (default `true`), `attachments.max_file_mb` (default `25`), `attachments.max_repo_mb` (default `2048`) — see [Files in issues and comments](#files-in-issues-and-comments) |
| `FRG_MIRROR_ALLOW_LOOPBACK`, `FRG_MIRROR_ALLOW_PRIVATE` | `mirror.allow_loopback`, `mirror.allow_private` — let mirrors and webhooks connect to this machine / private networks |
| `FRG_METRICS_ENABLED`, `FRG_METRICS_TOKEN_FILE`, `FRG_METRICS_TOKEN` | `metrics.enabled` (default `false`), `metrics.token_file`, or the token itself — see [Metrics](#metrics) |
| `FRG_PPROF_ENABLED`, `FRG_PPROF_BLOCK_RATE`, `FRG_PPROF_MUTEX_FRACTION` | `pprof.enabled` (default `false`), `pprof.block_rate`, `pprof.mutex_fraction` — see [Profiling](#profiling-pprof) |
| `FRG_HEALTHCHECKS_PING_URL`, `FRG_HEALTHCHECKS_PING_URL_FILE`, `FRG_HEALTHCHECKS_INTERVAL_SECONDS` | `healthchecks.ping_url` (default empty: off), `healthchecks.ping_url_file`, `healthchecks.interval_seconds` (default `300`) — see [Healthchecks.io](#healthchecksio) |
| `FRG_SMTP_ENABLED`, `FRG_SMTP_HOST`, `FRG_SMTP_PORT`, `FRG_SMTP_USERNAME`, `FRG_SMTP_PASSWORD`, `FRG_SMTP_PASSWORD_FILE`, `FRG_SMTP_FROM`, `FRG_SMTP_TLS` | `smtp.*` (default `enabled: false`, `port: 587`, `tls: starttls`) — see [Email notifications](#email-notifications) |
| `FRG_AUTH_OIDC_<NAME>_CLIENT_SECRET` | `auth.oidc[].client_secret` override for a named OIDC provider (`-` replaced with `_`) |
| `FRG_AUTH_LDAP_ENABLED`, `FRG_AUTH_LDAP_URL`, `FRG_AUTH_LDAP_STARTTLS`, `FRG_AUTH_LDAP_INSECURE_SKIP_VERIFY` | `auth.ldap.enabled` (default `false`), `url`, `starttls`, `insecure_skip_verify` |
| `FRG_AUTH_LDAP_BIND_DN`, `FRG_AUTH_LDAP_BIND_PASSWORD`, `FRG_AUTH_LDAP_BIND_PASSWORD_FILE` | `auth.ldap.bind_dn`, `bind_password`, `bind_password_file` |
| `FRG_AUTH_LDAP_USER_BASE_DN`, `FRG_AUTH_LDAP_USER_FILTER`, `FRG_AUTH_LDAP_USERNAME_ATTR`, `FRG_AUTH_LDAP_EMAIL_ATTR`, `FRG_AUTH_LDAP_NAME_ATTR`, `FRG_AUTH_LDAP_ADMIN_GROUP_DN`, `FRG_AUTH_LDAP_AUTO_REGISTER` | `auth.ldap.*` search and provisioning settings — see [External authentication (OIDC and LDAP)](#external-authentication-oidc-and-ldap) |
| `FRG_LOG_FORMAT`, `FRG_LOG_LEVEL` | `log.format`, `log.level` |

Invalid values (`FRG_ANONYMOUS_READ=nope`), unknown keys in the config file and a missing `-c` file
stop startup with an error instead of being ignored.
The runner has variables of its own, one per flag, such as `FRG_RUNNER_SERVER` and `FRG_RUNNER_TOKEN_FILE`:
`frg runner --help` lists them all.

**Logging** goes to stderr, either human-readable or as JSON lines (for journald, Docker, Loki, …):

```yaml
log:
  format: pretty   # or json
  level: info      # debug, info, warn, error  (-debug / FRG_DEBUG=1 force debug)
```

For the runner, use `frg runner --log-format json --log-level warn` or the same `FRG_LOG_FORMAT` / `FRG_LOG_LEVEL`
variables. Pretty output is colored only on a terminal.

Set `ssh.public_addr` and `http.public_url` to what users and runners can reach.

**Private instance.** To allow only known people in, set:

```yaml
anonymous_read: false      # FRG_ANONYMOUS_READ=false
allow_registration: false  # the default
```

The SSH server then refuses unregistered keys at login ("Permission denied (publickey)"), and HTTP
(git, API, registry, packages) requires a token for everything. Provision the first admin with
`FRG_INITIAL_ADMIN_KEYS` or `frg admin user create --admin`. Add people with `ssh host user create`.
Enabling regular registration alone never permits initial admin signup. For isolated setup only,
`FRG_ALLOW_FIRST_ADMIN=true` lets the first person to register through the SSH TUI become admin.
Disable it after setup.

**Renaming.** Users can rename themselves (`ssh host user rename NEW`, Account tab → `R`, or
`PATCH /api/v1/users/{name}`); site admins can rename anyone and org owners their org. Repositories,
packages, secrets and permissions move along, but old clone URLs, git remotes and image references
stop working — there are no redirects. The first admin is called `admin` unless you set
`initial_admin_name` (`FRG_INITIAL_ADMIN_NAME`) before the first start.

### Docker Compose

[`deploy/docker-compose.yml`](deploy/docker-compose.yml) runs the server and an optional runner
for trusted local testing. Restrict `deploy/.env` to the operator account.

```sh
cp deploy/.env.example deploy/.env        # set ports, public addresses, your SSH key
chmod 600 deploy/.env
docker compose -f deploy/docker-compose.yml up -d frg
# Optional local runner for trusted workloads only
docker compose -f deploy/docker-compose.yml exec frg frg admin runner create compose
# put the token into FRG_RUNNER_TOKEN in deploy/.env, then
docker compose -f deploy/docker-compose.yml --profile runner up -d
```

- `FRG_SSH_PORT` and `FRG_HTTP_PORT` select the host ports. Compose publishes HTTP on
  `FRG_HTTP_BIND` (default `127.0.0.1`). The server listens on 23231/23232 inside the container.
  Keep `FRG_SSH_PUBLIC_ADDR` and `FRG_HTTP_PUBLIC_URL` in sync with the public endpoints.
- Use the bundled runner profile only for trusted local testing. Its Docker socket grants the
  runner control of the host. Jobs reach the server over plain HTTP on the `frg-ci` network.
  For production, use dedicated runner hosts and HTTPS for the server and registry.
- Workspaces live in `/var/lib/frg-runner`, mounted at the same path inside the runner, because
  job containers bind-mount them from the host.
- Images run as non-root may not be able to write to the workspace, which belongs to root.

Other deployment examples: [`deploy/`](deploy) (systemd units, Dockerfile).

Use `GET /healthz` for process liveness and `GET /readyz` to route traffic. Readiness checks
database reads and writes, local storage, hooks and configured S3 access. It returns 503 during
shutdown. Enable authenticated `GET /metrics` for Prometheus. To be told when the server is down, let it
report to [Healthchecks.io](#healthchecksio).

### External authentication (OIDC and LDAP)

Both OpenID Connect (OIDC) and LDAPv3 authentication are **strictly optional** and **off by default**
with zero background activity when unconfigured.

#### OIDC (`auth.oidc`)

Add one or more OIDC providers under `auth.oidc` (requires `web.enabled: true` and a valid
`http.public_url`). Register `<http.public_url>/-/auth/oidc/<name>/callback` as the redirect URI
with your identity provider:

```yaml
auth:
  oidc:
    - name: sso
      display_name: "Company SSO"
      issuer: "https://idp.example.com/application/o/frg/"
      client_id: "frg-client-id"
      client_secret_file: /etc/frg/oidc-sso.secret   # or client_secret / FRG_AUTH_OIDC_SSO_CLIENT_SECRET
      scopes: ["openid", "profile", "email"]         # default
      auto_register: false                           # explicitly enable first-login provisioning
      admin_group: "frg-admins"                      # optional: sync site admin flag from groups claim
      groups_claim: "groups"                         # default
```

- Uses Authorization Code flow with PKCE (`S256`), single-use server-stored `state`, and `nonce`
  verification.
- Fetches OIDC discovery (`/.well-known/openid-configuration`) and JWKS lazily on first use with
  bounded in-memory caching and rate-limited refresh on unknown `kid`.
- Verifies ID token signatures (`RS256/384/512`, `ES256/384/512`), `iss`, `aud`, `exp`, `iat` and
  `nonce`; rejects `alg: none` and symmetric algorithms.
- Existing users can link and unlink OIDC identities under *Settings → Profile* (unlinking is refused
  if it is the account's only sign-in method, and unlinking immediately ends sessions opened with that
  identity). The configured issuer must match exactly, including any trailing slash. FRG imports
  email only with `email_verified: true`. Group sync failures deny sign-in, including a proposed
  demotion of the last admin. Keep a separate local administrator account.

#### LDAP (`auth.ldap`)

Enable LDAPv3 directory authentication for the Web UI sign-in form and HTTP Basic Auth fallback:

```yaml
auth:
  ldap:
    enabled: true
    url: "ldaps://ldap.example.com:636"              # ldap:// or ldaps://
    starttls: false                                  # upgrade ldap:// via StartTLS
    insecure_skip_verify: false
    bind_dn: "cn=frg-bind,ou=services,dc=example,dc=com"
    bind_password_file: /etc/frg/ldap-bind.secret    # or bind_password / FRG_AUTH_LDAP_BIND_PASSWORD
    user_base_dn: "ou=people,dc=example,dc=com"
    user_filter: "(uid=%s)"                          # username is RFC 4515 escaped
    username_attr: "uid"
    email_attr: "mail"
    name_attr: "cn"
    admin_group_dn: "cn=frg-admins,ou=groups,dc=example,dc=com"
    auto_register: false                             # opt in for directory provisioning
```

For Active Directory, these settings find people by their login name, and skip disabled accounts:

```yaml
    user_filter: "(&(sAMAccountName=%s)(!(userAccountControl:1.2.840.113556.1.4.803:=2)))"
    username_attr: "sAMAccountName"
    name_attr: "displayName"
```

- Rejects empty usernames and empty passwords (never performs anonymous user binds) and escapes
  usernames per RFC 4515 before substituting into `user_filter`.
- Requires an exact single directory match before binding as the user's DN.
- Supports `memberOf` and group entry membership lookups when `admin_group_dn` is set (never
  stripping the last site admin).
- When enabled, HTTP Basic Auth (for git over HTTPS and the API) checks API tokens first and falls
  back to LDAP only on a token miss.

### Metrics

`GET /metrics` serves Prometheus metrics when enabled (`metrics.enabled: true`). The endpoint
is off by default. Security counters run independently of the endpoint.

```yaml
metrics:
  enabled: true
  token_file: /etc/frg/metrics.token   # openssl rand -hex 32 > /etc/frg/metrics.token; at least 16 characters
```

A scraper sends the token as `Authorization: Bearer <token>` (or set `FRG_METRICS_TOKEN` directly).
The metrics token grants access only to `/metrics`, not to repositories or the REST API. A site admin's
API token with the `site-admin` scope works too, so the token file is optional. Everyone else receives
401 or 403.

```yaml
# prometheus.yml
scrape_configs:
  - job_name: frg
    scheme: https
    authorization:
      credentials_file: /etc/prometheus/frg-metrics.token
    static_configs:
      - targets: ["git.example.com:443"]
```

All exported metrics are server-wide totals and expose no repository or user names: build info and
start time, HTTP requests by status class and open connections by state, runner claim outcomes, counts
of users, organizations, repositories, and runners (registered, enabled, seen in the last two minutes),
unfinished CI jobs and pipeline runs by status, database pool connections and waits, Go runtime stats
(read via `runtime/metrics` without stop-the-world pauses), and resident memory on Linux. Database
counts are read on demand in a single read-only snapshot transaction using indexed queries.

Monitor `frg_draining` during shutdown and alert on increases in `frg_audit_write_failures_total`.
`frg_auth_events_total` groups events by kind and outcome, and `frg_rate_limit_hits_total`
groups rejections by scope. These counters and the built-in rate limits are process-local.

### Healthchecks.io

frg can report to [Healthchecks.io](https://healthchecks.io), or to your own instance of it, that it is
up. Healthchecks.io alerts you when the reports stop, so you also hear about a crash, a power cut or a
lost connection, and the server doesn't have to be reachable from the internet. It is off by default:
without a URL nothing is sent.

Create a check there and give frg its ping URL:

```yaml
healthchecks:
  ping_url: https://hc-ping.com/<uuid>   # or https://hc-ping.com/<ping-key>/<slug>
  # ping_url_file: /etc/frg/healthchecks.url   # instead, to keep the URL out of this file (mode 0600)
  interval_seconds: 300                  # the default; at least 30
```

Set the check's period to the same interval, and its grace time to longer than a restart or an update
takes, for example five minutes.

- Before each ping the server does the checks of `/readyz`. If one fails, it sends a failure
  (`…/fail`) with the reason, such as "the database can't be written to", and you are alerted without
  waiting for the grace time.
- The first ping is sent 10 seconds after the start. A ping that fails is logged once and repeated every
  minute (or at the interval, if that is shorter) until it works.
- A shutdown sends nothing: you are alerted only if the server stays away longer than the grace time.
- Pings contain nothing but that reason. Whoever knows the URL can send pings, so frg doesn't log it.
- Pings use the proxy in `HTTPS_PROXY` / `HTTP_PROXY`, if set. Redirects aren't followed.

To monitor a pipeline instead, such as a nightly one, ping a check of its own with `curl` in its last step.

### Profiling (`pprof`)

Go profiling endpoints under `/debug/pprof/` (CPU, heap, allocations, goroutines, mutex, block, and
execution traces) are **disabled by default** (`pprof.enabled: false`). When enabled, every endpoint
requires `Authorization: Bearer <token>` with a site admin's API token that has the `site-admin` scope; the metrics
token is refused. See [`docs/performance.md`](docs/performance.md#profiling-runbook) for
configuration and `go tool pprof` / `go tool trace` commands.

### Backup and restore

```sh
frg admin backup /backups/frg-$(date +%F).tar     # the server can go on working
frg admin verify /backups/frg-2026-12-27.tar      # is the file complete and undamaged?
frg admin verify                                  # is everything in the data directory all right?
frg admin restore --key-file secret.key frg-2026-12-27.tar   # into an empty data directory
```

Run them on the server, as the user it runs as, with the same configuration (`frg admin -c FILE backup …`). A backup is
one tar file, readable only by you, with the database, repositories, wikis, packages, LFS objects, files
in issues, logs and artifacts. Your configuration file isn't in it. `-` instead of a file name is the standard output or
input, so that a backup can go through `zstd` or `ssh`, and `--rate-limit 20` writes at most 20 MB per second. While it runs, a copy of the database
needs room in the data directory.

- **Keep `data/secret.key` somewhere else.** It isn't in the backup, and the command reminds you: without it, CI
  secrets, mirror credentials, webhook secrets, package signing keys and authenticator secrets can't be read. The SSH host key isn't
  included either. `--with-keys` includes both; keep such a backup as safe as the server. If you have set
  `secret_key_file` or `FRG_SECRET_KEY`, that key is never included.
- `restore` never overwrites anything, and checks at the end that nothing is missing. If it is interrupted, the server
  refuses to start with what is there.
- A restored server does what the old one did, such as running pipelines and updating mirrors. Don't start it to try a
  backup while the original is in use; `restore` and `verify` don't need a running server.
- A push that arrives in the first moments of a backup can be restored without its pipeline and activity entry.
- Restore only backups you trust: the database in one decides who is an admin. Files that a backup never contains, and git
  settings of a repository that could run commands, are refused.

With Docker Compose:

```sh
docker compose -f deploy/docker-compose.yml exec -T frg frg admin backup --with-keys - > frg.tar
docker compose -f deploy/docker-compose.yml run --rm -T frg admin restore - < frg.tar     # with a new, empty volume
```

### Upgrading

Replace the binary or image and restart. If the new version changes the database, frg first saves a copy next to
it, such as `frg.db.schema-21.bak`. Without enough room for the copy it doesn't start, and changes nothing. Delete old
copies once you are happy with the upgrade; they hold everything the database does.

An older frg refuses a database that a newer one has upgraded. Only v1.0.0 doesn't check that, so never start it
with one. To go back, stop the server, delete `frg.db-wal` and `frg.db-shm`, replace `frg.db` with the copy and start
the old version. What happened since the upgrade is lost.

### Upgrading from forge

The project used to be called forge. Existing installs keep working without changes (the server logs a
warning while it still reads `FORGE_*` variables or `forge.yaml`):

- `FORGE_*` variables are read when the matching `FRG_*` one isn't set; `./forge.yaml` is used when
  there is no `./frg.yaml`, and `<data_dir>/forge.db` when there is no `frg.db`.
- Repositories still using `.forge.yml` or `.forge/pipelines/*.yml` keep working (each is ignored
  once the corresponding `.frg.yml` or `.frg/pipelines/` exists). Jobs get every `FRG_*` variable
  under its old `FORGE_*` name too, and `forge-job` still works as the job's username for git and
  the registry.
- The binary, the systemd units and the Docker images are now called `frg`. With Docker Compose
  the project and volume names changed too (`forge_forge-data` → `frg_frg-data`) and
  `deploy/docker-compose.yml` reads `FRG_*` from `deploy/.env`; rename `FORGE_*` to `FRG_*` in
  `deploy/.env` and, to keep your existing volume, add `external: true` and `name: forge_forge-data`
  under `volumes: frg-data:` in `deploy/docker-compose.yml`.

## Security notes

- Anonymous reads, first-admin signup and automatic OIDC or LDAP provisioning require explicit opt-in.
- The data directory must support executable Git hooks. FRG refuses Git pushes to repositories
  and wikis if either receive hook is missing, changed or unusable. Restore hook execution,
  restart the server and check `/readyz`. New repositories retain their default tag rule.
- Read the [threat model](docs/security/threat-model.md), [deployment guide](docs/security/deployment-hardening.md),
  [remaining risks](docs/security/security-review.md#remaining-risks) and [reporting process](SECURITY.md).
- If repository cleanup fails, inspect the leftover repository and wiki directories under
  `data/repos` before reusing the name. Creation, forks and renames refuse existing paths.

- The server log records who changed accounts, site admins, organization members, SSH and GPG keys, email addresses
  and runners (`"by"` is the person). Access to a repository, and its protection rules, show up in its activity.
- One site admin and one owner per organization always remain: the last one can't be removed or step down. Nobody
  changes their own admin flag; another admin does, or `frg admin user admin NAME false` on the server.
- Terminate TLS for the HTTP port with a reverse proxy (Caddy, nginx) in production; tokens travel in headers.
- CI secrets are encrypted in the database. The key comes from `FRG_SECRET_KEY`, else
  `secret_key_file`, else `data/secret.key` (created on first start). With the default, the key sits
  next to the database, so encryption only helps against a leaked copy of `frg.db` on its own.
  For real separation keep the key elsewhere and out of data-dir backups:

  ```sh
  openssl rand -base64 32 > /etc/frg/secret.key && chmod 600 /etc/frg/secret.key
  # frg.yaml: secret_key_file: /etc/frg/secret.key
  frg admin rekey --old-key-file data/secret.key   # re-encrypt existing secrets under the new key
  ```

  Losing the key means re-entering the secrets. On startup the server encrypts any plaintext
  secrets left from older versions, and logs an error if values were encrypted with a different key.
  `data/secret.key` also signs job clone tokens, so keep it either way.
- The Docker executor gives jobs a container, not a VM; jobs can use whatever the runner's Docker daemon allows.
  The `shell` executor has **no isolation** — use it only on dedicated, trusted machines.

## Status / not yet implemented

- Mirrors copy git data only: no LFS objects, wikis, issues or pull requests.
- The package registry has no Maven or Cargo packages.
- Issue forms (`.yml` templates) of other forges aren't supported.

## Development

```sh
make build    # bin/frg for this machine (server and runner are the same binary)
make dist     # cross-compile into dist/: linux, macOS (amd64/arm64), windows/amd64
make test     # unit + end-to-end tests (real git, SSH, HTTP and a shell-executor runner)
FRG_TEST_DOCKER=docker go test ./internal/e2e -run 'TestDocker|TestKilledRunner'   # jobs in real containers
make lint     # formatting, go vet and staticcheck, as in CI
make run      # serve with ./data
make measure         # startup time, idle memory and idle CPU of a minimal server (Linux; RUNS, IDLE, REPOS, WEB, METRICS)
make measure-runner  # separate server vs. runner idle RSS and CPU (Linux; RUNNERS, IDLE, EXECUTOR)
scripts/measure-clones.sh   # simultaneous HTTP clone latency, peak RSS and git process count (Linux; CLONES, SOURCE)
make bench           # reproducible Go benchmark suite across forge, store, web, webui and e2e
make perf-check      # run benchmarks and compare against docs/perf-baselines/linux-<arch>.json
```

See [`docs/performance.md`](docs/performance.md) for benchmark methodology, profiling instructions,
confirmed optimizations, regression testing, and baseline measurements.
