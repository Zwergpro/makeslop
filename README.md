<h1 align="center">
  <img src="docs/assets/logo.png" alt="makeslop" width="480">
</h1>

A sandboxed runner for any AI agent: isolates your agent in a per-project Docker container
with controlled mounts and secret masking. Bring an image with your preferred agent installed —
for example, Claude Code or Pi.

## What & why

makeslop gives each project its own container launched from an image you choose. The agent
gets your source tree plus the persistent mounts you explicitly configure: shared directories,
project-local directories, or existing host files/directories. There are no implicit agent-state
mounts or host environment variables; configure mounts under `cache` and variables under
`environments.host`. Shared mounts can intentionally expose credentials across projects.

Why use it:
- **Isolation** — each project runs in its own container; you choose which state to share.
- **Secret masking** — `.env`, PEM keys, and SSH keys are overlaid with `/dev/null` before launch.
- **Agent-neutral** — run your preferred agent inside the container; makeslop handles the sandbox,
  not the agent itself.
- **Bring your own image** — makeslop does not build images. Point it at any image you build or
  pull (a global `makeslop config set image <ref>`, a project `image:`, or `-i/--image`).
  [`examples/claudebox/Dockerfile`](examples/claudebox/Dockerfile) is a starting point. See
  [Using a custom Docker image](docs/reference.md#using-a-custom-docker-image).

## Requirements

- Docker daemon reachable (via `DOCKER_HOST` or `/var/run/docker.sock`).
- The `docker` CLI binary is **not** required — makeslop uses the moby/moby Go SDK directly.

## Install

**Go install (latest):**
```
go install github.com/Zwergpro/makeslop/cmd/makeslop@latest
```

**Prebuilt binaries** are published on [GitHub Releases](https://github.com/Zwergpro/makeslop/releases)
for each tagged version (built with [GoReleaser](https://goreleaser.com)).

## Quickstart

```
# 1. Build or pull an image with your preferred agent installed.
#    This example uses the included Dockerfile; run from a clone of this repo.
docker build -t agentbox examples/claudebox

# 2. Set a global fallback image
makeslop config set image agentbox

# 3. From your project directory — register the project and seed ~/.makeslop/
makeslop init

# 4. Open an interactive shell in the sandbox
makeslop run

# 5. Inside the container, launch the agent installed in your image
```

Use your own Dockerfile to install the agent and tools you need. The included Dockerfile is
only an example, not a required image or agent choice.

There is no default image. `run` and `bg run` fail and `status` reports not ready if no image
is selected. `init` only prints a note if the global image is unset. makeslop never pulls images:
a missing local image fails with a "build or pull it" hint (e.g. `docker pull <ref>`).

## Background terminals

With [zmx installed inside your image](docs/reference.md#image-contract), run from a registered project:

```sh
makeslop bg run --name backend --attach
```

`--name` is optional. Detached `bg run` prints the UUID to stdout; with `--attach`, it prints the
UUID to stderr before attaching. Once the launch succeeds, press **Ctrl-\** to detach and leave
your shell or agent running. Reconnect later with `makeslop bg attach backend`.

Run `makeslop bg ls` from anywhere to list running containers on the selected Docker daemon
(`-` means no alias). To get the previous all-states listing, use `makeslop bg ls -a`;
`makeslop bg ls -aq` prints only full UUIDs, one per line. Use `-f KEY=VALUE` to filter (OR within a
key, AND across keys), then `-l` for the newest match or `-n N` for up to N matches. Either limit
includes all states unless you select a state with `--status` or `-f status=STATE`.
For scripts, `makeslop bg ls --format json` prints one JSON object per line.

Use the exact alias or full UUID with `bg attach`, `exec`, `stop`, `start`, `restart`, and `remove`.
Use `bg ls -a` to find stopped containers that still hold their aliases.

`bg exec` runs an explicit command without interrupting the shared terminal. Use `-T` for
pipelines or scripts without a local TTY, and `-d` to start a command without waiting for it.

```sh
makeslop bg exec backend bash
printf 'hello\n' | makeslop bg exec -T backend cat
makeslop bg exec -T --interactive=false backend go test ./...
makeslop bg exec -d backend npm run dev
```

See the [background command reference](docs/reference.md#bg--background-terminals) for details.

### Connect with SSH or Rex

Use your own image with an OpenSSH server that can run as the non-root sandbox user (`user` in
this example) under the existing sandbox restrictions. Makeslop runs exactly `sshd -i -e` for
each connection. `sshd` must be on the PATH Docker gives non-interactive execs; adding it only in
a shell startup file is not enough. Put `sshd_config` at the installed server's default location,
commonly `/etc/ssh/sshd_config`. If you follow the [ADR's OpenSSH build example](docs/adr/0001-use-docker-exec-for-ssh-to-background-containers.md#dockerfile-example-install-and-run-openssh-as-user),
its default is `/home/user/.local/openssh/etc/sshd_config`. Add `/home/user/.local/openssh/sbin`
to the image's `ENV PATH`; do not use the example's illustrative absolute command or `-f` flag
as the proxy command.

Configure public-key-only authentication. Generate a distinct host key in each container after
creation, in a container-private directory outside shared caches and project mounts. Provision only
the client's **public** key in the server's `AuthorizedKeysFile`; keep the private key on the
client. Do not copy one host key into every image or container.

Add this one-time rule to your own `~/.ssh/config`:

```sshconfig
Host ms-*
    User user
    IdentityFile ~/.ssh/makeslop_ed25519
    IdentitiesOnly yes
    ForwardAgent no
    ProxyCommand "$HOME/.local/bin/makeslop" bg ssh-proxy %h
```

The explicit path lets Rex for Mac find `makeslop` even when its `PATH` differs from your
terminal's. If you installed `makeslop` elsewhere, use the path from `command -v makeslop`.

```sh
ssh ms-backend
```

`ms-backend` selects alias `backend`. The proxy strips exactly one `ms-`, so `ms-ms-backend`
selects alias `ms-backend`. Use `ssh ms-<full-uuid>` to connect to an unnamed container. Verify
the host fingerprint from the intended container through a trusted channel before accepting it.
If you reuse an alias for a replacement container, expect a different host key: independently
verify the replacement's fingerprint before updating the old known-host entry. Don't bypass
OpenSSH's host-key checks.

The proxy uses the Docker SDK and does not require the Docker CLI, SSH agent forwarding, or
published ports. It needs access to the selected Docker daemon, not a TCP listener in the container.
Makeslop does not install or configure OpenSSH, provision keys, or edit SSH client configuration.

## How it works

```
┌─ your terminal ──────────────────────────────────────────────────────────────┐
│  makeslop run                                                                │
│    │  scans for secrets (masks with /dev/null)                               │
│    │  mounts project root + explicitly configured caches                    │
│    ▼                                                                         │
│  ──────────────────────────────────────────────────────────────────────────  │
│  agent container      --cap-drop ALL  --security-opt no-new-privileges       │
│                                                                              │
│    /workspace/<name>    ← your project root (bind-mounted)                   │
│    /home/user/agent-state/ ← only if cache.shared requests agent-state       │
│    /tmp                 ← tmpfs (default 100m, not on disk)                  │
└──────────────────────────────────────────────────────────────────────────────┘
```

By default the container has normal Docker bridge networking and full internet access. Set
`network_mode` or `networks` in `.makeslop.yaml` to change that (for example, route all traffic
through a `container:proxy` sidecar); see [Configuration](#configuration) and
[docs/reference.md](docs/reference.md#container-networking-network_mode--networks-in-makeslopyaml).

## Configuration

`makeslop init` creates a `.makeslop.yaml` at the project root. Edit it to control the project
image, secret masking, and directory/file exclusions. `run`, `bg run`, and `status` use the first
nonblank image from `-i/--image`, the selected file's `image:`, and the global setting.

Without `-c`, these commands read the optional `.makeslop.yaml` at the registered project root.
Use `-c/--config PATH` to replace it rather than merge with it. Relative flag paths are resolved
from the directory where you invoke makeslop; relative YAML paths are resolved from the registered
project root. An explicit config must be a regular, non-symlink file with valid YAML and settings.
If it is missing or invalid, the command fails without falling back, even with `-i`.

For example, after building or pulling `agentbox:dev`, set the image in `profiles/dev.yaml`
under your registered project. Include any masking and other settings you want the profile to use:

```yaml
image: agentbox:dev
```

From the project root, check or launch that same profile:

```sh
makeslop status -c profiles/dev.yaml
makeslop run -c profiles/dev.yaml
makeslop bg run -c profiles/dev.yaml
```

See [Project images and config files](docs/reference.md#project-images-and-config-files).
Persistent mounts are opt-in, for example:

```yaml
cache:
  shared: [agent-state]     # ~/.makeslop/shared/<name> -> /home/user/<name>
  local: [docs]              # workspace cache -> container project/docs
  static:
    - "~/.config/agent:~/.config/agent"  # existing agent config directory
    - "./tools:/opt/tools"               # existing project-relative directory
```

Missing shared/local directories are created on real runs. Static sources must already exist;
files mount as files and directories as directories. Empty or missing `cache` mounts nothing.
See [cache layout and path rules](docs/reference.md#cache-layout).

Exclusion example:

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
  dirs: []    # mount these as empty tmpfs inside the container
  files: []   # overlay these with /dev/null inside the container
```

Inject environment variables into the container with an `environments:` block — fixed values under `static`, names to copy from the host under `host`:

```yaml
environments:
  static:
    HTTP_PROXY: "http://192.168.1.1:11111"
  host:
    - GITHUB_TOKEN
```

Static values must be scalars; numbers and booleans are coerced to strings. Host names are copied under the same name; unset ones are skipped. Absent block = no `-e` flags. See [docs/reference.md](docs/reference.md#environment-variables-environments-block-in-makeslopyaml) for the full spec.

Choose the container's network with `network_mode` or `networks` (compose names; set one, not both):

```yaml
network_mode: "container:proxy"   # bridge | host | none | container:<name|id> | <network>
# or:
networks: [myapp_default]
```

makeslop only attaches: it never creates networks or containers. A missing network, or a
`container:` target that is missing or not running, fails `run`'s pre-flight and the `status`
network row. Absent keys = Docker's default bridge. See
[docs/reference.md](docs/reference.md#container-networking-network_mode--networks-in-makeslopyaml).

Global settings (`~/.makeslop/settings.json`) control the fallback image, shell, and `/tmp` size:
```
makeslop config set image agentbox
makeslop config set shell /bin/zsh
makeslop config set tmp_dir_size 100m
```

## Security at a glance

Secret masking is config-driven: patterns in `exclude.scan.patterns` are basename globs; matched
files are overlaid with `/dev/null` so the agent sees a zero-byte file instead of the real secret.
Walk errors are fatal — if makeslop cannot prove a directory is secret-free it refuses to launch.
See [docs/security.md](docs/security.md) for the full masking spec and home-directory guard.

Scan patterns must be basename globs (e.g. `*.pem`); a pattern containing `/` (e.g.
`secrets/*.pem`) is a hard error at load time. A selected project config must be a regular file:
`run` and `bg run` reject symlinks. `status` shows config errors as a secret-scan warning and fails
its network check, so it reports not ready. `init` also rejects a symlinked `.makeslop.yaml`.

## Commands

| Command | What it does |
|---|---|
| `makeslop init` | Register project, seed `~/.makeslop/` |
| `makeslop run` | Launch an interactive agent container (TTY required) |
| `makeslop status` | Ordered readiness check: daemon, config, image, workspace, secrets, network |
| `makeslop config` | View or set global settings (`image`, `shell`, `tmp_dir_size`) |
| `makeslop ls` | List registered workspaces |
| `makeslop remove <name>` | Unregister a workspace and delete its cache directory |
| `makeslop version` | Print the build version |

`makeslop run --dry-run` prints the equivalent `docker run` command without launching.
`run`, `bg run`, and `status` accept `-i/--image <ref>` and `-c/--config PATH`.
`makeslop run -j <path>[:ro|:rw]` also mounts another makeslop project next to the current one.
To save joins for `run` and `bg run`, add a top-level `join:` list to the project config; see
[Joined projects](docs/reference.md#joined-projects---join).

## Documentation

- [Command & Runtime Reference](docs/reference.md) — all flags, mount table, exit codes, settings schema
- [Security](docs/security.md) — secret masking, egress model, home-directory guard
- [Architecture](docs/architecture.md) — design patterns, module boundaries, contributing

## License

MIT
