package web

// APIDocs is served at /api/v1/docs.
const APIDocs = `# frg HTTP API v1

Authenticate with a personal access token (create one in the TUI under
Home › Account, or with ` + "`ssh <host> token create <name>`" + `):

    Authorization: Bearer fgp_xxxxxxxx

Tokens have scopes (code, issues, ci, packages as :read or :write; admin;
site-admin; or * for everything), an optional list of repositories and an
optional expiry. Requests outside them get 403 "this token lacks the … scope",
or for other repositories what an anonymous client gets. Expired tokens get 401.

Anonymous requests can read public repositories when anonymous_read is enabled.
Lists that accept ?page= (from 1) and ?limit= (1…1000) return everything
without them and always set X-Total-Count. All bodies are JSON. Errors are {"error": "..."} with a 4xx/5xx status.

## Users
    GET    /api/v1/user                         current user (includes email and email_notifications)
    PATCH  /api/v1/user                         update your profile: {full_name?, email?, email_notifications?, name?} (admin scope)
    GET    /api/v1/user/gpg-keys                list your GPG keys
    POST   /api/v1/user/gpg-keys                {armored_public_key}  add a GPG key (admin scope)
    DELETE /api/v1/user/gpg-keys/{id}           remove a GPG key (admin scope)
    PATCH  /api/v1/users/{name}                 update a user or org: {name?, full_name?, email?, email_notifications?}
    GET    /api/v1/users/{name}
    GET    /api/v1/users/{name}/gpg-keys        list a user's GPG public keys
    GET    /api/v1/users/{name}/heatmap         contributions of the last year in 15-minute buckets:
                                                [{timestamp, contributions}] (readable repos only)
    GET    /api/v1/notifications                your inbox; reason is watching (the repository), takes_part
                                                (in the issue or pull request), mentioned, review (asked for one),
                                                assigned (to something, or not any more)
                                                or auto_merge (you asked to merge it when its checks pass)
    GET    /api/v1/user/orgs                    organizations you belong to, with your role
                                                (site admins: ?all=true for every organization)
    POST   /api/v1/orgs                         {name, full_name?}  you become its owner

## Account, repository and CI actions

A name at the end of a branch, tag or release URL may include slashes.
POST users accepts {name, key?, access?, admin?}. Deletion removes the user's repositories.
PUT members accepts {role: owner|member}. SSH keys require a full-access token. POST takes
{key, access?} and PATCH takes {access: full|git|git-read}. Lint accepts ?ref= and returns
expanded jobs with warnings or errors by file. GET pulls/{n} includes merge_blockers.

| Action | API | Scopes | SSH CLI | TUI | Web |
| --- | --- | --- | --- | --- | --- |
| DeleteBranch | DELETE .../branches/{name...} | code:write | — | yes | yes |
| DeleteTag | DELETE .../tags/{name...} | code:write | — | yes | yes |
| UpdateRelease | PATCH .../releases/{name...} | code:write | yes | yes | yes |
| DeleteRelease | DELETE .../releases/{name...} | code:write | yes | yes | yes |
| Blame | GET .../blame | code:read | yes | yes | yes |
| SourceArchive | GET .../archive | code:read | yes | — | yes |
| LintPipelines | GET .../ci/lint | code:read ci:read | yes | — | yes |
| LintRawPipeline | POST .../ci/lint | code:read ci:read | yes | — | — |
| PlanPipelines | POST .../ci/plan | code:read ci:read | yes | — | yes |
| RepoSchedules | GET .../ci/schedules | ci:read | yes | — | yes |
| ActiveQueue | GET /api/v1/ci/queue | ci:read | yes | — | — |
| CancelJob | POST .../runs/{n}/jobs/{id}/cancel | ci:write | yes | yes | yes |
| WatchRepo | PUT .../watch | issues:write | yes | yes | yes |
| WatchRepo | DELETE .../watch | issues:write | yes | yes | yes |
| SetArchived | PATCH /api/v1/repos/{owner}/{repo} | admin | yes | yes | yes |
| TransferRepo | POST .../transfer | admin | yes | yes | yes |
| WatchIssue | PUT .../issues/{n}/watch | issues:write | yes | yes | yes |
| WatchIssue | PUT .../pulls/{n}/watch | issues:write | yes | yes | yes |
| WatchIssue | DELETE .../issues/{n}/watch | issues:write | yes | yes | yes |
| WatchIssue | DELETE .../pulls/{n}/watch | issues:write | yes | yes | yes |
| Assign | PUT .../issues/{n}/assignees/{user} | issues:write | yes | yes | yes |
| Assign | PUT .../pulls/{n}/assignees/{user} | issues:write | yes | yes | yes |
| Assign | DELETE .../issues/{n}/assignees/{user} | issues:write | yes | yes | yes |
| Assign | DELETE .../pulls/{n}/assignees/{user} | issues:write | yes | yes | yes |
| IssueTemplates | GET .../issue-templates | issues:read | yes | yes | yes |
| ReadNotifications | POST /api/v1/notifications/read | issues:write | yes | yes | yes |
| AdminCreateUserWithAccess | POST /api/v1/users | site-admin | yes | yes | yes |
| DeleteUser | DELETE /api/v1/users/{name} | site-admin | yes | yes | yes |
| DeleteRunner | DELETE /api/v1/runners/{runner} | site-admin | yes | yes | yes |
| OrgMembers | GET /api/v1/orgs/{org}/members | admin | yes | yes | yes |
| SetOrgMember | PUT /api/v1/orgs/{org}/members/{user} | admin | yes | yes | yes |
| RemoveOrgMember | DELETE /api/v1/orgs/{org}/members/{user} | admin | yes | yes | yes |
| SSHKeys | GET /api/v1/user/ssh-keys | * | yes | yes | yes |
| AddKeyWithAccess | POST /api/v1/user/ssh-keys | * | yes | yes | yes |
| SetKeyAccess | PATCH /api/v1/user/ssh-keys/{id} | * | yes | yes | yes |
| DeleteKey | DELETE /api/v1/user/ssh-keys/{id} | * | yes | yes | yes |
| RequestReviews | POST .../pulls/{n}/review-requests | issues:write | yes | yes | yes |
| WithdrawReviewRequest | DELETE .../pulls/{n}/review-requests/{user} | issues:write | yes | yes | yes |
| ReviewsWanted | GET /api/v1/user/review-requests | issues:read | yes | yes | yes |
| ApplySuggestion | POST .../pulls/{n}/comments/{id}/apply | issues:write code:write | yes | yes | yes |
| ResolveThread | PUT .../pulls/{n}/comments/{id}/resolved | issues:write | yes | yes | yes |
| ResolveThread | DELETE .../pulls/{n}/comments/{id}/resolved | issues:write | yes | yes | yes |
| SetDraft | PATCH .../pulls/{n} | issues:write | yes | yes | yes |
| MergeWhenReady | PUT .../pulls/{n}/auto-merge | issues:write code:write | yes | yes | yes |
| CancelAutoMerge | DELETE .../pulls/{n}/auto-merge | issues:write | yes | yes | yes |
| MergeBlockers | GET .../pulls/{n} | issues:read | yes | yes | yes |
| Webhooks | GET .../hooks | admin | yes | yes | yes |
| AddWebhook | POST .../hooks | admin | yes | yes | yes |
| UpdateWebhook | PATCH .../hooks/{id} | admin | yes | yes | yes |
| RemoveWebhook | DELETE .../hooks/{id} | admin | yes | yes | yes |
| PingWebhook | POST .../hooks/{id}/ping | admin | yes | yes | yes |
| WebhookDeliveries | GET .../hooks/{id}/deliveries | admin | yes | yes | yes |
| WebhookDelivery | GET .../hooks/{id}/deliveries/{delivery} | admin | yes | yes | yes |
| RedeliverWebhook | POST .../hooks/{id}/deliveries/{delivery}/redeliver | admin | yes | yes | yes |
| StartJob | POST .../runs/{n}/jobs/{id}/start | ci:write | yes | yes | yes |
| RetryJob | POST .../runs/{n}/jobs/{id}/retry | ci:write | yes | yes | yes |
| StartJobDebug | POST .../runs/{n}/jobs/{id}/debug | ci:write | yes | — | — |
| SetEnvironment | PUT .../environments/{env} | admin | yes | yes | yes |
| DeleteEnvironment | DELETE .../environments/{env} | admin | yes | yes | yes |
| SetEnvironmentSecret | PUT .../environments/{env}/secrets/{name} | admin | yes | yes | yes |
| DeleteEnvironmentSecret | DELETE .../environments/{env}/secrets/{name} | admin | yes | yes | yes |
| RepoVariables | GET .../variables | ci:read | yes | yes | yes |
| SetRepoVariable | PUT .../variables/{name} | admin | yes | yes | yes |
| DeleteRepoVariable | DELETE .../variables/{name} | admin | yes | yes | yes |
| OwnerVariables | GET /api/v1/users/{name}/variables | admin | yes | yes | yes |
| SetOwnerVariable | PUT /api/v1/users/{name}/variables/{variable} | admin | yes | yes | yes |
| DeleteOwnerVariable | DELETE /api/v1/users/{name}/variables/{variable} | admin | yes | yes | yes |
| ApproveDeployment | POST .../runs/{n}/jobs/{id}/approve | ci:write | yes | yes | yes |
| RejectDeployment | POST .../runs/{n}/jobs/{id}/reject | ci:write | yes | yes | yes |
| Deployments | GET .../environments/{env}/deployments | ci:read | yes | yes | yes |
| RollbackDeployment | POST .../environments/{env}/deployments/{id}/rollback | ci:write | yes | yes | yes |
| ListLFSLocks | GET .../lfs/locks | code:read | yes | yes | yes |
| CreateLFSLock | POST .../lfs/locks | code:write | yes | — | — |
| DeleteLFSLock | DELETE .../lfs/locks/{id} | code:write | yes | yes | yes |
| RepoLanguages | GET .../languages | code:read | yes | yes | yes |
| SetArtifactKept | POST .../artifacts/{id}/keep | ci:write | yes | yes | yes |
| DeleteArtifact | DELETE .../artifacts/{id} | ci:write | yes | yes | yes |
| BrowseArtifact | GET .../artifacts/{id}/files | ci:read | yes | yes | yes |
| ListCaches | GET .../caches | ci:read | yes | yes | yes |
| DeleteCache | DELETE .../caches/{id} | ci:write | yes | yes | yes |
| PurgeRepoCaches | DELETE .../caches | ci:write | yes | yes | yes |
| UpdateAccount | PATCH /api/v1/user | admin | yes | yes | yes |

## Code search
    GET    /api/v1/search/code?q=&repo=owner/name&limit=
                                                matches on each repository's default branch,
                                                in all repositories you can read (or just repo)
    q: words are one phrase (case-insensitive unless it has capitals); "quoted phrase";
       /regex/; filters path:*.go path:docs/ repo:name owner:acme case:yes fork:yes

## Repositories
    GET    /api/v1/repos                        repositories visible to you; ?owner=user-or-org, ?q=text
                                                (name or description), ?page=&limit= (X-Total-Count)
                                                each has owner_org, ssh_url, http_url, has_wiki and,
                                                with a wiki, wiki_ssh_url / wiki_http_url (the ssh
                                                ones only for authenticated callers)
    POST   /api/v1/repos                        {owner?, name, description?, private?, lfs?}
                                                with "mirror": {url, username?, password?, interval?,
                                                run_ci?} it creates a read-only pull mirror
    GET    /api/v1/repos/{owner}/{repo}
    PATCH  /api/v1/repos/{owner}/{repo}         {description?, private?, default_branch?, name?, lfs?,
                                                 keep_log_days?, keep_artifact_days?} (0: as long as the server),
                                                 archived?: true makes it read-only for everyone
    DELETE /api/v1/repos/{owner}/{repo}
    POST   /api/v1/repos/{owner}/{repo}/forks   {owner?}
    POST   .../transfer                         {owner}  to you or an organization you own (site admins: to anybody)
    GET    .../branches | .../tags
    POST   .../branches                         {name, from?}   from: branch, tag or commit (default branch)
    POST   .../tags                             {name, target?, message?}   message: annotated tag
    GET    .../commits?ref=&path=&limit=&skip=  each with the author's account, if known, and signature verification
    GET    .../commits/{sha}                    commit (with verification) + per-file patches
    POST   .../commits/{sha}/revert             {branch?, pull_request?}  undo a commit with a new one
                                                (pull_request: on a new branch, with a PR)
    POST   .../commits/{sha}/cherry-pick        {branch, pull_request?}  apply a commit to branch
    GET    .../tree?ref=&path=
    GET    .../raw?ref=&path=                   file content
    GET    .../archive?ref=&format=zip|tar.gz   all files of a branch, tag or commit, in one directory
    GET    .../blame?ref=&path=&lines=12-20     who last changed each line: {sha, commits: [{sha, author, email,
                                                account?, date, subject}], hunks: [{sha, line, lines, path,
                                                original_line, before: {sha, path} | null}]}; before is where the
                                                file was before that change. Text files of up to 1 MiB
    PUT    .../contents/{path...}               {content, encoding?, branch?, message?, expect?, old_path?, new_branch?, pull_request?}
    DELETE .../contents/{path...}               {branch?, message?, expect?, new_branch?, pull_request?}
    GET    .../languages?ref=                   programming language breakdown ({name, bytes, percent, color})
    GET    .../events                           activity
    GET    .../collaborators
    PUT    .../collaborators/{user}             {role: read|write|admin}
    DELETE .../collaborators/{user}

## Mirrors (repo admin)
    GET    .../mirrors                          pull mirror and push mirrors with their state
    POST   .../mirrors                          {url, username?, password?, interval?}  add a push mirror
    PATCH  .../mirrors/{id}                     {url?, username?, password?, interval?, run_ci?}
    DELETE .../mirrors/{id}                     removing the pull mirror makes the repo writable
    POST   .../mirrors/{id}/sync                sync now (202; the result shows up in GET)

    Remotes: https/http (credentials stored encrypted) or ssh (git@host:x/y.git; frg
    generates a deploy key, returned as deploy_key). interval: 10m … 30d; push mirrors
    default to 0 = only after pushes. Mirrors copy refs/heads and refs/tags exactly.

## Webhooks (repo admin; for an owner: that user, org owners, site admin)
    GET    .../hooks                            webhooks with their latest delivery
    POST   .../hooks                            {url, secret?, events?, active?} -> 201 with secret
    PATCH  .../hooks/{id}                       {url?, secret?, events?, active?}
    DELETE .../hooks/{id}                       also deletes its deliveries
    POST   .../hooks/{id}/ping                  send a ping event (202 {delivery})
    GET    .../hooks/{id}/deliveries            the latest 100, newest first
    GET    .../hooks/{id}/deliveries/{d}        with payload and the start of the response
    POST   .../hooks/{id}/deliveries/{d}/redeliver   send it again as a new delivery (202 {delivery})
    The same routes under /api/v1/users/{owner}/hooks get the events of all the
    owner's repositories.

    events: push, tag, pull_request, issue, comment, pipeline (or "all"; default
    push). frg POSTs JSON with the headers X-Frg-Event, X-Frg-Delivery and
    X-Frg-Signature-256: sha256=<hex HMAC-SHA256 of the body with the secret>.
    Without a secret, frg makes one; it is returned only when it is created.
    A delivery that doesn't get a 2xx answer within 10 seconds is retried after
    15s, 1m, 4m, 16m and then hourly, for 24 hours. Redirects are not followed.
    Receivers on this machine or private networks need mirror.allow_loopback or
    mirror.allow_private.

## Protection of branches and tags
    GET    .../protections                      rules (readers)
    PUT    .../protections/{pattern}            {push: write|admin|none, required_approvals,
                                                 required_checks: ["ci"] or ["*"], allow_force_push,
                                                 allow_delete, block_on_requested_changes,
                                                 block_on_unresolved_threads,
                                                 require_signed_commits, merge_result_pipelines,
                                                 max_critical_vulns?, max_high_vulns?,
                                                 block_on_secrets?, block_on_test_failures?,
                                                 max_coverage_drop?, min_coverage?,
                                                 admins_bypass}   (repo admin)
    DELETE .../protections/{pattern}            (repo admin)

    {pattern} is a branch name or glob (main, release/*). Pushes over SSH and HTTP,
    pull request merges and branch deletion all follow the rules.

    For tags, {pattern} starts with refs/tags/ (refs/tags/v*). Only push (who may create
    them), allow_force_push (moving them), allow_delete and admins_bypass apply. New
    repositories start with a rule for refs/tags/v*.

## Issues
    GET    .../issues?state=open|closed|all&q=&label=&assignee=&page=&limit=
                                                several label= must all match; assignee is a name, @me or @none
    POST   .../issues                           {title, body, assignees?, template?}  assignees needs write access;
                                                template is an ID from issue-templates: it sets the labels, and the
                                                body and assignees if they are left out
    GET    .../issue-templates                  [{id, path, name, about, title, body, labels, assignees, problem?}]
                                                from .frg/issue_templates/*.md; problem: why it can't be used
    GET    .../issues/{n}                       includes closing_pull_requests: those whose description
                                                says "Closes #n", with closed_by_merge if that closed it
    PATCH  .../issues/{n}                       {title?, body?, state?, labels?}
    GET    .../issues/{n}/comments
    POST   .../issues/{n}/comments              {body}
    PATCH  .../issues/{n}/comments/{id}         {body}  your own, or any with write access
    PUT    .../issues/{n}/assignees/{user}      make somebody with write access, or who takes part in it, responsible
                                                (@me: you); returns assignees (also: pulls/{n}/assignees/{user})
    DELETE .../issues/{n}/assignees/{user}      no longer. Everyone can remove themselves
    PUT    .../issues/{n}/watch                 be notified of what happens in it (also: pulls/{n}/watch)
    DELETE .../issues/{n}/watch                 only when mentioned. Whoever takes part watches it already
    POST   .../issues/{n}/move                  {column: "name" | "2", index?}  move on the board

    Titles have at most 1 KiB, descriptions and comments 64 KiB, release notes 1 MiB.
    A discussion ends at 2000 comments or 4 MiB for people without write access.

    Files in issues, pull requests and comments:
    POST   .../attachments?name=screenshot.png  the body is the file; returns uid, name, type, size,
                                                sha256, path and markdown
    GET    .../attachments/{uid}                the file

    Put the returned markdown into a description or comment to show the file there. Until
    then only you can get it, and after a day it is deleted. The same happens to a file
    that was removed from the last text that had it. 413 = too large, or no space left.

## Wiki
    GET    .../wiki                             pages (name, path, last author, updated_at)
    GET    .../wiki/{page}?rev=                 one page with its Markdown; rev = an older commit
    PUT    .../wiki/{page}                      {content, message?, name? (rename), expect?}
                                                creates (201) or replaces (200) the page; expect =
                                                wiki_head from the GET, refused if someone saved since
    DELETE .../wiki/{page}

    Page names may contain spaces and folders: "Getting Started", "guides/Setup".
    The wiki is also a git repository: clone {owner}/{repo}.wiki.git over SSH or HTTP.

## Board (kanban)
    GET    .../board                            columns with their issues; the last
                                                column ("done": true) holds closed ones. "body" is
                                                empty here: get the issue for its text
    POST   .../board/columns                    {name}  added before the last column
    PATCH  .../board/columns/{id}               {name?, position?}  (1-based)
    DELETE .../board/columns/{id}               its cards go back to the first column

    Moving an issue into the last column closes it, moving it out reopens it.
    Columns need write access; issue authors may move their own issues.

## Pull requests
    GET    .../pulls?state=                     filters as for issues
    POST   .../pulls                            {head: "branch" | "owner/fork:branch", base?, title?, body?, draft?}
    PATCH  .../pulls/{n}                        {title?, body?, state?, labels?, draft?}  a draft can't be merged;
                                                false marks it as ready for review
    GET    .../pulls/{n}                        includes mergeability, files, reviews, checks, reports, merge_blockers,
                                                merge_result_pipelines, base_sha, merge_result_sha, merge_result_stale,
                                                closes_issues (from "Closes #12" in the body)
    GET    .../pulls/{n}/reports                bounded test, coverage and security (SARIF) summaries, failing tests, findings and deltas
    POST   .../pulls/{n}/comments               {body, path?, line?, head_sha?}, or {body, reply_to} to reply to a
                                                comment with a path. head_sha = the version that has the line
    PATCH  .../pulls/{n}/comments/{id}          {body}
    PUT    .../pulls/{n}/comments/{id}/resolved resolve the thread that the comment starts or is in. GET pulls/{n}
                                                has the number of open ones as unresolved_threads
    DELETE .../pulls/{n}/comments/{id}/resolved open it again
    POST   .../pulls/{n}/comments/{id}/apply    [?body_sha256=] commit the change that the comment suggests to the
                                                branch of the pull request, and resolve the thread. Returns sha.
                                                With the SHA-256 of its body: fails if it was edited meanwhile
    POST   .../pulls/{n}/reviews                {event: approve|changes|comment, body, head_sha?}
    POST   .../pulls/{n}/review-requests        {reviewers: ["bob"]}  ask for reviews; returns asked: those who
                                                hadn't been asked about, or approved, this version yet
    DELETE .../pulls/{n}/review-requests/{user} needs write access
    GET    /api/v1/user/review-requests         open pull requests that wait for your review
    POST   .../pulls/{n}/merge                  {method: merge|squash|ff, head_sha?, delete_branch?}
    PUT    .../pulls/{n}/auto-merge             the same, but as soon as the checks pass and nothing else is in the way.
                                                Returns merged and sha, or waiting_for. New commits cancel it.
                                                GET pulls/{n} has it as auto_merge
    DELETE .../pulls/{n}/auto-merge             cancel that
                                                head_sha = the head you looked at: 409 if there is a
                                                newer one. Files with "truncated": true aren't shown in full
    GET    .../pulls/{n}/conflicts              head_sha, base_sha and files: path, text (with conflict markers) and
                                                conflicts {line, head, base}. A file without text has a note that
                                                says why; choose one version. blocked = why you can't resolve them
    POST   .../pulls/{n}/conflicts              {head_sha, base_sha, files: [{path, use?, text?, conflicts?}]}
                                                merges the base branch into the pull request's, and returns sha.
                                                use: head|base (that version of the file; deleted if it has none),
                                                text (the whole new text), or without it conflicts: one {use, text?}
                                                each, with use: head|base|head+base|base+head|text.
                                                Needs write access to the pull request's branch; 409 if it moved
    GET    .../pulls/{n}/revisions              every head the PR has had (pushes, force pushes, jj rewrites)
    GET    .../pulls/{n}/interdiff?from=&to=    what changed between two revisions (default: the last push):
                                                per change (matched by jj change ID or identical patch):
                                                unchanged|rebased|reworded|rewritten|new|dropped, plus the
                                                whole-PR diff with the old revision replayed onto the new base
    POST   .../pulls/{n}/revert                 {branch?, pull_request?}  undo a merged PR
    POST   .../pulls/{n}/cherry-pick            {branch, pull_request?}  backport a merged PR

## Git LFS
    Standard Git LFS batch and file locking APIs at <repo>.git/info/lfs (basic transfer,
    POST /locks, GET /locks, POST /locks/verify, POST /locks/{id}/unlock). Enable LFS per
    repository ({"lfs": true}); see the README. Authenticate like git over HTTP.

    GET    .../lfs/locks                        list active LFS file locks (?path=&id=&cursor=&limit=)
    POST   .../lfs/locks                        {path, ref?}  lock a file (409 with existing lock if locked)
    DELETE .../lfs/locks/{id}                   release a lock (?force=true or {"force": true} for admins)

## Releases
    GET    .../releases
    POST   .../releases                         {tag, target?, title?, notes?}
    GET    .../releases/{tag}                   with "files": name, size, sha256, package, version and url of each
    PATCH  .../releases/{tag}                   {title?, notes?}
    DELETE .../releases/{tag}                   the tag stays; ?files=true deletes its files, too

## CI/CD
    GET    .../runs?limit=&pr=                  pr = only those of pull request number pr, also of its earlier versions; includes parent_run_id, parent_repo, parent_run_number when triggered by a readable parent run
    POST   .../runs                             {ref?, pipeline?}   manual trigger
    GET    .../runs/{n}                         run + jobs + previous_attempts + reports; includes parent_run_id/parent_repo/parent_run_number and per-job child_run_id/child_repo/child_run_number/child_status for child and cross-project triggers; "warnings" lists parts of the pipeline file that have no effect
    POST   .../runs/{n}/approve                 run a held fork PR run (write access)
    POST   .../runs/{n}/cancel
    POST   .../runs/{n}/rerun?failed=true
    POST   .../runs/{n}/jobs/{id}/start         start one waiting manual (or delayed) job
    POST   .../runs/{n}/jobs/{id}/retry         retry one current finished job (and its skipped dependents)
    POST   .../runs/{n}/jobs/{id}/debug         attach an interactive debug shell to a running job (requires ci.allow_debug, Upgrade: frg-debug; ?pty=1&cols=&rows=&term=)
    POST   .../runs/{n}/jobs/{id}/approve       approve a deployment job waiting for review
    POST   .../runs/{n}/jobs/{id}/reject        {comment?} reject a deployment job waiting for review
    GET    .../environments                     list deployment environments (readers)
    GET    .../environments/{env}               get one deployment environment (readers)
    PUT    .../environments/{env}               {url?, refs?, approvers?, required_approvals?, wait_seconds?, allow_self_approve?, protected_only?, locked?} (repo admin)
    DELETE .../environments/{env}               delete an environment and its secrets/variables (repo admin)
    GET    .../environments/{env}/variables     list environment-scoped variables (readers)
    PUT    .../environments/{env}/variables/{name} {value} set an environment-scoped variable (repo admin)
    DELETE .../environments/{env}/variables/{name} delete an environment-scoped variable (repo admin)
    GET    .../environments/{env}/secrets       list environment secret names (repo admin)
    PUT    .../environments/{env}/secrets/{name} {value} set an environment-scoped secret (repo admin)
    DELETE .../environments/{env}/secrets/{name} delete an environment-scoped secret (repo admin)
    POST   .../environments/{env}/stop          {reason?} stop environment and trigger on_stop cleanup job (writers)
    POST   .../environments/{env}/lock          {locked?: true} freeze/unfreeze deployments (repo admin)
    GET    .../environments/{env}/audit         structured deployment/environment audit trail (readers)
    GET    .../environments/{env}/deployments   deployment history for an environment (?limit=&before=)
    POST   .../environments/{env}/deployments/{id}/rollback
                                                roll back an environment to a previous successful deployment
    GET    .../deployments                      deployment history across all environments (?env=&limit=&before=)
    GET    .../deployments/audit                structured deployment audit trail (?env=&limit=)
    GET    .../runs/{n}/artifacts               all attempts, identified by job_id and attempt
    GET    .../runs/{n}/reports                 bounded test, coverage, security, secret, and SBOM summaries for the run
    GET    .../pulls/{n}/annotations            file/line annotations extracted from pull request reports
    GET    .../runs/analytics?days=&ref=&pipeline=
                                                success rate, durations, wait and runner time of the finished runs of the
                                                last 1 to 365 days (default 30): in total, per pipeline, job and day
    GET    .../reports/trends?ref=&pipeline=&limit= bounded historical report trends for the repository
    GET    .../artifacts/{id}                   download
    GET    .../jobs/{id}/log?follow=true        plain text, streams while running; the connection
                                                breaks if you lose access meanwhile (works for previous attempts too)
    GET    .../secrets                          names and protected, incl. inherited (repo admin)
    PUT    .../secrets/{name}                   {value?, protected?} (repo admin)
    DELETE .../secrets/{name}                   (repo admin)
    GET    /api/v1/users/{owner}/secrets        user/org secrets inherited by all its repos
    PUT    /api/v1/users/{owner}/secrets/{name} {value?, protected?} (that user, org owners, site admin)
    DELETE /api/v1/users/{owner}/secrets/{name}

    Secret names are upper-cased; letters, digits and _ (not leading digit);
    CI, FRG_* and MATRIX_* are reserved. Values are encrypted at rest and
    never returned. A repository secret overrides an owner secret of the same name.
    A protected secret goes only to runs on branches and tags that nobody with
    just write access can change alone; never to pull requests. Without
    protected, an existing secret keeps it; without value, only it changes.

    GET    .../variables                        CI variables with their values, incl. inherited (writers)
    PUT    .../variables/{name}                 {value} (repo admin)
    DELETE .../variables/{name}                 (repo admin)
    GET    /api/v1/users/{owner}/variables      user/org variables inherited by all its repos
    PUT    /api/v1/users/{owner}/variables/{name} {value} (that user, org owners, site admin)
    DELETE /api/v1/users/{owner}/variables/{name}

    Every job gets the variables in its environment, except those of pull requests from
    forks. They aren't secret or masked. A repository's wins over its owner's, and env: in
    the pipeline over both. Names follow the rules for secrets; at most 64 each, of 8 KiB.

    GET    /api/v1/runners                      (site admin)
    POST   /api/v1/runners                      {name, labels, repos?, protected?} -> {token} (site admin)
    POST   /api/v1/runners/registration-token   {labels?, protected?, ttl?} -> {token, scope, expires_at} (site admin)
    PATCH  /api/v1/runners/{name}               {labels?, enabled?, draining?, repos?, protected?} (site admin)
    POST   /api/v1/runners/{name}/drain         {draining?: true} (site admin, or org/repo admin for scoped runner)
    POST   /api/v1/runners/{name}/rotate        -> {name, token} (rotates runner token; revokes old token immediately)
    GET    /api/v1/orgs/{org}/runners           (org admin)
    POST   /api/v1/orgs/{org}/runners           {name, labels?, protected?} -> {token} (org admin)
    POST   /api/v1/orgs/{org}/runners/registration-token {labels?, protected?, ttl?} -> {token, scope, expires_at}
    GET    /api/v1/repos/{owner}/{repo}/runners (repo admin)
    POST   /api/v1/repos/{owner}/{repo}/runners {name, labels?, protected?} -> {token} (repo admin)
    POST   /api/v1/repos/{owner}/{repo}/runners/registration-token {labels?, protected?, ttl?} -> {token, scope, expires_at}
                                                labels replace the
                                                ones set on the server (extra_labels); the runner's
                                                own (reported_labels) are kept.
                                                repos: ["owner/name"], ["*"] for all, [] for no list;
                                                config_repos (ci.runner_repos) applies as well.
                                                protected: only jobs on protected branches and tags
    A queued, manual or delayed job of GET .../runs/{n} has "waiting": what it waits for (for example that no runner has its labels, a writer to start it, or its due_at time).

## Packages
Container images are served by the OCI distribution API at /v2/ (docker
login with username + API token; CI jobs use frg-job + $FRG_TOKEN), including
OCI Distribution Spec 1.1 referrers:

    GET    /v2/{name}/referrers/{digest}[?artifactType=]          referrers OCI image index (OCI-Filters-Applied when filtered)

    PUT    /api/packages/{owner}/generic/{name}/{version}/{file}   upload (body); 409 if it exists (?replace=1 overwrites)
    GET    /api/packages/{owner}/generic/{name}/{version}/{file}   download (Range supported)
    DELETE /api/packages/{owner}/generic/{name}/{version}[/{file}]

Debian / APT repositories (signed with an auto-generated per-owner PGP key):

    GET    /api/packages/{owner}/debian/repository.key
    GET    /api/packages/{owner}/debian/dists/{dist}/{InRelease|Release|Release.gpg}
    GET    /api/packages/{owner}/debian/dists/{dist}/{comp}/binary-{arch}/{Packages|Packages.gz}
    GET    /api/packages/{owner}/debian/pool/{dist}/{comp}/{name}/{file}
    PUT    /api/packages/{owner}/debian/pool/{dist}/{comp}/upload[?replace=1]
    DELETE /api/packages/{owner}/debian/pool/{dist}/{comp}/{name}/{file}

RPM / YUM / DNF repositories (optional {group}, signed with the owner's PGP key):

    GET    /api/packages/{owner}/rpm/repository.key
    GET    /api/packages/{owner}/rpm.repo
    GET    /api/packages/{owner}/rpm/{group}.repo
    GET    /api/packages/{owner}/rpm/[{group}/]repodata/{repomd.xml|repomd.xml.asc|*.xml.gz}
    GET    /api/packages/{owner}/rpm/[{group}/]packages/{arch}/{file}
    PUT    /api/packages/{owner}/rpm/[{group}/]upload[?replace=1]
    DELETE /api/packages/{owner}/rpm/[{group}/]packages/{arch}/{file}

Alpine / APK repositories (signed with an auto-generated per-owner RSA key):

    GET    /api/packages/{owner}/alpine/key
    GET    /api/packages/{owner}/alpine/{branch}/{repo}/{arch}/APKINDEX.tar.gz
    GET    /api/packages/{owner}/alpine/{branch}/{repo}/{arch}/{file}
    PUT    /api/packages/{owner}/alpine/{branch}/{repo}[?replace=1]
    DELETE /api/packages/{owner}/alpine/{branch}/{repo}/{arch}/{file}

npm registry (scoped @scope/name and unscoped packages):

    PUT    /api/packages/{owner}/npm/{pkg}                         publish packument + tarball attachment(s)
    GET    /api/packages/{owner}/npm/{pkg}                         package metadata (packument)
    GET    /api/packages/{owner}/npm/{pkg}/-/{filename}            tarball download
    GET    /api/packages/{owner}/npm/-/package/{pkg}/dist-tags     list dist-tags
    PUT    /api/packages/{owner}/npm/-/package/{pkg}/dist-tags/{tag}
    DELETE /api/packages/{owner}/npm/-/package/{pkg}/dist-tags/{tag}

PyPI repository (PEP 503 HTML / PEP 691 JSON simple index + twine upload):

    POST   /api/packages/{owner}/pypi[/][?replace=1]               twine multipart upload (:action=file_upload)
    GET    /api/packages/{owner}/pypi/simple[/]                    simple index root
    GET    /api/packages/{owner}/pypi/simple/{name}[/]             simple index for a package
    GET    /api/packages/{owner}/pypi/files/{name}/{version}/{file}

Go module proxy (GOPROXY protocol with !a case-encoding):

    PUT    /api/packages/{owner}/go/upload[?replace=1]             upload module .zip (inferred from go.mod)
    PUT    /api/packages/{owner}/go/{module...}/@v/{version}.zip[?replace=1]
    GET    /api/packages/{owner}/go/{module...}/@v/list
    GET    /api/packages/{owner}/go/{module...}/@v/{version}.info
    GET    /api/packages/{owner}/go/{module...}/@v/{version}.mod
    GET    /api/packages/{owner}/go/{module...}/@v/{version}.zip
    GET    /api/packages/{owner}/go/{module...}/@latest

    GET    /api/v1/packages[/{owner}]                              packages you can read
    GET    /api/v1/packages/{owner}/{type}/{name}                  tags (with referrers) or files (container|generic|debian|rpm|alpine|npm|pypi|go)
    PATCH  /api/v1/packages/{owner}/{type}/{name}                  {repository} link package to an owner's repository ("" to unlink)
    GET    /api/v1/packages/{owner}/usage                          owner storage usage, quota and retention policy
    PUT    /api/v1/packages/{owner}/quota                          {max_bytes?, keep_days?, keep_versions?} (-1 = server default, 0 = unlimited; site admin)
    POST   /api/v1/packages/gc                                     expire old versions and run package garbage collection (site admin)

Packages can be linked to any repository of the same owner (automatically via
matching name, CI job pushes, or the OCI org.opencontainers.image.source label,
or manually in the Web UI, TUI, CLI, or API) and inherit its permissions;
unlinked packages are private to the owner.

## Runner protocol
Runners authenticate with their own token (Bearer fgr_...). Send protocol 2 on
claims, and the features the runner supports ("services", "download", "cache"): a job that needs
one the runner lacks fails at once. Include the returned attempt number on
each job request.

    POST /api/v1/runner/register              {registration_token, name, labels?} -> 201 {name, scope, token}
    POST /api/v1/runner/claim                 {protocol: 2, labels, version, wait, features, os?, arch?, executor?, concurrency?, max_memory?, max_cpus?} -> 200 job | 204
    POST /api/v1/runner/jobs/{id}/log?attempt=N[&seq=M] raw bytes (idempotent when seq is provided)
    POST /api/v1/runner/jobs/{id}/heartbeat?attempt=N   -> {cancel, draining}
    POST /api/v1/runner/jobs/{id}/finish?attempt=N      {status, exit_code, failure_reason?} (idempotent)
    POST /api/v1/runner/jobs/{id}/release?attempt=N     {packages: [{name, version}]} (for release: true; idempotent)
    POST /api/v1/runner/jobs/{id}/artifacts?attempt=N&name=
    POST /api/v1/runner/jobs/{id}/report?attempt=N      bounded JSON test/coverage/security summary

## Git
    git clone http(s)://<host>/<owner>/<repo>.git
Use any username and an access token as the password for private repositories and pushes.
`
