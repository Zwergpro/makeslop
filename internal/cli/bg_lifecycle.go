package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Zwergpro/makeslop/internal/docker"
)

func newBGLifecycleCmd(verb, help string, deps dockerDeps) *cobra.Command {
	var (
		timeout int
		signal  string
		force   bool
		attach  bool
	)

	cmd := &cobra.Command{
		Use:   verb + " <uuid|name> [<uuid|name>...]",
		Short: help,
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if attach && len(args) != 1 {
				return errors.New("--attach requires exactly one target")
			}

			opts := docker.BGStopOptions{Signal: signal}

			if cmd.Flags().Changed("timeout") {
				if timeout < -1 {
					return errors.New("--timeout must be at least -1")
				}

				opts.Timeout = &timeout
			}

			if cmd.Flags().Changed("signal") && strings.TrimSpace(signal) == "" {
				return errors.New("--signal must not be blank")
			}

			if attach {
				if err := deps.api.CheckTTY(); err != nil {
					return bgTTYError(err)
				}
			}

			ctx := cmd.Context()
			rows, batchErr := resolveBGTargets(ctx, deps.api, args)

			for _, row := range rows {
				if ctx.Err() != nil {
					break
				}

				var err error

				switch verb {
				case "start":
					err = deps.api.StartBG(ctx, row)
				case "stop":
					err = deps.api.StopBG(ctx, row, opts)
				case "restart":
					err = deps.api.RestartBG(ctx, row, opts)
				case "remove":
					err = deps.api.RemoveBG(ctx, row, force)
				}

				if err != nil {
					batchErr = errors.Join(batchErr, fmt.Errorf("%s %s: %w", verb, row.UUID, err))

					continue
				}

				if !attach || ctx.Err() != nil {
					continue
				}

				if err := bgTTYError(deps.api.AttachResolvedBG(ctx, row)); err != nil {
					err = fmt.Errorf("attach %s: %w", row.UUID, err)

					// The top-level handler propagates terminal exit codes without printing them.
					var exit *docker.ExitError
					if errors.As(err, &exit) {
						fmt.Fprintf(cmd.ErrOrStderr(), "makeslop: %v\n", err)
					}

					batchErr = errors.Join(batchErr, err)
				}
			}

			if err := ctx.Err(); err != nil && !errors.Is(batchErr, err) {
				return errors.Join(batchErr, err)
			}

			return batchErr
		},
	}

	if verb == "start" || verb == "restart" {
		cmd.Flags().BoolVarP(&attach, "attach", "a", false, "attach to the terminal after it is ready")
	}

	switch verb {
	case "stop", "restart":
		cmd.Flags().IntVarP(&timeout, "timeout", "t", 0, "stop grace period in seconds (-1 waits indefinitely)")
		cmd.Flags().StringVarP(&signal, "signal", "s", "", "signal to send when stopping the container")

	case "remove":
		cmd.Aliases = []string{"rm"}
		cmd.Flags().BoolVarP(&force, "force", "f", false, "allow removal of running containers")
	}

	return cmd
}

func resolveBGTargets(ctx context.Context, api backgroundRunner, args []string) ([]docker.BGContainer, error) {
	var (
		rows      []docker.BGContainer
		lookupErr error
	)
	seen := make(map[string]struct{}, len(args))

	for _, target := range args {
		if ctx.Err() != nil {
			break
		}

		row, err := api.ResolveBG(ctx, target)
		if err != nil {
			lookupErr = errors.Join(lookupErr, fmt.Errorf("resolve %q: %w", target, err))

			continue
		}

		if _, ok := seen[row.ID]; !ok {
			seen[row.ID] = struct{}{}
			rows = append(rows, row)
		}
	}

	if err := ctx.Err(); err != nil && !errors.Is(lookupErr, err) {
		return rows, errors.Join(lookupErr, err)
	}

	return rows, lookupErr
}
