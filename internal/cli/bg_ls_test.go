package cli

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Zwergpro/makeslop/internal/docker"
)

func TestBGListSelection(t *testing.T) {
	const (
		a = "018009ac-5fec-4c37-891a-244c91beda77"
		b = "018009ac-5fec-4c37-891a-244c91beda78"
		c = "a4503e67-d64c-4c13-bbd0-fbad7f52182a"
		d = "a4503e67-d64c-4c13-bbd0-fbad7f52182b"
	)

	rows := []docker.BGContainer{
		{UUID: a, Name: "web-old", Project: "demo", State: "exited", Image: "dev:old"},
		{UUID: b, ID: "daemon", Name: "api", Project: "other", State: "running", Image: "dev:latest"},
		{UUID: c, Name: "api-dev", Project: "demo", State: "running", Image: "dev:latest"},
		{UUID: d, Project: "demo", State: "running", Image: "dev:latest"},
	}

	check := func(t *testing.T, rows []docker.BGContainer, args []string, want string) {
		t.Helper()
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false), rows: rows}
		deps := dockerDeps{api: p}
		out, stderr, err := runCmdWithDeps(t, t.TempDir(), deps, args...)
		if err != nil || stderr != "" || out != want || !slices.Equal(p.calls, []string{"ls"}) {
			t.Fatalf(
				"%v: stdout=%q, want %q; stderr=%q; err=%v; Docker calls=%v",
				args, out, want, stderr, err, p.calls,
			)
		}
	}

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
			check(t, rows, append([]string{"bg", "ls"}, strings.Fields(tt.args)...), tt.want)
		})
	}

	t.Run("literal comma and equals in filter value", func(t *testing.T) {
		rows := append(slices.Clone(rows),
			docker.BGContainer{UUID: "afc74530-328e-42d2-a0dc-d31ca2e0d33a", Project: "x", State: "running"},
			docker.BGContainer{UUID: "afc74530-328e-42d2-a0dc-d31ca2e0d33b", Project: "x,y=z", State: "running"},
		)
		check(t, rows, strings.Fields("bg ls -q -f project=x,y=z"), "afc74530-328e-42d2-a0dc-d31ca2e0d33b\n")
	})

	t.Run("valid statuses", func(t *testing.T) {
		for _, state := range []string{"created", "running", "paused", "restarting", "removing", "exited", "dead"} {
			t.Run(state, func(t *testing.T) {
				other := "created"
				if state == other {
					other = "running"
				}

				rows := []docker.BGContainer{{UUID: a, State: state}, {UUID: b, State: other}}
				check(t, rows, []string{"bg", "ls", "-q", "--status", state}, a+"\n")
			})
		}
	})

	const wantTable = "UUID                                  NAME     PROJECT  STATE    IMAGE\n" +
		b + "  api      other    running  dev:latest\n" +
		c + "  api-dev  demo     running  dev:latest\n" +
		d + "  -        demo     running  dev:latest\n"

	for _, tt := range []struct{ name, args string }{
		{name: "default table", args: "bg ls"},
		{name: "global quiet before command", args: "--quiet bg ls"},
		{name: "global quiet after command", args: "bg ls --quiet"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check(t, rows, strings.Fields(tt.args), wantTable)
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
