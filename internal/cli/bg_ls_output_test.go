package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Zwergpro/makeslop/internal/docker"
)

func TestBGListOutput(t *testing.T) {
	rows := bgListTestRows()
	b, c, d := rows[1].UUID, rows[2].UUID, rows[3].UUID

	run := func(t *testing.T, rows []docker.BGContainer, args ...string) string {
		t.Helper()
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
		deps := dockerDeps{api: p}
		out, stderr, err := runCmdWithDeps(t, t.TempDir(), deps, append([]string{"bg", "ls"}, args...)...)
		if err != nil || stderr != "" || !slices.Equal(p.calls, []string{"ls"}) {
			t.Fatalf("%v: stdout=%q stderr=%q err=%v Docker calls=%v", args, out, stderr, err, p.calls)
		}

		return out
	}

	t.Run("explicit table equals default", func(t *testing.T) {
		want := run(t, rows)
		assertBGList(t, t.TempDir(), rows, []string{"bg", "ls", "--format", "table"}, want)
	})

	t.Run("template includes unnamed row", func(t *testing.T) {
		want := b + " api\n" + c + " api-dev\n" + d + " \n"
		args := []string{"bg", "ls", "--format", "{{.UUID}} {{.Name}}"}
		assertBGList(t, t.TempDir(), rows, args, want)
	})

	t.Run("JSON Lines exposes only listed fields in row order", func(t *testing.T) {
		want := []map[string]string{
			{"UUID": b, "Name": "api", "Project": "other", "State": "running", "Image": "dev:latest"},
			{"UUID": c, "Name": "api-dev", "Project": "demo", "State": "running", "Image": "dev:latest"},
			{"UUID": d, "Name": "", "Project": "demo", "State": "running", "Image": "dev:latest"},
		}
		out := run(t, rows, "--format", "json")
		body, endsWithNewline := strings.CutSuffix(out, "\n")
		lines := strings.Split(body, "\n")
		if !endsWithNewline || len(lines) != len(want) {
			t.Fatalf("stdout = %q, want %d newline-terminated lines", out, len(want))
		}

		for i, line := range lines {
			var got map[string]string
			if err := json.Unmarshal([]byte(line), &got); err != nil {
				t.Fatalf("decode line %d: %v", i+1, err)
			}

			if !maps.Equal(got, want[i]) {
				t.Errorf("line %d = %v, want %v", i+1, got, want[i])
			}
		}
	})

	t.Run("empty table keeps header", func(t *testing.T) {
		out := run(t, rows, "-f", "name=absent")
		want := strings.Fields("UUID NAME PROJECT STATE IMAGE")
		if !slices.Equal(strings.Fields(out), want) {
			t.Fatalf("stdout = %q, want only the table header", out)
		}
	})

	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "empty IDs", args: []string{"-q"}},
		{name: "empty JSON Lines", args: []string{"--format", "json"}},
		{name: "empty template", args: []string{"--format", "{{.UUID}}"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"bg", "ls", "-f", "name=absent"}, tt.args...)
			assertBGList(t, t.TempDir(), rows, args, "")
		})
	}

	t.Run("control character in project", func(t *testing.T) {
		rows := []docker.BGContainer{{UUID: b, Project: "a\nb", State: "running"}}

		t.Run("table sanitizes", func(t *testing.T) {
			out := run(t, rows)
			if !strings.Contains(out, "a?b") {
				t.Fatalf("stdout = %q, want a?b", out)
			}
		})

		t.Run("JSON escapes without losing data", func(t *testing.T) {
			out := run(t, rows, "--format", "json")
			if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
				t.Fatalf("stdout = %q, want one newline-terminated line", out)
			}

			var got map[string]string
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("decode output: %v", err)
			}

			if got["Project"] != "a\nb" {
				t.Fatalf("Project = %q, want %q", got["Project"], "a\nb")
			}
		})

		t.Run("template keeps raw value", func(t *testing.T) {
			args := []string{"bg", "ls", "--format", "{{.Project}}"}
			assertBGList(t, t.TempDir(), rows, args, "a\nb\n")
		})
	})
}

func TestBGListOutputErrors(t *testing.T) {
	rows := bgListTestRows()

	for _, tt := range []struct {
		name      string
		args      []string
		wantError string
		wantCalls []string
	}{
		{name: "empty format", args: []string{"--format="}, wantError: "empty"},
		{name: "invalid template syntax", args: []string{"--format", "{{"}, wantError: "template:"},
		{name: "explicit table conflicts with IDs", args: []string{"-q", "--format", "table"}, wantError: "--ids"},
		{
			name:      "template cannot access Docker ID",
			args:      []string{"--format", "{{.ID}}"},
			wantError: ".ID",
			wantCalls: []string{"ls"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
			deps := dockerDeps{api: p}
			var out, stderr bytes.Buffer
			args := append([]string{"bg", "ls"}, tt.args...)
			code := runWithExitCodeAndDeps(t.TempDir(), &out, &stderr, deps, args)
			hasDiagnostic := strings.Contains(stderr.String(), tt.wantError)
			if code == 0 || !hasDiagnostic || out.Len() != 0 || !slices.Equal(p.calls, tt.wantCalls) {
				t.Fatalf("code=%d stdout=%q stderr=%q Docker calls=%v", code, &out, &stderr, p.calls)
			}
		})
	}

	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "table flush fails"},
		{name: "IDs write fails", args: []string{"-q"}},
		{name: "JSON write fails", args: []string{"--format", "json"}},
		{name: "template write fails", args: []string{"--format", "{{.UUID}}"}},
		{name: "template newline write fails", args: []string{"--format", "{{/* no text */}}"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
			deps := dockerDeps{api: p}
			var stderr bytes.Buffer
			args := append([]string{"bg", "ls"}, tt.args...)
			code := runWithExitCodeAndDeps(t.TempDir(), bgListClosedPipeWriter{}, &stderr, deps, args)
			hasDiagnostic := strings.Contains(stderr.String(), io.ErrClosedPipe.Error())
			if code == 0 || !hasDiagnostic || !slices.Equal(p.calls, []string{"ls"}) {
				t.Fatalf("code=%d stderr=%q Docker calls=%v", code, &stderr, p.calls)
			}
		})
	}
}

type bgListClosedPipeWriter struct{}

func (bgListClosedPipeWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}
