# Git Treeline

Worktree environment manager — isolated ports, databases, and services across parallel development environments.

## Why

Git worktrees let you check out multiple branches side by side. That's always been possible. What's changed is scale.

AI coding agents work in worktrees. You might have three agents building features in parallel, each in its own worktree — and when they're done, you need to *run* each one to review the work. Boot the server, click through the UI, verify the behavior. You can't review what you can't run, and you can't run three copies of the same app when they're all fighting over port 3000.

The problem gets worse when your app needs a database, Redis, or other local services — but the simplest case is just ports. If you run `next dev` in three worktrees, they all want port 3000. Git Treeline gives each one its own.

## How it works

Git Treeline has two layers of configuration and a central registry.

**Project config** (`.treeline.yml`, committed to your repo) describes what the project needs: port allocation, env vars to set, and optionally database cloning and setup commands.

**User config** (`config.json`, on your machine) controls allocation policy: port range and increment. This is per-developer, not per-project — it governs how resources are handed out across everything on your machine.

**The registry** (`registry.json`) is the ledger. When you run `gtl setup`, it allocates the next available port block, writes your env file, and records the allocation. When you run `gtl release`, it frees those resources. `gtl status` shows everything allocated across all projects.

For projects that need it, Treeline can also clone PostgreSQL or SQLite databases and assign Redis namespaces — but those are opt-in.

## Install

### Homebrew

```bash
brew install git-treeline/tap/git-treeline
```

This installs both `git-treeline` and the `gtl` shorthand alias.

### From source (requires Go 1.26+)

```bash
go install github.com/git-treeline/cli/cmd/git-treeline@latest
```

This installs `git-treeline`. Running `make install` from a source checkout also creates the `gtl` alias.

### From release binary

Download the latest binary from [GitHub Releases](https://github.com/git-treeline/cli/releases), extract, and place on your `PATH`.

> **Naming:** The binary is `git-treeline`, which also works as `git treeline` (git subcommand convention). Homebrew additionally installs `gtl` as a short alias. All three invocations are equivalent.

## First-time setup on your machine

### 1. Install the CLI

Use [Homebrew](#homebrew), [Go](#from-source-requires-go-126), or a [release binary](#from-release-binary). Installing `gtl` does **not** require `sudo` and does **not** install certificates or background services by itself.

### 2. Run `gtl install`

Whether you're the first developer setting up the project or you're joining a repo that already has `.treeline.yml`:

```bash
cd your-project
gtl install
```

This single command handles everything:
1. **Creates `.treeline.yml`** if missing and detects your framework
2. **Creates user config** if missing
3. **Installs the post-checkout hook** so future worktrees auto-setup
4. **Allocates ports and writes env** for the current worktree
5. **Optionally enables local HTTPS routing** — prompted with a link to the [networking docs](https://git-treeline.dev/docs/networking/#the-https-router-gtl-serve); requires sudo for CA trust and port forwarding. Can be skipped and run later via `gtl serve install`. If you skip it once, `router.mode` stays `prompt` and Treeline may offer it again later. If you disable future offers, Treeline saves `router.mode: disabled` and stays on localhost-only workflows until you manually run `gtl serve install` or reset the mode.

The HTTPS router gives you `https://project-branch.prt.dev` URLs. Without it, worktrees are accessible at `http://localhost:{port}`. `gtl setup`, `gtl new`, `gtl clone`, and `gtl review` all work without the router. See **`gtl serve status`** and **`gtl serve uninstall`** to inspect or remove the HTTPS stack.

**Safari on macOS** may not resolve custom domain subdomains without `/etc/hosts` entries. After you have routes, run **`gtl serve hosts sync`** (asks for `sudo`) to add a managed block to `/etc/hosts`, or use another browser.

> **`GTL_HEADLESS=1`** skips HTTPS router prompts and warnings — use in CI or automation only.

---

## Quick start

### 1. Install Treeline in the repo

```bash
cd your-project
gtl install
```

`install` auto-detects your framework when `.treeline.yml` is missing and generates a tailored config. It also creates user config if needed, installs the post-checkout hook, allocates resources for the current worktree, and optionally offers the HTTPS router.

After generating the config, Treeline runs framework-aware diagnostics and prints actionable warnings — for example, if your Vite project needs `vite.config.js` changes to read the allocated port, or if your Node project lacks a dotenv library. Commit `.treeline.yml` so your team shares it.

Use `gtl init` directly only when you want to generate or regenerate `.treeline.yml` without running the rest of install.

### 2. Create and set up a worktree

```bash
gtl new feature-auth
```

This creates the worktree, allocates resources, writes your env file, and runs setup commands — all in one step. Add `--start` to boot the app immediately.

If you already have a worktree, use `gtl setup` instead:

```bash
git worktree add ../myapp-feature-x feature-x
gtl setup ../myapp-feature-x
```

### 3. Boot the worktree

```bash
cd ../myapp-feature-auth
gtl start
```

`gtl start` runs the `commands.start` from `.treeline.yml` under a lightweight supervisor. Your server runs in your terminal with full log output — exactly like running `bin/dev` directly. The difference: AI agents and scripts can now control your server without taking over your terminal.

```bash
gtl stop       # stops the server — supervisor stays alive, ready to resume
gtl stop --kill # shuts down the supervisor entirely
gtl start      # resumes the server in your original terminal
gtl restart    # bounces the server in one step — logs keep flowing
```

`stop` + `start` lets agents pause the server, do work (run migrations, install packages), and bring it back — all in your terminal. `restart` is a single-step bounce. Ctrl+C in the terminal exits the supervisor entirely.

Supervisor sockets and state live in a private per-user directory under `/tmp`. After upgrading from a version that used shared temporary paths, run `gtl stop --kill` using the same directory path (including any symlink alias) used to launch each running worktree, then `gtl start`. You can also stop the older supervisor with Ctrl+C in its terminal. The upgrade command only sends shutdown to an owned, private legacy socket; it never forwards environment variables there.

The supervisor communicates over a Unix socket. With ordinary `gtl start`, your terminal owns the process and displays its logs. A fresh `gtl start --await` starts a background supervisor, prints its private log path, and returns once the server is ready. `gtl stop`, `gtl start`, and `gtl restart` can then control that supervisor; `gtl stop --kill` shuts it down. If startup times out or is interrupted, Treeline cleans up the supervisor it just launched.

For agents and scripts that need to wait for the server:

```bash
gtl start --await                  # block until TCP-ready, then exit 0
gtl start --await --await-timeout 120   # custom timeout (default 60s)
```

Your app starts on 3010. The main copy runs on 3000. No collisions. Some frameworks (Rails, Express) read `PORT` from the env file automatically; others (Next.js) need their dev script wired up — `gtl init` prints framework-specific guidance.

### 4. Access worktrees by name instead of port

Once you're running multiple worktrees, remembering port numbers gets old. Git Treeline has three networking commands that give you human-readable URLs.

#### `gtl serve` — local HTTPS subdomain router

```bash
gtl serve install
```

One-time setup that installs a background router mapping `https://{project}-{branch}.prt.dev` to the correct worktree port. After install, `https://salt-staff-reporting.prt.dev` just works — no port numbers, trusted HTTPS, automatic certificate management.

Requires macOS or Linux. The install needs `sudo` twice: once to trust the local CA, once to forward port 443 to the router.

```bash
gtl serve status       # show routes and service health
gtl serve uninstall    # remove everything (CA, port forwarding, service)
```

#### `gtl proxy` — single-port forwarding

```bash
gtl proxy 3000              # forward :3000 → current worktree's port
gtl proxy 3000 3050         # forward :3000 → :3050
gtl proxy 3000 --tls        # HTTPS on :3000 → current worktree's port
```

Useful when an external service (OAuth provider, Stripe webhooks) is configured to call `localhost:3000` and you need that traffic routed to whichever worktree you're working on.

#### `gtl tunnel` — public HTTPS via Cloudflare

```bash
gtl tunnel              # quick tunnel (random URL, no account needed)
gtl tunnel 3050         # expose a specific port
gtl tunnel setup        # configure a named tunnel with your own domain
```

Quick tunnels give you a random `*.trycloudflare.com` URL — good for one-off testing, MCP server access, or sharing a link. Named tunnels give you stable subdomains on your own domain (e.g. `salt-staff-reporting.myteam.dev`), matching the same routes as `gtl serve`.

Requires [cloudflared](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/). `gtl tunnel setup` walks you through authentication, tunnel creation, and DNS configuration interactively.

#### `gtl share` — private branch sharing

```bash
gtl share               # share current worktree's port (Cloudflare)
gtl share 3050          # share a specific port
gtl share --tailscale   # share via Tailscale Serve (tailnet-only)
```

Creates a private URL for your dev server. Two backends:

**Cloudflare (default):** Token-gated reverse proxy over a Cloudflare tunnel. The recipient opens the link, gets a session cookie, and sees clean URLs from there — no accounts, no installs. Uses your domain when a named tunnel is configured; falls back to `*.trycloudflare.com` otherwise. Use `--tunnel <name>` to pick a specific tunnel config.

**Tailscale (`--tailscale`):** Exposes the port on your tailnet via `tailscale serve`. No tokens needed — Tailscale handles identity-based auth with WireGuard encryption. Only people on your tailnet can reach the URL. Requires Tailscale installed and running.

Tokens (Cloudflare mode) rotate on every invocation. Both backends clean up on Ctrl+C. Unlike `gtl tunnel`, share URLs are not guessable from branch names. Use `share` to send a link to a teammate; use `tunnel` for stable webhook/OAuth URLs.

### 5. Clone and set up a new project

```bash
gtl clone git@github.com:org/repo.git
gtl clone git@github.com:org/repo.git -- --depth 1
```

Clones the repo, auto-detects the framework, generates `.treeline.yml` if absent, and runs `gtl setup`. All flags after the URL are passed through to `git clone`. Setup executes the repository's configured shell commands, so clone repositories whose setup commands you trust. The server starts only when you subsequently run `gtl start`.

### 6. Switch branches in a worktree

```bash
gtl switch feature-payments
gtl switch 42                  # accepts a PR number (resolved via gh)
gtl switch 42 --setup          # re-run setup commands after switching
```

Fetches from origin, checks out the branch, updates the registry, and refreshes the env file. Like `git switch` but Treeline-aware — handles fetch, env refresh, and PR lookup in one step.

### 7. Review a pull request

```bash
gtl review 42 --start
```

Fetches the PR branch via `gh`, creates a worktree, allocates resources, runs setup, and boots the app. Requires the [gh CLI](https://cli.github.com).

When run from inside a worktree, `review` prompts to switch the current worktree to the PR branch (same as `gtl switch`). `new` warns that the worktree will be created elsewhere and asks for confirmation; pass `--force` / `-f` to skip the prompt. From the main repo, both commands behave as before.

To bypass the switch confirmation in `review` permanently, set `review.skip_switch_confirm: true` in user config (`gtl config set review.skip_switch_confirm true`).

### 8. Open a worktree in the browser

```bash
gtl open
```

Opens the current worktree in your default browser. Prefers `https://{project}-{branch}.prt.dev` when `gtl serve` is running; falls back to `http://localhost:{port}`.

### 9. Show routing URLs

```bash
gtl routes              # human-readable
gtl routes --json       # structured output
```

Shows the routing URLs for the current worktree — one per allocated port. When `gtl serve` is running, shows `https://` URLs via `prt.dev`; otherwise falls back to `http://localhost`. Also shows the tunnel URL if configured.

### 10. Check project health

```bash
gtl doctor
```

Checks config, allocation, runtime, and diagnostics in one view — whether `.treeline.yml` exists, env file is on disk, gtl's agent section in `AGENTS.md`/`CLAUDE.md` is current, ports are allocated and listening, supervisor is running, and framework-specific guidance.

### 11. Check what's allocated

```bash
gtl status
```

```
myapp:
  :3010  feature-auth
  :3020  pr-42

api-service:
  :3030  experiment  db:api_development_experiment
```

Use `--check` to probe ports and show which services are running. Use `--watch` for a live-updating dashboard.

### 12. Inspect the environment

```bash
gtl env                   # print env file, annotate Treeline-managed keys
gtl env --json            # structured output for agents
gtl env --template        # show unresolved interpolation tokens
gtl env set KEY=VALUE     # set a value in this worktree's env file
gtl env set --seed KEY=VALUE  # set it in the main repo's seed file instead
gtl env unset KEY         # remove a key (same --seed option)
```

Prints the current worktree's env file contents. Keys that Treeline manages (defined in the `env:` block of `.treeline.yml`) are annotated with `[treeline]`. Use `--template` to see the raw tokens before interpolation.

`gtl env set` rewrites a key's existing assignment in place — keeping an `export ` prefix and collapsing duplicates to one line — or appends it, and leaves everything else in the file alone. Without `--seed` it writes this worktree's `env_file.path`, which must already exist (run `gtl setup` first, so the file is seeded before you add to it); with `--seed` it writes the file new worktrees are copied from on first provision — the main repo's `env_file.seed_from`, or its `.env` when that does not exist (existing worktrees are not updated). `gtl env unset` removes every assignment of the given keys from the same target. Keys declared in the `env:` block are refused by both, since Treeline would overwrite or re-add them on the next sync, and neither writes through a symlinked env file.

Env synchronization records the assignments Treeline writes. Removing a configured key removes its old env-file assignment if it is still unchanged; unrelated entries and manual edits to removed keys are preserved. Assignments from older installations become tracked when next synchronized, so keys deleted before that first sync need manual cleanup.

### 13. Release when done

```bash
gtl release ../myapp-feature-auth --drop-db --remove-worktree
```

`--remove-worktree` runs `git worktree remove` after freeing the allocation. If the worktree has uncommitted changes, removal is skipped unless `--force` is also set.

Without the flag, releasing and removing the directory are separate steps:

```bash
gtl release ../myapp-feature-auth --drop-db
git worktree remove ../myapp-feature-auth
```

`gtl release PATH --archive` does the whole job for a program or a script, and
can be run again after any interruption. It stops the worktree's server, runs
`pre_release`, deletes the folder, drops its databases (closing their
connections), removes its hosts entry and its registration, and runs
`post_release` in the primary clone. It prints one JSON object (schema 1) with
`status`, `reason`, `message`, `work` and `warnings`, and exits 0 only for `ready`
and `archived`:

- Uncommitted changes, new files that are not ignored, an interrupted rebase or
  merge, changes or unpushed commits in a submodule, and commits no branch, tag or
  remote reaches are never deleted. Clones kept in an ignored folder count too:
  changes in them, and commits and stashes they never pushed. The answer is
  `refused` with `uncommitted_changes` or `unreachable_commits`, and nothing has
  been touched.
  `work` lists what was found with a `fingerprint` of its content.
- `--discard FINGERPRINT` deletes exactly that work. If anything has changed since,
  the answer is `work_changed` with a new fingerprint.
- `--check` only answers: `ready`, or what would be refused.
- A locked worktree, a primary clone, a worktree with another worktree inside it
  (of any repository, also in an ignored folder), a worktree on a disk that is not
  mounted and one that cannot be checked are refused. Failed hooks, databases and
  hosts entries are `warnings`.

Before it is deleted the folder is moved to a hidden name beside its place and
checked once more, so a program that uses its path can no longer write to it. If
it changed, it is put back.

For bulk cleanup: `gtl release --project myapp --drop-db` or `gtl release --all --drop-db`.

Tracked allocations retain an operation ID when release cannot finish. Use the
reported `gtl release status <operation-id>` to inspect its JSON outcome, and
`gtl release resume <operation-id>` to continue that same request. Resume skips
completed phases; it refuses to repeat a hook or cleanup whose outcome is unknown.
Changed target identities or bound configuration also block execution; the
refusal is printed to stderr as `gtl: release refused: <reason>: <text>`.
Database cleanup uses `database.host`, `database.port` and `database.user` when
set; on macOS with Postgres.app, Homebrew or EDB clients, unset ones default to
what setup used (the `/tmp` socket, port 5432, the current user). Any `PG*`
variable other than `PGPASSWORD`/`PGPASSFILE` refuses the drop.

The development host contract begins with
`gtl release inspect PATH --operation-id UUID`, which returns a
[`ReleaseRequest`](internal/registry/release_operations.go) without starting
cleanup or retaining an operation. Explicit `--drop-db`, `--remove-worktree`,
`--force-dirty` and `--ignore-hook-failure` flags set the requested policies.
The host must retain that exact request before submitting it to
`gtl release start` as bounded JSON on stdin. Use the same status/resume commands
after a lost response; do not inspect again to replace an interrupted request.
A new request replaces an earlier one for the same worktree only while none of
the earlier one's phases has completed, started or become uncertain; otherwise it
is refused with `reservation_refused`, and stderr names the operation to resume.
`gtl registry forget` and `gtl prune` follow the same rule.
Release never asks for a password: a managed `/etc/hosts` entry it cannot edit is
left for the next `gtl serve hosts sync` and reported on stderr.
Its explicit policies independently select
database cleanup, directory removal, dirty removal and hook-failure override.
Submitting a request does not silently enable any of them. JSON responses use
schema 1 and include the retained operation and its phase outcomes.

Tracked execution requires registry schema 4 and a fresh supported worktree
creation/start sequence. Legacy ownership is not inferred from a missing process
or socket; structured release refuses unknown runtime ownership. Mixed old/new
lifecycle writers and automatic live migration are not supported. Host rollout
must require a compatible CLI before enabling this contract. Ordinary `new`,
`review`, and `claim` continue to work with existing legacy registries without
opting those allocations into tracked runtime ownership. Do not run an older CLI
against a registry enrolled in tracked execution: older release commands can run
hooks or database cleanup before detecting an unsupported registry version.

App-managed development hosts (`TREELINE_MANAGED=app` and
`TREELINE_CHANNEL=dev`) support a bounded fixture lifecycle using the canonical
`GTL_HOME=$HOME/.treeline-dev/gtl`. Existing state directories must be owned by
the current user: `.treeline-dev` must not be group/world writable, and `gtl`
must be private. Neither directory nor its registry/config files may redirect
through symlinks. Missing state is not created by inspection.

Supported reads are `status --json`, `related --json`, `env`/`env show`, `routes`
and `doctor` with `--json --read-only`, `claim --inspect-json --operation-id UUID`,
`release status UUID`, and `provision --dry-run`, plus help/version. Status does
not reap processes, create process trackers, or update stored branches.

With the resource contract configured, `setup`, `new`, `claim`, `start`, `stop`,
`restart`, `release inspect`/`start`/`resume` and `release --archive` are admitted after resource and
ownership checks. Repositories, worktrees, Git metadata, and copied fixtures
must stay within `$HOME/.treeline-dev/workspaces`. Ports come only from four
explicitly reserved ten-port blocks, 42000–42039, with project/branch mappings
and no overlap with normal allocations. Supported resources are HTTP services,
contained SQLite files, the loopback PostgreSQL QA template
`treeline_dev_host_migration_qa_template` and its worktree-suffixed databases,
and Redis prefixes `host_migration_qa:<worktree-name>` on
`redis://localhost:6379`. PostgreSQL and Redis require the `host_migration_qa`
project. Hooks, arbitrary setup commands, Redis database allocation, shared
router/hosts-file/tunnel changes, and resources outside this contract remain
unavailable. Normal CLI use, including a standalone `GTL_HOME` override, retains
its existing behavior.

### 14. Refresh after config changes

```bash
gtl refresh --dry-run    # preview what would change
gtl refresh              # apply changes, restart supervised servers
```

After adding or changing port reservations (or `port_count`), `gtl refresh` walks every allocation and re-resolves ports. Supervised servers (`gtl start`) are restarted automatically. Servers you started manually are flagged so you know which ones to bounce.

### 15. Prune stale allocations

```bash
gtl prune --stale
gtl prune --merged --drop-db
```

`--stale` removes allocations for worktrees that no longer exist on disk. `--merged` targets branches already merged into the merge target branch. Treeline auto-detects the merge target via git (works with any remote host), but you can set `merge_target` in `.treeline.yml` if your repo uses something other than `main`/`master` (e.g. `develop`, `staging`).

A worktree counts as gone when its path is missing, and `gtl setup` prunes such allocations automatically. A worktree on a volume that is unmounted or moved also reads as missing, so its allocation is removed and Treeline stops tracking its database. The database itself is not dropped; reconnect the volume and run `gtl setup` in the worktree to allocate it again.

### 16. Manage worktree databases

```bash
gtl db name                          # print the worktree's database name
gtl db reset                         # drop and re-clone from the configured template
gtl db reset --from staging_snapshot # clone from a different database instead
gtl db restore dump.sql              # drop and restore from a pg_dump file
gtl db drop                          # just drop the database
```

`db reset` re-clones from the `database.template` in `.treeline.yml`. Use `--from` to override the source — useful when a teammate has a clean database or you've pulled a sanitized staging dump.

`db restore` auto-detects the dump format (pg_dump custom format vs plain SQL) and uses `pg_restore` or `psql` accordingly.

#### Update the root template database

`gtl db template update` fetches `merge_target` from `origin` and runs
`commands.migrate` in a temporary detached checkout. Without `merge_target`, it
uses `origin/HEAD`, falling back to `main`. The primary checkout can be on another
branch or have uncommitted changes; existing checkout branches are left alone.
This operation requires Git 2.29 or newer and checks the version before fetching.

The command reads `.treeline.yml` from the invoking checkout and requires an
`env` mapping that connects the migration command to `database.template`:

```yaml
database:
  template: myapp_development
env:
  POSTGRES_DATABASE: "{database}"
commands:
  migrate: bin/rails db:migrate
```

Use the variable your application actually reads for its primary database.
`{database}`, `{database.name}`, and `{database_1}` resolve to the root template
for this operation; relative SQLite template paths resolve against the primary
checkout. The mapping is applied to both the temporary env file and the migration
process. A `DATABASE_URL` found in the configured env file, `.env`, `.env.local`,
or the selected environment's dotenv files must also use a primary database
token in `env.DATABASE_URL`. The selected environment comes from literal
`RAILS_ENV`, `RACK_ENV`, or `NODE_ENV` settings, with development as the default.
Conflicting unbound URLs stop the update before migrations run. Custom loaders
must also honor the explicit process environment.

Configured `copy_files` and the primary checkout's env seed supply local
configuration. The application loads the seed through its usual dotenv loader;
the seed's quoting and interpolation are preserved. Ordinary inherited variables
(such as `PGUSER`) remain available; explicit env mappings override them.
Worktree database selectors and Bundler checkout overrides are removed from the
inherited environment. Auxiliary URLs such as `SHADOW_DATABASE_URL` need an
explicit migration-safe env mapping; a shadow database must be separate from
the root template. No ports or databases are allocated, and ordinary setup
commands and hooks do not run. If dependencies
need preparation in a fresh checkout, include that in `commands.migrate` (for
example, `bundle install --quiet && bin/rails db:migrate`). The migration command
must honor the configured database environment; arbitrary commands can still
have their own side effects.

`database.sync_on_create` uses the same update process before cloning. If a
primary database env mapping is missing, automatic sync warns that the template
was **not refreshed** and continues using the existing template. Strict database
mode and explicit `db template update` reject that missing configuration. Unsafe
targets, Git failures, migration failures, and cleanup failures still stop setup.
Existing worktree databases keep their current state; run `gtl db reset` in a worktree to
re-clone from the updated template. Temporary checkouts are removed after success
or failure; a cleanup failure reports the retained path. Concurrent template
updates for the same repository are rejected.
Cancellation gives the migration process group one second to exit after SIGTERM,
then kills remaining members before removing the temporary checkout.

#### Pull a remote database into the worktree

`gtl db pull` fetches a production/staging database into the **current worktree's** database — handy for developing migrations against realistic data. The template (db root) is never touched.

```bash
gtl db pull production               # dump remote, restore into the worktree db, keep the dump
gtl db pull production --dry-run     # resolve + print the plan (password redacted), change nothing
gtl db pull production --debug       # echo each command run (passwords redacted)
gtl db refresh                       # reset the worktree db from the last pulled sample (no network)
gtl db refresh production            # reset from a specific retained sample
```

`pull` does dump → drop/recreate → restore in one shot, retaining the dump under the worktree's `tmp/gtl-db/<env>.dump`. `refresh` re-imports that retained dump without re-downloading — the tight inner loop when iterating on a migration: build it, let it mangle the data, `gtl db refresh` back to the clean sample, retry. Dumps live in the worktree's `tmp/` and are removed when the worktree is torn down. Add `-f`/`--force` to skip the confirmation prompt. Postgres only.

Configure remote sources under `database.sources` in `.treeline.yml`:

```yaml
database:
  adapter: postgresql
  template: club_value_development
  sources:
    production:
      via: fly                # read creds via `fly ssh console -a <app> -C 'printenv'`
      app: cv-prod
      var: DATABASE_URL       # optional (default); falls back to discrete PG* vars
    staging:
      via: env                # read the URL from a local environment variable
      var: STAGING_DATABASE_URL   # the local env var holding postgres://...
  extensions:
    require: [pg_trgm, citext]    # CREATE EXTENSION IF NOT EXISTS before restore
    strip:   [pgaudit]            # commented out of the restore TOC (cloud-only extensions)
  sslmode: require                # optional; defaults to require
```

Source types (`via:`) are `fly` (reads the Fly app's environment), `heroku` (reads the Heroku app's config vars), and `env` (reads a local environment variable named by `var:`). All require the remote host to be directly reachable from your machine — managed/hosted Postgres such as Crunchy Bridge, Fly-hosted, or RDS with a public endpoint. Internal-only hosts (e.g. `*.internal`/`*.flycast`) aren't supported yet; `pull` reports this clearly when it can't connect.

### 17. Resolve cross-worktree services

```bash
gtl resolve api                  # URL for api project on same branch
gtl resolve api staging          # URL for api project on staging branch
gtl resolve api --json           # structured output
```

Looks up another project's allocated URL from the registry. Uses same-branch matching by default — if your frontend and API repos both have `feature-auth` checked out, `gtl resolve api` returns the API's URL without any configuration.

#### Runtime linking

```bash
gtl link api staging             # override: resolve api → staging branch
gtl link api staging --restart   # override + bounce the supervised server
gtl link                         # list active links
gtl unlink api                   # revert to same-branch default
```

Links are stored in the registry and survive restarts, refresh, and re-setup. They're visible in `gtl status` and `gtl doctor`. Use links when you want your frontend worktree to talk to a specific API branch regardless of branch naming.

#### Env template integration

Use `{resolve:project}` in your `.treeline.yml` env block:

```yaml
env:
  API_URL: "{resolve:api}"
  AUTH_URL: "{resolve:auth/main}"
```

Tokens are resolved at setup time. `{resolve:api}` checks link overrides first, then falls back to same-branch matching. `{resolve:api/main}` always resolves to the `main` branch.

### 18. Manage user config

```bash
gtl config list                      # dump all settings
gtl config get port.base             # read a value (dot notation)
gtl config set port.base 4000        # write a value
gtl config path                      # print the config file location
gtl config edit                      # open in $EDITOR
```

### 19. AI agent integration (MCP)

git-treeline speaks [MCP](https://modelcontextprotocol.io/) natively. Add this to your editor config and agents automatically get access to your worktree allocations, ports, databases, and dev server controls.

**Cursor** (`.cursor/mcp.json`):

```json
{
  "mcpServers": {
    "gtl": { "command": "gtl", "args": ["mcp"] }
  }
}
```

**Claude Code**: `claude mcp add gtl -- gtl mcp`

Once configured, agents can query allocations (`status`, `port`, `list`), check project health (`doctor`), read config values (`config_get`), get database names (`db_name`), and control the supervised dev server (`start`, `stop`, `restart`) — all as structured JSON without parsing CLI output.

The server also sends agents gtl's lifecycle rules when it starts (the MCP `instructions` field): discover ports and env instead of guessing, only stop or restart a server you started, never create or drop databases by hand (`gtl db reset` rebuilds one), leave `PARALLEL_WORKERS` and the other env lines gtl manages alone, release with `gtl release` rather than `git worktree remove` or `rm -rf`, and run `gtl doctor` first when something looks wrong. The rules ship with the binary, so they always match the gtl that acts on them. `gtl mcp-config` prints their first line.

### 20. Diagnose and recover worktrees in the dashboard

Run `gtl dashboard` (aliases: `gtl dash`, `gtl ui`) to browse allocated worktrees
across projects. Select a worktree with the arrow keys or `j`/`k`.

- `1`: resource overview. `2` or `h`: run doctor and inspect Health. `3`: inspect
  the latest operation in Activity.
- `s`: start or stop the selected server. Starting a new supervisor waits for
  readiness; it continues running after the dashboard exits.
- `r`: restart with the current runtime environment. `e`: sync the env file and
  editor settings. `o`: open in the browser.
- `n`: create a worktree using the selected worktree as the CLI context.
  `d`: confirm allocation release, retaining its directory and databases.
- `Tab`: switch between the list and details. In details, use arrows, `j`/`k`,
  Page Up/Down, or Home/End to scroll. `Esc` returns to the list and clears its
  filter; `/` filters worktrees. `?` shows help.

Actions use the same workflows and validation as their CLI commands. Activity
shows the target, progress, and captured completion output, including errors,
until the next operation. One operation runs at a time; quitting cancels an
unfinished command and waits for it to exit. Captured output retains the last
64 KiB and marks omitted output. Activity is command output, not live app logs.

Health is a diagnostic snapshot: actions mark the affected worktree's previous
report stale. Press `h` to recheck after recovery. On narrow terminals, `Tab`
switches between the full-width worktree list and details.

## Port-dependent data

If your app stores URLs that include the port (e.g., OAuth redirect URIs, webhook endpoints), the cloned database will have stale values pointing to the wrong port. Use `commands.setup` to patch them — setup commands run after the env file is written, so `PORT` is available:

```yaml
commands:
  setup:
    - bundle install --quiet
    - bin/rails runner "Doorkeeper::Application.update_all(redirect_uri: 'http://localhost:' + ENV['PORT'] + '/oauth/callback')"
```

This runs on every `gtl setup`, including re-setup after a release/re-allocation.

## Framework examples

Git Treeline is framework-agnostic. The `.treeline.yml` config adapts to your stack.

### Next.js

```yaml
project: myapp

env_file: .env.local

env:
  PORT: "{port}"
  NEXT_PUBLIC_APP_URL: "http://localhost:{port}"

commands:
  setup:
    - npm install
  start: npm run dev
```

Next.js loads `.env.local` into `process.env` for your app code, but the dev server **does not** use `PORT` for its listen port. Update your `package.json` dev script:

```json
"dev": "next dev --port ${PORT:-3000}"
```

`gtl init` prints this guidance automatically for Next.js projects.

### Next.js with Prisma + Postgres

```yaml
project: myapp

env_file: .env.local

env:
  PORT: "{port}"
  DATABASE_URL: "postgresql://localhost:5432/{database.name}"
  NEXT_PUBLIC_APP_URL: "http://localhost:{port}"

database:
  adapter: postgresql
  template: myapp_development
  name: "{template}_{worktree}"

commands:
  setup:
    - npm install
    - npx prisma migrate deploy
  start: npm run dev
```

### Vite (React, Vue, Svelte, etc.)

```yaml
project: website

env_file: .env.local

env:
  PORT: "{port}"

commands:
  setup:
    - npm install
  start: npx vite
```

**Port wiring:** Vite loads `.env.local` for `import.meta.env` but does _not_ use `PORT` for its dev server by default. Add this to your `vite.config.js`:

```js
import { defineConfig, loadEnv } from 'vite'
export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), '')
  return {
    server: { port: parseInt(env.PORT || '5173') }
  }
})
```

### Node.js / Express

```yaml
project: myapi

env_file: .env

env:
  PORT: "{port}"

commands:
  setup:
    - npm install
  start: node server.js
```

When the env file written by Treeline differs from the one seeded from the main repo, use the extended form:

```yaml
env_file:
  path: .env
  seed_from: .env.example
```

### Rails

```yaml
project: myapp
merge_target: develop     # branch that prune --merged checks against (auto-detected if omitted)
port_count: 2

env_file: .env.local

database:
  adapter: postgresql
  template: myapp_development
  name: "{template}_{worktree}"
  extra:
    test: "{database.name}_test"

redis:
  strategy: database      # Sidekiq has no key namespace: each worktree needs its own Redis DB

copy_files:
  - config/master.key

env:
  PORT: "{port}"
  DATABASE_NAME: "{database.name}"
  TEST_DATABASE_NAME: "{database.extra.test}"
  REDIS_URL: "{redis_url}"
  ESBUILD_PORT: "{port_2}"
  APPLICATION_HOST: "localhost:{port}"

commands:
  setup:
    - bundle install --quiet
    - yarn install --silent
  start: bin/dev
```

Rails apps using `dotenv-rails` (most do) will load the env file automatically at boot. No additional gems needed.

### Frontend SPA (no server resources)

```yaml
project: dashboard

env_file: .env.local

env:
  PORT: "{port}"

commands:
  setup:
    - npm install
```

## Configuration

### User config (`config.json`)

Controls allocation policy for your machine. Created automatically by `gtl init` or `gtl config`.

```json
{
  "port": {
    "base": 3000,
    "increment": 10,
    "reservations": {
      "salt": 3000,
      "truherd": 3002,
      "api-docs": 3004
    }
  },
  "redis": {
    "strategy": "prefixed",
    "url": "redis://localhost:6379",
    "databases": 16
  },
  "router": {
    "port": 3001
  },
  "test": {
    "parallel_workers": "auto"
  },
  "tunnel": {
    "default": "gtl",
    "tunnels": {
      "gtl": { "domain": "myteam.dev" }
    }
  },
  "worktree": {
    "path": ".worktrees/{branch}"
  },
  "editor": {
    "name": "cursor",
    "themes": { "salt": "Monokai" },
    "colors": { "salt/staging": "#7b241c" }
  }
}
```

**Worktree path:** `worktree.path` controls where `gtl new` and `gtl review` create worktrees. Supports `{project}` and `{branch}` interpolation. Relative paths resolve from the repo root. If the resulting path is inside the repo, Treeline automatically ensures the directory is in `.gitignore`.

```json
{
  "worktree": {
    "path": ".worktrees/{branch}"
  }
}
```

Without this setting, worktrees are created as siblings of the repo (e.g. `../myapp-feature-x`).

**Router config:** `router.port` sets the port the subdomain router listens on (default 3001). Port 443 is forwarded here by `gtl serve install`. `router.domain` must be `localhost` or a valid DNS suffix below a public suffix, such as `prt.dev` or `dev.example.com`. Wildcards, IP addresses, public suffixes such as `com` or `co.uk`, and whitespace are rejected because this value also limits the local CA's authority.

**Tunnel config:** `tunnel.tunnels` stores named tunnel configurations, each with a domain. `tunnel.default` selects which tunnel is used when no `--tunnel` flag is passed. Run `gtl tunnel setup` to add tunnels interactively. Use `gtl tunnel default <name>` to switch the active default. Use `gtl tunnel remove <name>` to delete a tunnel from config (does not affect the Cloudflare tunnel itself). Old configs (`tunnel.name`/`tunnel.domain`) are auto-migrated on first load.

**Editor detection:** `gtl init` auto-detects your editor (Cursor, VS Code, Zed, JetBrains) and stores `editor.name`. The menulet uses this for "Open in Editor" labels. If detection fails, no name is stored — override manually with `gtl config set editor.name cursor`. The `themes` and `colors` maps are per-project or per-branch overrides for the `editor.theme` and `editor.color` settings in `.treeline.yml`.

**Parallel test workers:** `test.parallel_workers` caps how many parallel workers a Rails test run in a worktree uses, so several agents testing at once don't each start one worker per CPU. gtl writes it into each worktree's env file as `PARALLEL_WORKERS` (which Rails' `parallelize` honours over its `workers:` argument) on `gtl setup`, `gtl env sync`, `gtl start` and `gtl restart`. The value is `auto` (the default: a quarter of the logical CPUs, at least 2), a positive number, or `off` (gtl writes nothing and removes a value it wrote). A project that sets `PARALLEL_WORKERS` in its `.treeline.yml` `env:`, or a worktree whose env file has its own `PARALLEL_WORKERS` line, keeps its value. `gtl config get test.parallel_workers` prints the resolved value and its source; `gtl doctor` shows what the current worktree gets.

```bash
gtl config set test.parallel_workers 6    # or auto, or off
```

**Port reservations** pin stable ports to specific projects or branches. A project-level key (e.g. `salt`) applies to the main repo. A `project/branch` key (e.g. `salt/staging`) pins a specific branch — useful for long-lived worktrees that need a known port. Branch-specific keys take priority over project-level keys. Reserved ports block the full `port.increment` range and are excluded from the dynamic pool so they never collide.

```bash
# Main repo always gets port 3000
gtl config set port.reservations.salt 3000

# The staging worktree always gets port 3020
gtl config set port.reservations.salt/staging 3020

# Another project's main repo
gtl config set port.reservations.truherd 3002
```

User config and registry live at the platform-appropriate location:

| Platform | Path |
|---|---|
| macOS | `~/Library/Application Support/git-treeline/` |
| Linux | `$XDG_CONFIG_HOME/git-treeline/` (defaults to `~/.config/git-treeline/`) |
| Windows | `%APPDATA%/git-treeline/` |

### Project config (`.treeline.yml`)

See [Framework examples](#framework-examples) for complete examples. Available fields:

| Field | Description |
|---|---|
| `project` | Project name (defaults to directory name). Once allocated, renaming triggers drift detection — see below |
| `merge_target` | Branch that `prune --merged` checks against (auto-detected if omitted); also the default base for `gtl new` when `worktree_base` is unset |
| `port_count` | Number of contiguous ports per worktree (default: 1) |
| `env_file` | Project-relative env file path (string shorthand, e.g. `.env.local`) — or map with `path` and `seed_from` when they differ. Absolute paths, `..` components, and symlinks escaping the project root are rejected |
| `database.adapter` | `postgresql` or `sqlite` |
| `database.template` | Source database to clone from (omit if no DB needed) |
| `database.name` | Naming pattern for the worktree's database — `{template}_{worktree}` — with `{template}` `{worktree}` `{project}` tokens. Mints `{database.name}` (alias `{database}`). Reads the older `database.pattern` key and migrates it in place |
| `database.extra` | Auxiliary databases (e.g. a Rails test DB), either a map of `name: pattern` entries — each minting `{database.extra.<name>}` — or a list of patterns, each minting `{database_N}` by position. Same tokens as `database.name` plus `{database.name}` (alias `{database}`) — extras render independently of each other, so one extra cannot reference another. Treeline names them, tracks them, and drops them on `release --drop-db` (including `_0..N` parallel-test shards), but never creates them. Extras keyed `test` or ending in `_test` are test databases: every release drops them and their worker copies (`_N`, `-N`, and parallel_tests' `N`), with or without `--drop-db` |
| `redis.strategy` | `database` or `prefixed`. Sets how this project's worktrees are isolated in Redis, overriding the user config's `redis.strategy`. Omit it to follow the user config. Any other key or value under `redis` is a config error, as is `{redis_prefix}` in `env` alongside `database` — see [Redis namespacing](#redis-namespacing-optional) |
| `copy_files` | Project-relative files copied from main repo to worktree. Paths must remain inside both roots; absolute paths, `..` components, and escaping symlinks are rejected |
| `env` | Key-value pairs written to the env file, with token interpolation |
| `commands.setup` | Shell commands run in the worktree after setup |
| `commands.start` | Whatever you'd type to boot the app — `bin/dev`, `npm run dev`, `foreman start`, etc. (used by `gtl start` and `--start` on `new`/`review`) |
| `editor.title` | Window title template — `{project}`, `{port}`, `{branch}`, `{url}`, `{router_url}` tokens (VS Code, Cursor) |
| `editor.color` | Title/status bar color — `"auto"` (deterministic from branch), or hex like `"#1a5276"` |
| `editor.theme` | Full IDE theme override (e.g. `"Monokai"`, `"GitHub Dark"`) |
| `hooks.pre_setup` | Commands run before `commands.setup` — abort setup on failure |
| `hooks.post_setup` | Commands run after all setup — warn on failure |
| `hooks.pre_release` | Commands run before resource release, on every release path (`release`, `release --project/--all`, `prune --merged`) — a failure aborts that worktree's release, unless `--force` (warn and release anyway) |
| `hooks.post_release` | Commands run after resource release, on every release path — warn on failure |
| `hooks.<name>.auto` | `true` to run this hook on every fresh `gtl start` (default: `false`, requires `--with`) |
| `hooks.<name>.pre_start` | Shell command(s) run before the supervisor launches — string or array of strings |
| `hooks.<name>.post_stop` | Shell command(s) run in reverse order when the supervisor exits (Ctrl+C) — string or array |
| `provision.apt` | Archive package names a host needs before setup (Linux; installed with `sudo apt-get`). Apt options, local package paths, and operands ending in `-` are rejected. Installs abort if they would remove an installed package. Skipped on macOS |
| `provision.services` | Service packages to apt-install and `systemctl enable --now` (Linux). Skipped on macOS |
| `provision.database.source` | A `database.sources.<env>` name to hydrate the template database from (preferred — real data) |
| `provision.database.hydrate` | Fallback shell command, run in the repo dir, to fill the template when no `source` is set (e.g. `bin/rails db:schema:load db:seed`) |
| `provision.database.auto` | Allow `gtl new`/`gtl setup` to run `source` hydration automatically when the template DB is missing (default `false` — pulling a remote dump stays opt-in) |
| `provision.database.template` | Template database name to create (defaults to `database.template` — the DB gtl clones worktree DBs from) |

### Interpolation tokens

Available in `env` values. A dotted token is a path to a field in this file; a
bare token is minted by treeline. Both spellings are permanent — neither is
deprecated.

| Token | Value |
|---|---|
| `{port}` | First allocated port |
| `{port_N}` | Nth allocated port (e.g. `{port_2}`) |
| `{database.name}` | The worktree's database, as named by `database.name` |
| `{database.extra.<name>}` | The auxiliary database declared under that name in a map-form `database.extra` |
| `{database}` | Alias for `{database.name}` |
| `{database_N}` | Nth database by position: `{database_1}` is the primary (alias for `{database}`), `{database_2}` the first entry of a list-form `database.extra`, and so on |
| `{redis_url}` | Full Redis URL |
| `{redis_prefix}` | Redis key prefix (if using prefixed strategy) |
| `{project}` | Project name |
| `{worktree}` | Worktree name |
| `{router_url}` | HTTPS router URL (e.g. `https://salt-feature.prt.dev`) — see note below |
| `{router_domain}` | Router base domain (e.g. `prt.dev` or `localhost`) |
| `{tunnel_host}` | Tunnel base domain (e.g. `gtltunnel.dev`) — empty if no tunnel configured |
| `{resolve:project}` | URL of another project's allocation (same-branch default, checks link overrides) |
| `{resolve:project/branch}` | URL of another project's allocation on a specific branch |

> **`{router_url}` vs `localhost:{port}` for your app's host:** Use `localhost:{port}` for your application's canonical host (e.g. `APPLICATION_HOST`, `APP_URL`). It works whether or not `gtl serve` is running and has zero external dependencies. Reserve `{router_url}` for values that specifically need the HTTPS router domain — CORS allowed origins, CSP directives, or cross-service display links.

### Project name drift detection

Once a worktree is allocated, the `project` name is stored in the registry and used for database names, Redis key prefixes, router URLs, and resolve links. If you rename `project:` in `.treeline.yml` without releasing and re-allocating, those persistent identifiers become stale.

`gtl start`, `gtl setup`, and `gtl env sync` detect this mismatch and prompt to revert `.treeline.yml` to the registry name. `gtl doctor` reports drift diagnostically.

To actually rename a project: release all worktrees (`gtl release --all --project <old-name>`), update `.treeline.yml`, then run `gtl setup`.

## Provisioning a host (optional)

`gtl setup` assumes the host already has what the project needs — Postgres with a
template database, the right language runtime, system libraries. On your own Mac
that's usually true. On a fresh box (a cloud VPS, a new machine, CI) it isn't.

`gtl provision` reads a `provision:` section from `.treeline.yml` and brings the
host up to that declared baseline. Every step checks before acting, so it's safe
to re-run:

```yaml
database:
  template: salt_development         # the DB gtl clones worktree DBs from
provision:
  apt: [libvips, imagemagick]        # system packages (Linux; needs sudo)
  services: [redis-server]           # apt-install + systemctl enable --now
  database:
    source: production               # hydrate the template from real data…
    hydrate: "bin/rails db:schema:load db:seed"   # …or this, if no source
```

- **apt / services** are Linux-only and are skipped with a note on macOS.
- **Runtimes** install via `mise` when the repo pins one (`.ruby-version`,
  `.tool-versions`, `mise.toml`, …) and `mise` is on `PATH`.
- **Template database**: if the template doesn't exist, it's created from
  `source` (reusing the `gtl db pull` machinery), else via the `hydrate`
  command, else empty (with a warning).

```bash
gtl provision --dry-run   # print the plan without acting
gtl provision             # apply it
```

Run it once when you first put a repo on a new host — after cloning, before
`gtl setup`. `gtl setup` and `gtl new` do **not** invoke the full plan
automatically. One exception: in repos with a `provision:` section, when the
template database is missing at worktree-creation time, the database step
runs on its own (for `source` hydration only with
`provision.database.auto: true`). If the template can't be produced — or the
repo has no `provision:` section — the worktree is created anyway with an
empty database and a warning explaining how to recover; pass `--strict` to
`gtl new` to fail hard instead.

## Database cloning (optional)

If your project uses PostgreSQL or SQLite, Treeline can clone your development database per-worktree.

**PostgreSQL** uses `createdb --template` to clone your database. This copies the full schema and seed data without running migrations, so each worktree gets a complete database in seconds.

**SQLite** clones by copying the database file. Set `database.adapter: sqlite` and `database.template` to the path of your SQLite database.

Set `database.template` in your `.treeline.yml` to enable cloning. Omit it entirely if your project doesn't need database isolation, or if you use migrations instead (e.g. `npx prisma migrate deploy` in `commands.setup`).

Use `--drop-db` with `gtl release` to clean up cloned databases. The template database itself is never dropped this way — on the main worktree the allocation's database *is* the template — so the clone source survives releases; remove it deliberately with `gtl db drop` if you really mean to.

Test databases are different: a test database never holds anything worth keeping, so every release (`gtl release`, `--archive`, `--project`/`--all`, `gtl prune`) drops the worktree's declared test databases (`database.extra` keys `test` or `*_test`) and their parallel worker copies (`<name>_N`, `<name>-N`, and the parallel_tests gem's `<name>N`), even without `--drop-db`. Only a name the project's naming scheme gives that worktree alone is dropped: a test name shared between worktrees, equal to the worktree's own development database, or belonging to the main checkout is left alone, and so is any name that could also be the development database of another existing worktree (with `database.name: "{template}_{worktree}"`, worktree `fix-flaky`'s test database `…_fix_flaky_test` is also worktree `fix-flaky-test`'s development database). A worker copy that is also another existing worktree's test database is left alone too (`…_swift_ridge2` is a copy of `…_swift_ridge`, but also worktree `swift-ridge2`'s own). A database a live worktree uses, the template, and the main checkout's databases are never dropped, a database with open connections is skipped rather than forced, and Postgres is never asked for a password interactively.

Test databases left behind by worktrees that are already gone are listed by `gtl db prune` (a dry run) and dropped by `gtl db prune --apply`. Only names that follow the project's naming scheme for a worktree's test database, for a worktree that no longer exists, are listed; `gtl doctor` shows the count. A name that could also be the development database of a worktree that is gone (which may hold work) is listed separately as ambiguous and dropped only with `--apply --include-ambiguous`. With `database.name: "{template}_{worktree}"` and `test: "{database}_test"` every leftover test database reads that way, so review the list before passing it. A project gtl cannot check keeps every database named after its template off the list.

## Redis namespacing (optional)

If your project uses Redis, Treeline can assign each worktree its own namespace to prevent key collisions.

**Prefixed** (default): All worktrees share Redis DB 0, keys are namespaced (`myapp:feature-x:...`). No limit on concurrent worktrees. Recommended when you run many worktrees.

**Database**: Each worktree gets its own Redis DB number (1 to `databases`-1). Use this if your app doesn't support key prefixing (e.g. Sidekiq, which discourages namespacing).

Slot capacity comes from your Redis `databases` directive (stock Redis is 16 → indices 0–15, so 15 usable worktree slots; db0 is reserved for the main worktree). When every slot is taken, `gtl new` fails with an explicit error rather than silently sharing a database — and `gtl status` flags any worktrees that already share a DB. To grow the pool, raise `databases` in `redis.conf`, restart Redis, then mirror the value so Treeline can use the new slots:

```
gtl config set redis.databases 64
gtl reallocate --all-registry --apply
```

Configure in your user config under `redis.strategy` and `redis.databases`.

The user config is a machine-wide default, and it cannot know which apps honor a key prefix. A project whose app only isolates one way should say so in `.treeline.yml`, where it applies on every machine:

```yaml
redis:
  strategy: database
```

The project's declaration overrides the user config for that project's worktrees. Under `prefixed`, the app has to apply `{redis_prefix}` to its own keys; `{redis_url}` alone points every worktree at DB 0. If the app reads only `{redis_url}`, declare `database`.

Under `database`, `{redis_prefix}` is empty, so a project that declares `database` cannot use that token in `env` — setup rejects it. A Redis DB does not scope pub/sub channels; namespace those with `{project}` and `{worktree}`. Main worktrees always use DB 0, whatever the strategy.

A worktree allocated before its project declared `database` holds a prefix and still shares DB 0. Its next `gtl setup` (or `gtl reallocate --apply`) moves it onto its own DB, keeps its ports and databases, and rewrites the env file; restart its dev server and workers to pick up the new `REDIS_URL`. `gtl switch` runs the same step. `gtl start`, `gtl restart`, `gtl env sync` and `gtl refresh` do not: they render the env file from the allocation as stored, so run `gtl setup` once in each existing worktree.

The declaration is read from the worktree's own `.treeline.yml`, so a worktree on a branch that predates it is not moved until that branch has it — merge or rebase first. If the pool is full, that setup fails with the same explicit error as `gtl new` until a slot is freed. If setup fails after the move, the DB stays reserved for the worktree; whatever next renders its env file — `gtl setup`, or `gtl start`, `gtl restart` and `gtl env sync` — writes the new `REDIS_URL`, and anything started before that needs a restart.

Only the project's declaration moves an existing worktree. Changing the user config's `redis.strategy` applies to worktrees allocated afterwards; reusing an allocation otherwise keeps the Redis isolation it has, and never takes a DB away — including when the worktree later switches to a branch without the declaration, where `{redis_prefix}` then renders empty.

Treeline does not clear a Redis DB when its worktree is released, so a slot can still hold the previous worktree's keys. Clear it before first use if that matters to your app (`redis-cli -n <db> flushdb`).

## Use with AI agents

Git Treeline is designed to support AI coding agents that work in worktrees. Any tool that creates worktrees — Conductor, Claude Code, Cursor — can use Treeline to ensure each worktree gets isolated resources.

### Agent context generation

`gtl init` (and `gtl clone` when it writes `.treeline.yml`) writes a short `## Git Treeline` section to `AGENTS.md` (created if it doesn't exist, appended otherwise). If `CLAUDE.md` exists but `AGENTS.md` doesn't, it appends there instead. The section tells agents to use `gtl port` for port discovery, lists the allocated env vars, and points at the MCP server, which carries the lifecycle rules. Nothing else writes it — not `gtl setup`, not `gtl new`.

`AGENTS.md` is read by Cursor, Claude Code, and Codex — one file covers all three. Use `--skip-agent-config` to opt out.

The section sits between `<!-- gtl:agent-context v<N> -->` and `<!-- /gtl:agent-context -->`, where `<N>` is the template's version. `gtl doctor` reports it as `current`, `stale` (an older version), `legacy` (an unmarked section written before markers) or `none` (fine: the MCP server carries the rules). To bring it up to date:

```bash
gtl init --refresh-agent-context
```

This runs in a repo that already has `.treeline.yml` and rewrites only gtl's section: the bytes between the markers, or a legacy section that is exactly what an older gtl wrote. It writes nothing else. A legacy section you have edited is left alone: a marked section is added beside it and gtl tells you to delete the old text by hand.

Agents can query the port programmatically:

```bash
PORT=$(gtl port)
curl http://localhost:$PORT/health
```

### Lifecycle hooks

Most agent frameworks support setup/teardown hooks:

```bash
# On worktree creation
gtl setup .

# On worktree teardown
gtl release . --drop-db
```

Every release drops the worktree's test databases, with or without `--drop-db`; `--drop-db` also drops its development database.

### Programmatic access

Use `--json` for machine-readable output:

```bash
gtl status --json          # allocations + supervisor state + port listening
gtl doctor --json          # config, allocation, runtime, diagnostics
gtl port --json            # {"port": 3000, "ports": [3000, 3001]}
gtl db name --json         # {"database": "myapp_feature_xyz"}
```

`gtl status --json` automatically probes port listening and supervisor state for each allocation — no `--check` flag needed.

### Conductor

```json
{
  "setup": "gtl setup .",
  "archive": "gtl release . --drop-db"
}
```

## CLI reference

| Command | Flags | Description |
|---|---|---|
| `gtl install` | | Set up git-treeline for this project and machine (config, hook, setup, optional HTTPS) |
| `gtl init` | `--project` `--template-db` `--skip-agent-config` `--refresh-agent-context` | Generate `.treeline.yml` (auto-detects framework, writes `AGENTS.md` section); `--refresh-agent-context` rewrites only gtl's agent section in an existing project |
| `gtl new <branch>` | `--base` `--path` `--start` `--open` `--no-setup` `--allocate-only` `--strict` `--dry-run` `--force`/`-f` | Create worktree + allocate + setup in one step; `--allocate-only` requires a fresh destination and defers environment/provisioning to `gtl setup --complete-allocation <generation>` |
| `gtl claim <branch>` | `--path` `--no-setup` | Fetch a branch and ensure a worktree exists at its latest commit — adopts (never creates) the branch and fast-forwards; idempotent, prints only the worktree path to stdout |
| `gtl review <PR#>` | `--path` `--start` `--open` `--no-setup` | Check out a GitHub PR into a worktree with full setup (requires `gh`) |
| `gtl switch <branch-or-PR#>` | `--setup` `--restart` | Switch worktree to a different branch or PR — fetches, checks out, refreshes env |
| `gtl setup [PATH]` | `--main-repo` `--dry-run` `--complete-allocation <generation>` | Allocate resources and configure a worktree (idempotent) |
| `gtl provision [PATH]` | `--dry-run` | Make a host meet a repo's declared prerequisites (apt/services/runtimes/template DB) before setup (idempotent) |
| `gtl release [PATH]` | `--drop-db` `--remove-worktree` `--project` `--all` `--force`/`-f` `--dry-run` `--archive` `--check` `--discard` `--json` | Free allocated resources (confirms before releasing unless `--force`). `--archive` removes the whole worktree, never uncommitted work, and prints JSON |
| `gtl port` | `--json` | Print the allocated port for the current worktree |
| `gtl refresh` | `--dry-run` `--force`/`-f` | Re-allocate all worktrees with current reservations; restarts supervised servers |
| `gtl doctor` | `--json` `--fix` `--read-only` | Check config, allocation, runtime, and diagnostics |
| `gtl update` | `--check` `--json` | Update git-treeline via the package manager it was installed with (Homebrew or `go install`); `--check` only reports |
| `gtl status` | `--project` `--json` `--check` `--watch` `--interval` | Show allocations across projects |
| `gtl worktrees` | aliases: `wt` | Interactive TUI picker for worktrees (grouped by project) |
| `gtl where <branch>` | | Print path to a worktree by branch name (use `project/branch` to disambiguate) |
| `gtl prune` | `--stale` `--merged` `--drop-db` `--remove-worktree` `--force` | Remove orphaned allocations |
| `gtl start` | `--await` `--await-timeout` | Run `commands.start` under supervisor (or resume). `--await` blocks until TCP-ready. |
| `gtl stop` | `--kill` | Stop the server process (supervisor stays alive). `--kill` shuts down the supervisor entirely. |
| `gtl restart` | | Restart the server process in the original terminal |
| `gtl open` | | Open current worktree in browser (prefers serve HTTPS URL) |
| `gtl clone <url>` | (passthrough to git) | Clone + detect framework + init + setup in one step |
| `gtl env` / `gtl env show` | `--json` `--template` `--read-only` | Print env file with Treeline-managed key annotations |
| `gtl env sync` | | Re-sync env file and editor settings from `.treeline.yml` |
| `gtl env set KEY=VALUE...` | `--seed` | Set values in this worktree's env file, or the main repo's seed file with `--seed` |
| `gtl env unset KEY...` | `--seed` | Remove keys from this worktree's env file, or the main repo's seed file with `--seed` |
| `gtl routes` | `--json` `--read-only` | Show routing URLs for the current worktree (all ports + tunnel) |
| `gtl resolve <project> [branch]` | `--json` | Look up another project's allocated URL |
| `gtl link <project> <branch>` | `--restart` `--json` | Override resolve target for a project |
| `gtl unlink <project>` | | Revert resolve override to same-branch default |
| `gtl completion <shell>` | | Output shell completion script (bash, zsh, fish, powershell) |
| `gtl serve` | | Local HTTPS subdomain router (`https://{branch}.prt.dev`) |
| `gtl serve install` | | One-time setup: CA trust, port forwarding, background service |
| `gtl serve status` | | Show router routes and service health |
| `gtl serve uninstall` | | Remove CA trust, port forwarding, and service |
| `gtl serve restart` | `--pf` `--if-installed` | Restart the router daemon (verifies it answers before reporting success) |
| `gtl serve reload-pf` | | Reapply the 443→router port-forwarding rules (macOS pf / Linux iptables) |
| `gtl serve logs` | `--follow`/`-f` | Print or tail the router log (journalctl on Linux) |
| `gtl serve hosts sync` / `clean` | | Add/remove managed `/etc/hosts` entries for the router domain |
| `gtl serve alias [name] [port]` | `--remove` | Add/remove/list static subdomain aliases. Port auto-detected from current directory when omitted |
| `gtl proxy <port> [target]` | `--tls` | Forward traffic from a stable port to a worktree port |
| `gtl tunnel [port]` | `--domain` `--tunnel` | Expose a local port via Cloudflare tunnel (quick or named) |
| `gtl tunnel setup` | | Interactive setup for named tunnels with BYO domain |
| `gtl tunnel status` | | Show all tunnel configurations and readiness |
| `gtl tunnel default [name]` | | Get or set the default tunnel configuration |
| `gtl tunnel remove <name>` | | Remove a named tunnel from local config |
| `gtl share [port]` | `--tunnel` `--tailscale` | Private share URL (Cloudflare token-gated or Tailscale tailnet) |
| `gtl config` | | Show or initialize user-level config |
| `gtl db` | `name` `reset` `restore` `drop` (`reset`/`restore`/`drop` take `--force`/`-f` `--dry-run`) — `name --json` | Manage worktree databases |
| `gtl db prune` | `--apply` `--yes` `--include-ambiguous` `--project` | List test databases left behind by worktrees that are gone; `--apply` drops them after confirmation (`--yes` without a terminal) |
| `gtl list` | `--json` | Scriptable, non-interactive list of all registered worktrees |
| `gtl nuke` | `--force`/`-f` | Machine-wide recovery: kill processes holding gtl ports and clear stale supervisors |
| `gtl relate <target>` | `--from` `--type` | Link the current worktree to another (durable, survives archive/recreate) |
| `gtl unrelate <target>` / `gtl related` | `--json` | Remove a relationship / list the current worktree's relationships |
| `gtl rename <new-name>` | | Rename the project across registry, reservations, and databases |
| `gtl reallocate [PATH...]` | `--apply` `--all-registry` | Preview (default) or apply re-allocation for specific worktrees |
| `gtl registry` | `validate` (`--json`) `repair` `forget <path>` | Inspect and repair the allocation registry |
| `gtl dashboard` | aliases: `dash`, `ui` | Interactive TUI for monitoring and managing all worktrees |
| `gtl mcp` | | MCP server for AI agents (started automatically by your editor) |
| `gtl version` | | Print version |

`routes`, `env`, `env show`, and `doctor` accept `--json --read-only` for
non-writing introspection: no configuration migrations, state-directory changes,
update checks, or lifecycle hooks. This flag requires JSON and cannot combine
with `--fix` or `--template`; it does not apply to `env sync` or lifecycle commands.
Malformed or unreadable configuration and registry files fail instead of silently
using defaults. Missing files keep their usual defaults or missing-allocation
behavior. Runtime health probes still run; this is not an offline mode.

## Acknowledgments

Special thanks to [Josh Ferrara](https://github.com/joshferrara) for early feedback that shaped the direction of the project.

## License

MIT License — see [LICENSE.txt](LICENSE.txt).
