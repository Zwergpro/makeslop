package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
	"golang.org/x/term"
)

type bgExecClient struct {
	bgIdentityClient
	execID       string
	opts         moby.ExecCreateOptions
	attachOpts   moby.ExecAttachOptions
	execAttaches int
	execInspects int
	startIDs     []string
	startOpts    moby.ExecStartOptions
	status       int
	connection   net.Conn
	createErr    error
	startErr     error
	resizedID    string
	resizeSize   moby.ExecResizeOptions
	onAttach     func()
	onInspect    func()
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
	f.execAttaches++
	f.attachOpts = opts

	if f.onAttach != nil {
		f.onAttach()
	}

	return moby.ExecAttachResult{HijackedResponse: moby.NewHijackedResponse(f.connection, "")}, nil
}

func (f *bgExecClient) ExecStart(
	_ context.Context,
	id string,
	opts moby.ExecStartOptions,
) (moby.ExecStartResult, error) {
	f.startIDs = append(f.startIDs, id)
	f.startOpts = opts

	return moby.ExecStartResult{}, f.startErr
}

func (f *bgExecClient) ExecInspect(
	_ context.Context,
	_ string,
	_ moby.ExecInspectOptions,
) (moby.ExecInspectResult, error) {
	f.execInspects++

	if f.onInspect != nil {
		f.onInspect()
	}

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
		{
			name: "attach to stopped session", tty: true, state: "exited", attach: true,
			wantErr: "bg start " + testBGUUID,
		},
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

func TestBGExecModes(t *testing.T) {
	t.Run("non-TTY pipeline drains both streams after stdin EOF", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()

		stdin, inputWriter, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		defer inputWriter.Close()

		const input = "input"
		if _, err := io.WriteString(inputWriter, input); err != nil {
			t.Fatal(err)
		}

		if err := inputWriter.Close(); err != nil {
			t.Fatal(err)
		}

		stdinEOF := make(chan struct{})
		f := &bgExecClient{
			bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
			connection:       bgHalfCloseConn{a, stdinEOF},
			status:           17,
		}

		var stdout, stderr bytes.Buffer
		assertOutput := func() {
			t.Helper()

			if stdout.String() != "out" || stderr.String() != "err" {
				t.Fatalf("stdout %q, stderr %q; want out and err", &stdout, &stderr)
			}
		}
		f.onInspect = assertOutput
		d, err := New(
			WithClient(f),
			WithTTYCheck(func() bool { return false }),
			WithStreams(stdin, &stdout),
		)
		if err != nil {
			t.Fatal(err)
		}

		peerDone := make(chan error, 1)

		go func() {
			defer b.Close()

			got := make([]byte, len(input))
			if _, err := io.ReadFull(b, got); err != nil {
				peerDone <- err

				return
			}

			if string(got) != input {
				peerDone <- fmt.Errorf("input %q, want %q", got, input)

				return
			}

			select {
			case <-stdinEOF:
			case <-ctx.Done():
				peerDone <- ctx.Err()

				return
			}

			if _, err := b.Write(sshDockerFrame(stdcopy.Stdout, []byte("out"))); err != nil {
				peerDone <- err

				return
			}

			_, err := b.Write(sshDockerFrame(stdcopy.Stderr, []byte("err")))
			peerDone <- err
		}()

		env := []string{"A=x,y", "B=2"}
		err = d.ExecBG(ctx, testBGUUID, ExecOptions{
			Argv: []string{"prog"}, Interactive: true, Env: env, Workdir: "/app", Stderr: &stderr,
		})
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 17 {
			t.Fatalf("exec: %v, want exit 17", err)
		}

		if err := <-peerDone; err != nil {
			t.Fatal(err)
		}

		assertOutput()

		streams := f.opts.AttachStdin && f.opts.AttachStdout && f.opts.AttachStderr
		process := f.opts.User == "1000" && f.opts.WorkingDir == "/app" && slices.Equal(f.opts.Env, env)
		if !streams || !process || f.opts.TTY || f.opts.Privileged || f.attachOpts.TTY || f.resizedID != "" {
			t.Fatalf("create %+v, attach %+v, resized %q", f.opts, f.attachOpts, f.resizedID)
		}

		if len(f.startIDs) != 0 || f.execAttaches != 1 || f.execInspects != 1 {
			t.Fatalf("starts %v, attach calls %d, inspect calls %d", f.startIDs, f.execAttaches, f.execInspects)
		}
	})

	t.Run("TTY without input", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		_ = b.Close()

		f := &bgExecClient{
			bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
			connection:       a,
		}
		var raw bool
		var stdin bgExecReadProbe
		d, err := New(
			WithClient(f),
			WithTTYCheck(func() bool { return true }),
			WithRawMode(func(int) (*term.State, error) { raw = true; return nil, nil }),
			WithStreams(&stdin, io.Discard),
		)
		if err != nil {
			t.Fatal(err)
		}

		d.getTTYSize = func(int) (int, int, error) { return 91, 37, nil }

		if err := d.ExecBG(t.Context(), testBGUUID, ExecOptions{Argv: []string{"prog"}, TTY: true}); err != nil {
			t.Fatal(err)
		}

		if raw || stdin.read.Load() || stdin.closed || f.opts.AttachStdin {
			t.Fatal("disabled input was attached, read, closed or set raw")
		}

		if f.opts.User != "1000" || f.opts.WorkingDir != "/workspace/demo" || f.opts.Privileged {
			t.Fatalf("process overrides: %+v", f.opts)
		}

		if !f.opts.TTY || !f.attachOpts.TTY || f.resizedID != "exec-id" {
			t.Fatalf("create %+v, attach %+v, resized %q", f.opts, f.attachOpts, f.resizedID)
		}
	})

	t.Run("cancel while idle", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()

		read, write := io.Pipe()
		defer func() {
			if err := errors.Join(write.Close(), read.Close()); err != nil {
				t.Errorf("close stdin pipe: %v", err)
			}
		}()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		f := &bgExecClient{
			bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
			connection:       a,
		}
		d, err := New(
			WithClient(f),
			WithTTYCheck(func() bool { return false }),
			WithStreams(bgExecCancelInput{read, cancel}, io.Discard),
		)
		if err != nil {
			t.Fatal(err)
		}

		err = d.ExecBG(ctx, testBGUUID, ExecOptions{Argv: []string{"prog"}, Interactive: true})
		if !errors.Is(err, context.Canceled) || f.execInspects != 0 {
			t.Fatalf("cancelled exec: %v, inspect calls %d", err, f.execInspects)
		}

		// Bound the write without masking a failure to close stdin during streaming.
		_ = read.CloseWithError(context.DeadlineExceeded)
		if _, err := io.WriteString(write, "input"); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("stdin wasn't closed by streaming: %v", err)
		}
	})

	t.Run("cancel with backpressured stderr and idle stdin pipes", func(t *testing.T) {
		deadline, stream, peer := newSSHTestStream(t)
		ctx, cancel := context.WithCancel(deadline)
		defer cancel()

		stdin, inputWriter, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		defer inputWriter.Close()

		stderrReader, stderr, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stderr.Close()
		defer stderrReader.Close()

		f := &bgExecClient{
			bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
			connection:       stream.Conn,
		}
		d, err := New(WithClient(f), WithStreams(stdin, io.Discard))
		if err != nil {
			t.Fatal(err)
		}

		result := make(chan error, 1)

		go func() {
			result <- d.ExecBG(ctx, testBGUUID, ExecOptions{Argv: []string{"prog"}, Interactive: true, Stderr: stderr})
		}()

		// Use a frame that cannot fit in the local pipe and stop reading after its first byte.
		payload := bytes.Repeat([]byte("x"), 2<<20)
		if _, err := peer.Write(sshDockerFrame(stdcopy.Stderr, payload)); err != nil {
			t.Fatal(err)
		}

		until, _ := deadline.Deadline()
		if err := stderrReader.SetReadDeadline(until); err != nil {
			t.Fatal(err)
		}

		var first [1]byte
		if _, err := io.ReadFull(stderrReader, first[:]); err != nil || first[0] != 'x' {
			t.Fatalf("first output byte %q, err %v", first, err)
		}

		cancel()

		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) || f.execInspects != 0 {
				t.Fatalf("cancelled exec: %v, inspect calls %d", err, f.execInspects)
			}
		case <-deadline.Done():
			t.Fatal("exec did not stop with blocked output and idle input")
		}

		if _, err := io.WriteString(inputWriter, "x"); err != nil {
			t.Fatalf("stdin was closed by exec: %v", err)
		}

		if err := stdin.SetReadDeadline(until); err != nil {
			t.Fatal(err)
		}

		if _, err := io.ReadFull(stdin, first[:]); err != nil || first[0] != 'x' {
			t.Fatalf("stdin was still being read after exec: byte %q, err %v", first, err)
		}
	})

	for _, startErr := range []error{nil, errors.New("start failed")} {
		name := "detach"
		if startErr != nil {
			name = "detach start error"
		}

		t.Run(name, func(t *testing.T) {
			f := &bgExecClient{
				bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
				startErr:         startErr,
			}
			var ttyChecks int
			var stdin bgExecReadProbe
			d, err := New(
				WithClient(f),
				WithTTYCheck(func() bool { ttyChecks++; return false }),
				WithStreams(&stdin, io.Discard),
			)
			if err != nil {
				t.Fatal(err)
			}

			d.getTTYSize = func(int) (int, int, error) { t.Fatal("detach queried console size"); return 0, 0, nil }

			err = d.ExecBG(t.Context(), testBGUUID, ExecOptions{
				Argv: []string{"prog"}, Interactive: true, TTY: true, Detach: true,
			})
			if !errors.Is(err, startErr) {
				t.Fatalf("detach: %v, want %v", err, startErr)
			}

			if !slices.Equal(f.startIDs, []string{"exec-id"}) || f.execAttaches != 0 || f.execInspects != 0 {
				t.Fatalf("starts %v, attach calls %d, inspect calls %d", f.startIDs, f.execAttaches, f.execInspects)
			}

			streams := f.opts.AttachStdin || f.opts.AttachStdout || f.opts.AttachStderr
			localIO := ttyChecks != 0 || stdin.read.Load() || stdin.closed || f.resizedID != ""
			if streams || localIO || !f.opts.TTY || f.startOpts != (moby.ExecStartOptions{Detach: true, TTY: true}) {
				t.Fatalf("create %+v, start %+v, used local I/O: %v", f.opts, f.startOpts, localIO)
			}
		})
	}
}

func TestBGExecStdinFailure(t *testing.T) {
	inputErr := errors.New("local stdin failed")

	t.Run("returns while the peer remains open", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()

		stdinEOF := make(chan struct{})
		f := &bgExecClient{
			bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
			connection:       bgHalfCloseConn{a, stdinEOF},
		}
		d, err := New(WithClient(f), WithStreams(io.NopCloser(iotest.ErrReader(inputErr)), io.Discard))
		if err != nil {
			t.Fatal(err)
		}

		err = d.ExecBG(ctx, testBGUUID, ExecOptions{Argv: []string{"prog"}, Interactive: true})
		if !errors.Is(err, inputErr) || err == inputErr || f.execInspects != 0 {
			t.Fatalf("exec: %v, inspect calls %d; want wrapped stdin failure without inspection", err, f.execInspects)
		}

		select {
		case <-stdinEOF:
			t.Fatal("stdin failure was sent to the child as normal EOF")
		default:
		}
	})

	t.Run("is not masked by remote EOF and status zero", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()

		// Simulate a child that closes its output with status 0 once the input side closes.
		f := &bgExecClient{
			bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
			connection:       bgExecEOFAfterCloseConn{a, b},
		}
		d, err := New(WithClient(f), WithStreams(io.NopCloser(iotest.ErrReader(inputErr)), io.Discard))
		if err != nil {
			t.Fatal(err)
		}

		err = d.ExecBG(ctx, testBGUUID, ExecOptions{Argv: []string{"prog"}, Interactive: true})
		if !errors.Is(err, inputErr) || err == inputErr || f.execInspects != 0 {
			t.Fatalf("exec: %v, inspect calls %d; want wrapped stdin failure without inspection", err, f.execInspects)
		}
	})
}

func TestBGExecEarlyExitWithIdleStdin(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	read, write := io.Pipe()
	defer func() {
		if err := errors.Join(write.Close(), read.Close()); err != nil {
			t.Errorf("close stdin pipe: %v", err)
		}
	}()

	reading := make(chan struct{})
	f := &bgExecClient{
		bgIdentityClient: bgIdentityClient{result: bgInspection(testBGUUID, "running")},
		connection:       a,
		status:           17,
	}
	d, err := New(WithClient(f), WithStreams(bgExecNotifyInput{read, reading}, io.Discard))
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		select {
		case <-reading:
			_ = b.Close()
		case <-ctx.Done():
		}
	}()

	err = d.ExecBG(ctx, testBGUUID, ExecOptions{Argv: []string{"prog"}, Interactive: true})
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 17 || f.execInspects != 1 {
		t.Fatalf("exec: %v, inspect calls %d; want exit 17 with one inspection", err, f.execInspects)
	}
}

type bgExecEOFAfterCloseConn struct {
	net.Conn
	peer net.Conn
}

func (c bgExecEOFAfterCloseConn) Close() error {
	return c.peer.Close()
}

func (c bgExecEOFAfterCloseConn) CloseWrite() error {
	return c.peer.Close()
}

type bgExecNotifyInput struct {
	*io.PipeReader
	reading chan struct{}
}

func (r bgExecNotifyInput) Read(p []byte) (int, error) {
	close(r.reading)

	return r.PipeReader.Read(p)
}

type bgExecReadProbe struct {
	read   atomic.Bool
	closed bool
}

func (r *bgExecReadProbe) Read([]byte) (int, error) {
	r.read.Store(true)

	return 0, io.EOF
}

func (r *bgExecReadProbe) Close() error {
	r.closed = true

	return nil
}

type bgExecCancelInput struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (r bgExecCancelInput) Read(p []byte) (int, error) {
	r.cancel()

	return r.PipeReader.Read(p)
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
