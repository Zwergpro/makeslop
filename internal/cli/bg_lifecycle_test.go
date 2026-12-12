package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Zwergpro/makeslop/internal/config"
	"github.com/Zwergpro/makeslop/internal/docker"
)

func TestBGLifecycleBatch(t *testing.T) {
	base := t.TempDir()
	t.Chdir(t.TempDir())
	writeFile(t, filepath.Join(base, config.SettingsFile), "not-json")
	backend := docker.BGContainer{ID: "a", UUID: bgTestUUID, Name: "backend", Project: "demo"}
	frontend := docker.BGContainer{ID: "b", UUID: "118009ac-5fec-4c37-a91a-244c91beda77", Name: "frontend"}
	newProbe := func() *bgCLIProbe {
		return &bgCLIProbe{
			fakeDocker: newFakeDocker(0, false),
			resolved:   map[string]docker.BGContainer{"backend": backend, bgTestUUID: backend, "frontend": frontend},
		}
	}

	t.Run("resolve in order before acting once per ID", func(t *testing.T) {
		p := newProbe()
		var out, stderr bytes.Buffer
		args := []string{"bg", "--quiet", "restart", "backend", "missing", bgTestUUID, "frontend"}
		code := runWithExitCodeAndDeps(base, &out, &stderr, dockerDeps{api: p}, args)
		trace := p.lifecycleTrace
		want := []string{
			"resolve:backend", "resolve:missing", "resolve:" + bgTestUUID, "resolve:frontend", "restart:a", "restart:b",
		}
		if code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), "missing") || !slices.Equal(trace, want) {
			t.Fatal(code, trace, stderr.String())
		}

		if !slices.Equal(p.lifecycleActions, []docker.BGContainer{backend, frontend}) {
			t.Fatalf("actions did not receive saved rows: %+v", p.lifecycleActions)
		}
	})

	t.Run("continue after an action fails", func(t *testing.T) {
		p := newProbe()
		p.onLifecycleAction = func(_ context.Context, id string) error {
			if id == "a" {
				return errors.New("start failed")
			}

			return nil
		}
		var out, stderr bytes.Buffer
		args := []string{"bg", "--quiet", "start", "backend", "missing", "frontend"}
		code := runWithExitCodeAndDeps(base, &out, &stderr, dockerDeps{api: p}, args)
		want := []string{"resolve:backend", "resolve:missing", "resolve:frontend", "start:a", "start:b"}
		diagnostic := stderr.String()
		reportsBoth := strings.Contains(diagnostic, `"missing"`) &&
			strings.Contains(diagnostic, bgTestUUID+": start failed")

		if code != 1 || out.Len() != 0 || !reportsBoth || !slices.Equal(p.lifecycleTrace, want) {
			t.Fatal(code, p.lifecycleTrace, diagnostic)
		}
	})

	t.Run("silent success", func(t *testing.T) {
		for _, verb := range []string{"start", "stop", "restart", "remove", "rm"} {
			t.Run(verb, func(t *testing.T) {
				p := newProbe()
				var out, stderr bytes.Buffer
				args := []string{"bg", verb, "backend", "frontend"}
				code := runWithExitCodeAndDeps(base, &out, &stderr, dockerDeps{api: p}, args)
				action := verb
				if verb == "rm" {
					action = "remove"
				}

				want := []string{"resolve:backend", "resolve:frontend", action + ":a", action + ":b"}
				if code != 0 || out.Len() != 0 || stderr.Len() != 0 || !slices.Equal(p.lifecycleTrace, want) {
					t.Fatal(code, p.lifecycleTrace, stderr.String())
				}
			})
		}
	})

	t.Run("lifecycle options", func(t *testing.T) {
		indefinite, zero, five := -1, 0, 5

		for _, tt := range []struct {
			args  []string
			stop  []docker.BGStopOptions
			force []bool
		}{
			{args: []string{"stop"}, stop: []docker.BGStopOptions{{}}},
			{args: []string{"stop", "-t", "-1"}, stop: []docker.BGStopOptions{{Timeout: &indefinite}}},
			{
				args: []string{"stop", "-t", "0", "-s", "SIGINT"},
				stop: []docker.BGStopOptions{{Timeout: &zero, Signal: "SIGINT"}},
			},
			{
				args: []string{"restart", "--timeout", "5", "--signal", "SIGUSR1"},
				stop: []docker.BGStopOptions{{Timeout: &five, Signal: "SIGUSR1"}},
			},
			{args: []string{"remove"}, force: []bool{false}},
			{args: []string{"rm", "-f"}, force: []bool{true}},
			{args: []string{"remove", "--force"}, force: []bool{true}},
		} {
			t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
				p := newProbe()
				var out, stderr bytes.Buffer
				args := append(append([]string{"bg"}, tt.args...), "backend")
				code := runWithExitCodeAndDeps(base, &out, &stderr, dockerDeps{api: p}, args)
				if code != 0 || out.Len() != 0 || stderr.Len() != 0 {
					t.Fatal(code, out.String(), stderr.String())
				}

				if !reflect.DeepEqual(p.stopOptions, tt.stop) || !slices.Equal(p.removeForces, tt.force) {
					t.Fatalf(
						"stop options %+v, force %v; want %+v and %v",
						p.stopOptions, p.removeForces, tt.stop, tt.force,
					)
				}
			})
		}
	})

	t.Run("reject before lookup", func(t *testing.T) {
		for _, tt := range []struct {
			args []string
			want string
		}{
			{[]string{"start"}, "requires at least 1 arg"},
			{[]string{"stop"}, "requires at least 1 arg"},
			{[]string{"restart"}, "requires at least 1 arg"},
			{[]string{"remove"}, "requires at least 1 arg"},
			{[]string{"rm"}, "requires at least 1 arg"},
			{[]string{"start", "--timeout", "0", "backend"}, "unknown flag: --timeout"},
			{[]string{"stop", "--force", "backend"}, "unknown flag: --force"},
			{[]string{"restart", "--force", "backend"}, "unknown flag: --force"},
			{[]string{"remove", "--signal", "SIGINT", "backend"}, "unknown flag: --signal"},
			{[]string{"stop", "-t", "-2", "backend"}, "--timeout must be at least -1"},
			{[]string{"restart", "--signal=", "backend"}, "--signal must not be blank"},
			{[]string{"stop", "--signal", " \t", "backend"}, "--signal must not be blank"},
		} {
			t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
				p := newProbe()
				var out, stderr bytes.Buffer
				args := append([]string{"bg"}, tt.args...)
				code := runWithExitCodeAndDeps(base, &out, &stderr, dockerDeps{api: p}, args)
				if code != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), tt.want) {
					t.Fatal(code, out.String(), stderr.String())
				}

				if len(p.lifecycleTrace) != 0 {
					t.Fatal("validation reached Docker:", p.lifecycleTrace)
				}
			})
		}
	})

	t.Run("cancel", func(t *testing.T) {
		for _, stage := range []string{"resolve", "action"} {
			t.Run(stage, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				p := newProbe()
				want := []string{"resolve:backend"}
				if stage == "resolve" {
					p.beforeResolve = func(context.Context, string) { cancel() }
				} else {
					p.onLifecycleAction = func(context.Context, string) error {
						cancel()

						return nil
					}
					want = append(want, "resolve:frontend", "stop:a")
				}

				cmd := newRootCmdWithDeps(base, dockerDeps{api: p})
				cmd.SetArgs([]string{"bg", "stop", "backend", "frontend"})
				var out, stderr bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&stderr)
				err := cmd.ExecuteContext(ctx)
				code := exitCodeFromError(err, &stderr)
				if code != 1 || !errors.Is(err, context.Canceled) || out.Len() != 0 {
					t.Fatal(code, out.String(), stderr.String(), err)
				}

				if !slices.Equal(p.lifecycleTrace, want) {
					t.Fatalf("trace %v, want %v", p.lifecycleTrace, want)
				}
			})
		}
	})
}

func TestBGLifecycleAttach(t *testing.T) {
	base := t.TempDir()
	backend := docker.BGContainer{ID: "a", UUID: bgTestUUID, Name: "backend", Project: "demo"}
	newProbe := func() *bgLifecycleAttachProbe {
		return &bgLifecycleAttachProbe{bgCLIProbe: &bgCLIProbe{
			fakeDocker: newFakeDocker(0, false),
			resolved:   map[string]docker.BGContainer{"backend": backend, bgTestUUID: backend},
		}}
	}

	for _, binding := range []struct{ verb, flag string }{{"start", "-a"}, {"restart", "--attach"}} {
		verb, flag := binding.verb, binding.flag
		t.Run(verb, func(t *testing.T) {
			for _, tt := range []struct {
				name                         string
				ttyErr, actionErr, attachErr error
				extraArg, diagnostic         string
				trace                        []string
				code                         int
			}{
				{
					name: "success", trace: []string{"tty", "resolve:backend", verb + ":a", "attach:a"},
				},
				{
					name: "no TTY", ttyErr: docker.ErrNoTTY, code: 1, diagnostic: "run in an interactive terminal",
					trace: []string{"tty"},
				},
				{
					name: "duplicate target", extraArg: bgTestUUID, code: 1,
					diagnostic: "--attach requires exactly one target",
				},
				{
					name: "readiness failed", actionErr: errors.New("session not ready"), code: 1,
					diagnostic: bgTestUUID + ": session not ready",
					trace:      []string{"tty", "resolve:backend", verb + ":a"},
				},
				{
					name: "attach failed", attachErr: docker.ErrNoTTY, code: 1,
					diagnostic: bgTestUUID + ": " + docker.ErrNoTTY.Error() + " — run in an interactive terminal",
					trace:      []string{"tty", "resolve:backend", verb + ":a", "attach:a"},
				},
				{
					name: "terminal exit failure", attachErr: &docker.ExitError{Code: 23}, code: 23,
					diagnostic: bgTestUUID + ": container exited with code 23",
					trace:      []string{"tty", "resolve:backend", verb + ":a", "attach:a"},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					p := newProbe()
					p.ttyErr, p.errorAttach = tt.ttyErr, tt.attachErr
					p.onLifecycleAction = func(context.Context, string) error { return tt.actionErr }

					args := []string{"bg", "--quiet", verb, flag, "backend"}

					if tt.extraArg != "" {
						args = append(args, tt.extraArg)
					}

					var out, stderr bytes.Buffer
					code := runWithExitCodeAndDeps(base, &out, &stderr, dockerDeps{api: p}, args)
					trace := p.lifecycleTrace

					if code != tt.code || !slices.Equal(trace, tt.trace) || out.Len() != 0 {
						t.Fatalf("exit %d, trace %v, stdout %q, stderr %q", code, trace, out.String(), stderr.String())
					}

					if tt.diagnostic == "" {
						if stderr.Len() != 0 || p.attached != backend {
							t.Fatalf("exit %d, stderr %q, attached %+v", code, stderr.String(), p.attached)
						}

						return
					}

					if !strings.Contains(stderr.String(), tt.diagnostic) {
						t.Fatalf("exit %d, stderr %q, want %q", code, stderr.String(), tt.diagnostic)
					}
				})
			}
		})
	}

	for _, verb := range []string{"stop", "rm"} {
		t.Run(verb, func(t *testing.T) {
			p := newProbe()
			var out, stderr bytes.Buffer
			args := []string{"bg", verb, "-a", "backend"}
			code := runWithExitCodeAndDeps(base, &out, &stderr, dockerDeps{api: p}, args)
			unknownFlag := strings.Contains(stderr.String(), "unknown shorthand flag: 'a'")

			if code != 1 || !unknownFlag || out.Len() != 0 || len(p.lifecycleTrace) != 0 {
				t.Fatalf(
					"exit %d, trace %v, stdout %q, stderr %q", code, p.lifecycleTrace, out.String(), stderr.String(),
				)
			}
		})
	}
}

type bgLifecycleAttachProbe struct {
	*bgCLIProbe
	attached docker.BGContainer
}

func (p *bgLifecycleAttachProbe) CheckTTY() error {
	p.lifecycleTrace = append(p.lifecycleTrace, "tty")

	return p.bgCLIProbe.CheckTTY()
}

func (p *bgLifecycleAttachProbe) AttachResolvedBG(_ context.Context, row docker.BGContainer) error {
	p.lifecycleTrace = append(p.lifecycleTrace, "attach:"+row.ID)
	p.attached = row

	return p.errorAttach
}
