## [Unreleased]

## [0.63.2]

- **`gtl share --tailscale` works for apps served over plain HTTP.** gtl told Tailscale Serve the app spoke TLS (`https+insecure://localhost:<port>`), so every request to the share URL returned 502 while gtl reported success. It now proxies to `http://localhost:<port>`, as the Cloudflare share does.

## [0.63.1]

- **`gtl db prune` no longer lists the parallel_tests gem's worker copies of living worktrees' test databases.** That gem names a copy by appending `TEST_ENV_NUMBER` with no separator (`<test>2`, `<test>3`, …), so `<project>_test_trunk_develop2`, a copy of living worktree trunk-develop's test database, read as the test database of a worktree `trunk_develop2` that does not exist and was listed as an orphan (`--apply` would have dropped it). gtl now recognises `<name>N` (no leading zero; 1 included for `--first-is-1`) as a worker copy alongside `<name>_N` and `<name>-N`, and a name that reads either way is kept when any of its readings belongs to a current worktree or the main checkout, so a living worktree literally named `swift-ridge2` keeps its databases too. The copies of a gone worktree's test database are listed with it. Releasing a worktree now also drops its `<test>N` copies, except one that is also the test database (or a copy of one) of another existing worktree or of the main checkout.
- **`gtl mcp` tells agents gtl's lifecycle rules.** The server's initialize result now carries MCP `instructions`: find ports, URLs, env and database names with the tools or `gtl port`/`gtl env --json`/`gtl db name` instead of guessing; start, stop and restart the dev server through gtl and only stop or restart one you started; never create or drop databases by hand (`gtl db reset` rebuilds the worktree's; test databases go on release); leave `PARALLEL_WORKERS` and the other env lines gtl manages alone; finish with `gtl release`, never `git worktree remove` or `rm -rf`; and run `gtl doctor` first when something looks wrong. The text ships with the binary, stays within 15 lines, and names only tools and commands that exist. `gtl mcp-config` prints its first line.
- **The `AGENTS.md`/`CLAUDE.md` section is marked, versioned and can be refreshed.** `gtl init` and `gtl clone` write `## Git Treeline` between `<!-- gtl:agent-context v1 -->` and `<!-- /gtl:agent-context -->`, as a short pointer (port, env vars, the MCP server for the rules). The new `gtl init --refresh-agent-context` runs in a repo that already has `.treeline.yml` and rewrites only that section, writing nothing else. An unmarked section from an earlier gtl is replaced in place only if it is byte for byte what gtl wrote; an edited one is left alone, a marked one is added beside it, and gtl says to delete the old text by hand. `gtl setup` still never writes the file.
- **`gtl doctor` reports the agent section** as `current`, `stale`, `legacy` or `none` (`project.agent_context` in `--json`), and names `gtl init --refresh-agent-context` for stale and legacy sections. Auto-fix never writes the file.

## [0.63.0]

- **Parallel test runs are capped per machine.** The new user setting `test.parallel_workers` (`auto` by default: a quarter of the logical CPUs, at least 2; a number; or `off`) is written into each worktree's env file as a Treeline-managed `PARALLEL_WORKERS`, which Rails' `parallelize` uses instead of its `workers:` argument. A `PARALLEL_WORKERS` in the project's `.treeline.yml` `env:`, or a line in the env file that gtl did not write, wins and is left alone. `gtl env --json` lists the key in `treeline_managed` only when gtl wrote it, `gtl config get test.parallel_workers` prints the resolved value and its source, and `gtl doctor` shows the cap the current worktree gets. With `off`, a value gtl wrote is removed.
- **Releasing a worktree always drops its test databases.** A test database never holds anything worth keeping, so every release that retires an allocation (`gtl release`, `--project`/`--all`, `--archive`, `gtl prune` including `--stale` and `--merged`, and `gtl release start`/`resume`) drops the test databases recorded for it under `database.extra` (keys `test` or ending in `_test`) and their parallel worker copies, `<name>_N` (Rails 8.1) and `<name>-N` (Rails 7.2, 8.0), found by listing the server. `--drop-db` keeps governing the development database and the other extras. A live worktree's database or a worker copy of one, the template, and the main checkout's allocation are never touched, and a database with open connections is skipped, never forced. Only a name the project's naming scheme gives that worktree alone is dropped (never a shared test name, the worktree's own development database or a main-checkout name), and none that could also be another existing worktree's development database. Postgres is never asked for a password, and a server that does not answer is given up on. A drop that fails never fails the release: plain release warns, `--archive` adds a `database_not_dropped` warning, and a checked release prints `gtl: release note: test_databases: <count> not dropped` with its JSON unchanged. `--dry-run` and the prompt list what will be dropped.
- **`gtl db prune` lists test databases left behind by worktrees that are gone**, with their size and a total, and drops them with `--apply` after a confirmation (`--yes` when there is no terminal). A database is listed only if its name follows the project's naming scheme for a worktree's test database (`database.name` and its test extra, plus an optional `_N`/`-N`) and no current git worktree or allocation owns that worktree name. No reading of a listed name may belong to a current worktree, as a test or as a development database. A name that could also be the development database of a worktree that is gone is listed apart as ambiguous and dropped only with `--include-ambiguous`. The main checkout's databases and the template are never listed, nothing is forced, a project whose worktrees gtl cannot list is skipped and named and keeps its databases off the list, and `--project` with an unknown project is an error. `gtl doctor` shows the count and points at it.

- **`gtl new` branches from `merge_target` when no `worktree_base` is set.** Repos set up by `gtl init` or `gtl clone` only write `merge_target`, so new worktrees branched from whatever branch was checked out (or `main`). Resolution order is now: `--base` flag → `worktree_base` → `merge_target` → current branch → `main`. An explicit `worktree_base` still wins.

## [0.62.0]

- **`gtl release PATH --archive` removes a whole worktree and can always be run again.** It stops the worktree's server, runs `pre_release`, deletes the folder, drops its databases (closing their connections), removes its hosts entry and its registration, runs `post_release` in the primary clone, and prints one JSON object. Everything that can refuse does so before anything is touched. After that nothing holds the worktree: a failed hook, database or hosts entry is a warning, and a run that was killed at any point is finished by running the command again. Missing config, worktrees gtl never registered, older registrations and unfinished `gtl release start` operations are no reason to refuse; unfinished operations for the path are removed with the registration. The existing flags, `gtl release inspect`/`start`/`status`/`resume` and their output are unchanged.
- **Archiving never deletes work nobody agreed to lose.** Uncommitted and new files, files Git was told to ignore changes in (`assume-unchanged`, `skip-worktree`), an interrupted rebase or merge, changes and unpushed commits in submodules, and commits that no branch, tag or remote reaches refuse the archive. The refusal carries a fingerprint of the content, and only `--discard` with that fingerprint deletes it. The folder is moved aside and checked once more right before it is deleted; if it changed it is put back. `--check` answers without changing anything. Ignored files are deleted, but repositories among them are looked at: changes, stashes and unpushed commits in a clone are work like any other, and a linked worktree of any repository refuses the archive. Clean checkouts that package managers leave, such as SwiftPM's and Mix's, do not.
- **`gtl prune` keeps worktrees on a disk that is not mounted.** An unmounted disk looked like a deleted worktree, so its allocation was lost. The registration now records where the disk is mounted when it is not the home disk, and older registrations count as away under `/Volumes`, `/media`, `/run/media` and `/mnt` while nothing is mounted there. `gtl prune` names what it keeps on stderr, and `gtl registry validate` no longer calls those worktrees missing. The same holds for the pruning `gtl setup` and the doctor fix do.
- **`gtl prune` follows worktrees moved with `git worktree move`.** Their allocation was dropped, and with it the ports and databases they still used. It now points at the new folder. A server that was started in the old folder is stopped, because it can no longer be reached.
- **`gtl start` works again after a restart or a crash.** For worktrees made with `gtl new`, gtl kept the record of the running server in `/tmp` and refused every later start with `runtime ownership is unknown` once that record was gone, or said the server was never stopped. A start now only asks whether something is still running: the old supervisor, the server it started, or anything on the worktree's port. If not, it starts, also after a `pre_start` hook that failed. A socket left by a dead supervisor no longer blocks a start because another process got its number.
- **A start that is refused says what is in the way.** It names the process and the command that ends it. gtl stops nothing by itself here, and never starts a second server next to one that still runs. Tracked worktrees now get this check of the port on every start.
- **`gtl stop` and `gtl stop --kill` succeed when the server is already dead**, and `gtl restart` says that it is not running, instead of `runtime ownership is unknown`.
- **`gtl nuke` and `gtl stop --kill` no longer kill a process that only got a dead supervisor's number.** They trusted the pid files a crash leaves behind. Now the process must have been running when the file was written; otherwise it is left alone, named on stderr, and only the leftover files are removed.

## [0.61.2]

- **A hosts file gtl cannot edit no longer stops a checked release.** `gtl release start`/`resume` never ask for a password, so on a machine using `gtl serve hosts sync` they refused at preflight with `privilege_required`. The worktree's line in the managed block of `/etc/hosts` is now left in place and the release goes on, as it does when the block is malformed, unreadable or lists unknown names. One stderr line says so: `gtl: release note: hosts_privilege: <text>`, or `managed_hosts`. The next successful `gtl serve hosts sync` drops the line, now also when no routes are left. Only a hosts write that began and whose result is unknown still stops a release. The refusal reasons `hosts_privilege` and `managed_hosts` are no longer printed.
- **A release that did nothing no longer blocks the next one.** An operation refused before its first phase kept its worktree reserved, so every new release was refused with `reservation_refused`. A new `gtl release inspect`/`start`, or a plain `gtl release` of a tracked worktree, now replaces an operation whose phases are all pending or blocked; `start` prints `gtl: release note: superseded`. The replaced operation is removed, so resuming it answers `not_found`. An operation with a completed, started or uncertain phase still refuses. The registry format is unchanged.
- **`gtl registry forget` and `gtl prune` no longer stop at a release that did nothing.** One allocation held by such an operation made `forget` refuse and failed the whole prune for every other allocation, also once its directory was gone. Both now drop the allocation together with the operation. An allocation held by an operation that may have had an effect stays: `forget` refuses and names the operation, and `prune` (with `--stale` or `--merged` too), `gtl registry repair` and the doctor fix skip it, name it on stderr and go on with the others.
- **Other projects' databases no longer stop a checked release.** A release dropping two or more databases lists the server to find parallel-test shards, and refused with `database_plan` when any database on that server had a name gtl would not create, such as one with a hyphen, or when there were more than 4096. Those databases were never candidates and are now ignored.
- **`reservation_refused` names the operation that holds the worktree**, on stderr: `gtl: release refused: reservation_held: <text> <operation-id>`. The code and the JSON are unchanged.
- **A schema-2 registry whose allocations carry enrollment fields is readable again.** Every command that read the registry strictly, including `gtl status --json --read-only` and every command that writes, refused such a file with `runtime bindings require schema 4` or `enrollment identities require schema 3`. No gtl writes `allocation_generation` or `runtime_binding` below schema 3, so neither who wrote them nor their content can be trusted. They are now ignored when read, and the allocations are treated as ordinary legacy allocations whose runtime ownership is unknown. A tracked release therefore never skips the supervisor stop on an unverified `never_started` claim: `gtl release` takes the compatibility path, which stops the worktree's supervisor, and `gtl release inspect` refuses with `runtime_binding_unavailable`, so no checked release can start. Reads still write nothing. The next write migrates the file the way it migrates any schema-2 file: schema 3 with new enrollment identities, and every allocation, port and database kept. A schema-2 file with release operations, a schema-3 file with runtime bindings, and a schema-4 file with missing or invalid bindings are still refused.

## [0.61.1]

- **Checked releases drop databases for projects that name no database coordinates.** Since 0.59.2, `gtl release start`/`resume` with database cleanup refused at preflight unless `.treeline.yml` set all of `database.host`, `database.port` and `database.user`, so most projects could not archive a worktree that held a PostgreSQL database. An unset coordinate is now bound to the value setup used when it created the database: libpq's defaults for the PostgreSQL client gtl runs, made explicit as the `/tmp` socket directory, port 5432 and the current user. Those values are stated only for macOS clients from Postgres.app, Homebrew and the EDB installer; other builds (Linux distributions, Nix) move the socket directory, so they still need the coordinates in config. Any `PG*` environment variable other than `PGPASSWORD` and `PGPASSFILE` still refuses the drop, as before. A config that sets all three behaves as before, and the stored database revision is unchanged, so an operation blocked by the old rule completes with `gtl release resume <operation-id>`; no config change is needed. The refusal is still recorded on the next phase (often `pre_release_hook`, `blocked`/`failed`) although no hook ran.
- **Release refusals say why.** When the preflight refuses, `gtl release start` and `resume` print one stderr line, `gtl: release refused: <reason>: <text>`, with a stable reason such as `database_unbound`, `pg_environment`, `config_changed`, `hooks_changed`, `target_changed`, `managed_hosts`, `hosts_privilege` or `supervisor`. The text never includes paths, hosts, users or environment values. JSON on stdout is unchanged.
- **`gtl release inspect --drop-db` refuses a database that start would refuse**, before the caller reserves anything. It exits with the existing `config_unavailable` refusal and prints the reason line; inspect still starts no process and writes nothing.
- **The CLI builds with Go 1.26.12 and `golang.org/x/net` 0.64.0**, which carry fixes for `net/http` vulnerabilities reported by govulncheck.

## [0.61.0]

- **A project can declare its Redis strategy.** `redis.strategy` in `.treeline.yml` (`database` or `prefixed`) overrides the user config's `redis.strategy` for that project's worktrees. The user config is a machine-wide default and cannot know which apps honor a key prefix: an app that reads only `{redis_url}` — Sidekiq, which has no key namespace — shares DB 0 with every other worktree under `prefixed`, and one worktree's worker runs another's jobs. Such a project now declares `redis: {strategy: database}` and is isolated on every machine. **Upgrade:** `redis` was not a project key before and was ignored with a warning; any key under it other than `strategy`, or any value other than `database` or `prefixed`, is now a config error, so a misspelling cannot fall back to the default. A project that declares `database` cannot use `{redis_prefix}` in `env`, where it would always be empty.
- **A project's existing worktrees move onto their own Redis DB.** Setup reuses an allocation's stored Redis choice, so a declaration alone would only reach worktrees created after it. A worktree whose `.treeline.yml` declares `database` and that holds no DB is moved onto one at its next `gtl setup` or `gtl reallocate --apply`; its ports and databases are kept, the env file is rewritten, and setup (and the MCP `setup` result, as `redis_moved`, or `redis_would_move` on a dry run) says to restart the dev server. `gtl switch` runs the same step; `gtl start`, `gtl restart` and `gtl refresh` do not. The declaration is read from the worktree's own branch. If setup fails after the move, the DB stays reserved for the worktree and the next setup or env sync writes its `REDIS_URL`. When the pool is full that setup fails with the pool-exhausted error, as `gtl new` does. Changing the user config's strategy still applies only to new worktrees, and reuse never takes a DB away. Main worktrees keep DB 0.
- **`gtl status` reports the Redis pool whenever any worktree holds a DB**, not only when the user strategy is `database`, so projects that declare it are counted and shared DBs are flagged. The pool-exhausted error no longer prints credentials from `redis.url`, and suggests releasing worktrees rather than a user setting when the project declares the strategy.

## [0.58.3]

- **Template database updates no longer pull into the primary checkout.** Both `gtl db template update` and `database.sync_on_create` use a temporary detached checkout of the remote merge target and bind migration env variables to the root template. Existing branches and worktree databases stay unchanged. Git 2.29+ is required. Migration dependencies must be available or prepared by `commands.migrate`; normal setup commands and hooks do not run.
- **Template migration targeting is explicit.** An env mapping using a primary database token is required for manual updates and strict setup. Automatic sync warns and skips the refresh when that mapping is missing, preserving creation from the existing template. Unbound database URLs in common dotenv files and implicit auxiliary URL targets are rejected. Ordinary inherited settings are preserved, configuration failures show actionable hints, and cancellation gives the entire migration process group a bounded graceful shutdown.

- **Privileged router installation uses captured, validated content.** CA trust, hosts updates, and firewall/daemon installation stage files in private root-owned directories after authorization. Linux forwarding selects system executables, failed firewall loads stop installation, and macOS daemon directories remain readable for health checks.
- **Managed project paths stay within their roots.** Env files, seed files, and configured copies reject absolute paths, parent traversal, and escaping symlinks. Rooted file operations protect setup, refresh, and CLI/MCP env reads; database source names and dump directories receive additional validation.
- **Destructive actions and credentials are handled more safely.** Port cleanup requires an explicit yes. Database overwrite/drop prompts identify connection targets, and status/error output redacts Redis and PostgreSQL URL credentials. Provisioning rejects removal-style package operands and aborts installs that would remove an existing package.
- **Local HTTPS authority and development exposure are restricted.** Router domains must be localhost or a valid narrow DNS suffix. Existing CA roots must match the expected constraints and private key and contain no subject alternative names; failed old-CA removal stops rotation. Generated Vite and Django commands bind to loopback, and backend status pages no longer load third-party JavaScript.
- **Status checks avoid repeated work.** Relationship probes are bounded and registry reads reuse a snapshot. The CLI uses Go 1.26.9 security fixes. GitHub CI and E2E tests run on Linux; macOS testing stays local, with release signing and notarization retained.

## [0.58.2]

- **Database pulls and refreshes protect the template.** `gtl db pull` and `gtl db refresh` refuse the main worktree, including older allocations without a main-worktree flag, and any target matching the configured template. `--force` cannot bypass this guard; use `gtl db template update` to refresh the clone source.
- **Deferred worktree setup respects existing Git hooks.** `gtl new --no-setup` defers setup even when an older installed checkout hook invokes `gtl setup`, and leaves an existing worktree's allocation untouched.
- **Config loading avoids destructive false renames.** Unreadable or invalid project config no longer triggers project-drift handling. The legacy `setup_commands` migration leaves unsupported list layouts unchanged instead of stripping their header.
- **Router aliases are validated and escaped.** Alias names must be plain DNS labels, are normalized to lowercase for routing, and are HTML-escaped in status and not-found pages. Linux CA installation and removal pass literal arguments to privileged commands instead of interpolating paths into a shell.
- **Tunnel logs and database-source errors handle sensitive output more safely.** Tunnel daemon logs live beside the private socket and refuse symlink targets. Failed Fly environment resolution redacts command output that may contain credentials.
- **Dashboard clicks select the rendered worktree.** Mouse selection accounts for project-header rows and scrolling. Linux verification now checks real certificate trust before installation, after installation, and after removal; the Docker harness includes its required tools and reaps child processes, and the supervisor shutdown test waits for readiness before sending SIGHUP.

## [0.58.1]

- **Credential files and retained database exports stay private.** Managed env files are written at `0600`, including tightening older files during sync; an already-private file with unchanged content is left untouched. Configured file copies preserve source permissions, including private keys and executables. Database dump directories use `0700`, staging files are uniquely named and private before `pg_dump` starts writing, and a failed pull preserves the previous sample. Retained dumps, generated restore lists, and manifests use `0600`.
- **Supervisor commands validate private per-user state before sending runtime configuration.** Sockets, PID files, locks, and hook state now live in an owned private directory under `/tmp`; unsafe ownership, permissions, and symlink targets are refused. Worktree aliases resolve to the same new supervisor socket. **Upgrade:** stop older supervisors with `gtl stop --kill` from the original launch directory path, including any symlink alias, then run `gtl start`. Ctrl+C in the original terminal also works. Older sockets receive only a validated shutdown request, never environment values.
- **Server lifecycle commands keep the correct process and environment.** A stopped supervisor resumes in its original terminal, concurrent starts run one hook pair, and a fresh `gtl start --await` returns after readiness with a controllable background supervisor and private logs. Failed or interrupted startup cleans up its process. CLI and MCP runtime changes consistently replace managed environment values, remove stale managed keys, and refresh allocated ports.
- **Previews and database operations preserve existing work.** Preview paths avoid setup side effects, SQLite clones include committed WAL data, failed provisioning cleans up newly created resources, and managed env updates retain user-owned values. MCP worktree operations use the requested repository context.
- **Shared HTTPS requests and source installation behave consistently.** Forwarding preserves the original HTTPS scheme. The documented `go install github.com/git-treeline/cli/cmd/git-treeline@latest` entry point installs `git-treeline`; `make install` also creates the `gtl` alias. CI now verifies source installation alongside race tests, formatting, lint, vulnerability checks, and builds.

## [0.58.0]

- **`gtl update` self-updates through the channel that installed it, and gtl now mentions when a newer release exists.** Updating meant remembering which install channel — Homebrew, `go install`, or a release binary — put this particular binary on this machine, and running that channel's upgrade by hand. `gtl update` detects the channel from the binary's location: a Cellar path runs `brew update` then `brew upgrade git-treeline` (the formula's post-install hook restarts the router as usual), a GOBIN/GOPATH location re-runs `go install github.com/git-treeline/cli@latest`, and a release binary can't be detected, so it prints the per-channel instructions instead of guessing. Before upgrading it checks the newest published release: an up-to-date install exits with "already on the latest version" without invoking the package manager, an outdated one shows exactly which versions it's moving between, and an offline machine gets a warning and the upgrade anyway rather than a hard failure. Afterwards it re-runs the binary at its stable path and refuses to claim success when the upgrade ran but an older binary still shadows it in `$PATH` — that failure names the path and points at `which -a gtl`. `--check` (and `--json` for scripts) reports current and latest versions without installing anything. Separately, normal commands now end with a one-line notice when a newer release exists. The check never blocks a command: it reads a 24-hour on-disk cache in-band and refreshes it in the background, so the notice appears on the run after a check completes. It prints only to a terminal — piped and scripted output is untouched — stays quiet for dev builds and on failing commands, and `GTL_NO_UPDATE_NOTIFY=1` suppresses it entirely.
- **A router that only answers through the 443 forward no longer reads as dead.** macOS Tahoe 26.6.2 (25G83, observed 2026-08-28) has been seen dropping most direct loopback SYNs to a port that is an lo0 `rdr` target — connections to `127.0.0.1:3001` hang in SYN_RCVD while the translated `:443` traffic reaches the very same listener normally, so every `https://*.prt.dev` URL works while the port the liveness probe dials is blackholed. The probe concluded the router was down, doctor prescribed a restart that could never help, and `gtl serve install`/`restart` hard-failed bounce verification against a router that was serving the whole time. When the direct probe fails and port forwarding is configured, the probe now retries through `127.0.0.1:443` and requires the router's own health contract in the reply — an `ok` body, not merely something answering, so a stray dev server squatting on 443 can't vouch for a dead router. A router alive via the forward passes bounce verification, and doctor reports the true state: serving, with the OS packet filter dropping the direct port. The `router_port` check gained the matching discrimination — a timed-out dial with our PID still on the socket is pf interference only when the forward answers; when it doesn't, that same signature is a wedged router, and the check says so and prescribes the restart that actually fixes it. Linux is unaffected by the macOS fault but shares the code, so its diagnostics say "firewall" rather than handing out `pfctl` commands.

## [0.57.0]

- **Databases are addressable by name instead of position.** `.treeline.yml`'s `database.extra` was a positional list whose first entry surfaced as the env token `{database_2}` — nothing in the file said what that database was, or that `{database}` was the rendered result of the `pattern` field above it. `extra` now also accepts a map of `name: pattern` entries, each minting a `{database.extra.<key>}` token, and the primary answers to `{database.name}`; the rule the spellings encode is that a dotted token is a path to a field in this file while a bare token is minted by treeline. To make that path real, `database.pattern` is renamed to `database.name` by an idempotent in-place migration in the style of `default_branch` → `merge_target`. Validation rejects references a site cannot resolve — extras render independently against the primary, so an extra may reference only `{database.name}`, and a chained or unknown dotted token is a config error naming the offending path instead of a silently mangled database name. Named extras allocate, track, drop, and drift exactly like positional ones, serializing into the registry's ordered `databases` array sorted by key after the primary, alongside a new `database_extra` map so tokens resolve from a registry entry alone. Nothing existing breaks: list-form configs render byte-identical env output, `{database}` and `{database_N}` remain permanent aliases with no deprecation warnings, and the legacy registry fields are still written. The one compatibility caveat is the key rename itself — once a config is migrated to `database.name` on disk, a pre-0.57 binary reading the same worktree no longer recognizes the key and falls back to the default `{template}_{worktree}` pattern, so mixed-version teams with custom patterns should upgrade together.

## [0.56.2]

- **Orphaned `git` probes from a force-killed `gtl status` are cleaned up instead of piling up.** Bounding status in 0.56.1 stopped it stalling and made it reap its own children on `SIGINT`/`SIGTERM`, but a caller that force-kills with `SIGKILL` gives a process no chance to clean up, and macOS has no way to tie a child's lifetime to its parent. Ten polls killed mid-probe left ten orphaned `git` processes — the process storm the bounding work set out to prevent, made rarer rather than impossible. Since a process can't clean up after its own `SIGKILL`, the next run does it: each run records the process groups it spawns and a later run reaps whatever a dead predecessor left behind, so orphans are bounded to a single generation instead of accumulating. The same ten-poll run now holds flat at one, and drops to none after any poll that completes. This also covers a caller that kills the whole process group, which 0.56.1 had started escaping by giving each probe a group of its own. Reaping is deliberately conservative: a recorded group is killed only once its process is confirmed to be the one recorded, by start time, so a recycled pid is left alone. Normal operation is unchanged — a clean run records nothing to reap, and you'll only see a one-line note on the rare occasion a previous run's leftovers are cleared.
- **A corrupt pid file can no longer turn a cleanup into a session kill.** `gtl nuke` and the server lifecycle read pids from files and signal the process group they name. `kill(-1, …)` is not "the group led by 1" — it means every process belonging to the user — so a pid file containing `1`, through corruption or a truncated write, would have killed everything the user owns rather than one stray dev server. Signalling now refuses pids whose negation has a special meaning to the kernel (`0`, our own group; `1`, the whole session). Nothing legitimate ever passed those values, so no normal cleanup path changes.

## [0.56.1]

- **`gtl status` is bounded, and no longer strands `git` processes when a caller gives up.** Status fanned out `git rev-parse` and `git remote get-url` across every worktree with no deadline and waited on all of them, then probed each supervisor socket sequentially with a 30-second timeout, so one worktree on a hung network mount or holding a stale `index.lock` stalled the whole command indefinitely. Anything polling status — an agent, a dashboard — then timed out and killed `gtl`, whose `git` children were orphaned rather than dying with it, and every later poll stacked more of them into a process storm. Each git probe now runs under its own 3-second deadline, supervisor probes run concurrently at 2 seconds, port checks joined the same concurrent pass, and the command as a whole is capped at 10 seconds; branch write-backs take a single registry lock instead of one per worktree. `SIGINT`/`SIGTERM` cancel the in-flight probes and kill their process groups, so a caller that gives up takes the children with it instead of leaving them for the next poll. A caller that sends a bare `SIGKILL` can still orphan an in-flight `git` — macOS offers no way to bind a child's lifetime to its parent — but status now finishes well inside any reasonable poll timeout, so it shouldn't come to that.
- **The template database is never dropped as a side effect.** On the main worktree the registry's primary database *is* the template — the clone source every future worktree needs — and a worktree naming pattern could resolve to it too, so `gtl release` and `gtl prune --drop-db` could destroy it and leave every subsequent `gtl new` unable to clone. Drops now skip any target that is the worktree's configured `database.template`, printing a notice instead, mirroring the rule `gtl setup`'s rename path already applied. The main repo's registry entry records `main_worktree` at allocation time, so a template renamed in config afterwards stays protected; on SQLite, where identity is (directory, name), the name match only protects the main worktree's entry, so a per-worktree clone that happens to share the template's file name still drops correctly. An unparseable `.treeline.yml` now refuses the drop rather than degrading to "no template configured", `gtl db reset` refuses when the target is the clone source, and setup's drift resolution no longer offers to drop or rename a protected template. Deliberate removal is still available through `gtl db drop` and `gtl db template`; auxiliary databases, which frameworks can rebuild, drop as before.

## [0.56.0]

- **Auxiliary per-worktree databases via `database.extra`.** Rails-style projects need more than one database per worktree — a test DB, plus the `_0..N` shards `rails test:parallel` derives from it — and until now those were bolted on with env templating and shell hooks: unnamed, untracked, and orphaned on release. `.treeline.yml`'s `database:` block gains an `extra:` list of naming patterns (`{template}` `{worktree}` `{project}` tokens, plus `{database}` for the primary's final name). Treeline allocates and tracks the names in the registry alongside the primary, exposes them as positional `{database_N}` env tokens mirroring `{port_N}` (`{database_1}` is the primary), and drops them on `release`/`prune --drop-db` — including the parallel-test shards, discovered by listing the configured server. Treeline never *creates* extras; frameworks do (`rails db:prepare`). Cleanup is deliberately guarded: drops run against the project's configured database host/port instead of psql's default server, names still tracked by live registry entries are never dropped (keyed by the symlink-resolved worktree paths the registry stores), the primary only ever drops by exact name, and release confirmations disclose the full database list before asking. Project-rename and drift cleanup carry extras along — renamed with the primary when they share the old prefix, dropped otherwise — instead of orphaning them. Existing configs are untouched, and registry entries keep the legacy `database` field so older gtl binaries sharing a registry keep working.
- **`{router_url}` in generated env files is branch-aware again.** The allocation-to-interpolation map dropped the branch, so `gtl setup` wrote the shared project URL (e.g. `https://myapp.localhost`) into env files instead of the documented worktree-specific URL (`https://myapp-feature.localhost`). From Zach Sents (@zachsents) — thanks!
- **Go 1.26.6.** Picks up the six Go stdlib security fixes (net/http, encoding/asn1, x/net/idna et al.) published against 1.26.5.

## [0.55.0]

- **TLS proxies now negotiate HTTP/2.** Both the router (`gtl serve`) and the single-port `gtl proxy` wrapped their listener with `tls.NewListener` before calling `Server.Serve`, which bypasses `net/http`'s HTTPS protocol setup — ALPN never advertised `h2`, so browsers silently downgraded every HTTPS request to HTTP/1.1. Both paths now hand the listener to `Server.ServeTLS`, so Go configures ALPN and HTTP/2 automatically. Backends are unchanged (still proxied over HTTP/1.1), and websockets are unaffected — browsers open those on their own HTTP/1.1 connection. First outside contribution, from Zach Sents (@zachsents) — thanks!

## [0.54.2]

- **Port-443 forwarding now survives macOS updates.** macOS updates restore `/etc/pf.conf` to the stock file, silently deleting the treeline rdr-anchor/load lines — the boot daemon then reloaded a ruleset with no 443 redirect, and `gtl serve reload-pf` re-applied the gutted file, reporting success while port 443 stayed dead. The daemon's bare `pfctl -ef` is replaced by a root-owned repair script that re-inserts the missing lines (validated with `pfctl -n` before swapping), runs at boot, and — via `WatchPaths` on `/etc/pf.conf` — re-fires the moment anything rewrites the file, so an OS update triggers its own repair. `reload-pf` runs the same script, `serve status`/`serve restart` call out the reverted state explicitly instead of a bare "not configured", and `gtl serve install` upgrades outdated daemons.

## [0.54.1]

- **`gtl db template` pulls with `--ff-only` and explains divergence instead of merging through it.** The template refresh ran a bare `git pull` in the main repo, so a local `main` that had diverged from origin could produce a surprise merge (or a merge-conflict prompt) inside a repo the user wasn't working in. The pull is now fast-forward-only, and when it can't fast-forward the error says the branch has diverged and shows the exact reset command if origin is the source of truth.

## [0.54.0]

- **`--no-setup` on `gtl new`, `gtl claim`, and `gtl review` creates the worktree and stops there.** For handing a worktree off to a human or a follow-up step that will run its own setup, `--no-setup` skips the whole provisioning pass — port/database allocation, env-file writing, and `commands.setup` — leaving just the checked-out worktree plus a reminder to run `gtl setup` later. Because nothing is allocated, `--start` and `--open` (both of which need a port) are now an explicit flag conflict with `--no-setup` rather than a silent no-op.
- **Branch lookup no longer matches a prefix of another checked-out branch.** `FindWorktreeForBranch` compared the porcelain `branch refs/heads/<name>` line by prefix, so asking for `feature/foo` could resolve to a worktree checked out on `feature/foo-bar`. The `new`/`claim`/`review` "already checked out" resume path then adopted the wrong worktree and could fast-forward the wrong branch; matching is now exact.

## [0.52.1]

- **Postgres client tools now resolve when gtl runs under the Treeline mac app's stripped `$PATH`.** gtl forks `psql`/`pg_dump`/`pg_restore`/`createdb`/`dropdb` by bare name, which fails under the launchd-default PATH (`/usr/bin:/bin:/usr/sbin:/sbin`) a GUI-launched app passes to its children — a DB-backed `gtl setup` or `db reset` died with `exec: "psql": executable file not found in $PATH` even with Postgres installed. Binary resolution now falls back to well-known macOS install locations (Postgres.app's active version, Homebrew including keg-only libpq on both architectures, the EnterpriseDB installer) when `$PATH` misses. `$PATH` stays authoritative, so terminal behavior is unchanged, and if nothing resolves the original "not found" error is preserved. This is the binary-lookup sibling of the earlier ConnArgs fix that made the pg *connection* GUI-app-safe.

## [0.52.0]

- **`gtl claim <branch>` makes "check out a branch at its freshest remote state" a single, idempotent command.** Fetches the branch from origin, then either fast-forwards an existing worktree for it or adopts it into a new one (same DWIM-tracking + setup path `gtl new` uses for an existing branch) and fast-forwards that. Re-running against an already-claimed branch just pulls the latest — safe to call repeatedly, e.g. from an orchestrator handing off a branch to a human. If the branch has diverged from origin, `claim` warns and leaves the worktree untouched rather than failing or resetting; the worktree existing is the claim, resolving the divergence is on you. Unlike `gtl new`, `claim` never creates a new branch (`--base` doesn't apply) and only supports `--path`. Its stdout carries only the worktree path (script-friendly: `wt=$(gtl claim my-branch)`); all progress goes to stderr — new shared plumbing (`runSetupWithRollback`, and an `io.Writer`-aware `ensureWorktreeAllocation`) now routes `gtl new`/`gtl review`'s setup output the same way they always printed (stdout), so this is additive, not a behavior change for them.
- **`gtl where` resolves slashed branch names correctly.** A branch whose name itself contains a `/` (e.g. `feature/foo`, `impl/717f7b0e`) was misread as `project/branch` and reported not found. Resolution now tries the whole argument as a branch in the current project first, then the documented `project/branch` disambiguation — but only when that project actually has that branch — then the whole argument across all projects. When the current project's literally-named branch shadows a valid `project/branch` reading, a stderr note points out the other interpretation.
- **Supervised stop reliably removes the child pgid sidecar.** A guard added with the terminal-reconnect fix meant a normal `stop` left the sidecar file behind, so a later force-kill could aim at a recycled process group. The stop path now removes it once the child has actually exited; a child that survives SIGKILL keeps it, since the pgid is still needed. (Also in this release: the reconnect fix itself — reconnecting to a running supervisor after terminal loss no longer hangs, and a shutdown wait that times out auto-falls-back to force-kill.)

## [0.51.0]

- **`gtl serve install` and `gtl serve restart` no longer report failure on healthy routers.** Two structural fixes to the service lifecycle (macOS + Linux). Install now compares the rendered service definition against what's on disk: when unchanged (the Homebrew-upgrade case) it restarts via `kickstart`/`systemctl restart` instead of `bootout`+`bootstrap`, sidestepping launchd's asynchronous deregistration race that produced false `exit status 5` failures. When the definition did change, the reload waits for launchd to actually drop the old registration (polling, not fixed sleeps) before bootstrapping, and bootstrap failures now carry launchd's reason string instead of a bare exit code. Success everywhere — install, restart, and doctor's auto-fix — is now gated on the router answering health checks, not merely its process starting, with the deadline sized to real TLS/route-hydration startup (30s interactive, 10s under `--if-installed` so the Homebrew hook still fails fast).

## [0.50.0]

- **`worktree_base` config field sets the default base branch for `gtl new`.** Repos whose start-from branch differs from their merge-into branch (e.g. `develop` vs `main`) can now declare `worktree_base: develop` in `.treeline.yml` and skip `--base` on every `gtl new`. Resolution order: `--base` flag → `worktree_base` config → current branch → `main`. Distinct from `merge_target`, which controls what `gtl prune --merged` checks against.

## [0.49.0]

- **`pre_release`/`post_release` hooks now fire on every release path.** Previously only `gtl release <path>` ran them; `gtl release --project`, `gtl release --all`, and `gtl prune --merged` skipped hooks entirely, so teardown tasks declared in `.treeline.yml` silently didn't run. Batch paths now run both hooks per worktree, before any destructive step and after teardown respectively. A failing `pre_release` hook skips only that worktree's release (with a warning) instead of blocking the rest of the batch; `post_release` failures warn, matching single-release semantics. Under `--force`, a `pre_release` failure warns and the release proceeds anyway (on all paths, single included) — hooks stay best-effort on the aggressive/non-interactive paths so a broken script can't hold resources hostage.

## [0.48.0]

Follow-up hardening from the post-remediation deep audit:

- **Data safety.** Hand-editing `project:` in `.treeline.yml` and re-running `gtl setup` in the main repo no longer drops the template database (the registry entry's database *is* the template there); the entry is kept and `gtl rename` is suggested instead. Editor configuration now refuses to rewrite a `.vscode/settings.json` it cannot parse (VS Code JSONC with comments) instead of silently replacing the user's settings with gtl's three keys.
- **Allocation.** Main-repo allocation now runs inside the same locked registry transaction as worktree allocation, closing the remaining window where two concurrent setups could pick the same port block. Registry writes fsync before the atomic rename, refuse to rewrite a registry created by a newer gtl (preventing silent field loss on downgrade), and path matching canonicalizes consistently — including deleted directories under symlinked parents (macOS `/var`), so `gtl release` after `rm -rf` works.
- **Supervisor.** The control-socket protocol reads requests and replies in full (client half-close + read-to-EOF) instead of fixed-size buffers — an `update-env` payload over 4KB previously truncated an env value mid-string and restarted the child with the corrupted value; long `get-command` replies no longer produce false "commands.start has changed" warnings. A `start` arriving while a stop is mid-flight now answers "stop in progress — retry" instead of a false "ok". `gtl start`'s stale-pidfile recovery verifies the recorded PID actually owns the port before offering to kill it (PID reuse could previously target an unrelated process).
- **Tunnels.** The tunnel daemon rebuilds its cloudflared ingress from live registration state instead of caller snapshots, so two branches registering at the same moment can no longer drop one hostname from the tunnel.
- **Router.** `X-Forwarded-For` now carries the client IP without the port.
- **Internals.** Process discovery/kill logic (lsof parse, TERM→KILL escalation, port-free polling) consolidated into `internal/process`; the doctor diagnosis engine (request-flow walk, auto-fix planner, port-config classifier) extracted to `internal/doctor`; one fsync'd atomic-write helper in `internal/platform` replaces three copies; `gtl new`/`gtl review` share their resume/`--open`/`--start` paths; `gtl release`/`gtl prune --merged` share one teardown tail. The e2e lifecycle test now also drives `gtl doctor --json` against the running binary.

Audit remediation across the CLI. Grouped by area:

- **Diagnostics (`gtl doctor` / `gtl serve`).** The router liveness probe now uses the scheme the router actually serves (HTTPS when the CA is installed) instead of always probing HTTP, so a healthy TLS router is no longer reported as failing; a non-2xx/3xx health response is a warning, not "ok". `doctor` takes a single health snapshot per run (sections can no longer contradict each other), separates machine health from project health, and distinguishes an external firewall/VPN-killswitch blocking loopback `:443` from a real pf/iptables problem (with a loopback canary). `gtl serve restart` verifies the router answers before reporting success. New `gtl serve logs` tails the router log; `/_treeline/health` can return a JSON snapshot (version, uptime, routes, last refresh) while keeping the plain-text default.
- **Data safety.** `db drop`/`db reset`/`db restore` now confirm (with `--force` and `--dry-run`); default `prune` confirms and its `--force` works; `release` fails loudly instead of printing success after a failed release; an unparseable `.treeline.yml` is a hard error instead of silently falling back to defaults (which could drop a database); a corrupt `config.json` is never overwritten with defaults; config/env/`.treeline.yml` writes are atomic (temp+rename); the env seed no longer clobbers manual edits on re-runs.
- **Runtime reliability.** The supervisor persists its child's process-group id so a force-kill reaps the orphaned dev server instead of leaving it holding the port; a restart/start race that could spawn a duplicate child is fixed; reuse no longer mistakes the worktree's own running server for a squatter; a failed `gtl new` rolls back the worktree it created. Postgres template clones are serialized across processes.
- **Allocation.** Port and Redis-DB selection is now a single locked transaction, so concurrent `gtl new`/`gtl review` can't collide on the same port block or Redis database.
- **Security.** The local CA carries X.509 name constraints (limited to localhost + the configured domain), so a stolen CA key can't mint browser-trusted certs for arbitrary sites; reflected input in the 404 page is escaped; the cert cache is bounded (LRU); `X-Gtl-Hops` is normalized; router/share servers have idle timeouts; share-token comparison is constant-time.
- **Linux parity.** Browser CA trust via NSS (`certutil`), boot-time iptables persistence, sudo-aware port-forward detection with a 443-dial fallback, a working `reload-pf`, idempotent install / bounded uninstall, nftables support, hosts-drift handling, journalctl hints, and a graceful port-URL fallback when the 443 redirect can't be confirmed.
- **New commands.** `gtl nuke` (machine-wide recovery for wedged ports/supervisors), `gtl list --json` (scriptable worktree list), `gtl serve logs`.
- **UX & consistency.** Shell completion now works for the `gtl` command name (previously only `git-treeline`), with dynamic completion added for `where`/`resolve`/`link`/`relate`/`reallocate`/`registry forget`; `init` wires terminal stdio to the editor; `tunnel remove` confirms and aborts cleanly; drift prompts go to stderr and default to no; the `#N` PR form is documented and completes; `registry validate` gains `--json`.
- **TUI.** The dashboard release confirm acts on the worktree captured when opened (not whatever the cursor moved to), poll failures keep the last-known-good snapshot instead of blanking, release resolves the running binary path, and truncation is rune-aware.

## [0.44.0]

- **Durable cross-worktree relationships: `gtl relate` / `gtl unrelate`, plus a `related[]` surface in `gtl status --json`.** Worktrees can now be linked by a persistent edge keyed on repo identity + branch (`owner/name` from the `origin` remote, never the on-disk path), so a relationship survives archiving and recreating either worktree. `gtl relate <target> [--from <ref>] [--type <type>]` creates a symmetric, idempotent edge — `<target>`/`--from` accept `owner/name#branch`, a worktree path, or a bare branch resolved against the current repo; `gtl unrelate` removes it; `gtl related` lists the current worktree's links. Each worktree in `gtl status --json` gains a `repo` field and a `related[]` array whose entries resolve to the live worktree `path` (or `null` when not checked out, flagged `dangling`), tagged `source: "edge"` for runtime links (carrying `createdAt`) or `source: "config"` for structural siblings declared via a new `related_repos` key in `.treeline.yml`. Edges live in the registry, which migrates from schema v1 to v2 automatically on first write — no wipe or manual step. This is the storage/read/write surface for Treeline's Related pane and agent-context injection; the CLI owns edges and resolution, Treeline owns the UI and MCP injection.

## [0.43.18]

- **Redis database allocation is now capacity-aware and fails loud when exhausted.** The `database` isolation strategy previously hardcoded Redis's stock 16-database limit and, once all slots were taken, silently reused db1 — so worktrees beyond the 15th collided onto a shared database with no error or warning, cross-contaminating background jobs (e.g. Sidekiq). The slot count now comes from a new `redis.databases` config key (default 16); to grow the pool, raise `databases` in `redis.conf`, restart Redis, then `gtl config set redis.databases <N>`. When every slot is in use, `gtl new` now fails with an actionable error instead of colliding, and `gtl status` reports Redis pool usage and flags any databases already shared by more than one worktree.

## [0.43.17]

- **`gtl rename` now reads `.treeline.yml` from the current worktree instead of the main repo.** Running `gtl rename` from a linked worktree would fail with "no .treeline.yml found" when the main repo's branch didn't have the file. The fix mirrors the `db template update` fix from v0.43.16 — config is now loaded from the current worktree root via `DetectRepoRoot`, while `DetectMainRepo` is still used for registry lookups and the stale-name fallback.

## [0.43.16]

- **`gtl db template update` now reads `.treeline.yml` from the current worktree instead of the main repo.** Since `.treeline.yml` is branch-specific, the main repo's branch often didn't have `commands.migrate` configured yet — causing a spurious "No migrate command configured" error even when the worktree's config had the command set. The fix reads config from the worktree (matching how `gtl setup` already works) while still running the git pull and migration against the main repo.

## [0.43.15]

- **`gtl start`'s port-process detection now correctly restricts `lsof` to TCP listeners.** The previous `lsof -ti :PORT` matched any file whose local or foreign port equaled the number — including established outbound connections — so an unrelated process with a matching remote port could be incorrectly identified and killed. The call is now scoped to `tcp:PORT -sTCP:LISTEN`, matching only processes actively listening on that TCP port.

## [0.43.14]

- **`gtl start` uses `lsof` to identify and offer to kill unidentified processes blocking the allocated port.** Previously, when a process was occupying the port but had no `tmp/pids/server.pid` to attribute it, `gtl start` refused and required manual intervention. Now it finds the blocking listener's PID via `lsof`, shows the process name, and prompts to kill it before starting.
- **`gtl stop --kill` now escapes the stuck-supervisor state when the socket is unresponsive.** The supervisor writes its PID to a `.pid` file alongside its socket on startup. When `stop --kill` times out waiting for a response (e.g. the supervisor accepted the connection but is hung in shutdown), it falls back to reading that PID file, SIGKILLs the process directly, and cleans up the socket and PID files — printing "Supervisor force-killed (was unresponsive)" rather than leaving the user permanently blocked.

## [0.43.13]

- **`gtl start` is more resilient to orphaned server processes and dead terminals.** The supervisor now handles SIGHUP for graceful shutdown, so it exits cleanly when Conductor or any terminal emulator closes its window rather than surviving as an unresponsive zombie that blocks all subsequent `gtl start`/`gtl stop` commands. A write deadline on socket responses prevents a hung client from holding the supervisor's internal lock indefinitely. When a supervisor is alive but its server is stopped (original terminal gone after an app restart), `gtl start` now kills the orphaned supervisor and starts fresh in the current terminal so output appears where you're looking. A port pre-flight check detects when a previous server escaped cleanup and is still occupying the allocated port — it identifies the process via `tmp/pids/server.pid`, confirms it's the culprit, and prompts to kill it before startup rather than letting `bin/dev` fail with a cryptic framework error.

## [0.43.12]

- **`gtl rename` now fixes stale worktree configs when the main repo was already renamed.** When a project is renamed in the main repo and a linked worktree's branch predates the rename, running `gtl rename <new-name>` from that worktree would find the main repo already correct and exit with "Nothing to do" — leaving the worktree's `.treeline.yml` untouched, causing `gtl setup` and `gtl install` to keep failing with the invalid-name validation error. Now when the main repo already has the target name, `rename` detects the stale worktree config and updates it.

## [0.43.11]

- **`gtl version --json` outputs structured CLI and router version info.** Returns `{"cli": "0.43.11", "router": "0.43.11"}` — or `"router": null` when no router is running. Designed as a clean, stable contract for tooling (e.g. GTLRuntimeInstaller) to read the running router version without scraping human-readable output.

## [0.43.10]

- **`gtl rename` is now safe when worktrees are on different branches.** Previously, rename tried to drop databases and reallocate all registered worktrees immediately, but those worktrees still had the old project name in their branch's `.treeline.yml`, causing every reallocation to fail. `gtl rename` now only updates `.treeline.yml` in the current branch and migrates user config keys, then lists the worktrees that need re-provisioning. Each worktree self-heals on the next `gtl setup` run after rebasing: setup detects the project name mismatch between its registry entry and `.treeline.yml`, drops the old database, releases the stale registry entry, and allocates fresh under the new name.

## [0.43.9]

- **`database.sources` now supports `via: heroku` and renames `via: url` to `via: env`.** `via: heroku` fetches the connection URL directly from a Heroku app's config vars (`heroku config:get DATABASE_URL -a <app>`) — no local env var needed, same zero-secrets-in-config philosophy as `via: fly`. `via: url` is removed; use `via: env` with `var: VAR_NAME` as the escape hatch for platforms without native support (1Password-injected env, bastion tunnels, Neon, RDS, etc.) — the config stores only the env var name, never the URL itself. `database.sources.<env>.var` is now the unified field name across all source types (previously `env:` for the url source, `var:` for fly).

## [0.43.8]

- **`gtl db pull <env>` / `gtl db refresh` pull a remote Postgres database into the worktree's database.** Configure `database.sources` in `.treeline.yml` (`via: fly` reads creds from a Fly app's environment via `fly ssh console -C printenv`, falling back to discrete `PG*` vars; `via: url` reads a `postgres://` URL from a local env var), then `gtl db pull production` dumps the remote with `pg_dump -Fc`, retains it under the worktree's `tmp/gtl-db/`, and restores it into the worktree database — handy for developing migrations against production-like data. `gtl db refresh` re-imports the retained sample with no network (defaulting to the most recently pulled env, or offering a numbered menu when several exist), the tight inner loop: build a migration, let it mangle the data, refresh back to the clean sample, retry. Dumps are written to a temp path and verified with `pg_restore -l` before being renamed into place or restored, so a partial or corrupt dump is never retained or restored over a live database; the destructive overwrite always prompts unless `--force`. `database.extensions.require`/`strip` pre-create or comment out extensions for cloud-only cases (e.g. `pgaudit`), and `--dry-run`/`--debug` print the resolved plan with passwords redacted. Direct-dial Postgres only (managed/Fly-hosted/Crunchy Bridge); the template database root is never touched, and the SQLite adapter is rejected with a clear message.

## [0.43.7]

- **`gtl setup` and `gtl install` can now resolve project-name drift without throwing away local data.** When `.treeline.yml` has been renamed but the registry still has the old project name, setup/install now offer a Resolve path that keeps the YAML name, resets the registry entry, and either renames, drops, or leaves the existing worktree database based on an explicit prompt. Database operations fail closed: invalid prompt input, adapter errors, existence-check failures, drop failures, and SQLite rename collisions preserve the registry entry so the user can retry safely.
- **`gtl serve install` is more tolerant of transient macOS launchd reload failures.** LaunchAgent bootstrap now retries the narrow `launchctl` exit-code-5 case after re-running bootout, which covers the common "just unloaded but launchd still thinks it is loaded" race without retrying unrelated failures.
- **Go toolchain bumped to 1.26.4** to pick up standard-library security fixes flagged by `govulncheck`.

## [0.43.6]

- **Native macOS apps (e.g. Treeline.app) no longer get a Postgres.app permission dialog when creating worktree databases.** When `gtl` is spawned from a native app rather than a shell, `psql`/`createdb`/`dropdb` fell back to Unix socket connections, and Postgres.app's bundle-authorization dialog fired because the connection was attributed to the parent app's process family. Adding `host: localhost` (or any explicit host) to the `database:` block in `.treeline.yml` now forces TCP connections instead — bypassing the socket authorization entirely. `database.port` and `database.user` are also supported for full connection control.

## [0.43.5]

- **`gtl release --remove-worktree` now works on unmanaged worktrees.** Previously, if a worktree was created outside of GTL (e.g. by Conductor's agent runner via `git worktree add` directly), `gtl release <path> --remove-worktree` would return "No allocation found" and do nothing — leaving the directory on disk and the entry in git's worktree list. Now, when `--remove-worktree` is passed and the path is a valid linked git worktree with no allocation record, GTL removes it via `git worktree remove`, warns about unpushed commits beforehand, and honors `--force` and `--dry-run`. Worktrees with an allocation record follow the existing path unchanged.

## [0.43.4]

- **`gtl start` can now claim a server running in another terminal.** Previously, running `gtl start` from a second terminal in the same worktree hard-errored with "Server is already running" and forced you to remember and run `gtl stop --kill` (or `gtl restart`) yourself. The supervisor was attached to whichever terminal first ran `gtl start`, and the new terminal had no way to take over. Now when the second `gtl start` detects a running supervisor, it prompts: **Stop it and start fresh in this terminal** (default — shuts down the old supervisor, waits up to 15s for it to fully exit, then starts a brand-new supervisor here so logs and Ctrl+C land in your current terminal), **Restart in place** (sends a restart over the socket; logs stay in the original terminal), or **Cancel**. The prompt only fires for human-interactive use — non-TTY callers (agents, MCP, piped stdin) and `--await` still get the legacy error/behavior, so scripts won't hang on a hidden prompt. "Stop and start fresh" is treated as a fresh start: `pre_start` hooks fire and `--with` is honored.

## [0.43.3]

- **macOS binaries are now signed and notarized.** `git-treeline` for `darwin/amd64` and `darwin/arm64` is signed with Product Matter LLC's Apple Developer ID Application certificate using the Hardened Runtime, then submitted to Apple's notary service so Gatekeeper accepts it without a warning when downloaded outside Homebrew. Linux builds are unchanged. The release workflow now runs on `macos-latest` so it can invoke `codesign` and `notarytool`; signing material lives in GitHub org-level secrets. No user-facing behavior changes — this is groundwork for the upcoming Treeline Mac and iOS apps, both of which will bundle their own version-pinned `gtl` and need the binary to satisfy macOS's signing requirements.

## [0.43.2]

- **Fixed `gtl tunnel setup` false-negative DNS verification.** Setup verified the new CNAME using `net.LookupHost`, which goes through the OS resolver. On macOS, `mDNSResponder` caches `NXDOMAIN` for several minutes, so any earlier lookup of `*.{domain}` (browser, shell completion, gtl's own setup flow) pinned the negative answer and a 10s wait couldn't outlast it. When the lookup failed, gtl printed `Your cloudflared credentials are for a different Cloudflare zone.` — a hard-coded guess with no evidence behind it, since `cloudflared tunnel route dns` calls the Cloudflare API directly and a wrong-zone cert fails there with a 403, not silently. Users got pushed into a re-auth loop they didn't need. The fix has three parts: (1) `VerifyDNS` now dials `1.1.1.1:53` directly via `net.Resolver{PreferGo: true}`, bypassing the OS cache; (2) `cloudflared`'s exit status is treated as the authoritative zone signal — the post-routing DNS check is now a propagation hint, not a hard gate; (3) the re-auth offer moved to where the actual evidence lives (a non-nil error from `RouteDNSWithCert` on the first attempt with the default cert), and the misleading "different zone" message is gone.

## [0.43.1]

- **`gtl serve install` now bundles the pf-reload LaunchDaemon into the same sudo session as the pf rules.** Previously the daemon install was a second `sudo` call (`InstallPfReloadDaemon`) and any failure — a lapsed sudo cache, a Touch ID timeout, a dismissed prompt — left `/Library/LaunchDaemons/dev.treeline.pfreload.plist` missing while everything else looked installed. The boot-time reloader never ran and the 443→router redirect dropped on every reboot. Now both pf rules and the daemon land in one atomic root operation, and the post-install completeness check (`routerInstallIssues`) treats a missing daemon as a hard failure with the same "HTTPS router install incomplete: missing pf reload daemon" message used for CA trust and router service. Existing installs missing the daemon get it auto-installed the next time `gtl serve install` runs (fixes [#51](https://github.com/git-treeline/cli/issues/51)).

## [0.43.0]

- **New `gtl tunnel reset` command** — clears gtl's tunnel state on this machine when something gets wedged. Removes tunnel configs from user config, deletes `~/.cloudflared/cert.pem`, per-domain `cert-*.pem` files, and credential JSONs for configured tunnels. Prints a summary, confirms once, and notes that Cloudflare-side tunnel definitions are not deleted (with the `cloudflared tunnel delete <name>` hint). `--yes`/`-y` skips the prompt for scripts. Designed for the case where someone authenticated with a Cloudflare account that lacks the right permissions and the broken cert.pem keeps getting reused by subsequent setup attempts.
- **`gtl tunnel setup` refuses to adopt a tunnel whose connector credentials aren't on this machine.** Previously, if you saw an existing tunnel in your Cloudflare account but didn't have its credentials JSON locally (because Cloudflare doesn't distribute those through the API — only the creator has them), `gtl tunnel setup` would save a config that physically couldn't run a connector, then every `gtl tunnel` would fail mysteriously. Now setup hard-fails with two actionable options: have the original creator share the credentials JSON securely (it contains an API token), or pick a different tunnel name to create your own.
- **Better cloudflared error surfacing.** The daemon used to close client connections the instant cloudflared exited, before its stderr buffer was drained — so users saw "Tunnel down: cloudflared exited unexpectedly" with none of cloudflared's actual error context (e.g. "Tunnel credentials file ... doesn't exist or is not a file"). The daemon now waits for stderr to fully drain (with a 2s safety timeout) before broadcasting `tunnel_down`, so cloudflared's death-rattle errors reach the user.
- **Pre-flight credentials check in `gtl tunnel`.** Before invoking the daemon, gtl now checks that the connector credentials JSON actually exists locally. If it's missing, gtl errors immediately with the exact path it was looking for and an explanation that Cloudflare account access doesn't include connector credentials.

## [0.42.1]

- **Fixed `gtl tunnel` breaking when cloudflared emits stderr warnings.** `TunnelExists` and `lookupTunnelID` parsed `cloudflared tunnel list -o json` using `exec.CombinedOutput()`, which merges stderr into stdout. When Cloudflare shipped a release that made local cloudflared versions stale, cloudflared started emitting an "outdated version" WRN line on every invocation — that line got spliced into the JSON, parsing failed, and every named tunnel reported "(not found)" even when it existed. Capturing stdout only fixes it; a regression test pins the failure shape so future refactors don't reintroduce it. Users seeing `Tunnel "X" not found` without this fix can work around it with `brew upgrade cloudflared` to silence the warning.
- **New `{tunnel_url}` interpolation token** — full per-worktree tunnel URL (e.g. `https://salt-feature.gtltunnel.dev`), analogous to `{router_url}`. Previously `env:` blocks had `{tunnel_host}` (bare domain) but had to compose the full URL by hand.
- **New `{router_host}` token; `{router_domain}` kept as a deprecated alias.** Aligns naming with `{tunnel_host}` so the bare-host token is `_host` everywhere. Existing templates using `{router_domain}` keep working.
- **Fixed `{tunnel_host}` not working outside the `env:` block.** It was being injected into allocations but never registered in the interpolation token map, so it resolved correctly in `env:` but appeared literal everywhere else `Interpolate` is called.

## [0.42.0]

- **State-aware status pages from the router.** Clicking the router URL printed by `gtl start` used to surface Go's bare `ReverseProxy` error string when the dev server wasn't ready yet — looked broken when it was just still booting. The router now wires a custom `ErrorHandler` that probes the allocated port and the worktree's supervisor socket, then serves one of four Tailwind-styled pages: **Starting** (supervisor + child up, port not yet listening — 2s meta-refresh, amber pulsing badge, elapsed counter), **Not started** (supervisor not running — 10s refresh, suggests `gtl start` with copy button), **Stopped** (supervisor up but child crashed/stopped — no auto-refresh, user must intervene), and **Unreachable** (port listening but connection dropped mid-request — 502, no refresh). Pages are dark-mode aware and HTML-escape the subdomain to prevent script injection via crafted Host headers.

## [0.41.1]

- **Restored the `git-treeline` Homebrew formula.** The repo rename from `git-treeline/git-treeline` to `git-treeline/cli` silently changed goreleaser's default `project_name` from `git-treeline` to `cli`, so v0.40.0 through v0.41.0 updated a new `cli.rb` formula in the tap and stopped updating the legacy `git-treeline.rb`. Anyone who installed via `brew install git-treeline/tap/git-treeline` was frozen at v0.39.2 because `brew upgrade` saw no changes. Pinning `project_name: git-treeline` in `.goreleaser.yml` reverts tarball names to `git-treeline_X_*` and resumes updates to `git-treeline.rb`; the orphaned `cli.rb` has been removed from the tap.

## [0.41.0]

- **Multiplexed `gtl tunnel` across repos sharing a named tunnel.** Two concurrent `gtl tunnel` invocations used to overwrite each other's `~/.cloudflared/gtl-<name>.yml` and spawn competing cloudflared connectors; with Cloudflare's edge load-balancing, each URL only worked roughly half the time. A new lazy-start daemon (`internal/tunneldaemon`) now owns one cloudflared per named tunnel and merges every active `gtl tunnel`'s hostname into a single multi-host ingress. The first invocation forks the hidden `gtl tunnel-daemon` helper; subsequent invocations register over a Unix socket and disconnect cleanly on Ctrl+C. The daemon idle-exits 5s after the last client leaves.
- **Cloudflared crashes surface to the CLI.** If cloudflared dies on its own — expired cert, auth failure, network blip — the daemon broadcasts `tunnel_down` and closes connected clients so `gtl tunnel` returns with an error instead of pretending the URL is still live.
- **Daemon socket is user-private.** Lives under `~/.cloudflared/` (mode 0700) and is created `0600` atomically via a scoped `umask` around `net.Listen`. No `/tmp` exposure and no TOCTOU window between bind and chmod.
- **Go toolchain bumped to 1.26.3** to pick up stdlib security fixes in `net`, `net/http`, and `net/http/httputil` flagged by govulncheck.

## [0.40.2]

- **`gtl rename <new-name>`** — renames a project across `.treeline.yml`, the registry, user-config keys (port reservations, editor themes/colors, including `project/branch` variants), drops the old worktree databases, and re-runs setup so each worktree comes back up under the new name with a freshly cloned DB. Project names must match `[a-zA-Z_][a-zA-Z0-9_]*` (same rule as Postgres identifiers); the command suggests a sanitized form when given an invalid name.
- **`gtl init` derives the project name from `git remote get-url origin`** (basename, `.git` stripped) instead of the directory name or the Rails `application.rb` module — repo name is stable across rebrands and matches what the team calls the project. Result is sanitized to a valid identifier so a `fitter-app` repo lands as `fitter_app` in `.treeline.yml`.
- **Fixed dashed project / template names breaking Postgres clones.** A dash in `project:` or `database.template:` flowed through `{project}`/`{template}` substitution and produced identifiers Postgres rejects (`createdb: ERROR: syntax error at or near "-"`). `buildDatabaseName` now sanitizes the full post-substitution result, and `setup` validates `project` and `database.template` at config load with a `gtl rename <suggested>` hint when invalid.
- **`gtl init` warns when `config/database.yml` has a non-identifier database name** instead of silently dropping the value, so the misconfiguration is visible at init time.

## [0.40.1]

- **pf rules now survive a reboot.** `gtl serve install` ships a small LaunchDaemon at `/Library/LaunchDaemons/dev.treeline.pfreload.plist` that re-runs `pfctl -ef /etc/pf.conf` at boot. Apple's own pf service loads the rules but does NOT enable pf — without our daemon, the redirect from :443 to the router silently broke after every reboot until the user manually ran `sudo pfctl -ef`. The daemon invokes Apple's signed `/sbin/pfctl` directly (no Treeline binary in the boot path → no notarization or code-signing concerns). `gtl serve uninstall` removes it cleanly.
- **`gtl doctor` warns when the boot-time pf reloader is missing**, so users upgrading from v0.40.0 see exactly what to run (`gtl serve install`) to get the new daemon.
- **`gtl serve restart --if-installed`** — tooling-friendly variant that no-ops with exit 0 when the router service has not been installed for the current user.
- **Brew `post_install` auto-bounces the router on `brew upgrade`.** Wired via the `.goreleaser.yml` `brews.post_install` directive: after the new binary lands at `/opt/homebrew/bin/gtl`, brew runs `gtl serve restart --if-installed`. Users who installed serve get the new code running immediately; first-time installers stay quiet (the `--if-installed` no-op).
- **`gtl serve status` uses the same kernel-aware port-forwarding check as the doctor.** Previously it read `pf.conf` on disk and lied "active" while pf was actually disabled — the bug that masked the post-reboot outage. Distinguishes "we read pf state and it's disabled" from "we couldn't read pf state without sudo," so we never silently report a false "pf disabled" alarm on macOS Sequoia.

## [0.40.0]

- **Doctor & serve overhaul** — fixes a stack of issues exposed when a hard reboot dropped pf rules and a `brew upgrade` left the router running an older build. Most-impactful changes:

  - **`gtl serve restart`** — fast bounce of the router service via `launchctl kickstart -k` (or `systemctl --user restart` on Linux). No sudo, no plist rewrite, no pf reload. Replaces the silent `launchctl unload`/`load` pair that previously no-op'd on modern macOS, which is the cause of "I ran `gtl serve install` and nothing changed" reports.
  - **`gtl serve reload-pf`** — targeted `pfctl` reload for when only the port-forwarding rules dropped (after a reboot), without paying the cost of a full `gtl serve install`.
  - **`gtl doctor` actually verifies things.** Now compares the listener PID to `launchctl print`'s registered PID instead of substring-matching the process name (the legitimate `git-treeline` router was getting flagged as "rogue" because that string doesn't contain `gtl`). Adds a real HTTP liveness probe to `/_treeline/health` so a deadlocked router isn't reported as healthy. Reads pf state from the kernel (`pfctl -s nat`) instead of trusting `pf.conf` on disk — fixes `Port forwarding: active` lying when rules weren't loaded.
  - **Doctor: Request flow** — new section that walks the chain a worktree URL takes (app port → router → router_responding → pf → CA) and surfaces the FIRST failure as the actionable diagnosis. The other sections stay for detail; you no longer have to guess which one is the cause.
  - **Doctor: app-not-listening surfaces `commands.start`** as the fix instead of just printing "not listening".
  - **`gtl doctor --fix`** auto-runs the remediations the doctor was already printing as `fix:` hints (router restart, pf reload, registry prune for orphaned entries).
  - **`gtl reallocate`** — bulk re-runs setup. Modes: explicit paths, `--from <dir>` (scans Conductor-style layouts), `--all-registry` (every entry whose dir still exists). Defaults to dry-run.
  - **`gtl registry validate` / `repair` / `forget`** — read-only audit of the registry, safe automatic repair (pruning orphans, with a backup), and a single-entry removal for tooling integrations.
  - **`gtl prune --stale` no longer deletes Conductor workspaces.** The previous implementation cross-referenced `git worktree list` of the CWD as the only ground truth — Conductor uses standalone clones, not worktrees of a parent repo, so they all looked stale and got nuked. Now `--stale` distinguishes worktrees (`.git` is a file) from clones (`.git` is a directory) and only applies the worktree-list check to actual worktrees. When the worktree query fails, defaults to keep — never prune on a transient git error.
  - **Stale-router warning on every `gtl <cmd>`** — when the running router's version disagrees with the CLI binary, every command prints a single yellow line pointing at `gtl serve restart`. Suppressed for self-repairing commands (`install`, `serve …`) and via `GTL_NO_STALE_WARN=1`.

## [0.39.4]

- **`review.skip_switch_confirm` user config** — when `gtl review <PR>` is invoked from inside another worktree it prompts to confirm switching the current worktree to the PR branch. Setting `review.skip_switch_confirm: true` (e.g. `gtl config set review.skip_switch_confirm true`) bypasses the prompt for users who always want to switch. Default remains `false`, so the existing interactive flow is unchanged.

## [0.39.3]

- **Module path renamed** to `github.com/git-treeline/cli` (was `github.com/git-treeline/git-treeline`). The GitHub repo was renamed to `cli` to reflect that this is the CLI for the broader git-treeline project. End users see no change — `git-treeline` and `gtl` binaries, the Homebrew formula name, and all behavior are unchanged. `go install` users should switch to the new path; GitHub redirects handle the old path for now.

## [0.39.2]

- **`gtl install` auto-refreshes a stale router service** — after `brew upgrade`, launchd and systemd keep the long-lived router process running the previous binary, so `gtl install` would print "HTTPS router: already running" while the running process was actually the old version (or, worse, mapped to a deleted Cellar path). `gtl install` now detects this — when the plist/unit's binary path is missing on disk, or when the running router's recorded version differs from the CLI — and bounces the service in place. No sudo required, since only the launchd plist / systemd unit is rewritten. The Linux install path also now restarts the unit after `enable --now` so binary upgrades actually take effect.

## [0.39.0]

- **`gtl install` command** — single command to set up git-treeline for a project and machine. Creates `.treeline.yml` if missing, creates user config, installs the post-checkout hook, allocates ports, and optionally enables the local HTTPS router (prompted with a docs link). Safe to run on first clone or any time after — every step is idempotent. Replaces the fragmented `gtl init` → `gtl setup` onboarding flow and works for both first-project setup and later joiners.
- **Core worktree commands no longer require HTTPS router** — previously `gtl setup`, `gtl new`, `gtl clone`, and `gtl review` would hard-fail if `gtl serve install` hadn't been run. Now they print a warning and proceed, so developers can use localhost-only workflows without the HTTPS stack. The warning points to `gtl install` or `gtl serve install`.
- **Explicit router intent** — `router.mode` now records whether HTTPS routing should be prompted, disabled, or repaired automatically. `warnings.router: false` still suppresses reminders, but no longer changes env interpolation or disables router URLs by itself.
- **Cleaner start URLs** — `gtl start` now prints the localhost URL alongside the router URL and no longer prints the tunnel command hint in start output. Use `gtl routes` or `gtl tunnel` when you need tunnel URLs.

## [0.38.1]

- **`gtl serve alias` auto-detects port** — running `gtl serve alias <name>` from a worktree directory now looks up the allocated port automatically. If the allocation has multiple ports, an interactive selector is shown. Explicit `gtl serve alias <name> <port>` still works as before.

## [0.38.0]

- **Project name drift detection** — `gtl start`, `gtl setup`, and `gtl env sync` now detect when the `project` field in `.treeline.yml` doesn't match the registry allocation. On drift, the user is prompted to revert `.treeline.yml` to the registry name (default: yes). Declining aborts with a hint to release all worktrees first, then re-setup. `gtl doctor` reports drift diagnostically (text and `--json`).
- **Worktree-aware `review` and `new`** — `gtl review` from inside a worktree now prompts to switch the current worktree to the PR branch instead of blocking. `gtl new` from a worktree warns about the target path and asks for confirmation; `--force`/`-f` skips the prompt. The old `worktreeGuard` hard error is removed.
- **TUI dashboard expansion** — the interactive dashboard now shows router URLs, tunnel URLs, and supports env sync, worktree creation, and release actions directly from the TUI.
- **`gtl stop --kill`** — shuts down the supervisor entirely instead of keeping it alive for resume. Also exposed as `kill: true` in the MCP `stop` tool.
- **Fix WebSocket forwarding** — the router and proxy now forward the original `Host` as `X-Forwarded-Host` instead of rewriting `Host`, fixing WebSocket upgrades and static asset serving behind the HTTPS router.
- **`{tunnel_host}` env token** — the `env:` block now supports `{tunnel_host}`, which resolves to the bare tunnel domain (e.g. `gtltunnel.dev`). Use it for cookie domains, CORS wildcard patterns, or any config that needs the tunnel base domain without the project-branch subdomain.
- **Cleaner CLI errors** — domain and state errors no longer print the full usage block. Only flag/argument errors show usage.
- **Fix router service surviving Homebrew upgrades** — `gtl serve install` now stores the stable symlink path (e.g. `/opt/homebrew/bin/gtl`) in the launchd plist instead of the versioned Cellar path. Previously, `brew upgrade` would remove the old version directory and break the router on reboot. The health check binary comparison also resolves symlinks before comparing.

## [0.37.0]

- **`gtl routes` command** — shows routing URLs for the current worktree. Prints the HTTPS router URL (or localhost fallback) for every allocated port, plus tunnel URL when configured. Supports `--json` for scripting and MCP consumption.
- **MCP write operations** — the MCP server now supports `setup`, `new`, `link`, `unlink`, `config_set`, and `env_sync` tools. Read tools expanded with `resolve`, `env`, `where`, and `routes`. Tool descriptions improved for AI agent consumption.
- **Shared `proxy.BuildRouterURL`** — router URL construction extracted from three call sites into a single testable function. Eliminates duplication across `open`, `resolve`, `routes`, and MCP tools.
- **`internal/envparse` package** — env file parsing extracted from `cmd/env.go` into a shared package with its own test suite. Used by both the CLI and MCP tools.
- **Hardened test coverage** — added tests for database adapters (PostgreSQL, SQLite), service health checks, setup orchestration, worktree operations, tunnel cert management, doctor checks, release safety, and framework detection. +3,500 lines of test code.

## [0.36.0]

- **Start hooks** — `.treeline.yml` now supports named hooks with `pre_start` and `post_stop` commands, activated via `gtl start --with <name>`. Hooks with `auto: true` run on every fresh `gtl start` without needing `--with`. Both `pre_start` and `post_stop` accept a single string or an array of strings for multi-step hooks. Hooks are for quick environment setup/teardown (registering aliases, seeding data, setting debug flags), not for managing long-running processes. `pre_start` hooks abort on failure. `post_stop` hooks run in reverse order on supervisor exit (Ctrl+C) and log errors without blocking. Hooks support `{port}` interpolation and are not re-fired on `gtl restart` or resume.

## [0.35.6]

- **Fix pfctl reload on reinstall** — `gtl serve install` no longer fails with "pfctl reload failed: exit status 1" when pf is already enabled. The reload now separates `-f` (load rules) from `-e` (enable pf) so the "pf already enabled" exit code doesn't abort the install.

## [0.35.5]

- **Router version mismatch warning** — after upgrading the CLI, `gtl serve status` and `gtl start` now warn if the running router is an older version and prompt to run `gtl serve install`. The router records its version on startup; the CLI compares on each invocation.
- **`gtl serve install` is now an upgrade command** — running `install` when a router is already running restarts it with the new binary. No need to `uninstall` first. All fix hints throughout the CLI now recommend `gtl serve install` instead of `uninstall && install`.
- **Hot-reload user aliases** — `gtl serve alias` changes are now picked up by the running router within 5 seconds. Previously the router used a stale in-memory config and required a full reinstall to see new aliases.

## [0.35.4]

- **Set `X-Forwarded-Proto` and `X-Forwarded-For` on proxied requests** — the `gtl serve` router and `gtl proxy` now set standard forwarding headers when proxying to backends. Fixes CSRF origin mismatches in Rails and other frameworks that compare the `Origin` header against `request.base_url` — previously the backend saw `http://` while the browser sent `https://`.

## [0.35.2]

- **`{router_url}` and `{router_domain}` env tokens** — the `env:` block in `.treeline.yml` now supports `{router_url}` (e.g. `https://salt-feature.prt.dev`) and `{router_domain}` (e.g. `prt.dev`). Use `{router_domain}` for composable values like Rails `config.hosts << ".{router_domain}"` or cookie domains. Use `localhost:{port}` for your app's canonical host — see README for guidance.

## [0.35.1]

- **Fix pfctl anchor install ordering** — `gtl serve install` wrote the pf anchor file *after* the `pfctl -n` dry-run validation, so the dry-run failed with "No such file or directory" and the entire install was skipped. The anchor is now written before validation.

## [0.35.0]

- **Complete worktree config loading** — all commands now load `.treeline.yml` from the worktree you're in: `gtl open`, `gtl tunnel`, `gtl db`, `gtl release`, `gtl refresh`, plus `--start` in `gtl new`/`gtl review`. Branch-specific config overrides work everywhere. Commands that create worktrees (`gtl new`, `gtl review`) read from the main repo before creation, then switch to the new worktree's config for setup and `--start`.
- **Env sync on `gtl start`** — fresh `gtl start` (no supervisor running) now re-reads `env:` from `.treeline.yml` and updates the env file (e.g. `.env.local`) before starting the server. Editor settings are also synced. No more stale env files after editing `.treeline.yml`.
- **Env sync on `gtl restart`** — `gtl restart` syncs the env file and pushes updated environment variables to the supervisor's in-memory env map before restarting. Both the env file and the child process env are up to date.
- **Stale command detection** — `gtl restart` now warns if `commands.start` in `.treeline.yml` differs from what the supervisor is running, with a hint to Ctrl+C and `gtl start` fresh.
- **`gtl env sync` command** — new subcommand that re-syncs the env file and editor settings from `.treeline.yml` without starting a server. For users who start their server outside of `gtl`.
- **`gtl env show` subcommand** — `gtl env` is now a parent command. The previous `gtl env` behavior is available as `gtl env show` (or just `gtl env` with no subcommand, which defaults to show). `gtl env --json` and `gtl env --template` continue to work.
- **`gtl worktree` command** — prints the worktree path for the current directory. Useful for scripting and agent tooling.
- **Default domain `prt.dev` for new installs** — new installs default to `prt.dev` instead of `localhost`. Existing installs are not affected — the CLI detects pre-existing configs and preserves `localhost`. `gtl serve install` now persists `router.domain` to `config.json`. See `docs/DOMAIN_MIGRATION.md` for details.
- **pfctl anchor recreation fix** — `gtl serve install` now checks that the pf anchor file exists, not just the pf.conf marker. Fixes "port forwarding skipped" errors after running `gtl serve uninstall` then `gtl serve install`.
- **`gtl refresh` uses worktree `port_count`** — `gtl refresh` detection now reads `port_count` from the worktree's `.treeline.yml` instead of the main repo's. Branch-specific port count changes are now detected correctly.

## [0.33.0]

- **`gtl worktrees`** — interactive TUI picker for worktrees, grouped by project. Arrow keys to navigate, Enter to print path. Alias: `gtl wt`.
- **`gtl where <branch>`** — print the path to a worktree by branch name. Searches across all projects in the registry. Use `project/branch` to disambiguate when multiple projects have the same branch.
- **Zero-config worktrees** — `gtl new` now works without a `.treeline.yml`. Detects the framework; if it's a server framework (Rails, Node, etc.), prompts to run init. For non-server projects (Go CLI, Rust library), creates a plain worktree with no allocation.
- **Branch protection** — `gtl release` warns if the worktree has unpushed commits before releasing, reducing accidental data loss.
- **Dynamic resolve links** — `gtl link` and `gtl unlink` now immediately regenerate the env file and restart the supervised server. Previously, links only updated the registry — the env file stayed stale until a manual `gtl refresh` or restart. The `--restart` flag is deprecated (restart is now automatic).
- **Safari warnings configurable** — removed Safari/hosts sync warnings from `gtl new`/`gtl setup` output (noise for non-Safari users). Warnings still appear in `gtl serve status`. Disable entirely with `gtl config set warnings.safari false`.
- **Editor title URL tokens** — `editor.title` template now supports `{url}` (e.g., `http://localhost:3010`) and `{router_url}` (e.g., `https://salt-feature.localhost`).

## [0.32.0]

- **Multi-domain tunnel support**— `gtl tunnel setup` now supports multiple Cloudflare domains. When the requested domain differs from your current credentials, gtl prompts to authenticate with the correct zone and stores per-domain certificates (`cert-{domain}.pem`). DNS routing uses `--origincert` to target the correct zone. After routing, gtl verifies the DNS record was created in the intended zone; if not, it provides clear manual CNAME instructions with the tunnel UUID.
- **Worktree removal safety** — `gtl release --remove-worktree` and `gtl prune --remove-worktree` now detect if you're inside the worktree being removed. Warns about directory invalidation, prompts for confirmation, and prints `cd` instructions for your terminal. IDE users are advised to close/switch workspaces.

## [0.31.0]

- **Port preservation** — default `port.base` changed from 3000 to 3002; default `port.increment` changed from 10 to 2. Common framework ports (3000, 4000, 5000, 8000, 8080, etc.) are now skipped by the allocator, keeping them free for the proxy to claim for origin-preserving routing. Third-party services (OAuth, Mapbox, Stripe) whitelisted for `localhost:3000` now work transparently across branches.
- **Router port conflict detection** — the allocator hard-fails if `port.base` equals `router.port`, preventing silent conflicts where worktree allocations block the proxy listener.
- **Port config warnings** — `gtl doctor` and `gtl init` warn when `port.base` is a common framework default or conflicts with the router port, with fix commands and a link to docs.
- **File permission hardening** — the config directory is created with mode `0700` (owner-only) and tightened on every CLI invocation. `config.json` and `registry.json` are written with mode `0600`. Lock files changed from `0644` to `0600`. Prevents other users on shared machines from reading credentials or manipulating the registry that drives proxy routing.
- **`gtl start` port wiring warning** — warns at start time (not just doctor/setup) when the start command is missing `{port}` for frameworks that ignore the `PORT` env var (Vite, Next.js, Django).
- **Resumable `gtl review` / `gtl new`** — when the branch already has a worktree, both commands now run setup if no allocation exists, print allocation info, and respect `--open`/`--start` flags instead of printing a dead-end message.

## [0.30.0]

- **Configurable worktree path** — set `worktree.path` in user config to control where `gtl new` and `gtl review` create worktrees. Template supports `{project}` and `{branch}` interpolation. Example: `"worktree": {"path": ".worktrees/{branch}"}` creates worktrees inside the repo instead of as siblings. Relative paths resolve from the repo root; absolute paths are used as-is. Default behavior (sibling directories) is unchanged.
- **Automatic `.gitignore` protection** — when worktree paths resolve inside the repo root, Treeline verifies the directory is gitignored before creating the worktree. If not, it appends the pattern to `.gitignore` automatically. Prevents accidentally committing worktree contents. Sibling paths (the default layout) skip this check.
- **Hop-counted loop detection** — the HTTPS router replaces the binary `X-Gtl-Proxy` header with a counted `X-Gtl-Hops` header, allowing up to 5 legitimate proxy hops before returning 508. Fixes false positives in multi-service setups where requests pass through the router more than once.
- **DNS label truncation** — route keys for long project/branch combinations are truncated to 63 characters (the DNS label limit) with a deterministic hash suffix, preventing routing failures for long branch names.
- **HTML error pages** — the router's 404 (route not found) and 508 (loop detected) responses are now styled HTML pages with dark mode support, available route listings, and framework-specific fix suggestions.
- **Atomic registry writes** — `registry.json` is now written via temp file + rename, preventing corruption from interrupted writes. Corrupt JSON is detected and reported as an error instead of being silently replaced.
- **CA auto-renewal** — `gtl serve install` and `EnsureCA` now regenerate the local CA certificate when it's within 7 days of expiry, preventing surprise HTTPS failures.
- **Browser blocked port avoidance** — the port allocator now skips ports on the WHATWG "bad port" list (e.g. 6000, 6665–6669) that browsers silently refuse to connect to.
- **Stale supervisor detection** — `gtl start` detects when a supervisor socket already exists and reports the conflict instead of silently failing.
- **Security hardening** — privileged operations (`pfctl`, `iptables`, `cp`) now use full binary paths to prevent PATH injection in sudo contexts. `SECURITY.md` rewritten to document the trust model and privileged operations.
- **Structured CLI errors** — all user-facing errors now use a `CliError` type with message, remediation hint, and optional docs link. Centralized formatting in the root command ensures consistent output across every command.
- **Config validation** — `WarnUnknownKeys` detects unrecognized keys in both user config and `.treeline.yml`, with Levenshtein-distance "did you mean?" suggestions for likely typos.
- **Guard tests** — static analysis tests using `go/parser` enforce architectural rules: no `os.Exit` in `internal/` or `cmd/RunE`, no `fmt.Print` in `internal/`. Catches violations at test time.
- **Git exec abstraction** — `gitRun`, `gitOutput`, `gitCheck` helpers in `internal/worktree` replace scattered `exec.Command("git", ...)` calls with consistent error handling.
- **Framework-aware port interpolation** — `{port}`, `{port_2}`, `{port_3}` tokens in start commands resolve to the allocated port block, supporting multi-port frameworks out of the box.
- **Alias routing** — the HTTPS router accepts alias sources for non-registry routes (e.g. Redis UI, Mailhog). Registry routes override aliases on collision.
- **`/etc/hosts` sync** — `gtl serve hosts sync` writes entries for all active routes to `/etc/hosts`, enabling Safari compatibility (Safari doesn't resolve `*.localhost` to loopback).
- **Configurable router domain** — `router.domain` in user config changes the base domain from `localhost` to a custom value (e.g. `dev.local`).
- **macOS CI** — platform-specific packages (proxy, service, supervisor) now run on macOS in CI.

## [0.29.0]

- **`gtl dashboard`** — interactive TUI for monitoring and managing all worktrees in real time. Two-panel layout with project-grouped worktree list and live detail view. Keyboard-driven: start/stop/restart supervisors, open in browser, release worktrees with confirmation, filter search, and help overlay. Mouse support included. Accessible via `gtl dashboard`, `gtl dash`, or `gtl ui`. Built on Bubble Tea v2.

## [0.28.1]

- **`gtl tunnel remove <name>`** — remove a named tunnel from local config. If the removed tunnel was the default and other tunnels remain, another is promoted automatically. If it was the last tunnel, gtl falls back to quick tunnels (random URLs). Does not delete the Cloudflare tunnel itself.

## [0.28.0]

- **`gtl env`** — print the current worktree's environment. Default output shows every key from the env file, with Treeline-managed keys annotated `[treeline]`. `--json` for structured output. `--template` shows unresolved interpolation tokens instead of final values.
- **Port conflict detection on reuse** — `gtl setup` now checks `IsPortFree` when reusing an existing allocation. If any port is occupied (e.g. another process grabbed it since last allocation), Treeline automatically re-allocates to a free block, updates the registry, and prints a warning. Treeline never hands back a port it cannot actually use.
- **Shell completions** — `gtl completion bash|zsh|fish|powershell` outputs completion scripts. Homebrew installs completions automatically. Dynamic completions added for `gtl config get/set` (common config keys) and `gtl status --project` (project names).
- **`gtl start --await`** — blocks until the server is accepting TCP connections on its allocated port, then exits 0. Designed for agents and CI scripts that need to wait for readiness before hitting the server. `--await-timeout` sets the deadline in seconds (default 60). Works on both fresh start and resume (when the supervisor is already running).
- **`gtl open`** — opens the current worktree in the browser. Prefers `https://{project}-{branch}.localhost` when `gtl serve` is running; falls back to `http://localhost:{port}`. Always opens the primary port.
- **`gtl clone`** — clone a repo and set up Treeline in one step. Passes all flags through to `git clone`, detects the framework, generates `.treeline.yml` if absent, and runs `gtl setup`. Deliberately does not auto-start — cloning a foreign repo and running arbitrary shell commands is a trust boundary.
- **Lifecycle hooks** — `.treeline.yml` now supports `pre_setup`, `post_setup`, `pre_release`, and `post_release` hooks. Pre-hooks abort the operation on failure; post-hooks warn and continue. Hook ordering: allocate → env → DB → `pre_setup` → `commands.setup` → editor → `post_setup`. Release: confirm → `pre_release` → free/drop → `post_release`.
- **`gtl resolve`** — look up another worktree's URL by project name. Uses same-branch matching by default: if your frontend and API repos both have `feature-auth` checked out, `{resolve:api}` in an env template resolves to `http://127.0.0.1:{api-port}` automatically. Override with `gtl resolve api staging` or `{resolve:api/staging}` in templates. Supports `--json` for scripting.
- **`gtl link` / `gtl unlink`** — runtime resolve overrides stored in the registry. `gtl link api staging` redirects all `{resolve:api}` lookups to the `staging` branch instead of the same-branch default. Survives restarts and `gtl refresh`. Visible in `gtl status` and `gtl doctor`. Use `--restart` to bounce the supervised server after linking. `gtl unlink api` reverts to the default.
- **`{resolve:project}` interpolation** — new env template token. Resolved at setup time using the registry. Supports `{resolve:project}` (same-branch default) and `{resolve:project/branch}` (explicit branch). Fails setup with a clear error if the target is not allocated.
- **Links visibility** — `gtl status` and `gtl doctor` now display active link overrides for each worktree.

## [0.27.0]

- **`gtl share`** — private branch sharing via token-gated URLs. Creates a Cloudflare tunnel fronted by an auth proxy: the recipient opens the link, gets a session cookie, and sees clean URLs from there. Tokens are ephemeral — new token and tunnel hostname on every run, everything destroyed on Ctrl+C. Uses your configured domain when a named tunnel is available; falls back to `*.trycloudflare.com` otherwise.
- **`gtl share --tailscale`** — alternative Tailscale Serve backend for tailnet-only sharing. No tokens needed — Tailscale handles identity-based auth with WireGuard encryption. Only people on your tailnet can reach the URL. Detects Tailscale from PATH or the macOS app bundle. Mutually exclusive with `--tunnel`.
- **Multi-tunnel config** — store multiple named tunnel configurations with a default, like rbenv. `gtl tunnel setup` now adds to your tunnel list; `gtl tunnel default <name>` switches the active config. Both `gtl tunnel` and `gtl share` accept `--tunnel <name>` to override the default. Old single-tunnel configs (`tunnel.name`/`tunnel.domain`) are auto-migrated.

## [0.26.0]

- **`--json` everywhere** — `gtl doctor`, `gtl port`, and `gtl db name` now accept `--json` for structured output. `gtl status --json` auto-probes port listening and supervisor state without requiring `--check`.
- **`gtl new` shows serve URL** — after creating a worktree, `gtl new` prints the HTTPS router URL when `gtl serve` is running, matching the behavior of `gtl setup`.
- **Tunnel host hints** — `gtl tunnel` detects the project framework and prints the exact config change needed to whitelist the tunnel domain. Covers Rails (`config.hosts`), Vite (`server.allowedHosts`), and Django (`ALLOWED_HOSTS`). Named tunnels show the wildcard for your domain; quick tunnels suggest `.trycloudflare.com`.

## [0.25.0]

- **AI agent integration** — git-treeline now speaks MCP (Model Context Protocol). Add it to your editor's MCP config and agents can query allocations, check health, read config, get database names, and control the dev server — all via structured JSON. Exposes 9 tools and 2 resources.
- **Config rename** — `ports_needed` renamed to `port_count`. Existing configs are auto-migrated on load with a deprecation warning.

## [0.21.0]

- **Editor auto-detection** — `gtl init` detects which editor is running (Cursor, VS Code, Zed, JetBrains products) via terminal env vars or PATH probing, and stores `editor.name` in user config. Used by the menulet for "Open in Editor" labels. Falls back gracefully — if detection fails, no name is stored and the menulet hides the link.
- **Editor customization** — new `editor.title`, `editor.color`, and `editor.theme` config in `.treeline.yml` replace the old `editor.vscode_title`. Auto-migrated on first load.
  - `title`: window title template with `{project}`, `{port}`, `{branch}` interpolation
  - `color`: title/status/activity bar color — `"auto"` generates a deterministic color from the branch name, or set an explicit hex value. User config overrides via `editor.colors` in `config.json`.
  - `theme`: full IDE theme override (e.g. `"Monokai"`). User config overrides via `editor.themes` in `config.json`.
- **Workspace file detection** — when a `.code-workspace` file references the worktree, editor settings are written there (required for multi-root workspaces in VS Code/Cursor). Falls back to `.vscode/settings.json` for single-folder projects.
- **JetBrains support** — if `.idea/` exists, `editor.color` sets the project header color in `workspace.xml` (JetBrains 2023.2+).
- **User-level editor overrides** — `config.json` supports `editor.themes` and `editor.colors` maps keyed by `project` or `project/branch` for per-repo or per-branch IDE customization.
- **Port reservations** — pin stable ports to projects or specific branches via `port.reservations` in user config. Project-level keys (`salt: 3000`) apply to the main repo; `project/branch` keys (`salt/staging: 3020`) pin a specific branch and take priority. Reserved ports block the full `port.increment` range so dynamic allocations never collide.
- **`gtl refresh`** — re-allocate all registered worktrees with current config and reservations in one shot. Supervised servers are restarted automatically; manually-started servers are flagged for manual restart. Supports `--dry-run` and `--force`.
- **`gtl port`** — prints the allocated port for the current worktree. Designed for agents and scripts that need the port without parsing status output.
- **`AGENTS.md` integration** — `gtl init` now writes a treeline section to `AGENTS.md` (works with Cursor, Claude Code, and Codex) instead of `.cursor/rules/treeline.mdc`. Appends to existing `AGENTS.md` or `CLAUDE.md`, or creates `AGENTS.md` if neither exists. Includes `gtl port` as the primary port discovery instruction.
- **Reservation-aware reuse** — `gtl setup` now detects when an existing allocation's port doesn't match a reservation (or conflicts with another project's reservation) and automatically re-allocates instead of reusing stale ports.
- **Fix: stale port reuse** — re-running `gtl setup` after changing `port_count` in config now correctly re-allocates instead of reusing the old port count.
- **Fix: `ProjectDefaults` env_file** — defaults now use the string shorthand form, matching the canonical config shape.
- **Self-documenting templates** — `gtl init` generates `.treeline.yml` with commented-out optional config (port_count, Redis, editor, etc.) so available features are discoverable without reading docs. `port_count: 2` is never auto-emitted as active config.

## [0.19.0]

### New

- **`gtl switch`** — switch a worktree to a different branch or PR in one step. Accepts branch names or PR numbers (resolved via `gh`). Fetches from origin, checks out the branch, updates the registry, and refreshes the env file. Use `--setup` to re-run `commands.setup` after switching.
- **`gtl doctor`** — check project config, allocation, runtime, and diagnostics in one view. Reports on `.treeline.yml` presence, env file status, port allocation, supervisor state, and framework-specific guidance.
- **Tab completion** — `gtl new`, `gtl review`, and `gtl switch` now provide shell completions for branch names and PR numbers.
- **`gtl release` confirmation** — single-worktree releases now show what will be released and prompt for confirmation. Use `--force` to skip.
- **Worktree guard** — `gtl new` and `gtl review` now error if run from inside a worktree (which would create confusing sibling worktrees). Suggests `gtl switch` or navigating to the main repo instead. _(Superseded in 0.37.0 — both commands now work from worktrees with interactive prompts.)_

### Changed

- **Simplified `env_file` config** — `env_file: .env.local` now works as a string shorthand (replaces the old `target:`/`source:` map). For cases where the written file differs from the seed, use `path:`/`seed_from:`. Old configs are auto-migrated on first load.
- Templates now emit the simplified `env_file` string form.

## [0.18.0]

### New

- **`gtl start` injects env vars** — the supervisor now reads the worktree's allocation from the registry, resolves env templates from `.treeline.yml`, and passes them into the child process environment. `PORT`, `DATABASE_URL`, etc. are available as real env vars without requiring the app to read `.env` files.
- **Vite detection** — `gtl init` recognizes Vite projects (`vite.config.js/ts/mjs`) and generates a tailored `.treeline.yml` with `npx vite` start command and `.env.local` wiring
- **Post-init/setup diagnostics** — `gtl init` and `gtl setup` now print actionable warnings:
  - Vite: explains `vite.config.js` + `loadEnv` port wiring
  - Node without dotenv: warns that `.env` won't be auto-read, suggests install
  - Python without python-dotenv: same pattern
  - Go/Rust: suggests sourcing env file in start command
  - Missing `env_file` block when `env` vars are configured
- **Smarter env_file emission** — templates now emit `env_file` for frameworks that natively load env files (Next.js, Vite, Rails) even when no `.env` file exists yet on disk
- **dotenv detection** — detects `dotenv`, `dotenv-cli`, `python-dotenv`, `django-environ` in dependency files

## [0.17.0]

### Breaking

- `setup_commands` → `commands.setup` and `start_command` → `commands.start` in `.treeline.yml`
- Auto-migration: existing configs with old keys are rewritten on first load — no manual cleanup needed
- Generated templates now include `commands.start` per framework (Next.js, Rails, Node, Python)

## [0.16.0]

- `gtl start` / `gtl stop` / `gtl restart` — supervised dev server
  - `start` runs `start_command` from `.treeline.yml` under a Unix socket supervisor
  - `stop` pauses the server; supervisor stays alive for resume
  - `start` (again) resumes the server in the original terminal
  - `restart` atomic bounce — stop + start in one step
  - Ctrl+C in the terminal fully exits the supervisor
- Hardened supervisor: socket permissions (0600), read deadlines, `sync.Once` on shutdown, 30s client timeout

## [0.15.0]

- `gtl db` command group for worktree database management:
  - `db name` — print the worktree's database name
  - `db reset` — drop and re-clone from template
  - `db reset --from <db>` — clone from a different local database
  - `db restore <file>` — restore from pg_dump (auto-detects custom format vs plain SQL)
  - `db drop` — drop without re-cloning
- Document port-dependent data pattern (setup_commands for OAuth/webhook fixups)

## [0.14.1]

- Homebrew: `gtl` alias available via `brew install git-treeline`

## [0.14.0]

- `gtl config` CLI: `list`, `get`, `set`, `path`, `edit` subcommands for user-level config
- Rails template: `ports_needed: 2` and `ESBUILD_PORT` only emitted when JS bundler detected
- Fix incorrect Next.js PORT documentation
- Drop git-treeline-rails gem reference

## [0.13.0]

### Breaking

- Rename `default_branch` → `merge_target` in `.treeline.yml`
- Auto-migration: existing configs with `default_branch` are rewritten to `merge_target` on first load — no manual cleanup needed
- If both keys exist, `merge_target` wins and `default_branch` is silently removed

## [0.12.0]

- Smarter env file detection: `init` finds which env file actually exists (`.env.local`, `.env.development`, `.env`, etc.) instead of hardcoding per framework
- Interactive env file selection: confirms single match, prompts to choose when multiple found
- Framework-specific port wiring hints printed after `init` (Next.js, Node, Python)
- Port guidance included in generated agent context files (`treeline.mdc`, `CLAUDE.md`)

## [0.11.0]

- Store `branch` name in allocation registry — enables external consumers (menulets, dashboards) to display the actual branch instead of the worktree directory name
- `gtl status` syncs branches in parallel on every call, keeping the registry fresh without git hooks
- Add `format.DisplayName()`: prefers `branch`, falls back to `worktree_name` — used across `status`, `release`, and `prune`
- Add `registry.UpdateField()` for lock-safe single-field updates
- Reuse detected branch in editor title config (eliminates redundant git call)

## [0.10.0]

- Add merge target config field: `prune --merged` now works with any target branch (develop, staging, trunk, etc.)
- Improve default branch detection: tries `origin/HEAD`, then `git remote show origin`, then local candidates — works with any git host
- Smarter `init`: only emits `env_file` and `env` sections when env files are detected on disk
- Fix path resolution in registry lookups (macOS symlink normalization)
- Fix errcheck lint violations on defer Close

## [0.9.1]

- Harden codebase: fix potential panic in port allocation, consolidate helper functions, add godoc

## [0.9.0]

- Add `prune --merged`: detect and release allocations for worktrees on branches merged to main
- Add `release --project`: batch release all allocations for a given project
- Add `release --all`: release all allocations across all projects
- Add `--force` flag to skip confirmation prompts on batch operations
- Add `--dry-run` flag to `release --project` and `release --all`
- Support `--drop-db` on `prune --merged` for database cleanup
- Fix path normalization for macOS symlinks in worktree-to-branch mapping

## [0.8.0]

- Smarter `init`: auto-detects framework (Next.js, Rails, Node, Python, Rust, Go) and generates tailored .treeline.yml
- Auto-generates agent context files (.cursor/rules/treeline.mdc or CLAUDE.md section) during init
- Add --skip-agent-config flag to opt out of agent context generation
- Detection signals: package.json, Gemfile, next.config.*, prisma/schema.prisma, config/database.yml, and more

## [0.7.0]

- Add database adapter interface with pluggable clone/drop/exists
- Add SQLite database adapter: clones via file copy, drops via file removal
- Store database adapter in registry for correct cleanup on release
- Fix empty database name matching in PostgreSQL existence check
- Backward compatible with existing PostgreSQL-only registries

## [0.6.0]

- Add `gtl` as a short alias for `git-treeline` (installed via Homebrew symlink)
- Add test coverage for internal/setup pipeline

## [0.5.2] - 2026-04-03

- Fix: main worktree allocation now scans for free ports instead of blindly assigning base ports

## [0.5.1] - 2026-03-31

- Fix: root repo setup now uses base port and template database directly instead of treating it as a worktree

## [0.5.0] - 2026-03-31

- Add `new` command: create worktree + allocate resources + run setup in one step
- Add `review` command: check out a GitHub PR into a worktree with full setup (requires `gh` CLI)
- Add `--watch` flag to `status`: auto-refresh with port health checks on a loop
- Add `--interval` flag to `status --watch` for configurable refresh rate
- Add `start_command` config field in `.treeline.yml` for optional app startup
- Add `--start` flag on `new` and `review` to run `start_command` after setup
- Add `--dry-run` flag on `new` to preview without side effects
- Extract shared `internal/worktree` package for git worktree operations
- Extract `internal/github` package for `gh` CLI integration
- Refactor `detectMainRepo` from setup into shared worktree package

## [0.4.0] - 2026-03-31

- Add CI with golangci-lint, govulncheck, and go vet
- Add Dependabot for Go modules and GitHub Actions (monthly)
- Add Makefile with ci, test, lint, vulncheck, and build targets
- Add Homebrew tap support via GoReleaser
- Add community health files (CONTRIBUTING, CODE_OF_CONDUCT, SECURITY)
- Add issue and PR templates
- Bump Go to 1.24.12 to fix stdlib vulnerabilities

## [0.3.0] - 2026-03-31

- Rewrite CLI in Go (Cobra), replacing Ruby implementation
- Add reliability hardening: file locking, idempotent setup, atomic registry writes
- Add `refresh` command for re-interpolating env files without re-cloning
- Add `prune --stale` to clean up allocations not in `git worktree list`
- Add `status --check` to probe allocated ports
- Add `status --json` for machine-readable output
- Add `--dry-run` flag on setup
- Add PostgreSQL database cloning via `createdb --template`
- Add Redis namespacing (prefixed and database strategies)
- Add VS Code window title configuration
- Cross-platform support (macOS, Linux, Windows) via platform-specific config paths

## [0.2.0] - 2026-03-31

- Add multi-port allocation (`ports_needed` config)
- Extract Railtie into separate `git-treeline-rails` gem
- Fix gemspec metadata warnings

## [0.1.0] - 2026-03-31

- Initial release
