package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"text/template"
	"unicode"

	"github.com/Zwergpro/makeslop/internal/docker"
)

type bgListOutput struct {
	ids       bool
	jsonLines bool
	tmpl      *template.Template
}

type bgListRow struct {
	UUID, Name, Project, State, Image string
}

func parseBGListOutput(ids bool, format string, explicit bool) (bgListOutput, error) {
	if ids && explicit {
		return bgListOutput{}, errors.New("--ids cannot be combined with --format")
	}

	switch format {
	case "":
		return bgListOutput{}, errors.New("--format must not be empty")
	case "table":
		return bgListOutput{ids: ids}, nil
	case "json":
		return bgListOutput{jsonLines: true}, nil
	}

	tmpl, err := template.New("bg ls").Parse(format)
	if err != nil {
		return bgListOutput{}, fmt.Errorf("parse --format: %w", err)
	}

	return bgListOutput{tmpl: tmpl}, nil
}

func writeBGList(w io.Writer, rows []docker.BGContainer, output bgListOutput) error {
	switch {
	case output.ids:
		for _, row := range rows {
			if _, err := io.WriteString(w, row.UUID+"\n"); err != nil {
				return err
			}
		}

		return nil

	case output.jsonLines:
		return writeBGListJSONLines(w, rows)
	case output.tmpl != nil:
		return writeBGListTemplate(w, rows, output.tmpl)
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

func writeBGListJSONLines(w io.Writer, rows []docker.BGContainer) error {
	enc := json.NewEncoder(w)
	for _, row := range rows {
		if err := enc.Encode(projectBGListRow(row)); err != nil {
			return err
		}
	}

	return nil
}

func writeBGListTemplate(w io.Writer, rows []docker.BGContainer, tmpl *template.Template) error {
	for _, row := range rows {
		if err := tmpl.Execute(w, projectBGListRow(row)); err != nil {
			return err
		}

		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}
	}

	return nil
}

func projectBGListRow(row docker.BGContainer) bgListRow {
	return bgListRow{
		UUID:    row.UUID,
		Name:    row.Name,
		Project: row.Project,
		State:   row.State,
		Image:   row.Image,
	}
}

func safeBGCell(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}

		return r
	}, s)
}
