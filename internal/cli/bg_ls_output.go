package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/Zwergpro/makeslop/internal/docker"
)

type bgListOutput struct {
	ids bool
}

func writeBGList(w io.Writer, rows []docker.BGContainer, output bgListOutput) error {
	if output.ids {
		for _, row := range rows {
			if _, err := io.WriteString(w, row.UUID+"\n"); err != nil {
				return err
			}
		}

		return nil
	}

	out := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(out, "UUID\tNAME\tPROJECT\tSTATE\tIMAGE"); err != nil {
		return err
	}

	for _, row := range rows {
		name := safeBGCell(row.Name)
		if name == "" {
			name = "-"
		}

		_, err := fmt.Fprintf(
			out,
			"%s\t%s\t%s\t%s\t%s\n",
			row.UUID,
			name,
			safeBGCell(row.Project),
			safeBGCell(row.State),
			safeBGCell(row.Image),
		)
		if err != nil {
			return err
		}
	}

	return out.Flush()
}

func safeBGCell(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}

		return r
	}, s)
}
