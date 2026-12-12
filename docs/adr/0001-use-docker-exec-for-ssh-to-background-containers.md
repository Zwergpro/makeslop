---
status: accepted
date: 2026-12-12
---

# Use Docker exec for SSH access to makeslop background containers

## Context and Problem Statement

Several makeslop background containers can share the [WireGuard proxy](../../examples/proxy/PROXY.md)
with `network_mode: "container:vpn-proxy"`. Docker does not let these containers publish ports
independently. They also share localhost, so two SSH servers cannot both listen on the same
address and port. Publishing a different port on the proxy for every sandbox would couple
its configuration to the lifetime of each sandbox.

How can a developer connect [Rex](https://www.superlogical.com/rex/docs/linux/remote-access#ssh)
or another SSH client to each running sandbox without changing how outbound traffic is routed?

## Decision Drivers

- Select a specific sandbox even when several instances of the same project are running.
- Keep WireGuard egress independent of application support for `HTTP_PROXY` or `HTTPS_PROXY`.
- Avoid new network interfaces, listening ports, sandbox privileges, and Docker socket mounts.
- Work with the system SSH client that Rex uses and reuse makeslop's Docker SDK and identity checks.

## Considered Options

- A. Configure OpenSSH to call `docker exec` directly.
- B. Provide a native makeslop `ProxyCommand` backed by Docker exec.
- C. Ship a custom SSH server with makeslop.

## Decision Outcome

We chose **B** because makeslop can verify the target and carry the connection without requiring
the Docker CLI or implementing SSH itself. OpenSSH handles authentication and the SSH protocol.

For each connection, the host SSH client invokes makeslop as its `ProxyCommand`. Makeslop resolves
the target to a [background UUID](../architecture.md#background-identity-and-lifecycle), checks
that the container name and UUID label agree, and uses the inspected Docker ID. Missing, ambiguous,
stopped, or mismatched targets must fail rather than connect to a different sandbox.

Makeslop uses the Docker SDK to run `sshd -i` as the sandbox user for that connection only.
It relays the SSH byte stream over stdin and stdout without allocating a Docker TTY. Diagnostics
go to stderr. Unlike interactive `bg exec`, this transport must work without a terminal.
Neither SSH nor Rex needs a TCP listener: Rex can use its personal server's Unix socket in a
container-private directory.

Illustrative host configuration for `ssh://ms-backend` and `ssh://ms-frontend` (proposed syntax,
not an existing command):

```sshconfig
Host ms-*
    User user
    ForwardAgent no
    ProxyCommand makeslop bg ssh-proxy %h
```

A friendly name must map to exactly one sandbox UUID. How aliases are registered and how keys
are provisioned remain open implementation details.

### Consequences

- Sandboxes can accept simultaneous SSH sessions without reserving ports or restarting the proxy.
  The host needs Docker daemon access; the sandbox does not.
- Images need an OpenSSH server configured for unprivileged use. Each sandbox needs its own host
  key, and clients must verify it. Only the client's public authentication key belongs in the
  sandbox. Do not forward the host SSH agent.
- This decision does not isolate other TCP services sharing localhost or fix gaps in the VPN
  kill switch. It adds no new outbound route.

### Confirmation

Before shipping, verify the following with two background containers sharing `vpn-proxy`:

1. Connect concurrently from the Rex CLI and Rex for Mac. Check a distinct marker in each
   container, disconnect, and reconnect to the same personal server. Verify that `rex` is on the
   non-interactive SSH path or in `~/.local/bin`.
2. Confirm `sshd -i` works with `--cap-drop ALL` and `no-new-privileges`. Check that no SSH or
   Rex TCP listener, port mapping, or Docker socket mount was added.
3. Stop one sandbox. Its connection must fail without affecting the other. Test stale aliases,
   mismatched labels, and unexpected host keys.
4. Bring down the tunnel in a test environment. Local SSH should remain usable. Check separately
   that internet traffic and DNS cannot fall back to a direct connection.

## Pros and Cons of the Options

### A. Configure OpenSSH to call `docker exec` directly

- Requires no makeslop changes and is suitable for a prototype.
- Requires the Docker CLI and leaves identity checks and container selection to host configuration.

### B. Provide a native makeslop `ProxyCommand` backed by Docker exec

- Reuses makeslop's target validation and Docker client while keeping SSH policy in OpenSSH.
- Requires a non-interactive stream transport and a compatible `sshd` configuration in the image.

### C. Ship a custom SSH server with makeslop

- Removes the image's dependency on OpenSSH Server.
- Makes makeslop responsible for SSH authentication, session handling, and client compatibility.

### References

- [Docker networking restrictions for `container:` mode](https://docs.docker.com/engine/network/#container-networks)
- [OpenSSH `ProxyCommand`](https://man.openbsd.org/ssh_config#ProxyCommand) and [`sshd -i`](https://man.openbsd.org/sshd.8#i)
- [Background session security](../security.md#background-sessions)
