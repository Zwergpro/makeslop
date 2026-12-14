# makeslop — Command & Runtime Reference

Commands, configuration, and runtime behavior.

## Requirements

- A reachable Docker daemon (`DOCKER_HOST` or `/var/run/docker.sock`). The Docker CLI is not required.
- A local image. Build or pull one yourself; makeslop does neither. See [custom images](#using-a-custom-docker-image).
- **Background mode (`makeslop bg`)**: To run and reattach to a background session,
  install [zmx](https://zmx.sh/getting-started) on `PATH` **inside the container image**.
  The host does not need zmx, and foreground `makeslop run` does not require it.

---

## Commands

### init

Registers the current directory and creates structural `shared/` and `workspaces/` directories
under `~/.makeslop/`. The workspace cache starts empty. A new `.makeslop.yaml` enables the default
secret-scan patterns and has empty `cache.shared`, `cache.local`, and `cache.static` lists.
Existing regular configs and stored data are preserved; symlinked configs are rejected.

- If `pwd` is already a subdirectory of a registered workspace, the existing workspace's cache path
  is returned (idempotent, no mutation).
- Otherwise a new entry is added to `settings.json`, the cache directory is created, and its
  absolute path is printed to stdout.
- If no global image is configured, a non-blocking note is printed to stderr (suppressed by `--quiet`);
  `init` still succeeds:
  ```
  note: no image configured — run 'makeslop config set image <ref>'
  ```
- Prints to stderr (suppressed by `--quiet`): `registered <name> — run 'makeslop run'`
  (emitted on both fresh registration and re-init of an existing workspace).

**Flags:**
- `--out-of-home` — bypass the home-directory guard (see [security.md](security.md#home-directory-guard))

---

### run

From within a registered workspace, launches an interactive, project-scoped Docker container with
the workspace source tree mounted in. Persistent mounts are opt-in through `cache.shared`,
`cache.local`, and `cache.static` in the selected project config; there are no implicit agent or content
mounts. See [Cache layout](#cache-layout). Static environment values and host-passthrough
variables can be injected via the `environments:` block — see
[Environment variables](#environment-variables-environments-block-in-makeslopyaml). The
container's network is set by `network_mode` / `networks` — see
[Container networking](#container-networking-network_mode--networks-in-makeslopyaml).

- Exits with the container's exit code.
- Refuses to launch when stdin or stdout is not a TTY (see [TTY policy](#tty-policy)).
- **Image resolution:** use the first nonblank image from `-i/--image`, `image:` in the selected
  project config, and the global `image` setting. There is no default image; if none is set,
  `run` exits non-zero (this applies to `--dry-run` too):
  ```
  makeslop: no image configured — run 'makeslop config set image <ref>' or pass -i/--image
  ```
  The resolved value must be a valid image reference (lowercase name, optional tag/digest, no
  leading `-`). A CLI image does not bypass an invalid project config. See
  [Project images and config files](#project-images-and-config-files).
- If no ancestor directory is registered, exits non-zero with a hint to run `makeslop init`.
- Before launching, performs these pre-flight checks:
  1. Daemon reachability (`— is docker running?`)
  2. Image existence in the local daemon. makeslop never builds or pulls; a missing image fails
     with:
     ```
     makeslop: image "<ref>" not found locally — build or pull it (e.g. 'docker pull <ref>')
     ```
  3. Network targets from the selected project config, when set: the `container:` target must
     be running and each named network must exist (see
     [Container networking](#container-networking-network_mode--networks-in-makeslopyaml)).
- `--dry-run` skips the pre-flight checks and the TTY check (printed == executed invariant).

**Flags:**
- `--dry-run` / `-n` — print the equivalent shell command and exit without launching the container
- `--image` / `-i <ref>` — container image to run (overrides the project and global images; not persisted)
- `--config` / `-c PATH` — [replace](#project-images-and-config-files) the main project's `.makeslop.yaml`
- `--out-of-home` — bypass the home-directory guard (for the current project and all joined projects)
- `--join` / `-j <path>[:ro|:rw]` — also mount another makeslop project at
  `/workspace/<basename>`; repeatable. See [Joined projects](#joined-projects---join)

---

### bg — background terminals

From a registered project, launch the container and attach by its UUID only if launch succeeds:

```sh
id=$(makeslop bg run --name backend) && makeslop bg attach "$id"
```

The configured `shell` opens in zmx in the main project's workdir. Launch your agent from that
shell. Press **Ctrl-\** with the default zmx bindings, or close the host terminal, to disconnect
without ending the session. After a successful launch and detach, use `makeslop bg attach backend`
to return to the same shell and whatever is running in it. Multiple attached clients share the
same input and output.

| Command | Behavior |
|---|---|
| `bg run [--name <alias>] [--attach]` | Create a new container, optionally with an alias, and wait for the zmx terminal to be ready. By default stdout is exactly the UUID and a newline. `--attach` connects immediately and prints the UUID to stderr before terminal output, even with `--quiet`. |
| `bg ls [options]` | List running background containers on the selected daemon, newest first. |
| `bg attach <uuid\|name>` | Connect to the zmx session. If it is missing while the container is still running, zmx can open a fresh configured shell instead. This does not start a stopped container. |
| `bg exec [OPTIONS] <uuid\|name> [--] COMMAND [ARG...]` | Run an independent command in a running container, without reattaching to zmx. Foreground execution returns the command's exit status. |
| `bg ssh-proxy <ms-target>` | OpenSSH `ProxyCommand` for a running background container. No Docker TTY; stdout carries only SSH bytes and diagnostics go to stderr. Preserves the server process's exit status. |
| `bg stop [options] <uuid\|name>...` | Stop containers and end their processes. Still visible with `bg ls -a`. Already stopped is a no-op. |
| `bg start [options] <uuid\|name>...` | Start stopped containers and open fresh shells. If already running with a ready session, leave it alone. If running without a ready session, use `restart`. |
| `bg restart [options] <uuid\|name>...` | Start fresh sessions, keeping the same UUIDs and writable container layers. |
| `bg remove [-f] <uuid\|name>...` (alias `bg rm`) | Delete containers and their writable layers, freeing their aliases. Does not remove volumes, unregister workspaces, or delete host files or caches. |
| `bg prune [--current] [-f]` | Confirm and remove a fixed list of stopped makeslop containers and their writable layers. Takes no targets. |

`start`, `stop`, `restart`, and `remove` require at least one exact alias or full makeslop UUID.
They resolve all targets before acting, then process each distinct container once in the order
it first appeared. They continue after individual failures, identify failed targets on stderr
(even with `--quiet`), and exit nonzero if any target failed. Cancellation stops further work.
Successful operations without attachment print nothing.

`start` and `restart` accept `-a, --attach` with exactly one target. They check that stdin and
stdout are terminals before resolving the target or changing its state. Once the session is
ready, they attach to that same container without printing a UUID banner. A failed start or
attachment does not remove the container.

For `stop` and `restart`, `-t, --timeout SECONDS` sets the grace period: `-1` waits
indefinitely, `0` forces an immediate stop, and positive values set the wait in seconds.
`-s, --signal SIGNAL` sets the stop signal. Leave these flags unset for Docker's defaults.
Timeouts below `-1` and blank signals are rejected. Restarting an already stopped container
just starts it; stop options do not affect startup.

`remove` and `rm` reject running containers by default. Stop them first or use
`-f, --force` to allow removal while running. Paused, restarting, removing, and unknown
states are rejected even with `--force`.

`bg prune` selects containers in `created`, `exited`, or `dead` state on the selected daemon,
including containers that have never started. By default it checks all projects without reading
workspace settings. `--current` uses the same exact registered project-name match as
`bg ls --current`. This matches labels, not ownership. If workspace lookup fails, prune stops
before listing; it does not fall back to all projects.

If nothing matches, `bg prune` succeeds silently without reading stdin. Otherwise it lists the
candidates on stderr (UUID, name, project, and state), replaces control characters with `?`,
and prompts once, even with `--quiet`. Only `y` or `yes`, ignoring case and surrounding
whitespace, confirms. A final reply does not need a newline. An unconfirmed reply, including a
blank line, cancels successfully. EOF without a reply or an I/O failure during confirmation
fails without removing anything. With `bg prune`, `-f, --force` only skips confirmation and never
reads stdin. Unlike `bg remove --force`, it never forces Docker removal.

Prune only attempts the containers from the original list. Before removing each one, it
rechecks its identity and state. If a candidate disappeared, was replaced, or is now running,
prune reports a failure without removing or substituting it. Prune prints one full makeslop
UUID per successful removal to stdout, even with `--quiet` or `-f`. It reports failures
by UUID on stderr, continues to the other candidates, and exits nonzero if any failed.
Cancellation stops further removals. Prune frees aliases and deletes the writable layers, not
volumes, host files, caches, or workspace registrations.

By default, `bg ls` lists running containers across all projects, newest by creation time first,
then by UUID (ascending) for ties. Use `bg ls -a` (`--all`) for the previous all-states listing,
or `bg ls -aq` to print only full UUIDs, one per line. Global `--quiet` does not change stdout.

| Output option | Output per match | No matches |
|---|---|---|
| Default or `--format table` | Aligned `UUID`, `NAME`, `PROJECT`, `STATE`, and `IMAGE` columns | Header only |
| `-q`, `--ids` | Full makeslop UUID and newline, no header | Empty stdout |
| `--format json` | JSON Lines: one JSON object per line, not an array | Empty stdout |
| `--format TEMPLATE` | One Go `text/template` rendering followed by a newline, no automatic header | Empty stdout |

JSON and templates expose only `UUID`, `Name`, `Project`, `State`, and `Image`, all strings.
`Name` is empty for unnamed containers; `-` is only a table placeholder. The table replaces
control characters with `?`; JSON escapes them and templates receive the original values.
For example, `makeslop bg ls --format '{{.UUID}} {{.Name}}'` prints the UUID and alias for each match.
An explicit `--format` cannot be empty or combined with `-q` (`--ids`), even for `--format table`.
A valid query with no matches succeeds.

Repeat `--status STATE` or `-f status=STATE` to select states. These forms combine, override the
running-only default, and narrow `--all`. Valid states are `created`, `running`, `paused`,
`restarting`, `removing`, `exited`, and `dead`. `-l` (`--latest`) takes the newest match, and
`-n N` (`--last N`) takes up to N matches, where N must be positive. Limits apply after filtering
and cannot be combined. Without an explicit status selection, `--all` or either limit includes
all states.

Repeat `-f KEY=VALUE` (`--filter`) once per value. Filters are case-sensitive and literal; only
the first `=` separates the key and value. Values for one key match with OR; different keys match
with AND. `name` matches an alias substring (unnamed containers never match); `project` matches
an exact project label; `status` selects a state; `image` matches an exact image reference; `id`
matches the full makeslop UUID or a prefix of it, never a Docker ID. All matching rows are
eligible, even if a UUID prefix matches more than one container.

`bg ls --current` resolves symlinks in the working directory and uses the nearest registered
workspace. A container's project label must exactly match that workspace's registered name, in
addition to any `-f project=...` filters. This matches labels only; it does not verify ownership.
The command fails outside a registered workspace, if that workspace has no name, or if settings
cannot be loaded. Without `--current`, listing does not read workspace settings, even with a
`project` filter.

An alias must be 1–60 lowercase ASCII letters, digits, or hyphens and must start and end with a
letter or digit. Explicitly empty and UUID-shaped names are invalid. An alias belongs to one
container on the selected daemon, even while stopped. Use `bg ls -a` to find stopped containers
that still hold aliases. Removing the container frees the alias.

Management commands work outside the project. Targets must match an exact alias or a full UUID;
there are no partial matches or implicit project aliases. Docker names and IDs aren't used as
targets. An ambiguous alias is rejected; use the full UUID from `bg ls -a` to select the container.
`attach`, real `run --attach`, `start --attach`, and `restart --attach` require a TTY.

`bg exec` requires a command. Place makeslop flags before the UUID or name. After the target,
`bg exec` consumes one optional `--` separator, then passes the command and its arguments through
unchanged. Foreground execution requires a local TTY on stdin and stdout unless you disable the
TTY with `-T` (or `--tty=false`). Detached execution (`-d`) does not require a local terminal.

| Flag | Behavior |
|---|---|
| `-i`, `--interactive` | Keep stdin open by default. Use `--interactive=false` to disable stdin. |
| `-t`, `--tty` | Allocate a pseudo-TTY (the default). Can be combined with `-i` as `-it`. |
| `-T`, `--no-tty` | Disable pseudo-TTY allocation, keeping stdout and stderr separate and allowing piped stdin. Cannot be combined with an explicit `--tty` when both flags are true. |
| `-d`, `--detach` | Start the command without connecting local streams or waiting for the exit status. |
| `-e`, `--env KEY=VALUE` | Set an environment variable for this process only. Repeat for multiple variables. |
| `-w`, `--workdir PATH` | Override the container's working directory for this process only. |

`bg exec` always uses the container's sandbox user. It does not support user, privileged,
or replica index overrides.

`bg ssh-proxy` accepts `ms-<alias>` or `ms-<full-uuid>`. It strips exactly one `ms-` prefix:
`ms-ms-backend` targets alias `ms-backend`, not `backend`. Missing or ambiguous targets fail
without a fallback, and the proxy does not start, resume, or reattach to a container. See
[SSH setup](../README.md#connect-with-ssh-or-rex) for the `Host ms-*` rule and key provisioning.

`bg run` accepts the same `--image`, `--config`, `--join`, `--out-of-home`, and `--dry-run` options as `run`.
Dry runs do not connect to Docker, create a cache, or attach. They show a Docker command with an
example UUID and validate and display the alias label if `--name` is supplied. They do not check
alias availability. New background containers use the same sandbox and mount policy as foreground
containers.

Exiting the persistent **shell** stops the container; exiting an agent launched from it returns
to that shell. Start and restart reuse the original mounts, environment, and secret masks. They
**do not rescan files or read new configuration**. Stop the old container and run `bg run` again to
apply changed policy or mask newly added secrets. To reuse an alias for the new container, remove the
old container first. Attach and detach do not make state survive a container stop. See
[background session security](security.md#background-sessions).

---

### status

Runs an ordered health check and reports the result. CI-safe; does not require a TTY.

Checks (in order):
1. Daemon reachability — **blocking**
2. Base config (`settings.json`) presence — absent or corrupt is blocking (`✗`)
3. Image — **blocking**. Uses the same precedence as `run`: `-i/--image`, the selected project
   config's `image:`, then the global `image` setting. Fails if no image is configured, the
   reference is invalid, settings are unreadable without an explicit image, the daemon is down,
   or the image is missing locally (same "build or pull it" hint as `run`). Passing `-i` lets
   the image check run even when `settings.json` is absent or corrupt. If the project config fails
   to load, the image check is skipped and the network check fails.
4. Workspace registration — **blocking**
5. Secret scan summary — non-blocking. Uses the selected project config. If it fails to load,
   the warning (`!`) names the config and gives the cause.
6. Network — **blocking**. Uses the selected project config. `–` when the workspace is unresolved
   or neither `network_mode` nor `networks` is set; `✓` without a daemon call for the built-in
   modes (`bridge`, `host`, `none`, `default`). Otherwise `status` checks the `container:` target
   or named networks like `run` does, and a failure shows the same hint. If such a target needs
   checking and the daemon is down, the row is `✗ cannot check — daemon unreachable`. A config
   load error gives `✗ cannot check — <file> not loaded (see secret scan)`, so `status` is not
   ready on a config that `run` would reject.

Each check emits one aligned line with a glyph (`✓ ✗ ! –`). A final verdict line names the next
action. Exit code is 0 when all blocking checks pass.

**Flags:**
- `--json` — emit `{"checks":[{"name","state","detail"}...],"ready":bool}`; exit code still
  reflects readiness
- `--image` / `-i <ref>` — image to check (overrides the project and global images)
- `--config` / `-c PATH` — [replace](#project-images-and-config-files) the main project's `.makeslop.yaml`

---

### ls

Lists all registered workspaces in an aligned table. CI-safe; does not require a TTY or a live
Docker daemon.

Output columns: `NAME`, `PATH`, `CREATED` (UTC, format `2006-01-02 15:04 UTC`). Rows are sorted
by workspace name.

When no workspaces are registered, a nudge is printed to stderr and stdout stays empty:

```
no workspaces registered — run 'makeslop init'
```

The nudge is suppressed by `--quiet`; stdout stays empty in all cases (pipe-safe).

**Flags:** inherits `--quiet` (root-level persistent flag).

---

### remove

Unregisters a workspace **by name** and deletes its per-workspace cache directory
(`~/.makeslop/workspaces/<name>/`). Does not require a TTY or a live Docker daemon.

```sh
makeslop remove <name>
makeslop rm <name>       # alias
```

- Takes the workspace name as printed by `makeslop ls` (the `NAME` column).
- Removes the registry entry from `settings.json` under a file lock.
- Deletes the cache directory (`os.RemoveAll`) after the lock releases — idempotent if the
  directory was already deleted manually.
- Prints `removed <name>` to stderr on success (suppressed by `--quiet`).
- If the name is not registered, exits non-zero with:
  ```
  no workspace named "<name>" — run 'makeslop ls'
  ```
- **No confirmation prompt** — deletes immediately (CI-safe).
- **Always deletes the cache dir** — there is no opt-out flag.

**Residual:** if the `os.RemoveAll` step fails after the registry entry is already deleted,
re-running `remove <name>` will report "no workspace named" because the entry is gone. The error
message includes the cache-dir path so the user can delete it manually.

**Flags:** inherits `--quiet` (root-level persistent flag).

---

### config

Manages persistent settings in `~/.makeslop/settings.json`. Works without a prior `init`.

- `makeslop config` / `makeslop config list` — print all current effective settings as
  `key = value` lines.
- `makeslop config set <key> <value>` — validate and persist a setting.

**Configurable keys:**
- `image` — fallback container image reference, e.g. `claudebox` or `my-org/agent:latest`
  (**no default**). A project image or `-i/--image` takes precedence. `config set` rejects empty
  values and invalid references; unset shows as `image = ` in `config list`.
- `shell` — shell to exec in the container (default: `/bin/zsh`)
- `tmp_dir_size` — size of the `/tmp` tmpfs (default: `100m`)

Accepted `tmp_dir_size` forms: `100m`, `2g`, `512k`, `1048576` (bare number = bytes).

`config set` self-heals via `Save`'s `MkdirAll` (creates `~/.makeslop/` if absent).
`config list` reads only; it does not write and does not create the directory.

---

### version

Prints the version string stamped at build time via
`-ldflags "-X main.version=$(git describe --tags --always --dirty)"`. Prints `dev` when built
without ldflags (e.g. via a plain `go build`).

---

## Setup flow

Normal first-run order:

1. Build or pull an image yourself, e.g. `docker build -t claudebox examples/claudebox` from a
   clone of this repo.
2. `makeslop config set image <ref>`.
3. `makeslop init` in the project directory.
4. `makeslop run`.

Steps 2 and 3 can happen in either order. You can also skip step 2 and set an image in the
project config or pass `-i/--image`. `init` only notes an unset global image; `makeslop status`
reports what is still missing before launch.

### Project images and config files

`run`, `bg run`, and `status` use the first nonblank image from `-i/--image`, the selected
project config's top-level `image:` string, and the global `image` setting. There is no built-in
image, no automatic pull, and neither override writes global settings.

By default, the main project config is the optional `.makeslop.yaml` at the registered project
root. `-c/--config PATH` replaces that file; it does not merge with it or change the registered
root. Relative flag paths resolve from the physical invocation directory, including when you run
from a subdirectory. Absolute paths and files outside the project are allowed. Relative paths in
YAML still resolve from the registered root, and the secret scan still walks that root. Joined
projects keep their own `.makeslop.yaml` files and do not supply the image.

An explicit path cannot be empty and must name a regular, non-symlink file. Missing, unreadable,
or invalid explicit files fail with a diagnostic identifying the selection. There is no fallback
to the default file, and `-i` does not bypass config errors.

For example, set the image in `profiles/dev.yaml` under the registered root. Include any masking
and other settings the profile should use; none are inherited from `.makeslop.yaml`.

```yaml
image: agentbox:dev
```

Run these from the project root to check or launch the same profile:

```sh
makeslop status -c profiles/dev.yaml
makeslop run -c profiles/dev.yaml
makeslop bg run -c profiles/dev.yaml
```

### `.makeslop.yaml` validation

Invalid `.makeslop.yaml` configurations are hard errors, so masking is never silently lost. Full
details are in [security.md](security.md#project-local-exclusions).

**Path-style scan patterns error.** Entries in `exclude.scan.patterns` that contain `/` are
rejected at startup, because Scan matches basenames only. Move path-style
patterns to `exclude.files` for specific paths, or rewrite them as basename globs:

```
# Error: projectconfig: scan pattern "secrets/*.pem" contains a path separator — patterns match basenames only
```

Fix: replace `secrets/*.pem` with `*.pem` (or add `secrets/my.pem` to `exclude.files`).

**Symlinked `.makeslop.yaml` errors.** If `.makeslop.yaml` is a symlink, both `makeslop init`
and `makeslop run` exit with an error. Replace the symlink with a regular file:

```sh
cp --remove-destination "$(readlink .makeslop.yaml)" .makeslop.yaml
```

---

## Cache layout

All persistent mounts are opt-in. An absent/empty `cache:` block mounts nothing:

```yaml
cache:
  shared:
    - .claude
    - .codex
    - .config/tool
  local:
    - docs
    - .claude
  static:
    - "~/.claude.json:~/.claude.json"
    - "./tools:/opt/tools"
```

```text
~/.makeslop/
├── settings.json
├── shared/
│   ├── .claude/
│   ├── .codex/
│   └── .config/tool/
└── workspaces/
    └── <basename>-<sha256[:6]>/
        ├── docs/
        └── .claude/
```

`shared` directories are reused by every project requesting the same name. `local` directories
belong to the registered workspace and mount beneath that project's container root. Managed
names may contain nested paths, but cannot be absolute or contain `.`/`..` components, tildes,
colons (except the mode suffix below), or control characters. Directory names are normalized;
duplicates fail even when their mount modes differ.

On a real `run`, missing managed directories are created empty after image/network preflight.
Existing contents are preserved; nothing is copied from the project, host home, or image.
Mounts hide any existing content at their container destinations. Managed storage cannot contain
symlink components beneath the resolved makeslop base; existing sources must be real directories.
`run --dry-run` checks and prints mounts without creating directories, even on first use.

Every entry accepts an optional `:ro` (read-only) or `:rw` (read-write) suffix; omitting it
means `:rw`. For example:

```yaml
cache:
  shared: [.claude:rw]
  local: [docs:ro]
  static: ["./tools:/opt/tools:ro"]
```

The suffix controls writes through the container mount, not host filesystem permissions.
Missing shared/local directories are still created on real runs even for `:ro` mounts.
Unknown modes and extra colon-separated fields are rejected; colons within paths are unsupported.

`static` entries use `host-path:container-path[:ro|:rw]`.
**Static sources must already exist**: regular files mount as files, directories as directories;
missing paths and special files fail. Host symlinks resolve to their existing targets.
Prepare a `.claude.json` file yourself before requesting the example bind.

- Relative host paths resolve from the registered project root, including when invoked below it.
- Host `~` and `~/...` refer to the host user's home.
- Container `~` and `~/...` expand to `/home/user`, not a home discovered from the image.
- Relative container destinations resolve beneath the main project's container root, not the
  invocation directory: `settings.json` and `./settings.json` both mean
  `/workspace/<registered-name>/settings.json`. Nested paths are supported; relative paths
  cannot escape the project root with `..`. Mounting over the project root itself is prohibited.
- Absolute container destinations are used as given (after path normalization). The supported
  tilde forms still refer to `/home/user`; `~otheruser` is invalid.
- Paths are not shell-evaluated; environment variables are not expanded. Quote YAML strings when
  needed. Spaces, commas, and quotes in valid paths are preserved.

For example, to expose a host settings file read-only in the project directory:

```yaml
cache:
  static: ["~/.makeslop/settings.json:./settings.json:ro"]
```

No backward compatibility is provided for `cache.content`, `cache.agent`, or `init --global-only`.
Old config keys fail validation. Legacy cache data is **not moved, deleted, or mounted implicitly**;
move it manually or use an explicit static bind to its existing location. `remove` still deletes
that workspace's cache directory, including any static source deliberately placed inside it;
it leaves shared storage and external static sources alone.

---

## Container layout and mount table

The workdir is `/workspace/<name>`, where `<name>` is the registered workspace's cache-dir basename.
For the configuration above:

| Host | Container | Group |
| --- | --- | --- |
| `<projectRoot>` | `/workspace/<name>` | always |
| `<projectRoot>/.makeslop.yaml` | `/workspace/<name>/.makeslop.yaml` | read-only policy, when present |
| empty tmpfs | `/workspace/<name>/.git/hooks` | hooks mask, when `.git` is a directory |
| `~/.makeslop/shared/.claude/` | `/home/user/.claude/` | shared |
| `~/.makeslop/shared/.codex/` | `/home/user/.codex/` | shared |
| `~/.makeslop/shared/.config/tool/` | `/home/user/.config/tool/` | shared |
| `~/.makeslop/workspaces/<name>/docs/` | `/workspace/<name>/docs/` | local |
| `~/.makeslop/workspaces/<name>/.claude/` | `/workspace/<name>/.claude/` | local |
| `<host-home>/.claude.json` | `/home/user/.claude.json` | static file |
| `<projectRoot>/tools/` | `/opt/tools/` | static directory |

Cache mounts are emitted shared, local, then static, retaining list order. Secret masks follow
the mounts they cover. Duplicate, nested, or overlapping cache destinations fail instead of
using last-entry-wins behavior. Explicit excludes that overlap cache destinations also fail,
even when their host paths do not exist. Automatic scan masks retain their established precedence.

Cache destinations cannot replace `/`, the home, `/workspace`, a project root or its ancestors,
policy config/hook paths, or `/tmp`, `/proc`, `/sys`, `/dev` and their subtrees. Destinations inside
joined projects are rejected. Only the main project's cache config applies; joins add their root,
policy mounts, and masks without cache overlays. See [Joined projects](#joined-projects---join).

Shared caches are writable across participating projects. They can expose credentials and allow
cross-project modification. Neither shared/local cache contents nor arbitrary static sources
are secret-scanned. See [security](security.md#cache-mounts).

---

## Joined projects (`--join`)

`makeslop run` and `makeslop bg run` can mount other makeslop projects at
`/workspace/<basename>`, next to the current project, which remains the workdir. To save joins,
add an optional top-level list to the main project's config:

```yaml
join: ["../lib:ro", "../util"]
```

For one-off joins, repeat `-j <path>[:ro|:rw]` on the command line. Joins from the selected main
config come first in list order, followed by CLI joins in flag order.

```sh
makeslop run -j ../tools:ro
```

The default mode is writable. The suffix is recognized only when the final `:` segment is `ro`
or `rw`. Thus `foo:bar` is a path, and `foo:ro:rw` names a directory literally called `foo:ro`.
Relative configured paths resolve from the main project root. Relative CLI paths resolve from
the physical current directory, even when the shell's `$PWD` contains a symlink. The resolved
path sets the mount name. The shell expands `~` in `-j ~/lib`, but generally not in `--join=~/lib`;
makeslop itself does not expand it.

Each join must be a directory with a regular, non-symlinked `.makeslop.yaml`. Only its `exclude:`
settings apply, and only within that join. Its `cache:`, `environments:`, `network_mode`, and
`networks` settings are ignored; the current project's config controls those settings. A joined
project's `join:` list is not followed. Nonempty cache, environment, or network settings produce
one combined notice unless `--quiet` is set.
Ignored static cache sources are not checked for existence. Config and symlink warnings remain
visible under `--quiet` and name the join.

Roots cannot overlap the current project, the makeslop data directory, or another join. Mount
basenames must also be unique and differ from the current workspace name. Path and inode checks
catch case aliases and aliases of a root or its ancestors; a bind mount sourced from a
subdirectory can escape this check. See [Joined projects in the security guide](security.md#joined-projects).

The [home guard](security.md#home-directory-guard) applies to every join; one `--out-of-home`
covers all projects.

CLI join paths are validated before daemon preflight. Configured join paths are resolved after
daemon preflight and main config loading. Both sources are then validated together before joined
configs are loaded and scanned in combined order. A joined config removed between path validation
and loading fails the run. `--dry-run` still validates both sources, loads configs, and scans
projects, but skips daemon, image, and network preflight. `status` does not accept `--join`.

---

## Environment variables (`environments:` block in `.makeslop.yaml`)

Inject environment variables into the app container at runtime with an optional `environments:`
block in the project-local `.makeslop.yaml`. It has two optional sub-keys:

```yaml
environments:
  static:            # fixed KEY: value pairs
    NODE_ENV: production
    PORT: 8080
    API_BASE_URL: "https://api.example.com"
  host:              # names whose values are copied from the host environment at run time
    - GITHUB_TOKEN
    - TERM
```

Each resulting pair becomes a `-e KEY=VALUE` flag passed to Docker. Variables appear inside the
container alongside anything set in the image. All pairs (static and host) are passed sorted by
key (deterministic output in `--dry-run`).

### `static`

A mapping of `KEY: value`. Values must be YAML scalars; strings, numbers, and booleans are all
accepted and coerced to their string representation:

```yaml
environments:
  static:
    PORT: 8080        # → PORT=8080
    DEBUG: true       # → DEBUG=true
```

- Non-scalar values (lists, maps) are rejected with a hard error — `makeslop run` will not launch.
- Null values (`KEY:` or `KEY: null`) are rejected. A bare key with no value is almost always a
  mistake; provide an explicit value or remove the key.
- Explicit empty string (`KEY: ""`) is accepted and injects `KEY=`.
- Empty keys, keys containing `=`, and keys or values containing newline, carriage-return, or tab
  characters are rejected. Duplicate keys are rejected.

### `host`

A list of variable names. At `run` time each name is looked up in the host environment and copied
into the container **under the same name**:

- Set on the host → `NAME=<value>`.
- Set but empty on the host → `NAME=`.
- Unset on the host → skipped silently (no `-e` flag).
- Names must be non-empty and must not contain `=` or whitespace. Duplicates are dropped.
- Host values are passed **verbatim and are not validated** — unlike `static` values, they may
  contain newlines (e.g. a PEM key).
- Renaming (host `A` → container `B`) and default values are not supported.

A name listed in both `static` and `host` is an error:

```
projectconfig: environment key "NAME" listed in both environments.static and environments.host
```

### Validation and inspection

`environments:` must contain only `static` (a mapping) and `host` (a list). Duplicate keys,
unknown keys, malformed names, and YAML merge keys (`<<`) abort `run` before launch. YAML aliases
are supported. Errors name keys or line numbers, never secret values. An absent or empty block
adds no `-e` flags.

`makeslop run --dry-run` shows the resolved `-e` flags, including host secrets. Redact its output
before sharing it. See [host environment security](security.md#host-environment-passthrough).

---

## Container networking (`network_mode` / `networks` in `.makeslop.yaml`)

Two optional top-level keys choose the app container's network. They use compose's names and
meaning:

```yaml
network_mode: "container:proxy"   # bridge | host | none | container:<name|id> | <network>
# or, instead:
networks: [myapp_default, egress_internal]
```

- **Unset** (default): no `--network` flag, Docker's default bridge network. `network_mode: ""`
  and an empty or null `networks` list also count as unset.
- **`network_mode`** is passed verbatim as `--network <mode>` (SDK: `HostConfig.NetworkMode`).
  `container:<name|id>` shares another container's network namespace, so all traffic goes
  through it. makeslop keeps no list of modes; any name-shaped value is passed to the daemon.
- **`networks`** attaches the container to each listed network at create time, in file order, one
  `--network <name>` per entry. The first entry is the primary network. Attaching to more than
  one network at create time needs Docker Engine 25+ (API 1.44).
- **Not both.** Setting both keys is an error.

makeslop only attaches. It never creates or removes networks or containers. `--dry-run` prints
the `--network` flags.

### Validation errors

Names must match `^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`. Empty or duplicate entries are rejected.
Use `network_mode` for built-in modes (`bridge`, `host`, `none`, `default`) and `container:`;
`networks` accepts only a list of named networks, not compose's mapping form. Invalid settings
abort `run` before container creation, with the offending name or line number in the error.

### Pre-flight checks

`run` (not `--dry-run`) and `status` ask the daemon about the targets, bounded by the 10s
pre-flight timeout:

- `bridge`, `host`, `none`, `default`, or unset: nothing to check.
- `container:<x>`: the container must exist and be running. A paused or restarting
  (crash-looping) container counts as not running.
- any other `network_mode`, and every `networks` entry: the network must exist.

Failures (compose prefixes names, so the hints say how to find the real one):

```
makeslop: network_mode: container "proxy" not found — start it first; compose names containers <project>-<service>-1 unless container_name is set (check 'docker ps')
makeslop: network_mode: container "proxy" is not running (stopped, paused or restarting) — start or unpause it (check 'docker ps -a')
makeslop: networks: network "X" not found — create it with 'docker network create X'; compose prefixes networks with <project>_ (check 'docker network ls')
```

Each message starts with the key that named the target: a custom `network_mode: mynet` reports
`network_mode: network "mynet" not found …`.

Any other inspect error (permission denied, ambiguous name, timeout) is shown as-is:

```
makeslop: network_mode: check container "proxy": <error>
makeslop: networks: check network "X": <error>
```

Security implications (a cloned repository's config can pick `host` or join any container) are in
[security.md — Network egress](security.md#network-egress).

---

## In-container security flags

Security flags applied inside the container:

- `--tmpfs /tmp:size=<tmp_dir_size>` (default `100m`, configurable via `makeslop config set tmp_dir_size`)
- `--cap-drop ALL`
- `--security-opt no-new-privileges`

Mounts are emitted as `--mount type=bind,source=...,target=...` so paths containing `:` do not
break parsing.

**Sandbox-policy mounts** (applied when the host path exists):

| Mount | Condition | Effect |
|---|---|---|
| `.makeslop.yaml` read-only bind | regular file at project root | agent cannot modify its own scan/exclusion policy |
| `.git/hooks` tmpfs | `.git` is a directory at project root | agent cannot plant hooks that run on the host |

These mounts are layered on top of the read-write project bind. See
[security.md — Sandbox-policy protection](security.md#sandbox-policy-protection) for details and
known residuals. Selecting an alternate config keeps an existing regular default file read-only.
An alternate inside a mounted project is also protected as read-only unless already masked; cache
mounts cannot replace it. Selecting an external file does not add a mount for it. If `.makeslop.yaml`
is absent, the agent can create one (including `environments.host` entries) that takes effect on
subsequent runs without `-c`; keep a default file in every project (`makeslop init` creates it).

For secret masking and the home-directory guard, see [security.md](security.md).

---

## Host UID

The container runs as uid 1000. This works transparently on Docker Desktop (macOS) and on Linux
hosts where the running user is uid 1000. Full uid remapping is deferred to post-1.0.

---

## TTY policy

`makeslop run` is interactive-only. When stdin or stdout is not a TTY it exits non-zero with:

```
makeslop: stdin/stdout must be a TTY — run in an interactive terminal
```

`makeslop init`, `makeslop version`, `makeslop config`, `makeslop status`, `makeslop ls`, and
`makeslop remove` do not require a TTY and work correctly
in CI pipelines and non-interactive shells.

---

## Dry run

Pass `--dry-run` (short: `-n`) to `run` or `bg run` to inspect the container launch on stdout.
It checks the home-directory guard, workspace, project configuration, and secret masks, including
those for joins. It also validates cache mounts: a missing static source or a conflicting target
fails the preview, but missing managed cache directories are not created. Dry runs skip Docker
daemon, image, and network preflight.

Without joins, output is a backslash-continued `docker run` command. For `bg run`, the Docker name
and UUID label use an example UUID, not the ID of a session you can attach to. With joins,
blank lines and `# --- project: … ---` / `# --- join: … ---` comments separate mount groups.
Those comments break shell continuation, so joined output is for inspection only. Control
characters in labels are replaced with `?`.

```sh
makeslop run -n > cmd.sh   # masked-file counts go to stderr
```

The output includes resolved `environments.host` values in full, secrets included. Do not keep it
as a CI artifact or log it without redacting them. See
[security.md — Host environment passthrough](security.md#host-environment-passthrough).

---

## Exit codes

- `0` — success (`init` registered/reused a project, or the container exited cleanly, or
  `status` found all blocking checks passing).
- container's exit code — `makeslop run` propagates `exit N` from the container as the host's
  exit code.
- `1` — `makeslop status` exits 1 when any blocking check (daemon, base config, image, workspace,
  or network) fails.
- `1` — `makeslop remove` exits 1 when the workspace name is not registered.
- `1` — any other failure: no image configured, image not found locally, no workspace registered
  for pwd, no TTY available, corrupt `settings.json`, I/O error, etc. The reason is written to
  stderr.

---

## Output conventions

- **stdout**: machine result only (paths, values, container output, `--json` output).
- **stderr**: `masked N` notice, notes and hints, errors.
- Actionable errors follow the form `makeslop: <what failed> — <remedy>`.
- `--quiet` (inherited by all subcommands): silences stderr chrome (notices and hints) while
  keeping errors. Useful in scripts that parse stdout.

---

## Path resolution

`makeslop` resolves the current working directory through `filepath.EvalSymlinks` before consulting
the cache. As a result `/tmp/foo` and `/private/tmp/foo` (the macOS-style symlinked form) map to
the same workspace, and registering via either alias is idempotent. The key stored in
`settings.json` is always the fully-resolved path. The same applies to symlinked home directories
on Linux hosts.

---

## Docker container settings (settings.json)

The image, shell, and `/tmp` tmpfs size are configurable via `makeslop config set` or by editing
`~/.makeslop/settings.json` directly. `image` has no default; `shell` and `tmp_dir_size` default
to `/bin/zsh` and `100m`:

```json
{
    "image": "claudebox",
    "shell": "/bin/zsh",
    "tmp_dir_size": "100m",
    "workspaces": {}
}
```

**Field notes:**
- `image` — fallback used if neither `-i/--image` nor the selected project config provides an
  image. Omitted or empty means unset; it is never filled in with a default.
- Omitted or empty `shell`/`tmp_dir_size` fields fall back to their defaults.
- Unknown keys are ignored and dropped the next time makeslop writes the file.

`tmp_dir_size` accepts a positive integer with an optional suffix: `k`/`K` (kibibytes), `m`/`M`
(mebibytes), `g`/`G` (gibibytes), or no suffix (bytes). Example: `100m`, `2g`, `512k`, `1048576`.
A bare number without a suffix is interpreted by Docker as **bytes** — `512` means 512 bytes, not
512 MB.

---

## Using a custom Docker image

makeslop does not build, ship, or pull images. `run`, `bg run`, and `status` select an image from
`-i/--image`, the project config, or the global setting (see
[Project images and config files](#project-images-and-config-files)). You build or pull it yourself.

### Starting from the example image

[`examples/claudebox/Dockerfile`](../examples/claudebox/Dockerfile) is a ready-made image with
Claude Code, Codex, Go, and Node.js. From a clone of this repo:

```sh
docker build -t claudebox examples/claudebox
makeslop config set image claudebox
```

Copy and edit that Dockerfile to add packages, tools, or language runtimes, then rebuild with
`docker build`. makeslop never touches it.

### Any other image

```sh
docker pull my-org/my-agent:latest     # or: docker build -t my-org/my-agent:latest .
makeslop config set image my-org/my-agent:latest
makeslop run
```

To try an image without changing the setting, pass it for one invocation:

```sh
makeslop status -i my-org/my-agent:dev
makeslop run -i my-org/my-agent:dev
makeslop bg run -i my-org/my-agent:dev
```

`makeslop run` performs an **image-existence preflight** (a local image inspect) and launches the
image directly. It never pulls and never builds, so make sure the image is present in the local
daemon before running.

### Image contract

A custom image must satisfy the assumptions makeslop and the bind mounts rely on:

- **User:** runs as **uid 1000** with home `/home/user` (the container is launched as uid 1000; the
  agent-config mounts target `/home/user/.claude`, `/home/user/.codex`, etc.). See
  [Host UID](#host-uid).
- **Workdir:** a writable `/workspace` directory (the project tree is bind-mounted at
  `/workspace/<name>`). See the [mount table](#container-layout-and-mount-table).
- **Shell:** the configured `shell` must exist at its path inside the image. The container is exec'd
  with this shell as its command (default `/bin/zsh`). Either install that shell in your image, or
  point makeslop at one your image already has:
  ```sh
  makeslop config set shell /bin/bash
  ```
- **Background sessions:** install [zmx](https://zmx.sh/getting-started) on `PATH` inside the
  image. Its `attach` and `get` commands must be available (`zmx get agent` checks readiness without creating a session). Use an entrypoint that runs
  the supplied command. `bg run` passes the global `shell` setting to zmx as a single executable
  path. makeslop reserves `ZMX_DIR`
  (set to `/tmp/makeslop-zmx`), `ZMX_DIR_MODE`, `ZMX_SESSION`, and `ZMX_SESSION_PREFIX` for its
  container-private zmx setup. The full Docker/zmx smoke test is opt-in and does not run in CI.
- **SSH for background sessions (optional):** install `sshd` on the image PATH seen by Docker
  exec, not just interactive shells. The non-root sandbox user must be able to run `sshd -i -e`
  under the existing sandbox restrictions. The server reads its default `sshd_config` location;
  use public-key-only authentication and a distinct host key in each container. Do not start a
  server in the entrypoint. See [SSH setup](../README.md#connect-with-ssh-or-rex).
- **Agents (optional):** the `claude` / `codex` CLIs are not required by makeslop itself — include
  them only if you want them available in the container. Their per-workspace and global state
  directories are mounted regardless.

The in-container security flags (`--cap-drop ALL`, `--security-opt no-new-privileges`, the `/tmp`
tmpfs) and all bind mounts are applied by makeslop at launch time and are independent of which image
you use. Verify the exact launch with `makeslop run --dry-run`.
