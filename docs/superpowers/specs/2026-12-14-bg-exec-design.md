# Compose-style background exec

`makeslop bg exec [OPTIONS] <uuid|name> COMMAND [ARG...]` runs an independent process in a running session. Support both interactive use and automation without changing `bg attach`. A command is required; the previous implicit shell is intentionally removed. Consume one optional `--` immediately after the target and preserve all remaining child arguments.

## Approaches

The approved approach separates exec from zmx attachment with an ExecOptions value and reuses Docker SDK streaming and exit helpers. Adding mode booleans to the shared attach path would couple scripts to terminal checks. Docker exec's opt-in terminal defaults would require `-it` for normal interactive use; use Compose defaults instead.

## Behavior and constraints

Default to stdin and a TTY (`-i/--interactive`, `-t/--tty`, including `-it`). `-T/--no-tty` separates stdout and stderr and allows piped stdin. `--interactive=false` disables stdin. Foreground execution returns the child's exit status. `-d/--detach` starts without waiting or requiring a local terminal. Repeatable `-e/--env` and `-w/--workdir` apply only to this process. Preserve the sandbox user and container working directory unless the directory is overridden. No user, privileged or replica index flags.

Update docs/commands.md and CLI examples. Builder choices include flag conflict validation and stream cleanup; cover argument forwarding, mode selection, I/O, and status with tests.
