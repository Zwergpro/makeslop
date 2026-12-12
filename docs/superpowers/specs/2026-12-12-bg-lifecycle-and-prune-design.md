# Batch background container management and `bg prune`

## Intent and scope

Manage several persistent terminals in one command, connect immediately after starting one,
and clean up stopped makeslop containers without affecting running sessions. Preserve existing
single-target behavior by default. This changes `bg start`, `stop`, `restart`, `remove`, adds
`rm` and `prune`, and updates help and the command reference. No changes to `bg run`, `ls`,
`exec`, standalone `attach`, SSH, launch policy, or workspace removal.

## Approaches and decisions

- **Chosen: resolve first, act once per container.** Resolve every exact alias or full UUID
  before the first mutation. Keep the first occurrence of each verified Docker ID in argument
  order. The extra resolution phase avoids double restarts and prevents an alias reassignment
  during execution from redirecting an action. Acting immediately per argument is simpler but
  can act twice or report a spurious failure after successful removal.
- **Chosen: continue after individual errors.** Report all failed targets and return nonzero
  if any failed. Neither stopping on the first failure nor aborting the batch for one bad target
  fits bulk cleanup. This is not a transaction; never roll back successes.
- **Proposed for prune:** list, confirm a fixed set, then remove individually. A daemon-wide
  Docker prune would not enforce makeslop's name/UUID checks or limit removal to the specific
  containers shown to the user.

The remaining details are proposed defaults for review.

## Commands

```sh
makeslop bg start backend frontend worker
makeslop bg start -a backend
makeslop bg stop -s SIGINT -t 5 backend frontend
makeslop bg restart -a -t 10 backend
makeslop bg rm backend frontend
makeslop bg remove -f worker
makeslop bg prune --current
makeslop bg prune -f
```

All four lifecycle verbs require one or more targets. Keep exact alias/full makeslop UUID
validation and ambiguity checks. Never infer targets, accept prefixes as UUIDs, or require a
workspace. Validate flags and arity before operations. Process distinct containers sequentially;
stop scheduling work on cancellation. Keep successful non-attached operations silent. Identify
failed targets on stderr, including under `--quiet`. Do not expose internal IDs as target names.

- **`start` and `restart`** accept `-a, --attach`. Require exactly one positional target before
  deduplication and check the host TTY before any state change. Start reuses a ready running
  session and still rejects an unavailable live session with a restart hint. Restart always
  creates a fresh session in the same container. After readiness, attach to that same verified
  container using the existing zmx, user, workdir, and detach behavior. No extra UUID banner.
  A failed start or attachment never removes the container. Neither command reloads config,
  rescans secrets, nor changes the writable layer, mounts, environment, or masks.
- **`stop` and `restart`** accept `-t, --timeout SECONDS` and `-s, --signal SIGNAL`. Omit
  unset values so Docker applies its defaults. Use `-1` for indefinite wait, `0` for immediate
  forced stop, positive integers for the grace period; reject values below `-1`. Reject blank
  signals and let Docker validate other signal names or numbers. Apply options only to a stop,
  not startup/readiness. Stopping an already stopped container succeeds; restarting it just starts it.
- **`remove` and `rm`** are identical. By default reject running containers with a stop hint.
  `-f, --force` permits Docker force removal of a running container. Keep rejecting paused,
  restarting, removing, and unknown states. Removal deletes the writable layer and frees the
  alias, not host files, caches, or workspace registrations. Do not request volume removal.

## Prune

`bg prune` accepts no positional targets. Use `ListBG` on the selected daemon across all
projects unless `--current` is supplied. For `--current`, reuse `bg ls --current`'s exact
registered project-name match, not a path or proof of ownership. Fail before listing on a
workspace lookup error; never fall back to all projects. Otherwise do not load workspace settings.
Select only `created`, `exited`, and `dead`, matching existing stopped-state checks. A newly
created container can be eligible before it first starts; never apply force to overcome a race.

With no matches, succeed silently without prompting. Otherwise show the candidates (full UUID,
alias, project, state) and prompt once on stderr, even with `--quiet`. Sanitize label text as in
`bg ls`. For example:

```text
UUID                                  NAME     PROJECT  STATE
713da697-fb90-456f-aec0-308417552581  backend  app      exited
Remove 1 stopped makeslop container and its writable layer? [y/N]
```

Read one line from command stdin. Only trimmed, case-insensitive `y` or `yes` confirms.
A negative or blank reply cancels successfully. EOF without a reply or an I/O error fails
without deleting anything. `-f, --force` skips confirmation and stdin entirely; **it never
forces Docker removal**. Print one full makeslop UUID per successful removal to stdout,
including with `-f` or `--quiet`. Continue after individual failures as for explicit targets.

## Identity and implementation boundaries

Keep argument handling, project lookup, confirmation, and output in `internal/cli`. Keep
container verification, state rules, and Moby SDK calls in `internal/docker`. Use `lookupBG`
for explicit targets and preserve the inspected UUID and Docker ID. Recheck identity and current
state before acting on a saved target; use the pinned Docker ID for mutations and attachment,
never resolve an alias again. For prune, retain only the original list of candidates, verify
UUID, Docker ID, project and stopped state again after confirmation, and remove without Docker
force. Report disappeared, replaced, or newly running candidates as failures; never substitute
another container or expand the set. Keep bounded discovery and readiness checks separate from
confirmation, stop grace periods, and interactive sessions.

Leave internal API shapes, helper names, and test fixture organization to the builder. Update
`internal/cli/deps.go` and its stubs and test doubles together with the Docker implementation.

## Verification

- Exercise CLI arity, short and long flags, mixed aliases and UUIDs, duplicate identities,
  continuation after errors, cancellation, exit status, and stdout/stderr contracts.
- Verify TTY checks precede mutation, attachment follows readiness on the same ID, and stop
  options reach Docker unchanged, including omitted versus zero timeout. Test default and forced
  removal, unsupported states, and no removal after startup or attach errors.
- Cover both prune scopes, missing workspace, empty selection, prompt replies and read errors,
  noninteractive `-f`, changed identity or state, unrelated containers, and partial success.
  Assert no force or volume removal on prune, and no deletion before confirmation.
