# Listing and filtering `makeslop bg` containers

## Intent and scope

Find a running terminal quickly, recover stopped sessions, and pass full makeslop UUIDs to scripts
without parsing a table. Follow [Docker ps](https://docs.docker.com/reference/cli/docker/container/ls/)
for selection and [Compose ps](https://docs.docker.com/reference/cli/docker/compose/ps/) for status
and JSON output. This change only lists containers. It does not change `makeslop ls`, how other
commands resolve targets, or any container's state.

## Approaches and decisions

- **Docker-first (chosen):** `bg ls`, `bg ps`, and `bg list` are interchangeable and show running
  containers by default. **Breaking change:** use `bg ls -a` to get the previous all-states listing.
  Keeping all states by default would preserve scripts but surprise Docker users. Giving only `ps`
  a different default would make the names unreliable substitutes for one another.
- **UUID output (chosen):** use `-q, --ids`, not Docker's `--quiet`. The global `--quiet` still
  suppresses notices, never changes stdout, and never hides errors, regardless of flag position.
- **Selection (proposed):** filter in the CLI after `Docker.ListBG` verifies container identity and
  sorts the rows. Docker-side filtering could reduce data transfer, but Docker names and IDs differ
  from makeslop aliases and UUIDs. Limiting before identity checks or filtering can omit matches.
  Keep one Docker list request, the existing timeout, and no per-container inspections.

The remaining behavior below is proposed for review.

## Command and examples

All three names accept the same flags and no positional arguments. By default, list managed
containers from every project on the selected daemon, even outside a registered workspace.

```sh
makeslop bg ls                                      # Running containers
makeslop bg ps -a                                   # All states, including stopped
makeslop bg list -aq                                # Full UUIDs in all states
makeslop bg ps --current --status exited -l         # Newest exited container in this project
makeslop bg ls -f name=api -f name=web -f project=demo
makeslop bg ps -n 3 --format json                   # Three newest, regardless of state
makeslop bg ls --format '{{.UUID}} {{.Name}}'
```

## Selection rules

Apply scope, state, and filters before taking the newest matches. Preserve creation time descending,
then UUID ascending for ties. Never use start or restart time as creation time.

| Flag | Behavior |
|---|---|
| `--current` | Restrict results to the current registered workspace's project name. |
| `-a`, `--all` | Include all states unless an explicit status filter narrows them. |
| `--status STATE` | Select a state, including non-running states without `-a`. Repeatable. |
| `-f`, `--filter KEY=VALUE` | Add a filter. Repeat once per value. |
| `-l`, `--latest` | Return at most one match, equivalent to `--last 1`. |
| `-n N`, `--last N` | Return at most N matches. Require a positive integer. Reject combining with `--latest`. |

An explicit status selection always wins. Otherwise `--all`, `--latest`, or `--last` includes all
states; without any of them, select only `running`. For example, `-l --status running` finds the
newest running container even if the newest container overall has exited.

### Filters

Split each `--filter` at the first `=`. Match case-sensitive literal values, not regular expressions
or globs. Combine values of the same key with **OR**, and different keys with **AND**. For example,
the `demo` example above finds running containers in `demo` whose aliases contain `api` or `web`.

| Key | Match against |
|---|---|
| `name` | Substring of the makeslop alias. Unnamed containers never match. |
| `project` | Exact project label, not a path or a joined workspace. |
| `status` | Exact Docker state: `created`, `running`, `paused`, `restarting`, `removing`, `exited`, or `dead`. Combine with `--status` as the same key. |
| `image` | Exact image reference from the listing, including a tag or digest when present. |
| `id` | Full makeslop UUID or a literal prefix of it, never a Docker ID. Return all prefix matches. |

Partial matches are for discovery only. Commands such as `attach` still require an exact alias or
full UUID. Always print the full UUID, even when filtering by prefix.

### Current project

Only `--current` reads workspace settings. Resolve the working directory through symlinks, find the
nearest registered ancestor with `Workspaces.Lookup`, and match its registered name against the
main project label. This scope is an additional **AND** condition, not another `project` value:
`--current -f project=other` must never widen the scope. It is a label match, not proof of ownership.

If settings cannot be read or the directory is unregistered, fail rather than listing every project.
Without `--current`, even an explicit `-f project=demo` works with missing or malformed settings.
Do not read project YAML, scan files, or prepare a launch.

## Output

| Mode | Output per match | No matches |
|---|---|---|
| Default or `--format table` | Existing aligned table with `UUID`, `NAME`, `PROJECT`, `STATE`, `IMAGE` columns | Header only |
| `-q`, `--ids` | Full UUID and newline, no header | Empty stdout |
| `--format json` | JSON Lines: one object per line, not an array | Empty stdout |
| `--format TEMPLATE` | One Go `text/template` rendering per match followed by a newline, no automatic header | Empty stdout |

JSON and templates expose only `UUID`, `Name`, `Project`, `State`, and `Image`, all strings.
Use an empty `Name` for unnamed containers; `-` is only a table placeholder. Keep table control
character sanitization. JSON escapes control characters and preserves the original values when
decoded. Templates receive the same data fields, not the underlying Docker object or daemon ID.

```json
{"UUID":"a4503e67-d64c-4c13-bbd0-fbad7f52182a","Name":"","Project":"demo","State":"running","Image":"dev:latest"}
```

## Errors and acceptance checks

- Reject positional arguments, unknown filter keys, missing `=`, empty keys or values, unknown
  states, invalid limits, `-l` with `-n`, `--ids` with `--format`, empty formats, and template
  syntax errors before querying Docker. Report template execution, Docker, and output errors too.
- Invalid input or an operational error exits nonzero with a diagnostic on stderr. A valid query
  with no matches succeeds. Do not mix notices or errors into stdout.
- In CLI tests, use a newer exited row, an older running row, and rows from another project. Check
  all aliases, `-aq`, `--quiet` before and after the command, state precedence, repeated filters,
  limits after filtering, and each output mode with named, unnamed, and empty results.
- Exercise `--current` from a subdirectory and a symlink, conflicting project filters, an
  unregistered directory, and invalid settings. Keep the existing settings-independent listing test;
  use `-a` for its mixed-state assertion. Retain Docker identity and ordering tests.
- When implemented, update CLI help, `README.md`, and `docs/reference.md` together. Highlight the
  `bg ls` → `bg ls -a` migration, especially for finding stopped containers that still hold aliases.

Helper names, file layout, and test fixtures are left to the implementer.
