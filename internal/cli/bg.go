package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"github.com/spf13/cobra"

	"github.com/Zwergpro/makeslop/internal/docker"
	"github.com/Zwergpro/makeslop/internal/workspace"
)

const dryRunBGUUID = "00000000-0000-4000-8000-000000000000"

func newBGCmd(ws *workspace.Workspaces, baseDir string, deps dockerDeps) *cobra.Command {
	cmd := &cobra.Command{Use: "bg", Short: "Run and manage persistent background terminals", Args: cobra.NoArgs}

	cmd.AddCommand(
		newBGRunCmd(ws, baseDir, deps),
		newBGListCmd(ws, baseDir, deps),
		bgTargetCmd("attach", "Reconnect to a background terminal", deps.api.AttachBG),
		newBGExecCmd(deps),
		newBGSSHProxyCmd(deps),
		newBGLifecycleCmd("stop", "Stop background containers without removing them", deps),
		newBGLifecycleCmd("start", "Start stopped background containers", deps),
		newBGLifecycleCmd("restart", "Replace background terminals with fresh sessions", deps),
		newBGLifecycleCmd("remove", "Remove background containers", deps),
		newBGPruneCmd(ws, baseDir, deps),
	)

	return cmd
}

func newBGRunCmd(ws *workspace.Workspaces, baseDir string, deps dockerDeps) *cobra.Command {
	var (
		opts   launchOptions
		name   string
		attach bool
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start a persistent background terminal for this workspace",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if name == "" && cmd.Flags().Changed("name") {
				return errors.New("--name must not be empty")
			}

			opts.Quiet, _ = cmd.Flags().GetBool("quiet")

			return runBG(
				cmd,
				ws,
				baseDir,
				opts,
				name,
				attach,
				deps,
			)
		},
	}

	bindLaunchFlags(cmd, &opts)
	cmd.Flags().StringVar(&name, "name", "", "give the background container an alias")
	cmd.Flags().BoolVar(&attach, "attach", false, "attach to the terminal after starting it")

	return cmd
}

func runBG(
	cmd *cobra.Command,
	ws *workspace.Workspaces,
	baseDir string,
	opts launchOptions,
	name string,
	attach bool,
	deps dockerDeps,
) error {
	launch, err := prepareLaunch(cmd, ws, baseDir, opts, deps)
	if err != nil {
		return err
	}

	id := dryRunBGUUID
	if !opts.DryRun {
		id = uuid.NewV4().String()
	}

	spec, err := docker.BuildBackground(launch.Inputs, id, name)
	if err != nil {
		return err
	}

	if opts.DryRun {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "# Example UUID; no container was created.\n"+spec.ShellCommand())

		return err
	}

	if attach {
		if err := deps.api.CheckTTY(); err != nil {
			return bgTTYError(err)
		}
	}

	if err := prepareLaunchExecution(cmd, launch, deps); err != nil {
		return err
	}

	if err := deps.api.RunBG(cmd.Context(), spec); err != nil {
		return err
	}

	if !attach {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), id)

		return err
	}

	if _, err := fmt.Fprintln(cmd.ErrOrStderr(), id); err != nil {
		return err
	}

	return bgTTYError(deps.api.AttachBG(cmd.Context(), id))
}

func bgTargetCmd(verb, help string, action func(context.Context, string) error) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " <uuid|name>",
		Short: help,
		Args:  cobra.ExactArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return bgTTYError(action(cmd.Context(), args[0])) },
	}
}

func newBGExecCmd(deps dockerDeps) *cobra.Command {
	var opts docker.ExecOptions
	var noTTY bool

	cmd := &cobra.Command{
		Use:   "exec [OPTIONS] <uuid|name> COMMAND [ARG...]",
		Short: "Run a separate process in a background container",
		Example: `  makeslop bg exec backend bash
  printf 'hello\n' | makeslop bg exec -T backend cat
  makeslop bg exec -T --interactive=false backend go test ./...
  makeslop bg exec -d backend npm run dev`,
		DisableFlagsInUseLine: true,
		Args:                  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() == 0 {
				return errors.New("background UUID or name must precede '--'")
			}

			argv := args[1:]
			if len(argv) > 0 && argv[0] == "--" {
				argv = argv[1:]
			}

			if len(argv) == 0 {
				return errors.New("command is required")
			}

			if noTTY && opts.TTY && cmd.Flags().Changed("tty") {
				return errors.New("--tty and --no-tty cannot both be true")
			}

			request := opts
			request.Argv = argv
			request.TTY = opts.TTY && !noTTY
			request.Stderr = cmd.ErrOrStderr()

			return bgTTYError(deps.api.ExecBG(cmd.Context(), args[0], request))
		},
	}

	flags := cmd.Flags()
	flags.BoolVarP(&opts.Interactive, "interactive", "i", true, "keep stdin open")
	flags.BoolVarP(&opts.TTY, "tty", "t", true, "allocate a pseudo-TTY")
	flags.BoolVarP(&noTTY, "no-tty", "T", false, "disable pseudo-TTY allocation")
	flags.BoolVarP(&opts.Detach, "detach", "d", false, "start the command without waiting for it to exit")
	flags.StringArrayVarP(&opts.Env, "env", "e", nil, "set an environment variable (repeatable)")
	flags.StringVarP(&opts.Workdir, "workdir", "w", "", "override the command's working directory")

	// After the UUID or name, flags and any additional -- belong to the child process.
	flags.SetInterspersed(false)

	return cmd
}

func newBGSSHProxyCmd(deps dockerDeps) *cobra.Command {
	return &cobra.Command{
		Use:   "ssh-proxy <ms-target>",
		Short: "Relay OpenSSH to a running background container",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, ok := strings.CutPrefix(args[0], "ms-")
			if !ok || target == "" {
				return errors.New("SSH proxy host must be ms- followed by a background name or full UUID")
			}

			return deps.api.SSHProxyBG(cmd.Context(), target, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

func bgTTYError(err error) error {
	if errors.Is(err, docker.ErrNoTTY) {
		return fmt.Errorf("%w — run in an interactive terminal", err)
	}

	return err
}
