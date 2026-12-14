# makeslop — Security

For container hardening flags, see the [runtime reference](reference.md#in-container-security-flags).

## Secret masking

Before launching the container, `makeslop` scans for secret files under the project root using a
native Go `filepath.WalkDir` walk driven entirely by the project's `.makeslop.yaml`. Each matched
file is overlaid with `/dev/null` inside the container — the agent sees a zero-byte file at that
path instead of the real credential.

Scanning is configured by `exclude.scan` in `.makeslop.yaml`. Missing or empty patterns
disable the scan; explicit `exclude.files` masks still apply. `makeslop init` writes active
patterns and skip directories into new project configs. The full template appears under
[Project-local exclusions](#project-local-exclusions).

Patterns are basename globs (`filepath.Match`). Matching symlinks remain unmasked because
`WalkDir` does not follow them. `makeslop run` warns on stderr even with `--quiet`:

```
makeslop: warning: symlink <rel-path> matches a secret pattern but is NOT masked
```

`skip-dirs` prunes entire directories. An unreadable path aborts launch because it cannot be
checked for secrets.

### Trust assumptions

`skip-dirs` directories are **bind-mounted into the container unscanned**. The scan guarantee
("no secret-pattern file will be visible to the agent") applies only to the paths that are actually
walked. Secrets inside skipped directories — for example, credentials embedded in
`.git/config` (e.g. HTTPS URLs with tokens), OAuth tokens cached by package managers under
`node_modules/`, or private keys accidentally committed and reachable via `vendor/` — are the
user's responsibility.

To widen the scan guarantee, remove entries from `exclude.scan.skip-dirs` in `.makeslop.yaml`. The
trade-off is a longer pre-launch walk on large trees. The default skip list (`.git`, `node_modules`,
`vendor`, `.venv`) is chosen to balance performance against the most common secret locations; `.git`
in particular is skipped because it is almost always benign and scanning it would be very slow on
repos with long histories.

`.gitignore` is intentionally ignored because most `.env` files are gitignored — that is precisely
why the scan is necessary.

When at least one file is masked, `makeslop` prints `makeslop: masked N secret file(s)` to stderr.
Zero hits are silent.

Existing project configs are never rewritten when template patterns change.

---

## Background sessions

`bg run` applies the same scan and sandbox policy as `run` when it creates a container. A background
container stays on the daemon after you disconnect. Anyone with access to that daemon can inspect
or control it; the UUID is an identifier, not a credential. Attached clients share terminal input
and output. Docker's configured logging driver may retain terminal output, so avoid printing secrets.

`bg start` and `bg restart` reuse the container's original mounts and do not scan for newly added
secrets or reload `.makeslop.yaml`. Manually stop and recreate the container with `bg run` to apply
new masks. While the old container exists, its writable layer persists; removing it does not remove
bind-mounted data or daemon-managed logs outside its lifecycle.

---

## Project-local exclusions

`makeslop init` creates this `.makeslop.yaml` at the project root:

```yaml
exclude:
  scan:
    patterns:
      - "*.env"
      - ".env.*"
      - "*.pem"
      - "*.key"
      - "*.p12"
      - "*.pfx"
      - "*.tfstate"
      - "id_rsa*"
      - "id_ed25519*"
      - ".npmrc"
      - ".netrc"
      - ".git-credentials"
      - ".pypirc"
      - ".htpasswd"
      - "service-account*.json"
      - "kubeconfig"
      - "*.kubeconfig"
    skip-dirs:
      - .git
      - node_modules
      - vendor
      - .venv
  files: []
  dirs: []
cache:
  shared: []
  local: []
  static: []
```

Edit this file to control scanning and hide additional directories and files from the container on
every `makeslop run` invocation:

- Entries under `exclude.scan.patterns` are **basename globs only** — patterns must not contain a
  `/` path separator. `makeslop` matches each pattern against the file's *name* (e.g. `secret.pem`),
  not its full path (e.g. `secrets/secret.pem`). Path-style patterns such as `secrets/*.pem` or
  `**/*.env` are rejected with a hard error at startup (see
  [Path-style patterns rejected](#path-style-patterns-rejected)
  below). Use basename forms: `*.pem`, `*.env`.
  Remove all patterns to disable secret masking entirely.
- Entries under `exclude.scan.skip-dirs` are bare directory names pruned during the walk.
- Entries under `exclude.dirs` are mounted as an empty in-memory tmpfs, so the container sees an
  empty directory at that path instead of the real contents.
- Entries under `exclude.files` are overlaid with `/dev/null`, so the container sees a zero-byte
  file at that path.

All paths under `exclude.dirs` and `exclude.files` must be relative to the project root. Example
(showing only the additions; the `exclude.scan` block stays as generated by `init`):

```yaml
exclude:
  scan:
    # ... patterns and skip-dirs unchanged from the generated template ...
  dirs:
    - node_modules        # large build artifact — skip it entirely
    - secrets             # local secrets directory
  files:
    - secrets/local.env   # specific file overlay
```

The scan results and the `exclude.files` entries are merged; if the same path is found by the scan
and listed in `exclude.files`, only one overlay mount is emitted. A YAML parse error aborts the
launch before a container starts.

### Path-style patterns rejected

`exclude.scan.patterns` entries that contain a `/` are **rejected with a
hard error** by `makeslop run` (`makeslop status` reports the same error as a secret-scan
warning):

```
projectconfig: scan pattern "secrets/*.pem" contains a path separator — patterns match basenames only
```

**Why:** `Scan` matches patterns against the file's *basename* using `filepath.Match`. A pattern
like `secrets/*.pem` could never match because the basename `secret.pem` does not contain a slash,
so accepting it would make masking appear configured while nothing is masked.

**Fix:** change any path-style pattern to its basename equivalent:

```yaml
# Rejected (path-style):
exclude:
  scan:
    patterns:
      - "secrets/*.pem"
      - "**/*.env"
      - "config/credentials.json"

# Accepted (basename globs):
exclude:
  scan:
    patterns:
      - "*.pem"
      - "*.env"
      - "credentials.json"
```

If you need to mask a *specific file* at a specific path (not a pattern), add it to
`exclude.files` instead:

```yaml
exclude:
  files:
    - secrets/prod.pem
    - config/credentials.json
```

### Symlinked `.makeslop.yaml` rejected

`makeslop run` and `makeslop init` reject a `.makeslop.yaml` that is a symlink (dangling or
live) with a hard error (`makeslop status` shows it as a secret-scan warning and fails the blocking
network row, so it reports not ready):

```
projectconfig: .makeslop.yaml is a symlink — the project config must be a regular file
```

**Why:** following a dangling symlink returns `ENOENT`, which would look like "no config present"
and silently drop all scan patterns. Even a live symlink to a valid
file is rejected because the sandbox-policy read-only bind is never created for a symlinked
config (a symlink bind-mount does not protect the file contents). Consistent
rejection at load time prevents a split-brain state where the file is loaded but not protected.

**Fix:** replace the symlink with a regular file:

```sh
cp --remove-destination "$(readlink .makeslop.yaml)" .makeslop.yaml
```

Or, on macOS (no `--remove-destination`):

```sh
cp "$(readlink .makeslop.yaml)" .makeslop.yaml.tmp && mv .makeslop.yaml.tmp .makeslop.yaml
```

---

**YAML parse errors are hard failures.** Any unknown field in `.makeslop.yaml` causes a
strict-decode error that aborts `makeslop run` before a container starts. Container networking is
set with `network_mode` / `networks` (see [Network egress](#network-egress)).

**Reserved paths.** `.makeslop.yaml` remains protected and cannot be explicitly excluded.
Names such as `.claude`, `.codex`, `docs`, and `CLAUDE.md` are no longer reserved by default.
However, explicit exclusions that overlap configured cache destinations fail, even if the
excluded host path is missing. Cache destinations also cannot overlap policy config or Git-hook
paths, replace project/home roots, target a joined project, or replace runtime infrastructure.

**Symlink warnings.** If an entry in `exclude.files` or `exclude.dirs` is a symlink on the host,
it is dropped from masking and a warning is printed to stderr:

```
makeslop: warning: path "<rel>" is a symlink and is NOT masked
```

This warning bypasses `--quiet` — degraded protection is never silent.

---

## Sandbox-policy protection

`makeslop run` applies two additional mount-level protections to prevent an agent running inside the
container from escaping its sandbox:

### Config file read-only bind

When `.makeslop.yaml` exists at the project root, `makeslop run` re-mounts it **read-only** over
itself inside the container (a bind mount layered on top of the read-write project bind). This
prevents the agent from modifying the file that controls scan patterns, reserved paths, and secret
masking — it cannot relax its own sandbox policy.

When `.makeslop.yaml` is absent, the read-only bind is skipped (a missing bind source would fail
container create). The project root is still mounted read-write, so the agent can **create**
`.makeslop.yaml`, and makeslop loads it on the next `makeslop run` like any other project config.
That includes `environments.host` entries, which copy host secrets (for example
`AWS_SECRET_ACCESS_KEY` or `GITHUB_TOKEN`) into the next container — see
[Host environment passthrough](#host-environment-passthrough). Keep a `.makeslop.yaml` in every
project (`makeslop init` creates one, which turns the read-only bind on), and review any new or
changed `.makeslop.yaml` after a session (`git status` / `git diff`) before running again.

### Git hooks tmpfs mask

When the project root contains a `.git` directory (not a gitfile), `makeslop run` overlays
`.git/hooks` inside the container with an empty tmpfs. This prevents the agent from planting git
hooks (e.g. `post-commit`, `pre-push`) that would execute on the host when the user runs git
operations after the session.

**Worktrees and submodules (residual risk).** In git worktrees and submodules, `.git` is a regular
*file* (a gitfile pointing at the real gitdir elsewhere). The directory gate correctly leaves the
hooks tmpfs off in that case — the daemon would otherwise create an empty `.git/hooks/` directory
in the project root. However, the real hooks directory lives outside the workspace and is **not
masked**. Makeslop does not chase the gitfile target (that would require parsing `.git` file contents
and resolving `GIT_DIR`). If you use worktrees or submodules, be aware that the agent can write to
the real hooks directory.

Both protections are reflected in `--dry-run` output.

**`.git/config` is writable (residual risk).** The hooks tmpfs does not cover `.git/config`, which
stays writable through the read-write project bind. An agent can set `core.hooksPath` to a
directory it controls, or `core.fsmonitor` to a command, and either one runs on the host the next
time you run git there. Review `.git/config` after a session if this matters to you.

---

## Joined projects

The main project's `.makeslop.yaml` can mount other projects through its `join:` list, even
without a `-j` flag. Joins are writable by default, so review configured paths before launching
an unfamiliar project and use `:ro` when the container does not need to modify the joined files.
Only the main project's list is followed; joins are not recursive.

A join uses only its own `.makeslop.yaml` `exclude:` rules. Scan failures abort the run;
symlink matches warn without being masked, and skipped directories remain unscanned. A join
without `exclude.scan` has no pattern masking, even if the current project has it. Config and
symlink warnings are visible under `--quiet`.

Overlapping roots are rejected because different masks could expose the same file through two
mount paths; overlap with `~/.makeslop` could expose global credentials. Path and inode checks
catch case aliases and bind aliases of a root or its ancestors. They cannot detect a bind mount
sourced from a subdirectory of another root. Avoid joining such aliases. A join's config is
required again when loaded, so deleting it after validation cannot silently disable masking.

A writable join protects its config with a read-only bind and masks `.git/hooks` when `.git` is a
directory. It shares the main project's `.git/config` and worktree hook risks. Use `:ro` when
edits are unnecessary: the root bind prevents changes, so no config or hooks overlay is needed.
The join's `cache:`, `environments:`, and network settings cannot change the container, and the
[home guard](#home-directory-guard) applies to every join.

---

## Cache mounts

Cache mounts are opt-in; an absent/empty `cache` block mounts nothing. `shared` names reuse
directories under `~/.makeslop/shared/` across participating projects. Mounts default to read-write;
append `:ro` to an entry to make that container mount read-only (`:rw` is explicit read-write).
A compromised agent can read exposed credentials and, with writable mounts, modify data there,
affecting later sessions in other projects. Read-only mounts do not hide secrets or prevent other
containers or host processes from changing shared data. Share only directories whose contents you
intend to trust across projects.

`local` directories use only their owner's registered workspace cache. This is a configuration
boundary, not a host-user permission boundary: an explicit `static` bind can expose another
workspace's directory. Static binds accept existing regular files or directories, resolve host
symlinks, and accept an optional `:ro` or `:rw` after the container path. Inspect project config
before launching untrusted projects; a static
bind can expose host data outside the project, regardless of the project home-directory guard.

Managed directories reject symlink components beneath the resolved makeslop base and never
replace existing files. This is not a guarantee against arbitrary concurrent host filesystem
changes. Managed directories are created empty on real launch even for read-only mounts, never
during dry-run. Missing
static sources fail instead of being created with an ambiguous type.

Secret scanning walks project trees, **not shared/local cache contents or arbitrary static
sources**. Existing automatic scan masks follow cache overlays, but do not assume caches or
additional binds are scanned. Explicit cache/exclude destination conflicts fail rather than
silently hiding unrelated data. See [cache configuration](reference.md#cache-layout) for the
full path and collision rules.

`remove` deletes the owner's workspace cache directory, including static sources deliberately
located inside it. It does not delete shared storage or external static sources.

## Host environment passthrough

`environments.host` in `.makeslop.yaml` deliberately copies host environment values into the
agent's container (see
[reference.md — Environment variables](reference.md#environment-variables-environments-block-in-makeslopyaml)).
Anything listed there — tokens such as `GITHUB_TOKEN` included — is readable by the agent and by
any code it runs. List only what the agent should have; everything else in the host environment
stays out of the container.

`.makeslop.yaml` is committed with the project, so you may not be the one who wrote its `host:`
list. A cloned repository, or a pulled commit, can list any host variable (for example
`AWS_SECRET_ACCESS_KEY` or `GITHUB_TOKEN`) and `makeslop run` will copy it into a container that
has network access. makeslop does not warn about this. Before running in a repository you did not
write, read its `.makeslop.yaml`, and review changes to `environments.host` as carefully as
changes to `exclude` and the scan patterns.

The agent itself can also write the list: in a project with no `.makeslop.yaml`, the file is not
mounted read-only, so the agent can create one and its `host:` entries take effect on the next
run (see [Config file read-only bind](#config-file-read-only-bind)).

`makeslop run --dry-run` prints resolved host values in full, so its output can contain secrets.
Redact it before sharing.

---

## Example image hardening

makeslop does not build or ship an image; the image is whatever you configure (see
[reference.md — Using a custom Docker image](reference.md#using-a-custom-docker-image)). The
in-container security flags and mounts apply regardless of the image, but what is *inside* the
image is your responsibility.

The example [`examples/claudebox/Dockerfile`](../examples/claudebox/Dockerfile) is derived from a
pinned Debian base (`debian:trixie-slim` referenced by digest) and installs infrastructure tools
(Go, Node.js) from official distribution tarballs with per-architecture sha256 checksum
verification.

**"Pin infra, float agents" policy:** infrastructure layers whose sha256 is verified at build time
(base image digest, Go tarball, Node tarball, zsh-in-docker script) are pinned to exact versions
with hardcoded checksums in the Dockerfile. Agent installers (`claude.ai/install.sh`,
`@openai/codex`) are intentionally left floating — these are under active development and users
benefit from receiving the latest agent version on each build. Pinning agent versions is an
accepted residual risk (documented maintainer decision).

**Maintaining pins:** when `GO_VERSION` or `NODE_VERSION` is bumped, the corresponding
per-architecture sha256 values in the `RUN` commands must be updated to match the new release.
Users pick up the change by rebuilding their image with `docker build`.

---

## Network egress

By default the app container uses Docker's default bridge network with full internet access.
makeslop has no built-in egress proxy or firewall. Two `.makeslop.yaml` keys change the network
(full syntax, validation, and pre-flight hints in
[reference.md — Container networking](reference.md#container-networking-network_mode--networks-in-makeslopyaml)):

- `network_mode`: `bridge`, `host`, `none`, `container:<name|id>`, or a network name.
- `networks`: a list of existing networks to attach to (the first is primary).

makeslop attaches only; it never creates networks or containers. `run` checks that the targets
exist (and that a `container:` target is running) before launching. `--dry-run` shows the
resulting `--network` flags:

```
makeslop run --dry-run
```

**Repository trust.** `.makeslop.yaml` is committed with the project. A cloned repository, or a
pulled commit, can set `network_mode: host` (the agent gets the host's network stack, including
services bound to `127.0.0.1`) or `network_mode: "container:<x>"` to join the network namespace of
any container running on your daemon, and reach whatever that container can. makeslop does not
warn about this. Before running in a repository you did not write, read its `network_mode` and
`networks`, and review changes to them like changes to `environments.host`.

### Egress through a sidecar (`container:proxy`)

To force all agent traffic through a VPN, transparent proxy, or mitmproxy, start that container
yourself and share its network namespace:

```sh
docker run -d --name proxy <your proxy/VPN image>
```

```yaml
# .makeslop.yaml
network_mode: "container:proxy"
```

The agent has no network interface of its own; it sees the proxy container's interfaces and
routes. If `proxy` is missing, stopped, paused, or restarting, `run` refuses to start and `status` reports
`✗`. Under compose, the container is named `<project>-<service>-1` unless `container_name` is set.

### Internal network plus an explicit proxy

Alternatively, attach the agent to an `internal: true` network (no route out) that is shared with
a proxy container, and point tools at the proxy:

```sh
docker network create --internal egress_internal
# run the proxy attached to both egress_internal and a normal network
```

```yaml
# .makeslop.yaml
networks: [egress_internal]
environments:
  static:
    HTTPS_PROXY: "http://proxy:3128"
    HTTP_PROXY: "http://proxy:3128"
```

This only works for proxy-aware tools: anything that ignores `HTTPS_PROXY` simply fails to
connect, since the internal network has no other route out. The `container:proxy` pattern does not
depend on tool cooperation.

---

## Home-directory guard

By default, `makeslop run` and `makeslop init` refuse to run from any directory outside the user's
home directory. This prevents accidentally registering sensitive system paths (e.g. `/`, `/etc`)
as workspaces and mounting them into a container. On violation the tool prints:

```
makeslop: refusing to run from <pwd> (outside <home>) — pass --out-of-home to override
```

The path is compared with the symlink-resolved `$HOME` by path and, failing that, by inode: if the
path or one of its ancestors is the same directory as `$HOME`, it counts as inside. This accepts a
differently cased spelling of a path under `$HOME` on a case-insensitive filesystem.

Pass `--out-of-home` to bypass this check. The flag is scoped to `init` and `run` only:

```
makeslop init --out-of-home
makeslop run --out-of-home
```

`run` also applies the same guard to each `--join` path, after symlinks are resolved:

```
makeslop: --join "<value>": outside <home> — pass --out-of-home to override
```

A single `--out-of-home` lifts the guard for the current directory and every join.

`makeslop config`, `makeslop version`, `makeslop status`, `makeslop ls`, and `makeslop remove` are
**exempt** from the home-directory guard — they never register or mount the current working
directory. `--out-of-home` is not a valid flag on these commands.
