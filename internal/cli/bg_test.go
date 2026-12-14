package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Zwergpro/makeslop/internal/config"
	"github.com/Zwergpro/makeslop/internal/docker"
)

const (
	bgTestUUID       = "018009ac-5fec-4c37-891a-244c91beda77"
	bgTestAliasLabel = "io.makeslop.bg.name=backend"
)

type bgCLIProbe struct {
	*fakeDocker
	bgPreview                     string
	calls                         []string
	rows                          []docker.BGContainer
	listErr                       error
	execOptions                   docker.ExecOptions
	uuid                          string
	ttyErr, errorRun, errorAttach error
	beforeAttach                  func(string)
	beforeRun                     func(context.Context)
	sshTarget                     string
	sshProxy                      func(context.Context, io.Reader, io.Writer, io.Writer) error
	lifecycleTrace                []string
	lifecycleActions              []docker.BGContainer
	stopOptions                   []docker.BGStopOptions
	removeForces                  []bool
	resolved                      map[string]docker.BGContainer
	beforeResolve                 func(context.Context, string)
	onLifecycleAction             func(context.Context, string) error
}

func (p *bgCLIProbe) CheckTTY() error {
	p.calls = append(p.calls, "tty")

	return p.ttyErr
}

func (p *bgCLIProbe) RunBG(ctx context.Context, s docker.BackgroundSpec) error {
	p.calls = append(p.calls, "run")

	if p.beforeRun != nil {
		p.beforeRun(ctx)
	}

	if p.errorRun != nil {
		return p.errorRun
	}

	p.bgPreview = s.ShellCommand()

	return nil
}

func (p *bgCLIProbe) ListBG(context.Context) ([]docker.BGContainer, error) {
	p.calls = append(p.calls, "ls")

	return p.rows, p.listErr
}

func (p *bgCLIProbe) AttachBG(_ context.Context, id string) error {
	p.calls = append(p.calls, "attach")
	p.uuid = id

	if p.beforeAttach != nil {
		p.beforeAttach(id)
	}

	return p.errorAttach
}

func (p *bgCLIProbe) ExecBG(_ context.Context, id string, opts docker.ExecOptions) error {
	p.calls = append(p.calls, "exec")
	p.uuid = id
	opts.Argv = slices.Clone(opts.Argv)
	p.execOptions = opts

	return &docker.ExitError{Code: 23}
}

func (p *bgCLIProbe) SSHProxyBG(ctx context.Context, target string, stdin io.Reader, stdout, stderr io.Writer) error {
	p.calls = append(p.calls, "ssh-proxy")
	p.sshTarget = target

	return p.sshProxy(ctx, stdin, stdout, stderr)
}

func (p *bgCLIProbe) ResolveBG(ctx context.Context, target string) (docker.BGContainer, error) {
	p.lifecycleTrace = append(p.lifecycleTrace, "resolve:"+target)

	if p.beforeResolve != nil {
		p.beforeResolve(ctx, target)
	}

	row, ok := p.resolved[target]
	if !ok {
		return docker.BGContainer{}, errors.New("not found")
	}

	return row, nil
}

func (p *bgCLIProbe) StartBG(ctx context.Context, row docker.BGContainer) error {
	return p.recordLifecycleAction(ctx, "start", row)
}

func (p *bgCLIProbe) StopBG(ctx context.Context, row docker.BGContainer, opts docker.BGStopOptions) error {
	p.stopOptions = append(p.stopOptions, opts)

	return p.recordLifecycleAction(ctx, "stop", row)
}

func (p *bgCLIProbe) RestartBG(ctx context.Context, row docker.BGContainer, opts docker.BGStopOptions) error {
	p.stopOptions = append(p.stopOptions, opts)

	return p.recordLifecycleAction(ctx, "restart", row)
}

func (p *bgCLIProbe) RemoveBG(ctx context.Context, row docker.BGContainer, force bool) error {
	p.removeForces = append(p.removeForces, force)

	return p.recordLifecycleAction(ctx, "remove", row)
}

func (p *bgCLIProbe) recordLifecycleAction(ctx context.Context, verb string, row docker.BGContainer) error {
	p.lifecycleTrace = append(p.lifecycleTrace, verb+":"+row.ID)
	p.lifecycleActions = append(p.lifecycleActions, row)

	if p.onLifecycleAction != nil {
		return p.onLifecycleAction(ctx, row.ID)
	}

	return nil
}

type bgPolicyProbe struct {
	*bgCLIProbe
	checks []string
	trace  []string
}

func (p *bgPolicyProbe) CheckTTY() error {
	p.trace = append(p.trace, "tty")

	return p.bgCLIProbe.CheckTTY()
}

func (p *bgPolicyProbe) Run(ctx context.Context, s docker.ForegroundSpec) error {
	p.trace = append(p.trace, "run")

	return p.fakeDocker.Run(ctx, s)
}

func (p *bgPolicyProbe) RunBG(ctx context.Context, s docker.BackgroundSpec) error {
	p.trace = append(p.trace, "run")

	return p.bgCLIProbe.RunBG(ctx, s)
}

func (p *bgPolicyProbe) AttachBG(ctx context.Context, id string) error {
	p.trace = append(p.trace, "attach")

	return p.bgCLIProbe.AttachBG(ctx, id)
}

func (p *bgPolicyProbe) CheckDaemon(ctx context.Context) error {
	p.checks = append(p.checks, "daemon")
	p.trace = append(p.trace, "daemon")

	return p.fakeDocker.CheckDaemon(ctx)
}

func (p *bgPolicyProbe) ImageExists(ctx context.Context, image string) (bool, error) {
	p.checks = append(p.checks, "image")
	p.trace = append(p.trace, "image")

	return p.fakeDocker.ImageExists(ctx, image)
}

func (p *bgPolicyProbe) NetworkExists(ctx context.Context, name string) (bool, error) {
	p.checks = append(p.checks, "network:"+name)
	p.trace = append(p.trace, "network:"+name)

	return p.fakeDocker.NetworkExists(ctx, name)
}

func TestBGCommands(t *testing.T) {
	t.Run("attach runs after preflight and cache preparation", func(t *testing.T) {
		base, root, ws := runCacheFixture(t)
		cacheDir := filepath.Join(ws, "docs")
		writeCacheConfig(t, root, "cache:\n  local: [docs]\nnetworks: [devnet]\n")
		p := &bgPolicyProbe{bgCLIProbe: &bgCLIProbe{fakeDocker: newFakeDocker(0, true), ttyErr: docker.ErrNoTTY}}
		p.Networks = map[string]bool{"devnet": true}
		deps := dockerDeps{api: p}
		out, _, err := runCmdWithDeps(t, base, deps, "bg", "run", "--attach", "-n")

		if err != nil || !strings.Contains(out, "# Example UUID; no container was created.") || len(p.trace) != 0 {
			t.Fatalf("preview: stdout=%q trace=%v err=%v", out, p.trace, err)
		}
		if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
			t.Fatalf("preview touched cache: %v", err)
		}

		p.ttyErr = nil
		p.ImageErr = errors.New("inspect failed")
		out, _, err = runCmdWithDeps(t, base, deps, "bg", "run", "--attach")

		if err == nil || out != "" || !slices.Equal(p.trace, []string{"daemon", "tty", "image"}) {
			t.Fatalf("failed preflight: stdout=%q trace=%v err=%v", out, p.trace, err)
		}
		if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
			t.Fatalf("failed preflight touched cache: %v", err)
		}

		p.ImageErr, p.trace = nil, nil
		var stdout, stderr bytes.Buffer
		p.beforeRun = func(ctx context.Context) {
			if _, ok := ctx.Deadline(); ok || p.NetworkCtxNoDeadline {
				t.Error("preflight deadline should apply only to preflight")
			}
			if info, err := os.Stat(cacheDir); err != nil || !info.IsDir() {
				t.Errorf("managed cache not prepared at entry to RunBG: %v", err)
			}
		}
		p.beforeAttach = func(id string) {
			if !strings.Contains(stderr.String(), id+"\n") {
				t.Errorf("recovery ID missing before attach: %q", stderr.String())
			}
		}
		code := runWithExitCodeAndDeps(base, &stdout, &stderr, deps, []string{"bg", "run", "--attach", "--quiet"})
		want := []string{"daemon", "tty", "image", "network:devnet", "run", "attach"}

		if code != 0 || stdout.Len() != 0 || !slices.Equal(p.trace, want) {
			t.Fatalf("launch: code=%d stdout=%q stderr=%q trace=%v", code, &stdout, &stderr, p.trace)
		}
	})
	t.Run("shared policy and preflight", func(t *testing.T) {
		base, root, ws := runCacheFixture(t)
		cache := filepath.Join(ws, "docs")
		writeCacheConfig(t, root, "cache:\n  local: [docs]\nnetworks: [devnet]\n")
		p := &bgPolicyProbe{bgCLIProbe: &bgCLIProbe{fakeDocker: newFakeDocker(0, true)}}
		p.Networks = map[string]bool{"devnet": true}
		deps := dockerDeps{api: p}
		out, _, err := runCmdWithDeps(t, base, deps, "bg", "run", "-n")
		if err != nil || !strings.Contains(out, "--network devnet") || len(p.checks) != 0 {
			t.Fatalf("dry run: %q, checks %v, err %v", out, p.checks, err)
		}

		if _, err := os.Stat(cache); !os.IsNotExist(err) {
			t.Fatalf("dry run created cache: %v", err)
		}

		writeCacheConfig(t, root, "cache:\n  static: [./missing:/opt/missing]\nnetworks: [devnet]\n")
		_, _, err = runCmdWithDeps(t, base, deps, "bg", "run")
		if err == nil || !slices.Equal(p.checks, []string{"daemon"}) {
			t.Fatalf("invalid mount: checks %v, err %v", p.checks, err)
		}

		writeCacheConfig(t, root, "cache:\n  local: [docs]\nnetworks: [devnet]\n")
		p.checks = nil
		_, _, err = runCmdWithDeps(t, base, deps, "bg", "run")
		if err != nil || !slices.Equal(p.checks, []string{"daemon", "image", "network:devnet"}) {
			t.Fatalf("run: checks %v, err %v", p.checks, err)
		}

		if _, err := os.Stat(cache); err != nil {
			t.Fatalf("cache not created: %v", err)
		}

		if _, _, err := runCmdWithDeps(t, base, deps, "run"); err != nil {
			t.Fatal(err)
		}

		for _, flag := range []string{"--mount", "--network"} {
			if !slices.Equal(previewFlags(p.bgPreview, flag), previewFlags(p.LastPreview, flag)) {
				t.Errorf("foreground/background %s values differ", flag)
			}
		}
	})
	t.Run("named dry run", func(t *testing.T) {
		base, _, _ := runCacheFixture(t)
		p := &bgPolicyProbe{bgCLIProbe: &bgCLIProbe{fakeDocker: newFakeDocker(0, true)}}
		deps := dockerDeps{api: p}
		out, _, err := runCmdWithDeps(t, base, deps, "bg", "run", "--name", "backend", "-n")
		if err != nil || len(p.trace) != 0 || !strings.Contains(out, bgTestAliasLabel) {
			t.Fatalf("preview: stdout=%q trace=%v err=%v", out, p.trace, err)
		}
	})
	t.Run("invalid name dry run", func(t *testing.T) {
		base, _, _ := runCacheFixture(t)
		for _, tt := range []struct{ name, flag, want string }{
			{name: "empty", flag: "--name=", want: "--name must not be empty"},
			{name: "uppercase", flag: "--name=Backend", want: "invalid background name"},
			{name: "UUID", flag: "--name=" + bgTestUUID, want: "invalid background name"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				p := &bgPolicyProbe{bgCLIProbe: &bgCLIProbe{fakeDocker: newFakeDocker(0, true)}}
				deps := dockerDeps{api: p}
				out, _, err := runCmdWithDeps(t, base, deps, "bg", "run", tt.flag, "-n")
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("expected %q, got %v", tt.want, err)
				}

				if out != "" || len(p.trace) != 0 {
					t.Fatalf("invalid preview: stdout=%q trace=%v", out, p.trace)
				}
			})
		}
	})
	t.Run("creation", func(t *testing.T) {
		setHomeToTestParent(t)
		t.Chdir(t.TempDir())
		base := t.TempDir()
		initWithImage(t, base)

		const shell = "/bin/fish"
		if _, _, err := runCmd(t, base, "config", "set", "shell", shell); err != nil {
			t.Fatal(err)
		}

		writeFile(t, ".makeslop.yaml", "environments:\n  static:\n    ZMX_DIR: /tmp/overridden\n    COLOR: blue\n")
		uuidLine := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\n$`)
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, true)}
		deps := dockerDeps{api: p}
		out, stderr, err := runCmdWithDeps(t, base, deps, "bg", "run")
		if err != nil || !uuidLine.MatchString(out) || stderr != "" || !slices.Equal(p.calls, []string{"run"}) {
			t.Fatalf("run: %q / %q / %v, %v", out, stderr, err, p.calls)
		}

		wantName := "makeslop-" + strings.TrimSpace(out)
		hasName := slices.Contains(previewFlags(p.bgPreview, "--name"), wantName)
		hasShell := strings.HasSuffix(p.bgPreview, "  "+shell)
		hasEnv := slices.Contains(previewFlags(p.bgPreview, "-e"), "COLOR=blue")
		if !hasName || !hasShell || !hasEnv {
			t.Fatalf("background spec does not match launch: %s", p.bgPreview)
		}

		another, _, err := runCmdWithDeps(t, base, deps, "bg", "run")
		if err != nil || another == out {
			t.Fatalf("two runs %q %q, %v", out, another, err)
		}

		t.Run("named detached launch", func(t *testing.T) {
			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, true)}
			out, stderr, err := runCmdWithDeps(t, base, dockerDeps{api: p}, "bg", "run", "--name", "backend")
			if err != nil || !uuidLine.MatchString(out) || stderr != "" || !slices.Equal(p.calls, []string{"run"}) {
				t.Fatalf("run: %q / %q / %v, %v", out, stderr, err, p.calls)
			}

			wantName := "makeslop-" + strings.TrimSpace(out)
			hasDockerName := slices.Contains(previewFlags(p.bgPreview, "--name"), wantName)
			hasAlias := slices.Contains(previewFlags(p.bgPreview, "--label"), bgTestAliasLabel)
			if !hasDockerName || !hasAlias {
				t.Fatalf("background spec does not match launch: %s", p.bgPreview)
			}
		})

		p.calls = nil
		p.errorRun = errors.New("startup failed")

		if out, _, err := runCmdWithDeps(t, base, deps, "bg", "run"); out != "" || !errors.Is(err, p.errorRun) {
			t.Fatalf("startup: %q %v", out, err)
		}

		p.calls = nil
		p.errorRun = nil
		p.ttyErr = docker.ErrNoTTY
		out, _, err = runCmdWithDeps(t, base, deps, "bg", "run", "--attach")
		if out != "" || !errors.Is(err, docker.ErrNoTTY) || !slices.Equal(p.calls, []string{"tty"}) {
			t.Fatalf("non-tty attach run: %q %v %v", out, err, p.calls)
		}

		p.calls = nil
		out, _, err = runCmdWithDeps(t, base, deps, "bg", "run", "--dry-run", "--attach")
		hasCommand := strings.Contains(out, "--name makeslop-") && strings.Contains(out, shell)
		if err != nil || len(p.calls) != 0 || !hasCommand {
			t.Fatalf("dry run: %q %v %v", out, err, p.calls)
		}

		p.calls = nil
		p.ttyErr = nil
		p.errorAttach = errors.New("disconnected")
		cmd := newRootCmdWithDeps(base, deps)
		var stdout, errbuf bytes.Buffer
		cmd.SetArgs([]string{"bg", "run", "--name", "backend", "--attach", "--quiet"})
		cmd.SetOut(&stdout)
		cmd.SetErr(&errbuf)
		p.beforeAttach = func(id string) {
			if errbuf.String() != id+"\n" {
				t.Errorf("UUID not published before attach: %q", errbuf.String())
			}
		}
		err = cmd.ExecuteContext(t.Context())
		published := stdout.Len() == 0 && uuidLine.MatchString(errbuf.String())
		if !errors.Is(err, p.errorAttach) || !published || !slices.Equal(p.calls, []string{"tty", "run", "attach"}) {
			t.Fatalf("immediate attach: %v %q %q %v", err, stdout.String(), errbuf.String(), p.calls)
		}

		if !slices.Contains(previewFlags(p.bgPreview, "--label"), bgTestAliasLabel) {
			t.Fatalf("missing alias label in attached launch: %s", p.bgPreview)
		}
	})
	t.Run("management without settings", func(t *testing.T) {
		base := t.TempDir()
		t.Chdir(t.TempDir())
		writeFile(t, filepath.Join(base, config.SettingsFile), "not-json")
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false)}
		deps := dockerDeps{api: p}
		t.Run("list", func(t *testing.T) {
			wantHeader := []string{"UUID", "NAME", "PROJECT", "STATE", "IMAGE"}
			out, _, err := runCmdWithDeps(t, base, deps, "bg", "ls")
			if err != nil || !slices.Equal(strings.Fields(out), wantHeader) {
				t.Errorf("empty ls: %q, %v", out, err)
			}

			const unnamedUUID = "a4503e67-d64c-4c13-bbd0-fbad7f52182a"
			p.rows = []docker.BGContainer{
				{UUID: bgTestUUID, Name: "backend", Project: "project\nname", State: "exited", Image: "img"},
				{UUID: unnamedUUID, Project: "project", State: "running", Image: "img"},
			}
			out, _, err = runCmdWithDeps(t, base, deps, "bg", "ls", "-a")
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if err != nil || len(lines) != 3 {
				t.Fatalf("ls: %q, %v", out, err)
			}

			header, named, unnamed := lines[0], lines[1], lines[2]
			if !slices.Equal(strings.Fields(header), wantHeader) {
				t.Errorf("header: %q", header)
			}

			wantNamed := []string{bgTestUUID, "backend", "project?name", "exited", "img"}
			wantUnnamed := []string{unnamedUUID, "-", "project", "running", "img"}
			if !slices.Equal(strings.Fields(named), wantNamed) || !slices.Equal(strings.Fields(unnamed), wantUnnamed) {
				t.Fatalf("named: %q; unnamed: %q", named, unnamed)
			}
		})

		for _, target := range []string{bgTestUUID, "backend"} {
			p.calls = nil
			out, errText, err := runCmdWithDeps(t, base, deps, "bg", "attach", target)
			silent := out == "" && errText == ""
			calledTarget := p.uuid == target && slices.Equal(p.calls, []string{"attach"})
			if err != nil || !silent || !calledTarget {
				t.Fatalf("attach %s: %q %q %v %v", target, out, errText, err, p.calls)
			}

			if _, _, err := runCmdWithDeps(t, base, deps, "bg", "attach", target, "extra"); err == nil {
				t.Fatalf("attach %s accepted extra args", target)
			}
		}

		bad := dockerDeps{api: dockerNewErrStub{errors.New("docker config failed")}}

		if _, _, err := runCmdWithDeps(t, base, bad, "version"); err != nil {
			t.Fatal(err)
		}

		if _, _, err := runCmdWithDeps(t, base, bad, "bg", "ls"); err == nil {
			t.Fatal("missing daemon error")
		}
	})
}

func TestBGExecCommand(t *testing.T) {
	base := t.TempDir()
	t.Chdir(t.TempDir())
	writeFile(t, filepath.Join(base, config.SettingsFile), "not-json")

	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{name: "missing command", args: []string{"backend"}, want: "command is required"},
		{name: "separator without command", args: []string{"backend", "--"}, want: "command is required"},
		{
			name: "separator before alias",
			args: []string{"--", "backend", "prog"},
			want: "UUID or name must precede '--'",
		},
		{name: "separator before UUID", args: []string{"--", bgTestUUID}, want: "UUID or name must precede '--'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false)}
			args := append([]string{"bg", "exec"}, tt.args...)
			_, _, err := runCmdWithDeps(t, base, dockerDeps{api: p}, args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) || len(p.calls) != 0 {
				t.Fatalf("exec %v: error %v, calls %v; want %q and no Docker calls", tt.args, err, p.calls, tt.want)
			}
		})
	}

	for _, tt := range []struct{ args, want []string }{
		{[]string{"backend", "--", "prog", "-T", "--"}, []string{"prog", "-T", "--"}},
		{[]string{bgTestUUID, "--", "prog", "two words", "-n"}, []string{"prog", "two words", "-n"}},
		{[]string{bgTestUUID, "prog", "--", "-n"}, []string{"prog", "--", "-n"}},
		{[]string{bgTestUUID, "prog", "--"}, []string{"prog", "--"}},
		{[]string{bgTestUUID, "--", "--"}, []string{"--"}},
		{[]string{bgTestUUID, "-n"}, []string{"-n"}},
	} {
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false)}
		var out, stderr bytes.Buffer
		args := append([]string{"bg", "exec"}, tt.args...)
		code := runWithExitCodeAndDeps(base, &out, &stderr, dockerDeps{api: p}, args)
		opts := p.execOptions
		calledTarget := p.uuid == tt.args[0] && slices.Equal(p.calls, []string{"exec"})
		defaults := opts.Interactive && opts.TTY && !opts.Detach && opts.Env == nil && opts.Workdir == ""
		if code != 23 || !calledTarget || !slices.Equal(opts.Argv, tt.want) || !defaults {
			t.Errorf(
				"exec %v: code %d, target %q, options %+v, calls %v, stderr %q",
				tt.args, code, p.uuid, opts, p.calls, &stderr,
			)
		}
	}

	t.Run("help", func(t *testing.T) {
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false)}
		out, _, err := runCmdWithDeps(t, base, dockerDeps{api: p}, "bg", "exec", "--help")
		const want = "makeslop bg exec [OPTIONS] <uuid|name> COMMAND [ARG...]"
		if err != nil || !strings.Contains(out, "\n  "+want+"\n") || len(p.calls) != 0 {
			t.Fatalf("help: stdout %q, error %v, calls %v; want %q and no Docker calls", out, err, p.calls, want)
		}
	})
}

func TestBGExecFlags(t *testing.T) {
	base := t.TempDir()

	for _, tt := range []struct {
		name string
		args []string
		want docker.ExecOptions
		err  string
	}{
		{name: "combined shorthand", args: []string{"-it"}, want: docker.ExecOptions{Interactive: true, TTY: true}},
		{name: "no tty or input", args: []string{"-T", "--interactive=false"}},
		{name: "no tty", args: []string{"-T"}, want: docker.ExecOptions{Interactive: true}},
		{
			name: "tty false and no tty", args: []string{"--tty=false", "-T"},
			want: docker.ExecOptions{Interactive: true},
		},
		{
			name: "tty and no tty false", args: []string{"-t", "--no-tty=false"},
			want: docker.ExecOptions{Interactive: true, TTY: true},
		},
		{
			name: "tty conflict resolves to false", args: []string{"-t", "-T", "--tty=false"},
			want: docker.ExecOptions{Interactive: true},
		},
		{name: "tty conflict", args: []string{"-t", "-T"}, err: "--tty and --no-tty"},
		{name: "reversed tty conflict", args: []string{"-T", "-t"}, err: "--tty and --no-tty"},
		{name: "detach", args: []string{"-d"}, want: docker.ExecOptions{Interactive: true, TTY: true, Detach: true}},
		{
			name: "process overrides", args: []string{"-e", "A=x,y", "-e", "B=2", "-w", "/app"},
			want: docker.ExecOptions{Interactive: true, TTY: true, Env: []string{"A=x,y", "B=2"}, Workdir: "/app"},
		},
		{name: "user", args: []string{"--user", "root"}, err: "unknown flag: --user"},
		{name: "privileged", args: []string{"--privileged"}, err: "unknown flag: --privileged"},
		{name: "index", args: []string{"--index", "2"}, err: "unknown flag: --index"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &bgCLIProbe{fakeDocker: newFakeDocker(0, false)}
			var stderr bytes.Buffer

			argv := []string{"prog", "-T", "--", "--privileged"}
			args := append([]string{"bg", "exec"}, tt.args...)
			args = append(args, "backend", "--")
			args = append(args, argv...)

			cmd := newRootCmdWithDeps(base, dockerDeps{api: p})
			cmd.SetArgs(args)
			cmd.SetErr(&stderr)
			err := cmd.ExecuteContext(t.Context())
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) || len(p.calls) != 0 {
					t.Fatalf("error %v, calls %v; want %q and no Docker calls", err, p.calls, tt.err)
				}

				return
			}

			var exit *docker.ExitError
			if !errors.As(err, &exit) || exit.Code != 23 {
				t.Fatalf("exit: %v, want exit 23", err)
			}

			want := tt.want
			want.Argv, want.Stderr = argv, &stderr
			got := p.execOptions
			if p.uuid != "backend" || !slices.Equal(p.calls, []string{"exec"}) {
				t.Fatalf("target %q, calls %v; want backend and one exec", p.uuid, p.calls)
			}

			if !reflect.DeepEqual(got, want) || got.Stderr != &stderr {
				t.Fatalf("options %+v, want %+v", got, want)
			}
		})
	}
}

func TestBGSSHProxy(t *testing.T) {
	base := t.TempDir()
	project := t.TempDir()
	t.Chdir(project)
	writeFile(t, filepath.Join(base, config.SettingsFile), "not-json")
	writeFile(t, ".makeslop.yaml", "networks: [")

	newProbe := func() *bgPolicyProbe {
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, true), ttyErr: docker.ErrNoTTY}

		return &bgPolicyProbe{bgCLIProbe: p}
	}

	t.Run("target and streams", func(t *testing.T) {
		for _, tt := range []struct {
			name, host, target string
			quiet              bool
			status             int
		}{
			{name: "alias", host: "ms-backend", target: "backend"},
			{name: "strip one prefix", host: "ms-ms-backend", target: "ms-backend", quiet: true, status: 23},
			{name: "full UUID", host: "ms-" + bgTestUUID, target: bgTestUUID},
		} {
			t.Run(tt.name, func(t *testing.T) {
				request := []byte{0x00, 0x80, '\r', '\n', 0xff}
				reply := []byte{0xff, 0x00, '\n', 0xfe}
				in := bytes.NewReader(request)
				var out, stderr bytes.Buffer

				p := newProbe()
				p.sshProxy = func(_ context.Context, stdin io.Reader, stdout, diagnostic io.Writer) error {
					if stdin != in || stdout != &out || diagnostic != &stderr {
						t.Fatal("Cobra streams were not passed directly to the proxy")
					}

					got, err := io.ReadAll(stdin)
					if err != nil || !bytes.Equal(got, request) {
						t.Fatalf("stdin: got %x, err %v", got, err)
					}

					_, _ = stdout.Write(reply)
					_, _ = io.WriteString(diagnostic, "diagnostic\n")

					if tt.status != 0 {
						return &docker.ExitError{Code: tt.status}
					}

					return nil
				}

				args := []string{"bg", "ssh-proxy", tt.host}
				if tt.quiet {
					args = append(args, "--quiet")
				}

				cmd := newRootCmdWithDeps(base, dockerDeps{api: p})
				cmd.SetArgs(args)
				cmd.SetIn(in)
				cmd.SetOut(&out)
				cmd.SetErr(&stderr)
				code := exitCodeFromError(cmd.ExecuteContext(t.Context()), &stderr)

				if p.sshTarget != tt.target || !slices.Equal(p.calls, []string{"ssh-proxy"}) {
					t.Fatalf("target %q, calls %v; want %q and one ssh-proxy call", p.sshTarget, p.calls, tt.target)
				}

				if len(p.trace) != 0 || p.Started || len(p.ContainersInspected) != 0 {
					t.Fatalf("unexpected launch or preflight: %v, %v, %v", p.trace, p.Started, p.ContainersInspected)
				}

				if code != tt.status || !bytes.Equal(out.Bytes(), reply) || stderr.String() != "diagnostic\n" {
					t.Fatalf("code %d, stdout %x, stderr %q", code, out.Bytes(), stderr.String())
				}
			})
		}
	})

	t.Run("reject invalid arguments without output or Docker calls", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			args []string
			want string
		}{
			{name: "empty suffix", args: []string{"ms-"}, want: "ms-"},
			{name: "missing prefix", args: []string{"backend"}, want: "ms-"},
			{name: "no args", want: "accepts 1 arg"},
			{name: "extra arg", args: []string{"ms-backend", "extra"}, want: "accepts 1 arg"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				p := newProbe()
				p.sshProxy = func(context.Context, io.Reader, io.Writer, io.Writer) error {
					t.Fatal("invalid arguments reached the proxy")

					return nil
				}
				args := append([]string{"bg", "ssh-proxy"}, tt.args...)
				out, stderr, err := runCmdWithDeps(t, base, dockerDeps{api: p}, args...)
				if err == nil || !strings.Contains(err.Error(), tt.want) || out != "" || stderr != "" {
					t.Fatalf("stdout %q, stderr %q, error %v; want %q", out, stderr, err, tt.want)
				}

				if len(p.calls) != 0 || len(p.trace) != 0 {
					t.Fatalf("unexpected Docker calls: %v; preflight %v", p.calls, p.trace)
				}

				if p.Started || len(p.ContainersInspected) != 0 {
					t.Fatalf("unexpected launch or container inspection: %v, %v", p.Started, p.ContainersInspected)
				}
			})
		}
	})

	t.Run("daemon init failure", func(t *testing.T) {
		initErr := errors.New("docker config failed")
		deps := dockerDeps{api: dockerNewErrStub{initErr}}
		var out, stderr bytes.Buffer
		code := runWithExitCodeAndDeps(base, &out, &stderr, deps, []string{"bg", "ssh-proxy", "ms-backend", "--quiet"})
		if code != 1 || out.Len() != 0 || stderr.String() != "makeslop: docker config failed\n" {
			t.Fatalf("code %d, stdout %q, stderr %q", code, out.String(), stderr.String())
		}
	})

	t.Run("failed lookup does not fall back", func(t *testing.T) {
		lookupErr := errors.New("background target not found")
		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, true)}
		p.sshProxy = func(context.Context, io.Reader, io.Writer, io.Writer) error {
			return lookupErr
		}
		out, stderr, err := runCmdWithDeps(t, base, dockerDeps{api: p}, "bg", "ssh-proxy", "ms-ms-backend")
		if err != lookupErr || out != "" || stderr != "" {
			t.Fatalf("stdout %q, stderr %q, error %v", out, stderr, err)
		}

		if p.sshTarget != "ms-backend" || !slices.Equal(p.calls, []string{"ssh-proxy"}) {
			t.Fatalf("target %q, calls %v", p.sshTarget, p.calls)
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		p := &bgCLIProbe{fakeDocker: newFakeDocker(0, true)}
		p.sshProxy = func(got context.Context, _ io.Reader, _, _ io.Writer) error {
			cancel()
			if got != ctx {
				t.Error("command context was not passed directly to the proxy")
			}

			return got.Err()
		}
		cmd := newRootCmdWithDeps(base, dockerDeps{api: p})
		cmd.SetArgs([]string{"bg", "ssh-proxy", "ms-backend"})
		var out, stderr bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&stderr)

		if err := cmd.ExecuteContext(ctx); err != context.Canceled || out.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("stdout %q, stderr %q, error %v", out.String(), stderr.String(), err)
		}
	})
}
