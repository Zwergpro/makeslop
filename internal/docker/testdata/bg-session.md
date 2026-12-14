# Opt-in zmx background smoke test

Not run in the development sandbox: no Docker daemon/socket is available. SDK tests do not prove zmx and Docker PTY behavior. Run this procedure with a local image you control that contains zmx (start with 1.0.2) and `/bin/sh`. Record the daemon version, image ID, zmx version, container UID, shell, workdir, and result for each check. Leave acceptance pending until both the anchor and CLI checks pass. The Docker CLI here is a manual test tool only; makeslop does not invoke it.

```sh
image=your-local-zmx-image
id=$(docker run --pull=never -dit --tmpfs /tmp \
  -e ZMX_DIR=/tmp/makeslop-zmx -e ZMX_DIR_MODE=0700 \
  -e ZMX_SESSION= -e ZMX_SESSION_PREFIX= \
  "$image" zmx attach agent /bin/sh)
docker exec "$id" zmx version
docker version --format '{{.Server.Version}}'
docker inspect --format '{{.Image}} {{.Config.WorkingDir}} {{json .Config.Cmd}}' "$id"
docker exec "$id" id -u
docker exec "$id" pwd
docker exec "$id" zmx get agent  # exit 0, even with no labels
docker exec "$id" zmx get absent-session  # expect exit 1; must not create it
docker exec "$id" zmx list --short  # only agent
docker exec -it "$id" zmx attach agent /bin/sh
```

1. Check that startup requires no host input. Verify the two `get` exit statuses above and that the session list did not change.
2. Set `marker=alive` in the shell, print enough output to exceed normal stream buffers, and press Ctrl-\ to detach. Reattach with the last command and check `echo "$marker"`.
3. Attach from a second terminal, resize it, and check `stty size`. Close a host terminal and verify another client can reconnect. Check that the main client doesn't override the active client's terminal size.
4. Exit the persistent shell. `docker wait "$id"` must return; the stopped container must still exist. `docker start "$id"` must create a fresh session without the variable. Stop and remove this test container after the check.
5. Repeat startup with an image missing zmx and one with a non-delegating entrypoint. Neither may produce a usable session.

## Verify the makeslop CLI

From a registered test project, use a zmx-equipped local image:

```sh
first=$(makeslop bg run -i "$image")
makeslop bg run --attach -i "$image"  # store the UUID printed to stderr as `second`
```

1. In the second session set a non-exported `marker=alive`. Detach, attach twice (including once from another working directory), and check both clients see the same `marker`. Close one host terminal; the other should continue to work.
2. Use `makeslop bg exec "$second" -- /bin/sh`. Check the new shell cannot see `marker`; set a test file in the container's writable layer, not `/tmp`, the project, or a cache. Exit and confirm the persistent shell still has `marker`. Check `makeslop bg exec "$second" -- /bin/sh -c 'exit 23'` returns 23.
3. `bg start` on the running UUID must leave `marker` intact. After `bg stop`, `bg ls` must omit the stopped UUID, `bg ls -a` must include it, and `bg attach` must fail with a `bg start` hint. After `bg start` or `bg restart`, the variable must be gone and the test file must persist. `bg remove` must refuse a running container. Stop and remove both test UUIDs when done.
4. Separately create an unlabelled stopped test container named `makeslop-<unused-uuid-v4>`. Verify its UUID does not appear even in `bg ls -a` and `bg remove <unused-uuid-v4>` leaves it alone. Remove it directly with Docker after the test.
5. Attempt detached launch with a local image lacking zmx. It must fail and must not print a UUID to stdout or leave a managed background container behind.

## Opt-in SSH and Rex smoke test

This is a manual release check, not an automated test. Use two disposable background containers
from a test project sharing a lab `vpn-proxy` network namespace, and an image you control that
satisfies the [SSH setup requirements](../../../README.md#connect-with-ssh-or-rex). Use the
user-managed OpenSSH rule from that guide; do not edit production SSH or VPN configuration.
Record the image, daemon, client and Rex versions, both UUIDs and host fingerprints, and the
results. See [ADR 0001 confirmation](../../../docs/adr/0001-use-docker-exec-for-ssh-to-background-containers.md#confirmation).
The Docker CLI is only for manual inspection and provisioning, not the connection path.

1. Start containers with aliases `backend` and `frontend`. Put a different marker in each
   container's writable layer, outside project mounts and shared caches. Provision each
   container's own host key and the test client's public key. Record the fingerprints from the
   intended containers. Check that `sshd` is on the Docker exec PATH without a login shell.
2. Connect with `ssh ms-backend` and `ssh ms-frontend` and verify their respective fingerprints
   before accepting them. Check the markers, then connect concurrently using the Rex CLI and
   Rex for Mac with `ssh://ms-backend` and `ssh://ms-frontend`. Verify the markers again and that
   `rex` is on the non-interactive SSH PATH or in `~/.local/bin`. Disconnect and reconnect to
   each container's same personal server; keep its socket in a container-private directory.
3. While connected, confirm SSH works as the non-root sandbox user with `--cap-drop ALL` and
   `no-new-privileges`. Compare against the pre-connection setup: no new SSH or Rex TCP listeners,
   published ports, or Docker socket mounts. A Rex Unix socket is expected.
4. Stop `backend`. New connections by its alias and full UUID must fail; `frontend` must still
   work. Remove the stopped test container and check those stale targets still fail. In the lab,
   also check that a disposable container with mismatched identity labels is rejected rather
   than selected.
5. Reuse `backend` for a new container with its own host key and verify OpenSSH rejects the
   unexpected key. Independently check the replacement's fingerprint before updating the
   stale known-host entry. Reconnect and verify the replacement's marker, not `frontend`'s.
6. Compare normal internet egress and DNS with and without SSH/Rex connections in the lab.
   Bring down only the lab tunnel: SSH must remain usable via Docker, and internet traffic
   and DNS must not fall back to a direct connection. Restore the lab tunnel and clean up the
   disposable containers. Do not alter live VPN or host SSH configuration in automated tests.
