package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Zwergpro/makeslop/internal/docker"
	"github.com/Zwergpro/makeslop/internal/workspace"
)

type bgListQuery struct {
	filters map[string][]string
	limit   int // Zero means unlimited.
}

func newBGListCmd(ws *workspace.Workspaces, baseDir string, deps dockerDeps) *cobra.Command {
	var (
		all, latest          bool
		last                 int
		filterArgs, statuses []string
		output               bgListOutput
	)

	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List running background containers (use -a to include stopped containers)",
		Long: `List running background containers across all projects, newest first.
Use -a for all states, or -aq to print their full UUIDs only. Global --quiet does not change stdout.

An explicit status selection narrows results even with -a. Without a status selection,
-a, -l, or -n includes all states. Limits apply after filtering; -l and -n cannot be combined.

Repeat --filter KEY=VALUE to add case-sensitive literal filters. Values for one key
are combined with OR; different keys are combined with AND. Keys are name (alias substring),
project (exact label), status (same as --status), image (exact reference), and id (makeslop UUID prefix).
Valid states: created, running, paused, restarting, removing, exited, dead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("last") && last <= 0 {
				return errors.New("--last must be a positive integer")
			}

			filters, err := parseBGFilters(filterArgs, statuses)
			if err != nil {
				return err
			}

			limit := last
			if latest {
				limit = 1
			}

			includesAllStates := all || limit != 0
			if len(filters["status"]) == 0 && !includesAllStates {
				filters["status"] = []string{"running"}
			}

			ctx, cancel := docker.WithPreflightTimeout(cmd.Context())
			defer cancel()

			rows, err := deps.api.ListBG(ctx)
			if err != nil {
				return err
			}

			query := bgListQuery{filters: filters, limit: limit}

			return writeBGList(cmd.OutOrStdout(), selectBGRows(rows, query), output)
		},
	}

	flags := cmd.Flags()
	flags.BoolVarP(&all, "all", "a", false, "include all states unless a status filter is given")
	flags.BoolVarP(&output.ids, "ids", "q", false, "print only full makeslop UUIDs")
	flags.BoolVarP(&latest, "latest", "l", false, "list only the newest match")
	flags.IntVarP(&last, "last", "n", 0, "list at most this many newest matches (positive integer)")
	flags.StringArrayVarP(&filterArgs, "filter", "f", nil, "filter by KEY=VALUE (repeatable)")
	flags.StringArrayVar(&statuses, "status", nil, "filter by Docker state (repeatable)")
	cmd.MarkFlagsMutuallyExclusive("latest", "last")

	return cmd
}

func parseBGFilters(filterArgs, statuses []string) (map[string][]string, error) {
	filters := make(map[string][]string)

	for _, raw := range filterArgs {
		key, value, ok := strings.Cut(raw, "=")
		validPair := ok && key != "" && value != ""
		if !validPair {
			return nil, fmt.Errorf("invalid filter %q: expected KEY=VALUE with a non-empty key and value", raw)
		}

		switch key {
		case "name", "project", "status", "image", "id":
			filters[key] = append(filters[key], value)
		default:
			return nil, fmt.Errorf("unknown filter key %q", key)
		}
	}

	statuses = append(filters["status"], statuses...)
	for _, state := range statuses {
		switch state {
		case "created", "running", "paused", "restarting", "removing", "exited", "dead":
		default:
			return nil, fmt.Errorf("invalid status %q", state)
		}
	}

	if len(statuses) != 0 {
		filters["status"] = statuses
	}

	return filters, nil
}

func selectBGRows(rows []docker.BGContainer, query bgListQuery) []docker.BGContainer {
	matches := []docker.BGContainer{}

	for _, row := range rows {
		if !matchesBGFilters(row, query.filters) {
			continue
		}

		matches = append(matches, row)
		if len(matches) == query.limit {
			break
		}
	}

	return matches
}

func matchesBGFilters(row docker.BGContainer, filters map[string][]string) bool {
	for key, values := range filters {
		if !matchesBGFilter(row, key, values) {
			return false
		}
	}

	return true
}

func matchesBGFilter(row docker.BGContainer, key string, values []string) bool {
	switch key {
	case "name":
		return row.Name != "" && slices.ContainsFunc(values, func(value string) bool {
			return strings.Contains(row.Name, value)
		})

	case "project":
		return slices.Contains(values, row.Project)
	case "status":
		return slices.Contains(values, row.State)
	case "image":
		return slices.Contains(values, row.Image)
	case "id":
		return slices.ContainsFunc(values, func(value string) bool {
			return strings.HasPrefix(row.UUID, value)
		})

	default:
		return false
	}
}
