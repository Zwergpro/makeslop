package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Zwergpro/makeslop/internal/config"
	"github.com/Zwergpro/makeslop/internal/docker"
)

func bgListTestRows() []docker.BGContainer {
	const (
		a = "018009ac-5fec-4c37-891a-244c91beda77"
		b = "018009ac-5fec-4c37-891a-244c91beda78"
		c = "a4503e67-d64c-4c13-bbd0-fbad7f52182a"
		d = "a4503e67-d64c-4c13-bbd0-fbad7f52182b"
	)

	return []docker.BGContainer{
		{UUID: a, Name: "web-old", Project: "demo", State: "exited", Image: "dev:old"},
		{UUID: b, ID: "daemon", Name: "api", Project: "other", State: "running", Image: "dev:latest"},
		{UUID: c, Name: "api-dev", Project: "demo", State: "running", Image: "dev:latest"},
		{UUID: d, Project: "demo", State: "running", Image: "dev:latest"},
	}
}

func assertBGList(t *testing.T, baseDir string, rows []docker.BGContainer, args []string, want string) {
	t.Helper()
	p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
	deps := dockerDeps{api: p}
	out, stderr, err := runCmdWithDeps(t, baseDir, deps, args...)
	if err != nil || stderr != "" || out != want || !slices.Equal(p.calls, []string{"ls"}) {
		t.Fatalf(
			"%v: stdout=%q, want %q; stderr=%q; err=%v; Docker calls=%v",
			args, out, want, stderr, err, p.calls,
		)
	}
}

func TestBGListSelection(t *testing.T) {
	rows := bgListTestRows()
	a, b, c, d := rows[0].UUID, rows[1].UUID, rows[2].UUID, rows[3].UUID

	for _, tt := range []struct{ name, args, want string }{
		{name: "default running", args: "-q", want: b + "\n" + c + "\n" + d + "\n"},
		{name: "all states", args: "-aq", want: a + "\n" + b + "\n" + c + "\n" + d + "\n"},
		{name: "explicit status", args: "--ids --status exited", want: a + "\n"},
		{name: "explicit status with all states", args: "-aq --status exited", want: a + "\n"},
		{name: "status filter", args: "-q -f status=exited", want: a + "\n"},
		{name: "status filter with all states", args: "-qa -f status=exited", want: a + "\n"},
		{name: "latest across all states", args: "-lq", want: a + "\n"},
		{name: "last two across all states", args: "-q -n 2", want: a + "\n" + b + "\n"},
		{name: "latest after filtering", args: "-q -l --status running -f project=demo", want: c + "\n"},
		{
			name: "OR within keys and AND across keys",
			args: "-q -a --status exited -f status=running -f name=api -f name=web -f project=demo",
			want: a + "\n" + c + "\n",
		},
		{name: "shared UUID prefix", args: "-aq -f id=018009ac", want: a + "\n" + b + "\n"},
		{name: "Docker ID is not a UUID", args: "-q -f id=daemon", want: ""},
		{name: "case-sensitive name", args: "-q -f image=dev:latest -f name=API", want: ""},
		{name: "exact image", args: "-q -f image=dev", want: ""},
		{name: "dash matches only a real alias", args: "-q -f name=-", want: c + "\n"},
		{
			name: "repeat status",
			args: "-q --status running --status exited",
			want: a + "\n" + b + "\n" + c + "\n" + d + "\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertBGList(t, t.TempDir(), rows, strings.Fields("bg ls "+tt.args), tt.want)
		})
	}

	t.Run("literal comma and equals in filter value", func(t *testing.T) {
		rows := append(slices.Clone(rows),
			docker.BGContainer{UUID: "afc74530-328e-42d2-a0dc-d31ca2e0d33a", Project: "x", State: "running"},
			docker.BGContainer{UUID: "afc74530-328e-42d2-a0dc-d31ca2e0d33b", Project: "x,y=z", State: "running"},
		)
		args := strings.Fields("bg ls -q -f project=x,y=z")
		assertBGList(t, t.TempDir(), rows, args, "afc74530-328e-42d2-a0dc-d31ca2e0d33b\n")
	})

	t.Run("valid statuses", func(t *testing.T) {
		for _, state := range []string{"created", "running", "paused", "restarting", "removing", "exited", "dead"} {
			t.Run(state, func(t *testing.T) {
				other := "created"
				if state == other {
					other = "running"
				}

				rows := []docker.BGContainer{{UUID: a, State: state}, {UUID: b, State: other}}
				assertBGList(t, t.TempDir(), rows, []string{"bg", "ls", "-q", "--status", state}, a+"\n")
			})
		}
	})

	wantTable := "UUID                                  NAME     PROJECT  STATE    IMAGE\n" +
		b + "  api      other    running  dev:latest\n" +
		c + "  api-dev  demo     running  dev:latest\n" +
		d + "  -        demo     running  dev:latest\n"

	for _, tt := range []struct{ name, args string }{
		{name: "default table", args: "bg ls"},
		{name: "global quiet before command", args: "--quiet bg ls"},
		{name: "global quiet after command", args: "bg ls --quiet"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertBGList(t, t.TempDir(), rows, strings.Fields(tt.args), wantTable)
		})
	}

	t.Run("image comes from Docker", func(t *testing.T) {
		baseDir := t.TempDir()
		if err := config.Save(baseDir, &config.Settings{Image: "global:dev"}); err != nil {
			t.Fatal(err)
		}

		row := rows[1]
		row.Image = "project:dev"
		want := "UUID                                  NAME  PROJECT  STATE    IMAGE\n" +
			b + "  api   other    running  project:dev\n"
		assertBGList(t, baseDir, []docker.BGContainer{row}, []string{"bg", "ls"}, want)
	})
}

func TestBGListCurrent(t *testing.T) {
	baseDir := t.TempDir()
	parent := evalSymlinks(t, t.TempDir())
	nested := filepath.Join(parent, "nested")
	subdir := filepath.Join(nested, "subdir")
	writeFile(t, filepath.Join(nested, ".makeslop.yaml"), "networks: [")
	writeFile(t, filepath.Join(subdir, ".makeslop.yaml"), "networks: [")

	settings := &config.Settings{
		Workspaces: map[string]config.Workspace{
			parent: {Name: "other"},
			nested: {Name: "demo"},
		},
	}
	if err := config.Save(baseDir, settings); err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	link := filepath.Join(parent, "linked-subdir")
	if err := os.Symlink(subdir, link); err != nil {
		t.Fatalf("symlink subdirectory: %v", err)
	}

	rows := bgListTestRows()
	a, c, d := rows[0].UUID, rows[2].UUID, rows[3].UUID

	for _, loc := range []struct{ name, path string }{
		{name: "nested subdirectory", path: subdir},
		{name: "symlink within parent workspace", path: link},
	} {
		t.Run(loc.name, func(t *testing.T) {
			t.Chdir(loc.path)

			for _, tt := range []struct{ name, args, want string }{
				{name: "running only", args: "--current -q", want: c + "\n" + d + "\n"},
				{name: "latest across states", args: "--current -lq", want: a + "\n"},
				{name: "conflicting project filter", args: "--current -q -f project=other", want: ""},
				{
					name: "scope intersects project filters",
					args: "--current -q -f project=other -f project=demo",
					want: c + "\n" + d + "\n",
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					assertBGList(t, baseDir, rows, strings.Fields("bg ls "+tt.args), tt.want)
				})
			}
		})
	}
}

func TestBGListCurrentErrors(t *testing.T) {
	rows := bgListTestRows()
	c, d := rows[2].UUID, rows[3].UUID

	for _, tt := range []struct {
		name  string
		setup func(t *testing.T, baseDir, pwd string)
	}{
		{name: "unregistered directory"},
		{
			name: "malformed settings",
			setup: func(t *testing.T, baseDir, _ string) {
				writeFile(t, filepath.Join(baseDir, config.SettingsFile), "{not json")
			},
		},
		{
			name: "empty registered project name",
			setup: func(t *testing.T, baseDir, pwd string) {
				settings := &config.Settings{Workspaces: map[string]config.Workspace{pwd: {}}}
				if err := config.Save(baseDir, settings); err != nil {
					t.Fatalf("seed settings: %v", err)
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()
			pwd := evalSymlinks(t, t.TempDir())
			t.Chdir(pwd)
			if tt.setup != nil {
				tt.setup(t, baseDir, pwd)
			}

			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
			deps := dockerDeps{api: p}
			var out, stderr bytes.Buffer
			code := runWithExitCodeAndDeps(baseDir, &out, &stderr, deps, []string{"bg", "ls", "--current"})
			if code == 0 || stderr.Len() == 0 || out.Len() != 0 || len(p.calls) != 0 {
				t.Fatalf("code=%d stdout=%q stderr=%q Docker calls=%v", code, &out, &stderr, p.calls)
			}

			assertBGList(t, baseDir, rows, []string{"bg", "ls", "-q", "-f", "project=demo"}, c+"\n"+d+"\n")
		})
	}
}

func TestBGListInvalid(t *testing.T) {
	for _, tt := range []struct{ name, args string }{
		{name: "positional argument", args: "extra"},
		{name: "unknown filter", args: "-f unknown=x"},
		{name: "missing equals", args: "-f bad"},
		{name: "empty key", args: "-f =x"},
		{name: "empty value", args: "-f name="},
		{name: "unknown status flag", args: "--status stopped"},
		{name: "unknown status filter", args: "-f status=bad"},
		{name: "zero limit", args: "-n 0"},
		{name: "negative limit", args: "-n -1"},
		{name: "nonnumeric limit", args: "-n x"},
		{name: "conflicting limits", args: "-l -n 1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range []struct{ name, flag string }{
				{name: "default"},
				{name: "quiet", flag: " --quiet"},
			} {
				t.Run(mode.name, func(t *testing.T) {
					p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false)}
					deps := dockerDeps{api: p}
					var out, stderr bytes.Buffer
					args := strings.Fields("bg ls " + tt.args + mode.flag)
					code := runWithExitCodeAndDeps(t.TempDir(), &out, &stderr, deps, args)
					if code == 0 || out.Len() != 0 || stderr.Len() == 0 || len(p.calls) != 0 {
						t.Fatalf("%v: code=%d stdout=%q stderr=%q Docker calls=%v", args, code, &out, &stderr, p.calls)
					}
				})
			}
		})
	}
}

func TestBGListDockerError(t *testing.T) {
	p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), listErr: errors.New("docker list failed")}
	deps := dockerDeps{api: p}
	var out, stderr bytes.Buffer
	code := runWithExitCodeAndDeps(t.TempDir(), &out, &stderr, deps, []string{"bg", "ls", "--quiet"})
	hasDiagnostic := strings.Contains(stderr.String(), "docker list failed")
	if code == 0 || out.Len() != 0 || !hasDiagnostic || !slices.Equal(p.calls, []string{"ls"}) {
		t.Fatalf("code=%d stdout=%q stderr=%q Docker calls=%v", code, &out, &stderr, p.calls)
	}
}
