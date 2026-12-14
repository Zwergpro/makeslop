package docker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
	"golang.org/x/term"
)

type bgExecClient struct {
	bgIdentityClient
	execID     string
	opts       moby.ExecCreateOptions
	attachOpts moby.ExecAttachOptions
	status     int
	connection net.Conn
	createErr  error
	resizedID  string
	resizeSize moby.ExecResizeOptions
	onAttach   func()
}

func (f *bgExecClient) ExecCreate(
	_ context.Context,
	id string,
	opts moby.ExecCreateOptions,
) (moby.ExecCreateResult, error) {
	f.execID = id
	f.opts = opts

	return moby.ExecCreateResult{ID: "exec-id"}, f.createErr
}

func (f *bgExecClient) ExecAttach(
	_ context.Context,
	_ string,
	opts moby.ExecAttachOptions,
) (moby.ExecAttachResult, error) {
	f.attachOpts = opts

	if f.onAttach != nil {
		f.onAttach()
	}

	return moby.ExecAttachResult{HijackedResponse: moby.NewHijackedResponse(f.connection, "")}, nil
}

func (f *bgExecClient) ExecInspect(
	_ context.Context,
	_ string,
	_ moby.ExecInspectOptions,
) (moby.ExecInspectResult, error) {
	return moby.ExecInspectResult{ExitCode: f.status}, nil
}

func (f *bgExecClient) ExecResize(
	_ context.Context,
	id string,
	opts moby.ExecResizeOptions,
) (moby.ExecResizeResult, error) {
	f.resizedID = id
	f.resizeSize = opts

	return moby.ExecResizeResult{}, nil
}

type bgHalfCloseConn struct {
	net.Conn
	eof chan struct{}
}

func (c bgHalfCloseConn) CloseWrite() error {
	close(c.eof)

	return nil
}

func TestBGExecCommand(t *testing.T) {
	for _, tt := range []struct {
		name, target           string
		attach, tty, omitShell bool
		state                  container.ContainerState
		argv, want             []string
		code                   int
		createErr              error
		wantErr                string
	}{
		{name: "no TTY", state: "running", argv: []string{"prog"}},
		{name: "attach to stopped session", tty: true, state: "exited", attach: true, wantErr: "bg start " + testBGUUID},
		{
			name:   "new or existing session",
			tty:    true,
			state:  "running",
			attach: true,
			want:   []string{"zmx", "attach", "agent", "/bin/zsh"},
		},
		{
			name: "attach still requires shell metadata", tty: true, state: "running", attach: true,
			omitShell: true, wantErr: "has no configured shell metadata",
		},
		{name: "missing command", tty: true, state: "running", wantErr: "command is required"},
		{
			name: "exec in stopped session", target: "backend", tty: true, state: "exited",
			argv: []string{"prog"}, wantErr: "bg start backend",
		},
		{
			name: "exec in paused session", tty: true, state: "paused",
			argv: []string{"prog"}, wantErr: `state "paused"`,
		},
		{
			name:      "independent argv and exit without shell metadata",
			target:    "backend",
			tty:       true,
			state:     "running",
			omitShell: true,
			argv:      []string{"prog", "-T", "--"},
			want:      []string{"prog", "-T", "--"},
			code:      23,
		},
		{
			name:      "container stops during attach",
			tty:       true,
			state:     "running",
			attach:    true,
			want:      []string{"zmx", "attach", "agent", "/bin/zsh"},
			createErr: errors.New("container is not running"),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			stdinEOF := make(chan struct{})
			f := &bgExecClient{
				bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, tt.state)},
				connection:       bgHalfCloseConn{a, stdinEOF},
				status:           tt.code,
				createErr:        tt.createErr,
			}
			target := tt.target
			if target == "" {
				target = testBGUUID
			} else {
				f.items = []container.Summary{bgNamedSummary(testBGUUID, "daemon-id", target)}
				f.result.Container.Config.Labels[bgNameLabel] = target
			}
			if tt.omitShell {
				delete(f.result.Container.Config.Labels, bgShellLabel)
			}

			var out bytes.Buffer
			d, err := New(
				WithClient(f),
				WithTTYCheck(func() bool { return tt.tty }),
				WithRawMode(func(int) (*term.State, error) { return nil, nil }),
				WithStreams(strings.NewReader(""), &out),
			)
			if err != nil {
				t.Fatal(err)
			}

			d.getTTYSize = func(int) (int, int, error) { return 91, 37, nil }
			joined := false
			d.resizeGoroutineHook = func() { joined = true }
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			if tt.want != nil && tt.createErr == nil {
				go func() {
					defer b.Close()

					select {
					case <-ctx.Done():
					case <-stdinEOF:
						_, _ = io.WriteString(b, "tail")
					}
				}()
			} else {
				_ = b.Close()
			}

			if tt.attach {
				err = d.AttachBG(ctx, target)
			} else {
				err = d.ExecBG(ctx, target, ExecOptions{Argv: tt.argv, Interactive: true, TTY: true})
			}

			switch {
			case !tt.tty:
				if !errors.Is(err, ErrNoTTY) || f.execID != "" || f.inspected != "" {
					t.Fatalf("TTY: %v", err)
				}

				return
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || f.execID != "" {
					t.Fatalf("error %v, exec container %q; want %q and no exec", err, f.execID, tt.wantErr)
				}

				return
			case tt.createErr != nil:
				if !errors.Is(err, tt.createErr) {
					t.Fatalf("attach race: %v", err)
				}

				return
			case tt.code != 0:
				var exit *ExitError

				if !errors.As(err, &exit) || exit.Code != tt.code {
					t.Fatalf("status: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}

			correctTarget := f.execID == "daemon-id" && f.opts.WorkingDir == "/workspace/demo" && f.opts.User == "1000"
			if !correctTarget || !f.opts.TTY || !f.opts.AttachStdin || !slices.Equal(f.opts.Cmd, tt.want) {
				t.Fatalf("exec %q %+v", f.execID, f.opts)
			}

			if slices.Contains(f.opts.Env, "ZMX_DIR=/tmp/makeslop-zmx") != tt.attach {
				t.Fatalf("env: %v", f.opts.Env)
			}

			resized := f.resizedID == "exec-id" && f.resizeSize.Width == 91 && f.attachOpts.ConsoleSize.Height == 37
			if out.String() != "tail" || !resized || !joined {
				t.Fatalf("stream=%q resize=%q/%+v joined=%v", out.String(), f.resizedID, f.resizeSize, joined)
			}
		})
	}
}

func TestAttachResolvedBG(t *testing.T) {
	const (
		alias = "backend"
		id    = "daemon-id"
	)

	for _, tt := range []struct {
		name, currentID string
		state           container.ContainerState
		wantErr         string
	}{
		{name: "original ID", currentID: id, state: "running"},
		{name: "replaced ID", currentID: "replacement-id", state: "running", wantErr: "changed identity"},
		{name: "stopped session", currentID: id, state: "exited", wantErr: "bg start " + testBGUUID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			_ = b.Close()

			f := &bgExecClient{
				bgIdentityClient: bgIdentityClient{
					result: bgInspection(testBGUUID, "running"),
					items:  []container.Summary{bgNamedSummary(testBGUUID, id, alias)},
				},
				connection: a,
			}
			f.result.Container.Config.Labels[bgNameLabel] = alias
			d, err := New(
				WithClient(f),
				WithTTYCheck(func() bool { return true }),
				WithRawMode(func(int) (*term.State, error) { return nil, nil }),
				WithStreams(strings.NewReader(""), io.Discard),
			)
			if err != nil {
				t.Fatal(err)
			}

			row, err := d.ResolveBG(t.Context(), alias)
			if err != nil || row.ID != id || f.listCalls != 1 {
				t.Fatalf("resolve: %+v, %v, list calls %d", row, err, f.listCalls)
			}

			f.items = []container.Summary{bgNamedSummary(secondBGUUID, "other-id", alias)}
			f.result = bgInspection(testBGUUID, tt.state)
			f.result.Container.ID = tt.currentID
			f.listCalls, f.inspectCalls = 0, 0

			err = d.AttachResolvedBG(t.Context(), row)
			if f.listCalls != 0 || f.inspectCalls != 1 || f.inspected != "makeslop-"+testBGUUID {
				t.Fatalf("attach queried %q, list calls %d, inspect calls %d", f.inspected, f.listCalls, f.inspectCalls)
			}

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || f.execID != "" {
					t.Fatalf("attach: %v, want %q and no exec (ID %q)", err, tt.wantErr, f.execID)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			wantCmd := []string{"zmx", "attach", "agent", "/bin/zsh"}
			correctTarget := f.execID == id && f.opts.User == "1000" && f.opts.WorkingDir == "/workspace/demo"
			correctCommand := slices.Equal(f.opts.Cmd, wantCmd) && slices.Equal(f.opts.Env, bgZMXEnv)

			if !correctTarget || !f.opts.TTY || !correctCommand {
				t.Fatalf("exec %q %+v", f.execID, f.opts)
			}
		})
	}
}

func TestBGExecCancelledWhileIdle(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	stdin, write := io.Pipe()
	defer func() { _ = write.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &bgExecClient{
		bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
		connection:       a,
		onAttach:         cancel,
	}
	d, err := New(
		WithClient(f),
		WithTTYCheck(func() bool { return true }),
		WithRawMode(func(int) (*term.State, error) { return nil, nil }),
		WithStreams(stdin, io.Discard),
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := d.AttachBG(ctx, testBGUUID); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled idle attach: %v", err)
	}

	if _, err := write.Write([]byte("input")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("stdin wasn't closed: %v", err)
	}
}
