package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/Zwergpro/makeslop/internal/docker"
	"github.com/Zwergpro/makeslop/internal/workspace"
)

func newBGPruneCmd(ws *workspace.Workspaces, baseDir string, deps dockerDeps) *cobra.Command {
	var current, force bool

	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Remove stopped background containers after confirmation",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			query := bgListQuery{filters: map[string][]string{"status": {"created", "exited", "dead"}}}
			if current {
				project, err := currentBGProject(ws, baseDir)
				if err != nil {
					return fmt.Errorf("--current: %w", err)
				}

				query.currentProject = project
			}

			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return err
			}

			listCtx, cancel := docker.WithPreflightTimeout(ctx)
			rows, err := deps.api.ListBG(listCtx)
			cancel()

			if err != nil {
				return err
			}

			if err := ctx.Err(); err != nil {
				return err
			}

			rows = selectBGRows(rows, query)
			if len(rows) == 0 {
				return nil
			}

			if !force {
				confirmed, err := confirmBGPrune(ctx, cmd.InOrStdin(), cmd.ErrOrStderr(), rows)
				if err != nil {
					return fmt.Errorf("confirm prune: %w", err)
				}

				if !confirmed {
					return ctx.Err()
				}
			}

			return pruneBGRows(ctx, cmd.OutOrStdout(), deps.api, rows)
		},
	}

	cmd.Flags().BoolVar(&current, "current", false, "restrict to the current registered workspace's project label")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "skip confirmation (never force Docker removal)")

	return cmd
}

func confirmBGPrune(ctx context.Context, in io.Reader, out io.Writer, rows []docker.BGContainer) (bool, error) {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "UUID\tNAME\tPROJECT\tSTATE"); err != nil {
		return false, err
	}

	for _, row := range rows {
		name := safeBGCell(row.Name)
		if name == "" {
			name = "-"
		}

		_, err := fmt.Fprintf(
			table, "%s\t%s\t%s\t%s\n", safeBGCell(row.UUID), name, safeBGCell(row.Project), safeBGCell(row.State),
		)
		if err != nil {
			return false, err
		}
	}

	if err := table.Flush(); err != nil {
		return false, err
	}

	targets := "containers and their writable layers"
	if len(rows) == 1 {
		targets = "container and its writable layer"
	}

	if _, err := fmt.Fprintf(out, "Remove %d stopped makeslop %s? [y/N]\n", len(rows), targets); err != nil {
		return false, err
	}

	if file, ok := in.(*os.File); ok {
		in = bgPruneFileReader{ctx: ctx, file: file}
	}

	reply, err := bufio.NewReader(in).ReadString('\n')
	finalReply := errors.Is(err, io.EOF) && reply != ""
	if err != nil && !finalReply {
		return false, err
	}

	reply = strings.TrimSpace(reply)

	return strings.EqualFold(reply, "y") || strings.EqualFold(reply, "yes"), nil
}

// bgPruneFileReader polls before each read, including after a partial line, without changing file flags.
type bgPruneFileReader struct {
	ctx  context.Context
	file *os.File
}

func (r bgPruneFileReader) Read(p []byte) (int, error) {
	const pollIntervalMillis = 50

	conn, err := r.file.SyscallConn()
	if err != nil {
		return 0, err
	}

	for {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}

		var ready int
		var pollErr error
		err := conn.Control(func(fd uintptr) {
			fds := [...]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			ready, pollErr = unix.Poll(fds[:], pollIntervalMillis)
		})
		if err != nil {
			return 0, err
		}

		if pollErr != nil && pollErr != unix.EINTR {
			return 0, pollErr
		}

		if ready <= 0 {
			continue
		}

		if err := r.ctx.Err(); err != nil {
			return 0, err
		}

		return r.file.Read(p)
	}
}

func pruneBGRows(ctx context.Context, out io.Writer, api backgroundRunner, rows []docker.BGContainer) error {
	var batchErr error

	for _, row := range rows {
		if ctx.Err() != nil {
			break
		}

		if err := api.RemoveBG(ctx, row, false); err != nil {
			batchErr = errors.Join(batchErr, fmt.Errorf("prune %s: %w", row.UUID, err))

			continue
		}

		if _, err := io.WriteString(out, row.UUID+"\n"); err != nil {
			batchErr = errors.Join(batchErr, fmt.Errorf("report pruned %s: %w", row.UUID, err))
		}
	}

	if err := ctx.Err(); err != nil && !errors.Is(batchErr, err) {
		return errors.Join(batchErr, err)
	}

	return batchErr
}
